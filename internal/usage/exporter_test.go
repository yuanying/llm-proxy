package usage

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yuanying/llm-proxy/internal/auth"
)

func testExporter(t *testing.T, handler http.HandlerFunc) (*Exporter, *auth.FileStore, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	store := auth.NewUsageFileStore(dir)
	_, err := store.Save(auth.Credential{
		Provider: "codex", ClientID: "app_EMoamEEZ73f0CkXaXp7hrann",
		AccessToken: "private-access", RefreshToken: "private-refresh", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient("test")
	client.issuer, client.endpoint = srv.URL, srv.URL+"/usage"
	logs := new(bytes.Buffer)
	e := client.NewExporter(dir, 5*time.Minute, slog.New(slog.NewTextHandler(logs, nil)))
	e.now = func() time.Time { return time.Unix(1700000000, 0) }
	return e, store, logs
}

func scrape(t *testing.T, e *Exporter) string {
	t.Helper()
	w := httptest.NewRecorder()
	e.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatal("not a Prometheus text response")
	}
	return w.Body.String()
}

const weekly = `{"rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":35,"reset_at":1700400000}}}`

func TestUsageRequestIdentifiesTheClientAndUsesTheBearerGrant(t *testing.T) {
	e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer private-access" || r.UserAgent() != "llm-proxy/test" {
			http.Error(w, "wrong client or grant", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, weekly)
	})
	e.Poll(t.Context())
	if !strings.Contains(scrape(t, e), "7d") {
		t.Error("request did not identify the client and grant")
	}
}

func TestMetricsNameSubscriptionWindowsByLength(t *testing.T) {
	e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":0,"reset_at":1700000010},
		"secondary_window":{"limit_window_seconds":"604800","used_percent":"12.5"}}}`)
	})
	e.Poll(t.Context())
	got := scrape(t, e)
	for _, line := range []string{
		`llm_proxy_chatgpt_usage_ratio{window="5h"} 0`,
		`llm_proxy_chatgpt_usage_ratio{window="7d"} 0.125`,
		`llm_proxy_chatgpt_reset_timestamp_seconds{window="5h"} 1700000010`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %s", line)
		}
	}
	if strings.Contains(got, `reset_timestamp_seconds{window="7d"}`) {
		t.Error("invented reset time")
	}
}

func TestMetricsOmitPrivateDetailsAndModelWindows(t *testing.T) {
	e, _, logs := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"email":"private-email","account_id":"private-id","plan_type":"private-plan","credits":{"balance":"private-balance"},
		"additional_rate_limits":[{"limit_name":"private-model","rate_limit":{"primary_window":{"limit_window_seconds":3600,"used_percent":99}}}],
		"rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":20}}}`)
	})
	e.Poll(t.Context())
	got := scrape(t, e)
	if !strings.Contains(got, "7d") || strings.Count(got, "{window=") != 1 || strings.Contains(got+logs.String(), "private-") {
		t.Error("unexpected series or private data")
	}
}

func TestMissingAndNullWindowsDisappearWithoutFailingThePoll(t *testing.T) {
	var next atomic.Bool
	e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		if next.Swap(true) {
			_, _ = io.WriteString(w, `{"rate_limit":{"primary_window":null}}`)
			return
		}
		_, _ = io.WriteString(w, weekly)
	})
	e.Poll(t.Context())
	if !strings.Contains(scrape(t, e), "7d") {
		t.Fatal("missing weekly window")
	}
	e.Poll(t.Context())
	if got := scrape(t, e); strings.Contains(got, "{window=") || !strings.Contains(got, "llm_proxy_chatgpt_fetch_success 1") {
		t.Error("missing windows must not survive the next reading or cause an error")
	}
}

func TestUnreadableWindowMarksFailureButPublishesTheOtherWindow(t *testing.T) {
	e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":12},
		"secondary_window":{"limit_window_seconds":604800,"used_percent":{}}}}`)
	})
	e.Poll(t.Context())
	got := scrape(t, e)
	if !strings.Contains(got, `usage_ratio{window="5h"} 0.12`) || strings.Contains(got, "7d") ||
		!strings.Contains(got, "llm_proxy_chatgpt_fetch_success 0") || !strings.Contains(got, "llm_proxy_chatgpt_last_success_timestamp_seconds 0") {
		t.Errorf("partial reading not reported: %s", got)
	}
}

func TestScrapingAfterResetDoesNotExposeTheOldWindowOrPollAgain(t *testing.T) {
	var called atomic.Bool
	e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		if called.Swap(true) {
			t.Error("scrape triggered a fetch")
		}
		_, _ = io.WriteString(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":12,"reset_at":1700000010}}}`)
	})
	e.Poll(t.Context())
	if !strings.Contains(scrape(t, e), "5h") {
		t.Fatal("missing fresh window")
	}
	e.now = func() time.Time { return time.Unix(1700000010, 0) }
	if strings.Contains(scrape(t, e), "{window=") {
		t.Error("reset window still visible")
	}
}

func TestFailedFetchExpiresTheLastReadingButKeepsItsTimestamp(t *testing.T) {
	var next atomic.Bool
	e, _, logs := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		if next.Swap(true) {
			http.Error(w, "private-body", http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, weekly)
	})
	e.Poll(t.Context())
	e.now = func() time.Time { return time.Unix(1700000300, 0) }
	e.Poll(t.Context())
	if got := scrape(t, e); !strings.Contains(got, "llm_proxy_chatgpt_fetch_success 0") || !strings.Contains(got, "7d") || strings.Contains(got+logs.String(), "private-") {
		t.Error("failure lost the last good reading or leaked secrets")
	}
	e.now = func() time.Time { return time.Unix(1700000900, 0) }
	if got := scrape(t, e); strings.Contains(got, "{window=") || !strings.Contains(got, "llm_proxy_chatgpt_last_success_timestamp_seconds 1700000000") {
		t.Error("stale window or wrong last success time")
	}
}

func TestUnusableUsageDoesNotBecomeAZeroReading(t *testing.T) {
	for _, body := range []string{
		`{"rate_limit":{"primary_window":{"limit_window_seconds":18000}}}`,
		`{"private-field":42}`,
		weekly + strings.Repeat(" ", 1<<20),
		weekly + "private-junk",
	} {
		e, _, logs := testExporter(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
		e.Poll(t.Context())
		if got := scrape(t, e); strings.Contains(got, "{window=") || !strings.Contains(got, "llm_proxy_chatgpt_fetch_success 0") || strings.Contains(logs.String(), "private-") {
			t.Error("invalid response accepted or disclosed")
		}
	}
}

func TestUnauthorizedUsageRetriesWithThePersistedRotation(t *testing.T) {
	e, store, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "private-refresh" || r.FormValue("client_id") != "app_EMoamEEZ73f0CkXaXp7hrann" {
				t.Error("wrong grant used for refresh")
			}
			_, _ = io.WriteString(w, `{"access_token":"rotated","refresh_token":"next","expires_in":3600}`)
		case "/usage":
			if r.Header.Get("Authorization") != "Bearer rotated" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, weekly)
		}
	})
	e.Poll(t.Context())
	if c, _, err := store.Load(); err != nil || c.RefreshToken != "next" || !strings.Contains(scrape(t, e), "7d") {
		t.Error("401 did not recover with a saved rotation")
	}
}

func TestNextPollCanRefreshAfterATemporaryFailure(t *testing.T) {
	var failed atomic.Bool
	e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			if !failed.Swap(true) {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"rotated","refresh_token":"next","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer rotated" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, weekly)
	})
	e.Poll(t.Context())
	if !strings.Contains(scrape(t, e), "llm_proxy_chatgpt_fetch_success 0") {
		t.Fatal("temporary failure was not reported")
	}
	e.now = func() time.Time { return time.Unix(1700000300, 0) }
	e.Poll(t.Context())
	if !strings.Contains(scrape(t, e), "7d") {
		t.Error("the next poll did not recover")
	}
}

func TestARejectedTokenReplacedByLoginDoesNotNeedRefresh(t *testing.T) {
	var store *auth.FileStore
	e, store, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/usage" {
			t.Error("the new login must not be refreshed")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") == "Bearer new-login" {
			_, _ = io.WriteString(w, weekly)
			return
		}
		_, err := store.Save(auth.Credential{
			Provider: "codex", ClientID: "app_EMoamEEZ73f0CkXaXp7hrann",
			AccessToken: "new-login", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	e.Poll(t.Context())
	if !strings.Contains(scrape(t, e), "7d") {
		t.Error("retry did not use the replacement login")
	}
}

func TestAProviderChangeDuringTheRequestSuggestsTheUsageLogin(t *testing.T) {
	var store *auth.FileStore
	e, store, logs := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := store.Save(auth.Credential{AccessToken: "inference"}); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	e.Poll(t.Context())
	if strings.Contains(logs.String(), "llm-proxy login") || !strings.Contains(logs.String(), "llm-proxy usage-login") {
		t.Error("wrong login instructions after a 401")
	}
}

func TestContinuing401sDoNotConsumeMoreRefreshTokens(t *testing.T) {
	var refreshed atomic.Bool
	e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			if refreshed.Swap(true) {
				t.Error("rotated again while usage kept refusing access")
			}
			_, _ = io.WriteString(w, `{"access_token":"rotated","refresh_token":"next","expires_in":3600}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	e.Poll(t.Context())
	e.Poll(t.Context())
	if !refreshed.Load() || !strings.Contains(scrape(t, e), "llm_proxy_chatgpt_fetch_success 0") {
		t.Error("expected failure after one rotation")
	}
}

func TestWrongGrantNeverReachesChatGPTAndSuggestsOnlyTheUsageLogin(t *testing.T) {
	e, store, logs := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("sent a proxy credential to the usage or refresh endpoint")
	})
	if _, err := store.Save(auth.Credential{AccessToken: "private-inference", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	e.Poll(t.Context())
	if !strings.Contains(logs.String(), "llm-proxy usage-login") || strings.Contains(logs.String(), "llm-proxy login") {
		t.Error("the exporter must not tell the operator to replace the proxy grant")
	}
}

func TestExcessiveRetryAfterDoesNotBlockPollingForMoreThanADay(t *testing.T) {
	for _, value := range []string{"864000", time.Now().Add(72 * time.Hour).UTC().Format(http.TimeFormat)} {
		e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", value)
			w.WriteHeader(http.StatusTooManyRequests)
		})
		if delay := e.Poll(t.Context()); delay != 24*time.Hour {
			t.Errorf("Retry-After %q gave %s", value, delay)
		}
	}
}

func TestRateLimitDelaysTheNextPoll(t *testing.T) {
	e, _, _ := testExporter(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1200")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if delay := e.Poll(t.Context()); delay < 20*time.Minute {
		t.Errorf("retry after %s is too early", delay)
	}
}
