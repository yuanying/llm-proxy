package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yuanying/llm-proxy/internal/auth"
)

func callerProxy(t *testing.T, dir string) (http.Handler, *bytes.Buffer) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if values := r.Header.Values("Authorization"); len(values) != 1 || values[0] != "Bearer test-upstream" {
			t.Error("upstream did not receive only the subscription token")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	cfg, err := parseServe([]string{"--data-dir", t.TempDir(), "--caller-tokens-dir", dir, "--upstream", upstream.URL + "/v1", "--oauth-issuer", upstream.URL}, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	store := auth.NewFileStore(cfg.dataDir)
	if _, err := store.Save(auth.Credential{
		AccessToken: "test-upstream", RefreshToken: "test-refresh", ClientID: "test-client", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	handler, err := newHandler(cfg, newTokenSource(cfg, store, logger), logger)
	if err != nil {
		t.Fatal(err)
	}
	return handler, &logs
}

func TestCallerTokenReachesOnlyTheProxyAndItsNameIsLogged(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha"), []byte("test-first"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "beta"), []byte("test-second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	handler, logs := callerProxy(t, dir)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-second")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.Code)
	}
	if !strings.Contains(logs.String(), `"subject":"beta"`) || strings.Contains(logs.String(), "test-second") {
		t.Error("the log should identify the caller by name only")
	}
}

func TestOnlyOneValidBearerCredentialIsAccepted(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha"), []byte("test-caller"), 0600); err != nil {
		t.Fatal(err)
	}
	handler, logs := callerProxy(t, dir)
	for name, values := range map[string][]string{
		"missing":    nil,
		"wrong":      {"Bearer test-wrong"},
		"not bearer": {"Basic test-caller"},
		"multiple":   {"Bearer test-caller", "Bearer test-wrong"},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			for _, value := range values {
				req.Header.Add("Authorization", value)
			}
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			if resp.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", resp.Code)
			}
			if strings.Contains(resp.Body.String(), "test-") || strings.Contains(logs.String(), "test-") {
				t.Error("refusal disclosed a credential")
			}
		})
	}
}

func TestATokenSharedByTwoCallersIsRefused(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"alpha", "beta"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("test-shared"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	handler, _ := callerProxy(t, dir)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-shared")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.Code)
	}
}

func TestMissingCallerFileIsDiagnosedOnlyInLogs(t *testing.T) {
	dir := t.TempDir()
	handler, logs := callerProxy(t, dir)
	if err := os.Symlink("missing", filepath.Join(dir, "alpha")); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-private")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnauthorized || strings.Contains(resp.Body.String(), "alpha") {
		t.Error("caller should receive a generic 401")
	}
	if !strings.Contains(logs.String(), "alpha") || !strings.Contains(logs.String(), "no such file") || strings.Contains(logs.String(), "test-private") {
		t.Error("expected the missing file name and cause in the log, without the credential")
	}
}

func TestReplacingTheMountedSecretRevokesTheOldTokenWithoutRestart(t *testing.T) {
	dir := t.TempDir()
	for version, token := range map[string]string{"..2026_12_20_01": "test-old", "..2026_12_20_02": "test-new"} {
		if err := os.Mkdir(filepath.Join(dir, version), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, version, "alpha"), []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("..2026_12_20_01", filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..data/alpha", filepath.Join(dir, "alpha")); err != nil {
		t.Fatal(err)
	}
	handler, _ := callerProxy(t, dir)
	status := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp.Code
	}
	if status("test-old") != http.StatusNoContent {
		t.Fatal("initial token was refused")
	}
	if err := os.Symlink("..2026_12_20_02", filepath.Join(dir, "..next")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "..next"), filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	if status("test-old") != http.StatusUnauthorized || status("test-new") != http.StatusNoContent {
		t.Error("the proxy did not switch to the new token")
	}
}
