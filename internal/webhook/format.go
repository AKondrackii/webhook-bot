package webhook

import (
	"bytes"
	"encoding/xml"
	"errors"
	"html"
	"io"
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

type boundedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buffer.Len()
	if len(p) > remaining {
		n, _ := b.buffer.Write(p[:remaining])
		return n, errOutputLimit
	}
	return b.buffer.Write(p)
}

func render(route *config.Route, data TemplateData) (string, error) {
	buf := boundedBuffer{limit: 16384}
	if route.ParseMode == "HTML" {
		// HTML entities take more bytes than the visible text.
		buf.limit = 65536
	}
	err := route.Compiled.Execute(&buf, data)
	if err != nil && !errors.Is(err, errOutputLimit) {
		return "", err
	}
	text := strings.TrimSpace(strings.ToValidUTF8(buf.buffer.String(), ""))
	if text == "" {
		return "", errors.New("template rendered empty message")
	}
	forced := errors.Is(err, errOutputLimit)
	if route.ParseMode == "HTML" {
		return truncateHTML(text, forced)
	}
	return truncate(text, forced), nil
}

// Measure the visible text. When the message needs truncating, send the
// shortened text escaped as HTML so no tag or entity is cut in half.
func truncateHTML(text string, forced bool) (string, error) {
	if forced {
		if start := strings.LastIndex(text, "<"); start > strings.LastIndex(text, ">") {
			text = text[:start]
		}
		if start := strings.LastIndex(text, "&"); start > strings.LastIndex(text, ";") {
			text = text[:start]
		}
	}
	decoder := xml.NewDecoder(strings.NewReader(text))
	decoder.Strict = false
	var visible strings.Builder
	for {
		token, err := decoder.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if forced {
				break
			}
			return "", err
		}
		if chars, ok := token.(xml.CharData); ok {
			visible.Write(chars)
		}
	}
	plain := visible.String()
	if strings.TrimSpace(plain) == "" {
		return "", errors.New("template rendered empty message")
	}
	if !forced && len(utf16.Encode([]rune(plain))) <= 4096 {
		return text, nil
	}
	return html.EscapeString(truncate(plain, true)), nil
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
