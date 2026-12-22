package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"time"

	"webhook-bot/internal/config"
)

// APIError deliberately excludes the response description and URL (which may
// contain sensitive data or the bot token).
type APIError struct {
	Code       int
	Temporary  bool
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("Telegram API failure (code=%d, temporary=%t)", e.Code, e.Temporary)
}

type Client struct {
	baseURL  string
	http     *http.Client
	settings config.Telegram
}

func New(settings config.Telegram) *Client {
	return newClient(settings, "https://api.telegram.org")
}

func newClient(settings config.Telegram, baseURL string) *Client {
	return &Client{
		baseURL:  baseURL + "/bot" + settings.Token + "/",
		http:     &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		settings: settings,
	}
}

type envelope struct {
	OK         bool            `json:"ok"`
	Result     json.RawMessage `json:"result"`
	ErrorCode  int             `json:"error_code"`
	Parameters struct {
		RetryAfter int64 `json:"retry_after"`
	} `json:"parameters"`
}

func (c *Client) call(ctx context.Context, method string, params any, result any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return errors.New("cannot encode Telegram request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+method, bytes.NewReader(body))
	if err != nil {
		return errors.New("cannot construct Telegram request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return &APIError{Temporary: true}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil || len(data) > 4<<20 {
		return &APIError{Code: resp.StatusCode, Temporary: true}
	}
	var payload envelope
	if err := json.Unmarshal(data, &payload); err != nil {
		return &APIError{Code: resp.StatusCode, Temporary: retryable(resp.StatusCode) || resp.StatusCode == 200}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !payload.OK {
		code := payload.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		delay := payload.Parameters.RetryAfter
		if delay < 0 {
			delay = 0
		}
		// Avoid duration overflow even on a malformed upstream response.
		if delay > 86400 {
			delay = 86400
		}
		return &APIError{Code: code, Temporary: retryable(code) || retryable(resp.StatusCode), RetryAfter: time.Duration(delay) * time.Second}
	}
	if result != nil {
		if len(payload.Result) == 0 || bytes.Equal(bytes.TrimSpace(payload.Result), []byte("null")) {
			return &APIError{Code: resp.StatusCode, Temporary: true}
		}
		if err := json.Unmarshal(payload.Result, result); err != nil {
			return &APIError{Code: resp.StatusCode, Temporary: true}
		}
	}
	return nil
}

func retryable(code int) bool { return code == 408 || code == 429 || code >= 500 }

type sendRequest struct {
	config.Destination
	Text               string `json:"text"`
	ParseMode          string `json:"parse_mode,omitempty"`
	LinkPreviewOptions struct {
		IsDisabled bool `json:"is_disabled"`
	} `json:"link_preview_options"`
}

func (c *Client) Send(ctx context.Context, dest config.Destination, text, parseMode string) error {
	req := sendRequest{Destination: dest, Text: text, ParseMode: parseMode}
	req.LinkPreviewOptions.IsDisabled = true
	delay := c.settings.InitialDelay
	for attempt := 1; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, c.settings.AttemptTimeout)
		var message struct {
			MessageID *int64 `json:"message_id"`
		}
		err := c.call(attemptCtx, "sendMessage", req, &message)
		cancel()
		if err == nil {
			if message.MessageID != nil && *message.MessageID >= 0 {
				return nil
			}
			err = &APIError{Code: http.StatusOK, Temporary: true}
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || !apiErr.Temporary || attempt >= c.settings.MaxAttempts || ctx.Err() != nil {
			return err
		}
		wait := min(delay+time.Duration(rand.Int64N(int64(delay/4)+1)), c.settings.MaxDelay)
		if apiErr.RetryAfter > c.settings.MaxDelay {
			return err
		}
		wait = max(wait, apiErr.RetryAfter)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
			return err
		}
		if !sleep(ctx, wait) {
			return err
		}
		delay = min(delay*2, c.settings.MaxDelay)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Initialize verifies the bot token and checks for a conflicting Telegram webhook.
func (c *Client) Initialize(ctx context.Context) (string, error) {
	var user struct {
		Username string `json:"username"`
		IsBot    bool   `json:"is_bot"`
	}
	if err := c.call(ctx, "getMe", struct{}{}, &user); err != nil {
		return "", err
	}
	if !user.IsBot || user.Username == "" {
		return "", errors.New("getMe did not return a bot identity")
	}
	var info struct {
		URL string `json:"url"`
	}
	if err := c.call(ctx, "getWebhookInfo", struct{}{}, &info); err != nil {
		return "", err
	}
	if info.URL != "" {
		return "", errors.New("Telegram webhook is configured; remove it before using long polling")
	}
	return user.Username, nil
}
