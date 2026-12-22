package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"webhook-bot/internal/config"
	"webhook-bot/internal/telegram"
	"webhook-bot/internal/webhook"
)

func main() {
	path := flag.String("config", "config.yaml", "YAML configuration file")
	check := flag.Bool("check", false, "validate configuration and exit without network access")
	flag.Parse()
	if err := run(*path, *check); err != nil {
		slog.Error("application failed", "error", err)
		os.Exit(1)
	}
}

func run(path string, check bool) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	if check {
		fmt.Println("Configuration valid")
		return nil
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := telegram.New(cfg.Telegram)
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	username, err := client.Initialize(startup)
	cancel()
	if err != nil {
		return fmt.Errorf("Telegram initialization: %w", err)
	}
	handler := webhook.New(cfg, client, log)
	listener, err := net.Listen("tcp", cfg.HTTP.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: min(5*time.Second, cfg.HTTP.ReadTimeout),
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.ReadTimeout + cfg.HTTP.DeliveryTimeout + 5*time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	adminIDs := make(map[int64]bool)
	for _, id := range cfg.Telegram.Admins {
		adminIDs[int64(id)] = true
	}
	active := 0
	for _, route := range cfg.Routes {
		if route.Active() {
			active++
		}
	}
	admin := telegram.Admin{IDs: adminIDs, Username: username, Sources: len(cfg.Sources), Routes: active, Ready: handler.Ready, Sender: client}
	handler.SetReady(true)
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		client.Poll(ctx, admin, handler.SetReady, log)
	}()
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	log.Info("server started", "listen", listener.Addr().String(), "sources", len(cfg.Sources), "routes", active)
	defer notifyLifecycle(context.Background(), client, cfg.Telegram.Lifecycle, "🛑 Webhook Bot остановлен", log)
	notifyLifecycle(ctx, client, cfg.Telegram.Lifecycle, "✅ Webhook Bot запущен", log)

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-serverDone:
	}
	handler.Close()
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), cfg.HTTP.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		_ = server.Close()
		return fmt.Errorf("HTTP shutdown: %w", err)
	}
	select {
	case <-pollDone:
	case <-shutdown.Done():
		return errors.New("Telegram polling shutdown timed out")
	}
	log.Info("server stopped")
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

func notifyLifecycle(ctx context.Context, sender telegram.Sender, lifecycle *config.Lifecycle, title string, log *slog.Logger) {
	if lifecycle == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	text := fmt.Sprintf("<b>%s</b>\n<b>Дата:</b> %s", html.EscapeString(title), html.EscapeString(time.Now().In(lifecycle.Location).Format(config.DateLayout)))
	var wg sync.WaitGroup
	for _, destination := range lifecycle.Destinations {
		wg.Go(func() {
			if err := sender.Send(ctx, destination, text, "HTML"); err != nil {
				log.Warn("lifecycle notification failed", "message", title, "chat_id", destination.ChatID, "topic_id", destination.TopicID, "error", err)
			}
		})
	}
	wg.Wait()
}
