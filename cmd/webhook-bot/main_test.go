package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"webhook-bot/internal/config"
)

type lifecycleSender func(context.Context, config.Destination, string, string) error

func (s lifecycleSender) Send(ctx context.Context, dest config.Destination, text, mode string) error {
	return s(ctx, dest, text, mode)
}

func TestLifecycleNotifications(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	destinations := []config.Destination{{ChatID: -100123, TopicID: 42}, {ChatID: -100456}}
	lifecycle := &config.Lifecycle{Destinations: destinations, Location: time.FixedZone("MSK", 3*60*60)}
	for _, title := range []string{"✅ Webhook Bot запущен", "🛑 Webhook Bot остановлен"} {
		called := make(chan config.Destination, len(destinations))
		sender := lifecycleSender(func(ctx context.Context, dest config.Destination, text, mode string) error {
			if mode != "HTML" || !strings.Contains(text, "<b>"+title+"</b>") || !strings.HasSuffix(text, " MSK") {
				t.Errorf("unexpected notification: %q, mode %q", text, mode)
			}
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
				t.Error("notification has no bounded deadline")
			}
			called <- dest
			return errors.New("delivery failed")
		})
		notifyLifecycle(context.Background(), sender, nil, title, log)
		if len(called) != 0 {
			t.Fatal("notifications must be optional")
		}
		notifyLifecycle(context.Background(), sender, lifecycle, title, log)
		if len(called) != len(destinations) {
			t.Fatal("not all destinations received notification attempts")
		}
	}
}
