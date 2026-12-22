package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"webhook-bot/internal/config"
)

type Sender interface {
	Send(context.Context, config.Destination, string, string) error
}

type Update struct {
	ID      int64    `json:"update_id"`
	Message *Message `json:"message"`
}

type Message struct {
	From *struct {
		ID    int64 `json:"id"`
		IsBot bool  `json:"is_bot"`
	} `json:"from"`
	SenderChat *struct {
		ID int64 `json:"id"`
	} `json:"sender_chat"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	ThreadID int64  `json:"message_thread_id"`
	IsTopic  bool   `json:"is_topic_message"`
	Text     string `json:"text"`
}

type Admin struct {
	IDs      map[int64]bool
	Username string
	Sources  int
	Routes   int
	Ready    func() bool
	Sender   Sender
}

func (a Admin) Handle(ctx context.Context, update Update) error {
	m := update.Message
	if m == nil || m.From == nil || m.From.IsBot || m.SenderChat != nil || !a.IDs[m.From.ID] {
		return nil
	}
	if m.Chat.Type != "private" && m.Chat.Type != "group" && m.Chat.Type != "supergroup" {
		return nil
	}
	fields := strings.Fields(m.Text)
	if len(fields) == 0 {
		return nil
	}
	command, username, addressed := strings.Cut(fields[0], "@")
	if addressed && !strings.EqualFold(username, a.Username) {
		return nil
	}
	if m.Chat.Type != "private" && command != "/chatinfo" {
		return nil
	}
	var reply string
	topic := int64(0)
	if m.IsTopic && m.ThreadID > 0 {
		topic = m.ThreadID
	}
	switch command {
	case "/start", "/help":
		reply = "Webhook notification router. Administrator commands:\n/start — usage\n/help — commands\n/status — status\n/chatinfo — current chat and topic IDs (also available in groups)"
	case "/status":
		reply = fmt.Sprintf("Ready: %t\nSources: %d\nEnabled routes: %d", a.Ready(), a.Sources, a.Routes)
	case "/chatinfo":
		reply = fmt.Sprintf("Chat ID: %d\nUser ID: %d", m.Chat.ID, m.From.ID)
		if topic != 0 {
			reply += fmt.Sprintf("\nTopic ID: %d", topic)
		} else {
			reply += "\nTopic ID: none"
		}
	default:
		return nil
	}
	return a.Sender.Send(ctx, config.Destination{ChatID: config.ID(m.Chat.ID), TopicID: config.ID(topic)}, reply, "")
}

// Poll consumes one stream of message updates. Offsets advance after handling
// each command, including ignored messages and failed command responses.
func (c *Client) Poll(ctx context.Context, admin Admin, setReady func(bool), log *slog.Logger) {
	var offset int64
	delay := time.Second
	for ctx.Err() == nil {
		params := struct {
			Offset  int64    `json:"offset"`
			Timeout int      `json:"timeout"`
			Limit   int      `json:"limit"`
			Allowed []string `json:"allowed_updates"`
		}{offset, 20, 50, []string{"message"}}
		var updates []Update
		pollCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := c.call(pollCtx, "getUpdates", params, &updates)
		cancel()
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			setReady(false)
			log.Warn("Telegram polling failed", "error", err)
			wait := delay
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				wait = max(wait, apiErr.RetryAfter)
			}
			if !sleep(ctx, wait) {
				break
			}
			delay = min(delay*2, 30*time.Second)
			continue
		}
		delay = time.Second
		setReady(true)
		for _, update := range updates {
			if ctx.Err() != nil {
				break
			}
			if err := admin.Handle(ctx, update); err != nil {
				log.Warn("admin command delivery failed", "update_id", update.ID, "error", err)
			}
			offset = max(offset, update.ID+1)
		}
	}
	setReady(false)
}
