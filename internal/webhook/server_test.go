package webhook

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"webhook-bot/internal/config"
	"webhook-bot/internal/telegram"
)

const testConfig = `
sources:
  splitter:
    auth:
      mode: hmac
      header: X-Webhook-Signature
      secret_env: SPLITTER
    event: {json_path: detail.type}
    event_id: {header: X-Webhook-Splitter-Delivery}
  monitor:
    auth:
      mode: token
      header: X-Token
      secret_env: MONITOR
    event: {header: X-Event}
routes:
  - name: incident
    source: splitter
    event: down
    template: '{{.Payload.detail.description}}'
    destinations:
      - {chat_id: -100111, topic_id: 123}
      - {chat_id: -100222}
  - name: recovery
    source: splitter
    event: up
    destinations: [{chat_id: -100111, topic_id: 456}]
  - name: fallback
    source: splitter
    fallback: true
    destinations: [{chat_id: -100333}]
  - name: monitor
    source: monitor
    event: alert
    destinations: [{chat_id: 123456}]
`

type sent struct {
	dest      config.Destination
	text      string
	parseMode string
}
type fakeSender struct {
	mu        sync.Mutex
	sent      []sent
	fail      config.Destination
	remaining int
	entered   chan struct{}
	release   chan struct{}
}

func (f *fakeSender) Send(ctx context.Context, d config.Destination, text, parseMode string) error {
	f.mu.Lock()
	f.sent = append(f.sent, sent{d, text, parseMode})
	if f.fail == d && f.remaining > 0 {
		f.remaining--
		f.mu.Unlock()
		return &telegram.APIError{Code: 429, Temporary: true, RetryAfter: 2 * time.Second}
	}
	f.mu.Unlock()
	if f.entered != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func makeServer(t *testing.T, sender *fakeSender) *Server {
	t.Helper()
	return makeServerWithConfig(t, sender, testConfig)
}

func makeServerWithConfig(t *testing.T, sender *fakeSender, input string) *Server {
	t.Helper()
	cfg, err := config.Decode(strings.NewReader(input), func(k string) string {
		return map[string]string{"TELEGRAM_BOT_TOKEN": "123:dummy", "SPLITTER": "splitter-secret", "MONITOR": "monitor-secret"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, sender, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestHTMLTemplateAndDate(t *testing.T) {
	f := &fakeSender{}
	input := strings.Replace(testConfig, `template: '{{.Payload.detail.description}}'`, `parse_mode: HTML
    template: '<b>{{.Payload.detail.description}}</b> {{formatDate .Payload.timestamp "Europe/Moscow"}}'`, 1)
	s := makeServerWithConfig(t, f, input)
	data := []byte(`{"detail":{"type":"down","description":"<i>text</i> & more"},"timestamp":"2026-12-22T12:34:56.123Z"}`)
	if w := serve(s, splitterRequest(data, "html")); w.Code != 200 {
		t.Fatalf("HTML message: %d %s", w.Code, w.Body)
	}
	if got := f.sent[0]; got.parseMode != "HTML" || got.text != "<b>&lt;i&gt;text&lt;/i&gt; &amp; more</b> 22.12.2026 15:34:56 MSK" {
		t.Fatalf("wrong HTML delivery: %+v", got)
	}

	long := strings.Repeat("<&😀", 20000)
	data = []byte(fmt.Sprintf(`{"detail":{"type":"down","description":%q},"timestamp":"2026-12-22T12:34:56Z"}`, long))
	if w := serve(s, splitterRequest(data, "html-long")); w.Code != 200 {
		t.Fatalf("long HTML message: %d %s", w.Code, w.Body)
	}
	got := f.sent[2]
	plain := html.UnescapeString(got.text)
	if got.parseMode != "HTML" || !strings.HasPrefix(plain, "<&😀") || !strings.HasSuffix(plain, "[truncated]") || len(utf16.Encode([]rune(plain))) > 4096 || strings.Contains(got.text, "<") {
		t.Fatal("HTML message was not safely truncated")
	}
}

func sign(data []byte) string {
	mac := hmac.New(sha256.New, []byte("splitter-secret"))
	mac.Write(data)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func splitterRequest(body []byte, id string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	r.Header.Set(config.SourceHeader, "splitter")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Webhook-Signature", sign(body))
	r.Header.Set("X-Webhook-Splitter-Delivery", id)
	return r
}

func serve(s *Server, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestSplitterRoutingAndPartialRetry(t *testing.T) {
	f := &fakeSender{fail: config.Destination{ChatID: -100222}, remaining: 1}
	s := makeServer(t, f)
	data := []byte(`{"detail":{"type":"down","description":"<b>*unsafe*</b> & _plain_"}}`)
	w := serve(s, splitterRequest(data, "abc"))
	if w.Code != 503 || w.Header().Get("Retry-After") != "2" {
		t.Fatalf("%d: %s", w.Code, w.Body)
	}
	if len(f.sent) != 2 || f.sent[0].dest.TopicID != 123 || f.sent[0].text != "<b>*unsafe*</b> & _plain_" || f.sent[1].dest.TopicID != 0 {
		t.Fatalf("wrong deliveries: %+v", f.sent)
	}
	w = serve(s, splitterRequest(data, "abc"))
	if w.Code != 200 || len(f.sent) != 3 || f.sent[2].dest.ChatID != -100222 {
		t.Fatalf("wrong partial retry: %d %+v", w.Code, f.sent)
	}
	w = serve(s, splitterRequest(data, "abc"))
	if w.Code != 200 || len(f.sent) != 3 || !strings.Contains(w.Body.String(), "already_delivered") {
		t.Fatalf("wrong duplicate response: %s", w.Body)
	}
	w = serve(s, splitterRequest([]byte(`{"detail":{"type":"up"}}`), "abc"))
	if w.Code != 409 {
		t.Fatalf("expected ID conflict, got %d", w.Code)
	}
	for _, tc := range []struct {
		event string
		dest  config.Destination
	}{
		{"up", config.Destination{ChatID: -100111, TopicID: 456}},
		{"unknown", config.Destination{ChatID: -100333}},
	} {
		body := []byte(fmt.Sprintf(`{"detail":{"type":%q}}`, tc.event))
		w = serve(s, splitterRequest(body, tc.event))
		if w.Code != 200 || f.sent[len(f.sent)-1].dest != tc.dest {
			t.Fatalf("wrong route %s: %d", tc.event, w.Code)
		}
	}
}

func TestGzipAndRejections(t *testing.T) {
	f := &fakeSender{}
	s := makeServer(t, f)
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, _ = zw.Write([]byte(`{"detail":{"type":"up"}}`))
	_ = zw.Close()
	r := splitterRequest(compressed.Bytes(), "gzip")
	r.Header.Set("Content-Encoding", "gzip")
	if w := serve(s, r); w.Code != 200 {
		t.Fatalf("gzip: %d %s", w.Code, w.Body)
	}
	body := []byte(`{"detail":{"type":"up"}}`)
	tests := []struct {
		name   string
		change func(*http.Request)
		status int
	}{
		{"auth", func(r *http.Request) { r.Header.Set("X-Webhook-Signature", "sha256=bad") }, 401},
		{"duplicate auth", func(r *http.Request) { r.Header.Add("X-Webhook-Signature", sign(body)) }, 401},
		{"method", func(r *http.Request) { r.Method = "GET" }, 405},
		{"missing source", func(r *http.Request) { r.Header.Del(config.SourceHeader) }, 400},
		{"duplicate source", func(r *http.Request) { r.Header.Add(config.SourceHeader, "monitor") }, 400},
		{"unknown source", func(r *http.Request) { r.Header.Set(config.SourceHeader, "unknown") }, 404},
		{"wrong source credentials", func(r *http.Request) { r.Header.Set(config.SourceHeader, "monitor") }, 401},
		{"old endpoint", func(r *http.Request) { r.URL.Path = "/webhooks/splitter" }, 404},
		{"content", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, 415},
		{"missing id", func(r *http.Request) { r.Header.Del("X-Webhook-Splitter-Delivery") }, 400},
		{"wrong encoding", func(r *http.Request) { r.Header.Set("Content-Encoding", "br") }, 415},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := splitterRequest(body, tc.name)
			tc.change(r)
			if w := serve(s, r); w.Code != tc.status {
				t.Fatalf("got %d want %d", w.Code, tc.status)
			}
		})
	}
	for _, invalid := range []string{`null`, `[]`, `{} {}`, `{"detail":{"type":"up","type":"down"}}`, `{"detail":{"type":[]}}`} {
		if w := serve(s, splitterRequest([]byte(invalid), "invalid")); w.Code != 400 {
			t.Fatalf("invalid JSON %s got %d", invalid, w.Code)
		}
	}
	s.cfg.HTTP.MaxBodyBytes = 8
	if w := serve(s, splitterRequest(body, "large")); w.Code != 413 {
		t.Fatalf("body limit got %d", w.Code)
	}
	if len(f.sent) != 1 {
		t.Fatalf("unexpected deliveries: %+v", f.sent)
	}
}

func TestHeaderEventAndAuth(t *testing.T) {
	f := &fakeSender{}
	s := makeServer(t, f)
	for _, tc := range []struct {
		secret, event string
		code          int
	}{
		{"wrong", "alert", 401}, {"monitor-secret", "unknown", 422}, {"monitor-secret", "alert", 200},
	} {
		r := httptest.NewRequest("POST", "/webhook", strings.NewReader(`{}`))
		r.Header.Set(config.SourceHeader, "monitor")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Token", tc.secret)
		r.Header.Set("X-Event", tc.event)
		if w := serve(s, r); w.Code != tc.code {
			t.Fatalf("got %d want %d", w.Code, tc.code)
		}
	}
	if len(f.sent) != 1 || f.sent[0].dest.ChatID != 123456 {
		t.Fatalf("wrong deliveries %+v", f.sent)
	}
}

func TestWebhookWildcardRoute(t *testing.T) {
	f := &fakeSender{}
	s := makeServerWithConfig(t, f, testConfig+`  - name: system
    source: splitter
    event: "system.*"
    template: '{{.Event}}'
    destinations: [{chat_id: -100111, topic_id: 789}]
`)
	body := []byte(`{"detail":{"type":"system.error"}}`)
	if w := serve(s, splitterRequest(body, "system-error")); w.Code != 200 {
		t.Fatalf("wildcard webhook: %d %s", w.Code, w.Body)
	}
	if len(f.sent) != 1 || f.sent[0].dest != (config.Destination{ChatID: -100111, TopicID: 789}) || f.sent[0].text != "system.error" {
		t.Fatalf("wrong wildcard delivery: %+v", f.sent)
	}
}

func TestTemplateMissingAndLimit(t *testing.T) {
	f := &fakeSender{}
	s := makeServer(t, f)
	if w := serve(s, splitterRequest([]byte(`{"detail":{"type":"down"}}`), "missing")); w.Code != 422 {
		t.Fatalf("missing field: %d", w.Code)
	}
	long := strings.Repeat("😀", 3000)
	if w := serve(s, splitterRequest([]byte(fmt.Sprintf(`{"detail":{"type":"down","description":%q}}`, long)), "long")); w.Code != 200 {
		t.Fatalf("long message: %d %s", w.Code, w.Body)
	}
	for _, d := range f.sent {
		if len(utf16.Encode([]rune(d.text))) > 4096 || !strings.HasSuffix(d.text, "[truncated]") {
			t.Fatal("message was not safely truncated")
		}
	}
}

func TestConcurrentDuplicate(t *testing.T) {
	f := &fakeSender{entered: make(chan struct{}, 1), release: make(chan struct{})}
	s := makeServer(t, f)
	data := []byte(`{"detail":{"type":"up"}}`)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- serve(s, splitterRequest(data, "same")) }()
	<-f.entered
	if w := serve(s, splitterRequest(data, "same")); w.Code != 503 {
		t.Fatalf("in-flight duplicate got %d", w.Code)
	}
	close(f.release)
	if w := <-done; w.Code != 200 {
		t.Fatalf("original got %d", w.Code)
	}
	if len(f.sent) != 1 {
		t.Fatal("concurrent duplicate delivered")
	}
}

func TestHealth(t *testing.T) {
	s := makeServer(t, &fakeSender{})
	if w := serve(s, httptest.NewRequest("GET", "/health", nil)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := serve(s, httptest.NewRequest("GET", "/ready", nil)); w.Code != 503 {
		t.Fatal(w.Code)
	}
	s.SetReady(true)
	if w := serve(s, httptest.NewRequest("GET", "/ready", nil)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	s.Close()
	if w := serve(s, httptest.NewRequest("GET", "/ready", nil)); w.Code != 503 {
		t.Fatal(w.Code)
	}
}

func TestTemplateOutputBufferLimit(t *testing.T) {
	f := &fakeSender{}
	s := makeServer(t, f)
	long := strings.Repeat("😀", 20000)
	w := serve(s, splitterRequest([]byte(fmt.Sprintf(`{"detail":{"type":"down","description":%q}}`, long)), "long"))
	if w.Code != 200 {
		t.Fatalf("long output: %d %s", w.Code, w.Body)
	}
	for _, d := range f.sent {
		if len(utf16.Encode([]rune(d.text))) > 4096 || !strings.HasSuffix(d.text, "[truncated]") {
			t.Fatal("output limit not enforced")
		}
	}
}

func TestDedupLimit(t *testing.T) {
	cache := newDedup(config.Dedup{TTL: time.Hour, MaxEntries: 1})
	hash := sha256.Sum256([]byte("event"))
	key, entry, result := cache.acquire("source", "one", hash)
	if result != acquired || entry == nil {
		t.Fatal("failed to acquire")
	}
	if _, _, result := cache.acquire("source", "two", hash); result != full {
		t.Fatal("cache should be full")
	}
	cache.release(key)
	cache.mu.Lock()
	entry.expires = time.Now().Add(-time.Second)
	cache.mu.Unlock()
	if _, _, result := cache.acquire("source", "two", hash); result != acquired {
		t.Fatal("expired record not evicted")
	}
}

// Fixture generated with webhook-splitter/splitter/signing.py, using its
// configurable algorithm, encoding, and prefix.
func TestSplitterSignatureCompatibility(t *testing.T) {
	prefix := "v1="
	auth := config.Auth{Mode: "hmac", Header: "X-Webhook-Signature", Secret: "splitter-secret", Algorithm: "sha384", Encoding: "base64", Prefix: &prefix}
	header := http.Header{}
	header.Set(auth.Header, "v1=Y31LyV1+J16l7P8ZeXIMW2A8iJaYU5O5CuctdW7u8cUrULSRmVNiegEEgCsfvDSw")
	if !authenticate(auth, header, []byte(`{"event":"node.up"}`)) {
		t.Fatal("splitter signature fixture was rejected")
	}
	if authenticate(auth, header, []byte(`{"event":"node.down"}`)) {
		t.Fatal("tampered body was accepted")
	}
}
