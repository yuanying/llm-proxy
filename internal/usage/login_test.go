package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
	client := NewClient()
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
	client := NewClient()
	client.issuer = issuer.URL
	client.wait = func(context.Context, time.Duration) error { return nil }
	if err := client.Login(t.Context(), t.TempDir(), io.Discard); err == nil || strings.Contains(err.Error(), "private-") {
		t.Error("expected a sanitized error")
	}
}
