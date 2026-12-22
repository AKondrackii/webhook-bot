package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"webhook-bot/internal/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockClient(f roundTripFunc) *Client {
	c := newClient(config.Telegram{Token: "123:dummy", AttemptTimeout: time.Second, MaxAttempts: 3, InitialDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}, "https://example.invalid")
	c.http.Transport = f
	return c
}

func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestSendTopicAndRetry(t *testing.T) {
	calls := 0
	c := mockClient(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/bot123:dummy/sendMessage" {
			t.Fatalf("bad request %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["chat_id"] != float64(-100123456789) || body["message_thread_id"] != float64(42) || body["text"] != "<b>*literal*</b>" {
			t.Fatalf("unexpected payload: %+v", body)
		}
		if _, ok := body["parse_mode"]; ok {
			t.Fatal("plain text must not set parse_mode")
		}
		if calls == 1 {
			return response(500, `{"ok":false,"error_code":500}`), nil
		}
		if calls == 2 {
			return response(429, `{"ok":false,"error_code":429,"parameters":{"retry_after":0}}`), nil
		}
		return response(200, `{"ok":true,"result":{"message_id":1}}`), nil
	})
	if err := c.Send(context.Background(), config.Destination{ChatID: -100123456789, TopicID: 42}, "<b>*literal*</b>", ""); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 attempts, got %d", calls)
	}
}

func TestSendNoTopicAndPermanentFailure(t *testing.T) {
	calls := 0
	c := mockClient(func(r *http.Request) (*http.Response, error) {
		calls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["message_thread_id"]; ok {
			t.Fatal("topic must be omitted")
		}
		return response(403, `{"ok":false,"error_code":403,"description":"private secret"}`), nil
	})
	err := c.Send(context.Background(), config.Destination{ChatID: 42}, "test", "")
	api, ok := err.(*APIError)
	if !ok || api.Temporary || calls != 1 || strings.Contains(err.Error(), "private secret") {
		t.Fatalf("bad permanent error: %v calls=%d", err, calls)
	}
}

func TestSendHTML(t *testing.T) {
	c := mockClient(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["parse_mode"] != "HTML" || body["text"] != "<b>bold</b>" {
			t.Fatalf("unexpected payload: %+v", body)
		}
		return response(200, `{"ok":true,"result":{"message_id":1}}`), nil
	})
	if err := c.Send(context.Background(), config.Destination{ChatID: 42}, "<b>bold</b>", "HTML"); err != nil {
		t.Fatal(err)
	}
}

func TestRetryAfterAboveBoundAndTransportErrors(t *testing.T) {
	calls := 0
	c := mockClient(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(429, `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`), nil
	})
	err := c.Send(context.Background(), config.Destination{ChatID: 1}, "test", "")
	api, ok := err.(*APIError)
	if !ok || api.RetryAfter != time.Minute || !api.Temporary || calls != 1 {
		t.Fatalf("bad retry-after: %v calls=%d", err, calls)
	}
	calls = 0
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return nil, fmt.Errorf("private URL %s", r.URL)
	})
	err = c.Send(context.Background(), config.Destination{ChatID: 1}, "test", "")
	if err == nil || calls != 3 || strings.Contains(err.Error(), "dummy") {
		t.Fatalf("bad transport retry: %v calls=%d", err, calls)
	}
}

func TestRetryAfterHonored(t *testing.T) {
	calls := 0
	c := mockClient(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return response(429, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`), nil
		}
		return response(200, `{"ok":true,"result":{"message_id":1}}`), nil
	})
	c.settings.MaxDelay = 2 * time.Second
	start := time.Now()
	if err := c.Send(context.Background(), config.Destination{ChatID: 1}, "test", ""); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || time.Since(start) < time.Second {
		t.Fatal("retried before Telegram retry_after")
	}
}

func TestMalformedSuccessIsRetried(t *testing.T) {
	calls := 0
	c := mockClient(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(200, `{"ok":true,"result":{}}`), nil
	})
	if err := c.Send(context.Background(), config.Destination{ChatID: 1}, "test", ""); err == nil || calls != 3 {
		t.Fatalf("malformed success was accepted: %v calls=%d", err, calls)
	}
}
