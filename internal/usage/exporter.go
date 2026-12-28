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
	lastSuccess time.Time
	success     bool
}

type Exporter struct {
	client   *Client
	tokens   *auth.Source
	interval time.Duration
	log      *slog.Logger
	now      func() time.Time
	retried  bool

	mu     sync.Mutex
	latest snapshot
}

func (c *Client) NewExporter(dir string, interval time.Duration, logger *slog.Logger) *Exporter {
	tokens := auth.NewSource(auth.SourceConfig{
		Store:         auth.NewUsageFileStore(dir),
		Provider:      provider,
		Refresher:     c,
		RefreshBefore: 10 * time.Minute,
		Logger:        logger,
	})
	return &Exporter{client: c, tokens: tokens, interval: interval, log: logger, now: time.Now}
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
	if err == nil {
		e.latest = snapshot{windows: windows, lastSuccess: e.now(), success: true}
	} else {
		e.latest.success = false
	}
	e.mu.Unlock()
	if err == nil {
		e.retried = false
		return e.interval
	}
	e.log.Warn("reading ChatGPT usage failed", "error", err)
	if status, ok := errors.AsType[*refusal](err); ok && status.status == http.StatusTooManyRequests {
		return max(2*e.interval, time.Minute, status.retryAfter)
	}
	return e.interval
}

func (e *Exporter) fetch(ctx context.Context) ([]window, error) {
	token, err := e.tokens.Token(ctx)
	if errors.Is(err, auth.ErrNoCredential) {
		return nil, errors.New("no usage credential; run `llm-proxy usage-login`")
	}
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("empty usage token")
	}
	body, err := request(ctx, http.MethodGet, e.client.endpoint, "", nil, token)
	if status, ok := errors.AsType[*refusal](err); ok && status.status == http.StatusUnauthorized && !e.retried {
		e.retried = true
		token, err = e.tokens.TokenAfterRejection(ctx, token)
		if err != nil {
			return nil, err
		}
		body, err = request(ctx, http.MethodGet, e.client.endpoint, "", nil, token)
	}
	if err != nil {
		return nil, err
	}
	return parseWindows(body)
}

func parseWindows(body []byte) ([]window, error) {
	var response struct {
		Limits struct {
			Primary   json.RawMessage `json:"primary_window"`
			Secondary json.RawMessage `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if json.Unmarshal(body, &response) != nil {
		return nil, errors.New("invalid usage response")
	}
	var windows []window
	for _, raw := range []json.RawMessage{response.Limits.Primary, response.Limits.Secondary} {
		var w struct {
			Seconds json.Number     `json:"limit_window_seconds"`
			Percent json.Number     `json:"used_percent"`
			Reset   json.RawMessage `json:"reset_at"`
		}
		if json.Unmarshal(raw, &w) != nil {
			continue
		}
		seconds, err := w.Seconds.Int64()
		if err != nil || seconds <= 0 {
			continue
		}
		percent, err := w.Percent.Float64()
		if err != nil {
			continue
		}
		label := windowLabel(seconds)
		if len(windows) > 0 && windows[0].label == label {
			continue
		}
		var reset json.Number
		_ = json.Unmarshal(w.Reset, &reset)
		at, err := reset.Int64()
		if err != nil || at <= 0 || at >= 10_000_000_000 {
			at = 0
		}
		windows = append(windows, window{label: label, ratio: min(100, max(0, percent)) / 100, reset: at})
	}
	if len(windows) == 0 {
		return nil, errors.New("no usable subscription windows")
	}
	return windows, nil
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
