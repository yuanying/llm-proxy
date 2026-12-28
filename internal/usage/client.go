// Package usage reads ChatGPT subscription windows independently of the proxy.
package usage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/yuanying/llm-proxy/internal/oauth"
)

type Client struct {
	issuer   string
	endpoint string
	wait     func(context.Context, time.Duration) error
}

func NewClient() *Client {
	return &Client{
		issuer:   oauth.DefaultIssuer,
		endpoint: "https://chatgpt.com/backend-api/wham/usage",
		wait:     wait,
	}
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type refusal struct {
	status     int
	retryAfter time.Duration
}

func (e *refusal) Error() string { return fmt.Sprintf("upstream returned HTTP %d", e.status) }

func retryDelay(value string) time.Duration {
	if n, err := strconv.ParseUint(value, 10, 64); err == nil {
		return time.Duration(min(n, uint64(math.MaxInt64/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(at))
	}
	return 0
}

func request(ctx context.Context, method, target, contentType string, body io.Reader, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, errors.New("invalid endpoint")
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("upstream request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
		return nil, &refusal{resp.StatusCode, retryDelay(resp.Header.Get("Retry-After"))}
	}
	const maxBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return nil, errors.New("unreadable or oversized response")
	}
	if resp.StatusCode == http.StatusBadRequest {
		return data, &refusal{status: resp.StatusCode}
	}
	return data, nil
}
