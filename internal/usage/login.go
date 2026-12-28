package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/yuanying/llm-proxy/internal/auth"
	"github.com/yuanying/llm-proxy/internal/oauth"
)

const (
	clientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	provider = "codex"
)

func (c *Client) deviceRequest(ctx context.Context, path string, fields map[string]string) ([]byte, error) {
	body, _ := json.Marshal(fields)
	return c.request(ctx, http.MethodPost, c.issuer+"/api/accounts/deviceauth/"+path, "application/json", bytes.NewReader(body), "")
}

func checkWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".usage-login-*")
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

func (c *Client) Login(ctx context.Context, dir string, out io.Writer) error {
	if err := checkWritable(dir); err != nil {
		return fmt.Errorf("checking the usage credential directory: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	body, err := c.deviceRequest(ctx, "usercode", map[string]string{"client_id": clientID})
	if err != nil {
		return fmt.Errorf("starting device login: %w", err)
	}
	var device struct {
		ID       string      `json:"device_auth_id"`
		Code     string      `json:"user_code"`
		Interval json.Number `json:"interval"`
	}
	if json.Unmarshal(body, &device) != nil || device.ID == "" || device.Code == "" ||
		strings.IndexFunc(device.Code, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return errors.New("invalid device login response")
	}
	seconds, err := device.Interval.Int64()
	if err != nil || seconds < 0 || seconds > 900 {
		return errors.New("invalid device login interval")
	}
	_, _ = fmt.Fprintf(out, "Open %s/codex/device in your browser and enter this code: %s\n", oauth.DefaultIssuer, device.Code)
	cred, err := c.awaitApproval(ctx, device.ID, device.Code, time.Duration(max(1, seconds))*time.Second)
	if err != nil {
		return err
	}
	store := auth.NewUsageFileStore(dir)
	if _, err := store.Save(cred); err != nil {
		return fmt.Errorf("saving the usage credential: %w", err)
	}
	_, _ = fmt.Fprintf(out, "Saved the usage credential to %s.\n", store.Path())
	return nil
}

func (c *Client) awaitApproval(ctx context.Context, id, code string, interval time.Duration) (auth.Credential, error) {
	fields := map[string]string{"device_auth_id": id, "user_code": code}
	for {
		if err := c.wait(ctx, interval); err != nil {
			return auth.Credential{}, err
		}
		body, err := c.deviceRequest(ctx, "token", fields)
		if err == nil {
			var grant struct {
				Code     string `json:"authorization_code"`
				Verifier string `json:"code_verifier"`
			}
			if json.Unmarshal(body, &grant) != nil || grant.Code == "" || grant.Verifier == "" {
				return auth.Credential{}, errors.New("incomplete device authorization")
			}
			return c.token(ctx, url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {grant.Code},
				"code_verifier": {grant.Verifier},
				"redirect_uri":  {oauth.DefaultIssuer + "/deviceauth/callback"},
			})
		}
		if e, ok := errors.AsType[*refusal](err); ok {
			switch e.status {
			case http.StatusForbidden, http.StatusNotFound:
				continue
			case http.StatusTooManyRequests:
				interval = max(interval+5*time.Second, e.retryAfter)
				continue
			case http.StatusBadRequest:
				switch deviceError(body) {
				case "deviceauth_authorization_pending":
					continue
				case "slow_down":
					interval += 5 * time.Second
					continue
				}
			}
		}
		return auth.Credential{}, fmt.Errorf("waiting for device approval: %w", err)
	}
}

func deviceError(body []byte) string {
	var response struct {
		Error any `json:"error"`
	}
	_ = json.Unmarshal(body, &response)
	if details, ok := response.Error.(map[string]any); ok {
		response.Error = details["code"]
	}
	code, _ := response.Error.(string)
	return code
}

func (c *Client) token(ctx context.Context, form url.Values) (auth.Credential, error) {
	form.Set("client_id", clientID)
	body, err := c.request(ctx, http.MethodPost, c.issuer+"/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), "")
	if err != nil {
		return auth.Credential{}, fmt.Errorf("requesting a Codex token: %w", err)
	}
	var token struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int64  `json:"expires_in"`
	}
	if json.Unmarshal(body, &token) != nil || strings.TrimSpace(token.Access) == "" || strings.TrimSpace(token.Refresh) == "" ||
		token.Expires <= 0 || token.Expires > math.MaxInt64/int64(time.Second) {
		return auth.Credential{}, errors.New("invalid Codex token response")
	}
	return auth.Credential{
		AccessToken:  token.Access,
		RefreshToken: token.Refresh,
		ExpiresAt:    time.Now().Add(time.Duration(token.Expires) * time.Second),
		ClientID:     clientID,
		Provider:     provider,
	}, nil
}
