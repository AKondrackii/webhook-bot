package webhook

import (
	"bytes"
	"errors"
	"strings"
	"unicode/utf16"

	"webhook-bot/internal/config"
)

type TemplateData struct {
	Payload   map[string]any
	Source    string
	Event     string
	Route     string
	Timestamp string
	RequestID string
	EventID   string
}

var errOutputLimit = errors.New("template output limit")

type boundedBuffer struct{ buffer bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := 16384 - b.buffer.Len()
	if len(p) > remaining {
		n, _ := b.buffer.Write(p[:remaining])
		return n, errOutputLimit
	}
	return b.buffer.Write(p)
}

func render(route *config.Route, data TemplateData) (string, error) {
	var buf boundedBuffer
	err := route.Compiled.Execute(&buf, data)
	if err != nil && !errors.Is(err, errOutputLimit) {
		return "", err
	}
	text := strings.TrimSpace(strings.ToValidUTF8(buf.buffer.String(), ""))
	if text == "" {
		return "", errors.New("template rendered empty message")
	}
	return truncate(text, errors.Is(err, errOutputLimit)), nil
}

// A conservative UTF-16 limit also fits Telegram's Unicode character limit.
func truncate(text string, forced bool) string {
	const limit = 4096
	const suffix = "\n… [truncated]"
	if !forced && len(utf16.Encode([]rune(text))) <= limit {
		return text
	}
	available := limit - len(utf16.Encode([]rune(suffix)))
	units := 0
	for i, r := range text {
		size := 1
		if r > 0xffff {
			size = 2
		}
		if units+size > available {
			return text[:i] + suffix
		}
		units += size
	}
	return text + suffix
}
