package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yuanying/llm-proxy/internal/auth"
)

func TestUsageLoginWaitsForApprovalAndSavesOnlyTheUsageGrant(t *testing.T) {
	var pending atomic.Bool
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Error("login did not POST")
		}
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			var request map[string]string
			if json.NewDecoder(r.Body).Decode(&request) != nil || request["client_id"] != "app_EMoamEEZ73f0CkXaXp7hrann" {
				t.Error("not the Codex client")
			}
			_, _ = io.WriteString(w, `{"user_code":"ABCD-EFGH","device_auth_id":"private-device","interval":"5"}`)
		case "/api/accounts/deviceauth/token":
			var request map[string]string
			if json.NewDecoder(r.Body).Decode(&request) != nil || request["device_auth_id"] != "private-device" || request["user_code"] != "ABCD-EFGH" {
				t.Error("poll did not identify this login")
			}
			if !pending.Swap(true) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, `{"authorization_code":"private-auth","code_verifier":"private-verifier"}`)
		case "/oauth/token":
			if r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") != "private-auth" || r.FormValue("code_verifier") != "private-verifier" || r.FormValue("redirect_uri") != "https://auth.openai.com/deviceauth/callback" || r.FormValue("client_id") != "app_EMoamEEZ73f0CkXaXp7hrann" {
				t.Error("invalid device code exchange")
			}
			_, _ = io.WriteString(w, `{"access_token":"private-access","refresh_token":"private-refresh","expires_in":3600}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer issuer.Close()
	dir := t.TempDir()
	proxy := auth.NewFileStore(dir)
	if _, err := proxy.Save(auth.Credential{AccessToken: "inference"}); err != nil {
		t.Fatal(err)
	}
	client := NewClient("test")
	client.issuer = issuer.URL
	client.wait = func(context.Context, time.Duration) error { return nil }
	var out bytes.Buffer
	if err := client.Login(t.Context(), dir, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "https://auth.openai.com/codex/device") || !strings.Contains(out.String(), "ABCD-EFGH") || strings.Contains(out.String(), "private-") {
		t.Error("terminal output must show only the user instructions, not secrets")
	}
	if c, _, err := auth.NewUsageFileStore(dir).Load(); err != nil || c.Provider != "codex" || c.AccessToken != "private-access" || c.RefreshToken != "private-refresh" || !c.ExpiresAt.After(time.Now()) {
		t.Error("the usage credential is missing or unusable")
	}
	if c, _, err := proxy.Load(); err != nil || c.AccessToken != "inference" {
		t.Error("usage login replaced the proxy credential")
	}
}

func TestDeniedUsageLoginLeavesTheExistingGrantUntouched(t *testing.T) {
	dir := t.TempDir()
	store := auth.NewUsageFileStore(dir)
	version, err := store.Save(auth.Credential{AccessToken: "previous", Provider: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/accounts/deviceauth/usercode" {
			_, _ = io.WriteString(w, `{"user_code":"ABCD","device_auth_id":"private-device","interval":5}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"access_denied"}`)
	}))
	defer issuer.Close()
	client := NewClient("test")
	client.issuer = issuer.URL
	client.wait = func(context.Context, time.Duration) error { return nil }
	if err := client.Login(t.Context(), dir, io.Discard); err == nil {
		t.Fatal("denied login succeeded")
	}
	if changed, err := store.Changed(version); err != nil || changed {
		t.Error("denied login replaced the previous credential")
	}
}

func TestPendingAndSlowDownDelayTheNextDevicePoll(t *testing.T) {
	var polls atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			_, _ = io.WriteString(w, `{"user_code":"ABCD","device_auth_id":"private-device","interval":3}`)
		case "/api/accounts/deviceauth/token":
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":"deviceauth_authorization_pending"}}`)
			case 2:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"slow_down"}`)
			default:
				_, _ = io.WriteString(w, `{"authorization_code":"approved","code_verifier":"verifier"}`)
			}
		case "/oauth/token":
			_, _ = io.WriteString(w, `{"access_token":"access","refresh_token":"refresh","expires_in":3600}`)
		}
	}))
	defer issuer.Close()
	client := NewClient("test")
	client.issuer = issuer.URL
	var delays []time.Duration
	client.wait = func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}
	if err := client.Login(t.Context(), t.TempDir(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(delays, []time.Duration{3 * time.Second, 3 * time.Second, 8 * time.Second}) {
		t.Errorf("poll delays = %v", delays)
	}
}

func TestUnwritableDestinationStopsLoginBeforeAskingForApproval(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("started device authorization before checking the destination")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer issuer.Close()
	client := NewClient("test")
	client.issuer = issuer.URL
	if err := client.Login(t.Context(), dir, io.Discard); err == nil {
		t.Error("an unwritable destination should stop login")
	}
}

func TestUsageLoginNeverFollowsARedirectWithDeviceSecrets(t *testing.T) {
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			_, _ = io.WriteString(w, `{"user_code":"ABCD","device_auth_id":"private-device","interval":5}`)
		case "/api/accounts/deviceauth/token":
			w.Header().Set("Location", "/elsewhere?private-query")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = io.WriteString(w, `{"error":"private-body"}`)
		default:
			t.Error("redirect followed")
		}
	}))
	defer issuer.Close()
	client := NewClient("test")
	client.issuer = issuer.URL
	client.wait = func(context.Context, time.Duration) error { return nil }
	if err := client.Login(t.Context(), t.TempDir(), io.Discard); err == nil || strings.Contains(err.Error(), "private-") {
		t.Error("expected a sanitized error")
	}
}
