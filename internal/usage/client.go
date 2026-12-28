// Package usage reads ChatGPT subscription windows independently of the proxy.
package usage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yuanying/llm-proxy/internal/auth"
	"github.com/yuanying/llm-proxy/internal/oauth"
)

const maxRetryDelay = 24 * time.Hour

type Client struct {
	userAgent    string
	issuer       string
	endpoint     string
	wait         func(context.Context, time.Duration) error
	refreshAfter time.Time
}

func NewClient(version string) *Client {
	return &Client{
		userAgent: "llm-proxy/" + version,
		issuer:    oauth.DefaultIssuer,
		endpoint:  "https://chatgpt.com/backend-api/wham/usage",
		wait:      wait,
	}
}

func (c *Client) Refresh(ctx context.Context, previous auth.Credential) (auth.Credential, error) {
	if strings.TrimSpace(previous.RefreshToken) == "" || previous.ClientID != clientID {
		return auth.Credential{}, errors.New("invalid usage grant; run `llm-proxy usage-login` again")
	}
	if delay := time.Until(c.refreshAfter); delay > 0 {
		return auth.Credential{}, &refusal{http.StatusTooManyRequests, delay}
	}
	cred, err := c.token(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {previous.RefreshToken},
	})
	if e, ok := errors.AsType[*refusal](err); ok && e.status == http.StatusTooManyRequests {
		c.refreshAfter = time.Now().Add(max(time.Minute, e.retryAfter))
	}
	return cred, err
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
	if n, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(n, uint64(maxRetryDelay/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return min(maxRetryDelay, max(0, time.Until(at)))
	}
	return 0
}

func (c *Client) request(ctx context.Context, method, target, contentType string, body io.Reader, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, errors.New("invalid endpoint")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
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
