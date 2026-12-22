package config

import (
	"strings"
	"testing"
)

const validYAML = `
telegram:
  admins: [123]
sources:
  splitter:
    auth:
      mode: hmac
      header: X-Webhook-Signature
      secret_env: SIGNING_SECRET
    event:
      json_path: detail.event
    event_id:
      header: X-Webhook-Splitter-Delivery
routes:
  - name: fallback
    source: splitter
    fallback: true
    destinations: [{chat_id: -100123}]
  - name: up
    source: splitter
    event: node.up
    destinations: [{chat_id: -100123, topic_id: 12}]
`

func fakeEnv(key string) string {
	switch key {
	case "TELEGRAM_BOT_TOKEN":
		return "123:test_token"
	case "SIGNING_SECRET":
		return "a-test-secret"
	default:
		return ""
	}
}

func TestDecodeAndRoutePriority(t *testing.T) {
	cfg, err := Decode(strings.NewReader(validYAML), fakeEnv)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Route("splitter", "node.up"); got == nil || got.Name != "up" || got.Destinations[0].TopicID != 12 {
		t.Fatalf("wrong exact route: %+v", got)
	}
	if got := cfg.Route("splitter", "unknown"); got == nil || got.Name != "fallback" {
		t.Fatalf("wrong fallback: %+v", got)
	}
	if cfg.Route("other", "node.up") != nil {
		t.Fatal("matched other source")
	}
	if cfg.Sources["splitter"].Auth.Algorithm != "sha256" {
		t.Fatal("unexpected HMAC defaults")
	}
}

func TestWildcardRoutePriority(t *testing.T) {
	input := validYAML + `  - name: disabled
    source: splitter
    event: "*"
    enabled: false
    destinations: [{chat_id: -100123}]
  - name: system
    source: splitter
    event: "system.*"
    destinations: [{chat_id: -100123}]
  - name: errors
    source: splitter
    event: "*.error"
    destinations: [{chat_id: -100123}]
  - name: duplicate-wildcard
    source: splitter
    event: "system.*"
    destinations: [{chat_id: -100123}]
  - name: exact
    source: splitter
    event: system.error
    destinations: [{chat_id: -100123}]
`
	cfg, err := Decode(strings.NewReader(input), fakeEnv)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		event string
		want  string
	}{
		{"node.up", "up"},
		{"system.error", "exact"},
		{"system.disk.error", "system"},
		{"system.", "system"},
		{"application.error", "errors"},
		{"System.info", "fallback"},
		{"unknown", "fallback"},
		{"", "fallback"},
	} {
		t.Run(tt.event, func(t *testing.T) {
			route := cfg.Route("splitter", tt.event)
			if route == nil || route.Name != tt.want {
				t.Fatalf("route = %+v, want %s", route, tt.want)
			}
		})
	}
	if cfg.Route("other", "system.disk.error") != nil {
		t.Fatal("wildcard matched another source")
	}
}

func TestWildcardMatching(t *testing.T) {
	for _, tt := range []struct {
		pattern string
		event   string
		want    bool
	}{
		{"*", "", true},
		{"*", "any/path.event", true},
		{"system.*", "system.", true},
		{"system.*", "other.system.info", false},
		{"*.error", "system.error.extra", false},
		{"a*b*c", "abc", true},
		{"a*b*c", "a-middle-b-more-c", true},
		{"a*b*c", "acb", false},
		{"a**c", "ac", true},
		{"*abc*bc", "abc", false},
		{"literal.[x]?+*", "literal.[x]?+value", true},
		{"literal.[x]?+*", "literal.xvalue", false},
		{"система.*", "система.ошибка", true},
	} {
		t.Run(tt.pattern+"/"+tt.event, func(t *testing.T) {
			if got := matchWildcard(tt.pattern, tt.event); got != tt.want {
				t.Fatalf("matchWildcard(%q, %q) = %t, want %t", tt.pattern, tt.event, got, tt.want)
			}
		})
	}
}

func TestLifecycleConfig(t *testing.T) {
	input := strings.Replace(validYAML, "  admins: [123]", `  admins: [123]
  lifecycle:
    timezone: Europe/Moscow
    destinations: [{chat_id: -100123, topic_id: 12}]`, 1)
	cfg, err := Decode(strings.NewReader(input), fakeEnv)
	if err != nil {
		t.Fatal(err)
	}
	if lc := cfg.Telegram.Lifecycle; lc == nil || lc.Location.String() != "Europe/Moscow" || lc.Destinations[0].TopicID != 12 {
		t.Fatalf("unexpected lifecycle configuration: %+v", lc)
	}
	for _, invalid := range []string{
		strings.Replace(input, "Europe/Moscow", "Invalid/Zone", 1),
		strings.Replace(input, "destinations: [{chat_id: -100123, topic_id: 12}]", "destinations: []", 1),
	} {
		if _, err := Decode(strings.NewReader(invalid), fakeEnv); err == nil {
			t.Fatal("accepted invalid lifecycle configuration")
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	for name, input := range map[string]string{
		"unknown field":   validYAML + "bad_field: true\n",
		"missing secret":  strings.ReplaceAll(validYAML, "SIGNING_SECRET", "UNDEFINED"),
		"fractional chat": strings.ReplaceAll(validYAML, "chat_id: -100123", "chat_id: -100123.5"),
		"quoted chat":     strings.ReplaceAll(validYAML, "chat_id: -100123", "chat_id: '-100123'"),
		"invalid topic":   strings.ReplaceAll(validYAML, "topic_id: 12", "topic_id: -1"),
		"duplicate route": validYAML + `  - name: duplicate
    source: splitter
    event: node.up
    destinations: [{chat_id: -123}]
`,
		"duplicate destination": strings.ReplaceAll(validYAML, "[{chat_id: -100123}]", "[{chat_id: -100123}, {chat_id: -100123}]"),
		"invalid template":      strings.ReplaceAll(validYAML, "event: node.up", "event: node.up\n    template: '{{'"),
		"invalid parse mode":    strings.ReplaceAll(validYAML, "event: node.up", "event: node.up\n    parse_mode: MarkdownV2"),
		"unknown source":        strings.ReplaceAll(validYAML, "source: splitter", "source: other"),
		"reserved auth header":  strings.ReplaceAll(validYAML, "X-Webhook-Signature", "X-Webhook-Source"),
		"bad selector":          strings.ReplaceAll(validYAML, "json_path: detail.event", "json_path: detail..event"),
		"multidoc":              validYAML + "---\n{}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode(strings.NewReader(input), fakeEnv); err == nil {
				t.Fatal("expected validation failure")
			}
		})
	}
}
