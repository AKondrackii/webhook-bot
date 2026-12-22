package telegram

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"webhook-bot/internal/config"
)

type adminSender struct {
	messages     []string
	destinations []config.Destination
}

func (s *adminSender) Send(_ context.Context, d config.Destination, text, _ string) error {
	s.messages = append(s.messages, text)
	s.destinations = append(s.destinations, d)
	return nil
}

func TestAdminAuthorization(t *testing.T) {
	s := &adminSender{}
	a := Admin{IDs: map[int64]bool{123: true}, Username: "test_bot", Sources: 2, Routes: 4, Ready: func() bool { return true }, Sender: s}
	for _, tc := range []struct {
		input    string
		response bool
		text     string
		topic    config.ID
	}{
		{`{"message":{"from":{"id":999},"chat":{"id":999,"type":"private"},"text":"/start"}}`, false, "", 0},
		{`{"message":{"from":{"id":999},"chat":{"id":-5,"type":"supergroup"},"text":"/chatinfo"}}`, false, "", 0},
		{`{"message":{"from":{"id":123},"chat":{"id":123,"type":"private"},"text":"hello"}}`, false, "", 0},
		{`{"message":{"from":{"id":123},"chat":{"id":-5,"type":"supergroup"},"text":"/status"}}`, false, "", 0},
		{`{"message":{"from":{"id":123},"sender_chat":{"id":-5},"chat":{"id":-5,"type":"supergroup"},"text":"/chatinfo"}}`, false, "", 0},
		{`{"message":{"from":{"id":123},"chat":{"id":123,"type":"private"},"text":"/start"}}`, true, "/help", 0},
		{`{"message":{"from":{"id":123},"chat":{"id":123,"type":"private"},"text":"/help"}}`, true, "/status", 0},
		{`{"message":{"from":{"id":123},"chat":{"id":123,"type":"private"},"text":"/status"}}`, true, "Enabled routes: 4", 0},
		{`{"message":{"from":{"id":123},"chat":{"id":-100123,"type":"supergroup"},"text":"/chatinfo@TEST_BOT","message_thread_id":89,"is_topic_message":true}}`, true, "Topic ID: 89", 89},
		{`{"message":{"from":{"id":123},"chat":{"id":-100123,"type":"supergroup"},"text":"/chatinfo@other_bot"}}`, false, "", 0},
	} {
		var update Update
		if err := json.Unmarshal([]byte(tc.input), &update); err != nil {
			t.Fatal(err)
		}
		before := len(s.messages)
		if err := a.Handle(context.Background(), update); err != nil {
			t.Fatal(err)
		}
		if (len(s.messages) > before) != tc.response {
			t.Fatalf("unexpected response for %s", tc.input)
		}
		if tc.response && (!strings.Contains(s.messages[before], tc.text) || s.destinations[before].TopicID != tc.topic) {
			t.Fatalf("unexpected reply: %s", s.messages[before])
		}
	}
}
