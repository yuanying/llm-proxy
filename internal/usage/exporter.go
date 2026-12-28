package usage

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/yuanying/llm-proxy/internal/auth"
)

type window struct {
	label string
	ratio float64
	reset int64
}

type snapshot struct {
	windows     []window
	readAt      time.Time
	lastSuccess time.Time
	success     bool
}

type Exporter struct {
	client          *Client
	tokens          *auth.Source
	interval        time.Duration
	log             *slog.Logger
	now             func() time.Time
	refreshRejected bool

	mu     sync.Mutex
	latest snapshot
}

func (c *Client) NewExporter(dir string, interval time.Duration, logger *slog.Logger) *Exporter {
	e := &Exporter{client: c, interval: interval, log: logger, now: time.Now}
	e.tokens = auth.NewSource(auth.SourceConfig{
		Now:           func() time.Time { return e.now() },
		Store:         auth.NewUsageFileStore(dir),
		Provider:      provider,
		Refresher:     c,
		RefreshBefore: 10 * time.Minute,
		Logger:        logger,
	})
	return e
}

func (e *Exporter) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if wait(ctx, e.Poll(ctx)) != nil {
			return
		}
	}
}

// Poll has one caller. Scrapes read the last complete snapshot during I/O.
func (e *Exporter) Poll(ctx context.Context) time.Duration {
	windows, err := e.fetch(ctx)
	e.mu.Lock()
	e.latest.success = err == nil
	if err == nil || len(windows) != 0 {
		e.latest.windows = windows
		e.latest.readAt = e.now()
		e.refreshRejected = false
	}
	if err == nil {
		e.latest.lastSuccess = e.latest.readAt
	}
	e.mu.Unlock()
	if err == nil {
		return e.interval
	}
	if errors.Is(err, auth.ErrNoCredential) {
		err = errors.New("no usage credential; run `llm-proxy usage-login`")
	}
	e.log.Warn("reading ChatGPT usage failed", "error", err)
	if status, ok := errors.AsType[*refusal](err); ok && status.status == http.StatusTooManyRequests {
		return min(maxRetryDelay, max(2*e.interval, status.retryAfter))
	}
	return e.interval
}

func (e *Exporter) fetch(ctx context.Context) ([]window, error) {
	token, err := e.tokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("empty usage token")
	}
	body, err := e.client.request(ctx, http.MethodGet, e.client.endpoint, "", nil, token)
	if unauthorized(err) && !e.refreshRejected {
		token, err = e.tokens.TokenAfterRejection(ctx, token)
		if errors.Is(err, auth.ErrExpired) {
			return nil, errors.New("could not replace the rejected usage token")
		}
		if err != nil {
			return nil, err
		}
		body, err = e.client.request(ctx, http.MethodGet, e.client.endpoint, "", nil, token)
		e.refreshRejected = unauthorized(err)
	}
	if err != nil {
		return nil, err
	}
	return parseWindows(body)
}

func unauthorized(err error) bool {
	status, ok := errors.AsType[*refusal](err)
	return ok && status.status == http.StatusUnauthorized
}

func parseWindows(body []byte) ([]window, error) {
	var response struct {
		Limits *struct {
			Primary   json.RawMessage `json:"primary_window"`
			Secondary json.RawMessage `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if json.Unmarshal(body, &response) != nil || response.Limits == nil {
		return nil, errors.New("invalid usage response")
	}
	var windows []window
	var err error
	for _, raw := range []json.RawMessage{response.Limits.Primary, response.Limits.Secondary} {
		if raw == nil || string(raw) == "null" {
			continue
		}
		w, ok := parseWindow(raw)
		if !ok || (len(windows) > 0 && windows[0].label == w.label) {
			err = errors.New("unreadable subscription window")
			continue
		}
		windows = append(windows, w)
	}
	return windows, err
}

func parseWindow(raw json.RawMessage) (window, bool) {
	var w struct {
		Seconds json.Number     `json:"limit_window_seconds"`
		Percent json.Number     `json:"used_percent"`
		Reset   json.RawMessage `json:"reset_at"`
	}
	if json.Unmarshal(raw, &w) != nil {
		return window{}, false
	}
	seconds, err := w.Seconds.Int64()
	if err != nil || seconds <= 0 {
		return window{}, false
	}
	percent, err := w.Percent.Float64()
	if err != nil {
		return window{}, false
	}
	var reset json.Number
	_ = json.Unmarshal(w.Reset, &reset)
	at, err := reset.Int64()
	if err != nil || at <= 0 || at >= 10_000_000_000 {
		at = 0
	}
	return window{label: windowLabel(seconds), ratio: min(100, max(0, percent)) / 100, reset: at}, true
}

func windowLabel(seconds int64) string {
	for _, unit := range []struct {
		seconds int64
		suffix  string
	}{{86400, "d"}, {3600, "h"}, {60, "m"}} {
		if seconds%unit.seconds == 0 {
			return strconv.FormatInt(seconds/unit.seconds, 10) + unit.suffix
		}
	}
	return strconv.FormatInt(seconds, 10) + "s"
}
