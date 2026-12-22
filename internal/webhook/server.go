package webhook

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"webhook-bot/internal/config"
	"webhook-bot/internal/telegram"
)

type Server struct {
	cfg     *config.Config
	sender  telegram.Sender
	log     *slog.Logger
	dedup   *dedupCache
	slots   chan struct{}
	ready   atomic.Bool
	closing atomic.Bool
}

func New(cfg *config.Config, sender telegram.Sender, log *slog.Logger) *Server {
	return &Server{cfg: cfg, sender: sender, log: log, dedup: newDedup(cfg.Dedup), slots: make(chan struct{}, cfg.HTTP.MaxConcurrent)}
}

func (s *Server) SetReady(ready bool) { s.ready.Store(ready) }
func (s *Server) Ready() bool         { return s.ready.Load() && !s.closing.Load() }
func (s *Server) Close()              { s.closing.Store(true) }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" || r.URL.Path == "/ready" {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			reply(w, 405, "method_not_allowed", "")
		} else if r.URL.Path == "/ready" && !s.Ready() {
			reply(w, 503, "not_ready", "")
		} else {
			reply(w, 200, "ok", "")
		}
		return
	}
	if r.URL.Path != "/webhook" {
		reply(w, 404, "not_found", "")
		return
	}
	requestID := rand.Text()
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		reply(w, 405, "method_not_allowed", requestID)
		return
	}
	sourceNames := r.Header.Values(config.SourceHeader)
	if len(sourceNames) != 1 || strings.TrimSpace(sourceNames[0]) == "" {
		reply(w, 400, "missing_or_ambiguous_source", requestID)
		return
	}
	sourceName := strings.TrimSpace(sourceNames[0])
	source, exists := s.cfg.Sources[sourceName]
	if !exists {
		reply(w, 404, "unknown_source", requestID)
		return
	}
	if s.closing.Load() {
		retry(w, 1, "shutting_down", requestID)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		retry(w, 1, "overloaded", requestID)
		return
	}
	logger := s.log.With("source", sourceName, "request_id", requestID)
	if delivery := r.Header.Get("X-Webhook-Splitter-Delivery"); len(delivery) == 16 {
		if _, err := hex.DecodeString(delivery); err == nil {
			logger = logger.With("splitter_delivery", delivery)
		}
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (media != "application/json" && !(strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json"))) {
		reply(w, 415, "expected_json_content_type", requestID)
		return
	}
	encoding := strings.TrimSpace(r.Header.Get("Content-Encoding"))
	if len(r.Header.Values("Content-Encoding")) > 1 || (encoding != "" && !strings.EqualFold(encoding, "identity") && !strings.EqualFold(encoding, "gzip")) {
		reply(w, 415, "unsupported_content_encoding", requestID)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.HTTP.MaxBodyBytes))
	if err != nil {
		var sizeErr *http.MaxBytesError
		if errors.As(err, &sizeErr) {
			reply(w, 413, "payload_too_large", requestID)
		} else {
			reply(w, 400, "invalid_body", requestID)
		}
		return
	}
	if !authenticate(source.Auth, r.Header, raw) {
		logger.Warn("webhook authentication failed")
		reply(w, 401, "unauthorized", requestID)
		return
	}
	data, err := decompress(raw, encoding, s.cfg.HTTP.MaxBodyBytes)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			reply(w, 413, "payload_too_large", requestID)
		} else {
			reply(w, 400, "invalid_compressed_body", requestID)
		}
		return
	}
	payload, err := decode(data)
	if err != nil {
		reply(w, 400, "invalid_json_object", requestID)
		return
	}
	event, err := extract(source.Event, r.Header, payload)
	if err != nil {
		reply(w, 400, "invalid_event", requestID)
		return
	}
	route := s.cfg.Route(sourceName, event)
	if route == nil {
		logger.Info("unmatched webhook", "event", event)
		reply(w, 422, "unmatched_event", requestID)
		return
	}
	logger = logger.With("event", event, "route", route.Name)
	eventID := ""
	var rec *record
	if source.EventID != nil {
		eventID, err = extract(*source.EventID, r.Header, payload)
		if err != nil || eventID == "" {
			reply(w, 400, "missing_or_invalid_event_id", requestID)
			return
		}
		fingerprint := sha256.New()
		fingerprint.Write([]byte(event))
		fingerprint.Write([]byte{0})
		fingerprint.Write(data)
		var digest [32]byte
		copy(digest[:], fingerprint.Sum(nil))
		key, entry, result := s.dedup.acquire(sourceName, eventID, digest)
		switch result {
		case conflict:
			logger.Warn("event ID reused with different payload or event")
			reply(w, 409, "event_id_conflict", requestID)
			return
		case busy, full:
			logger.Warn("deduplication unavailable", "reason", result)
			retry(w, 2, "deduplication_busy", requestID)
			return
		}
		rec = entry
		defer s.dedup.release(key)
		if len(rec.delivered) == len(route.Destinations) {
			logger.Info("duplicate webhook already delivered")
			reply(w, 200, "already_delivered", requestID)
			return
		}
	}
	message, err := render(route, TemplateData{Payload: payload, Source: sourceName, Event: event, Route: route.Name,
		Timestamp: time.Now().UTC().Format(time.RFC3339), RequestID: requestID, EventID: eventID})
	if err != nil {
		// Template execution errors may contain payload values.
		logger.Warn("message template could not render")
		reply(w, 422, "template_render_failed", requestID)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.HTTP.DeliveryTimeout)
	defer cancel()
	s.deliver(ctx, w, route, rec, message, requestID, logger)
}

func (s *Server) deliver(ctx context.Context, w http.ResponseWriter, route *config.Route, rec *record, message, requestID string, logger *slog.Logger) {
	var temporary, failed bool
	var retryAfter time.Duration
	for _, dest := range route.Destinations {
		if rec != nil && rec.delivered[dest] {
			continue
		}
		log := logger.With("chat_id", dest.ChatID, "topic_id", dest.TopicID)
		if ctx.Err() != nil {
			failed, temporary = true, true
			log.Warn("delivery skipped after request deadline")
			continue
		}
		err := s.sender.Send(ctx, dest, message, route.ParseMode)
		if err != nil {
			failed = true
			var apiErr *telegram.APIError
			if errors.As(err, &apiErr) {
				temporary = temporary || apiErr.Temporary
				retryAfter = max(retryAfter, apiErr.RetryAfter)
				log.Warn("Telegram delivery failed", "code", apiErr.Code, "temporary", apiErr.Temporary)
			} else {
				temporary = true
				log.Warn("Telegram delivery failed")
			}
			continue
		}
		if rec != nil {
			rec.delivered[dest] = true
		}
		log.Info("Telegram delivery succeeded")
	}
	switch {
	case temporary:
		seconds := max(1, int((retryAfter+time.Second-1)/time.Second))
		retry(w, seconds, "temporary_delivery_failure", requestID)
	case failed:
		reply(w, 422, "delivery_rejected", requestID)
	default:
		reply(w, 200, "delivered", requestID)
	}
}

func retry(w http.ResponseWriter, seconds int, status, id string) {
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	reply(w, 503, status, id)
}

func reply(w http.ResponseWriter, code int, status, id string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(struct {
		Status    string `json:"status"`
		RequestID string `json:"request_id,omitempty"`
	}{status, id})
}
