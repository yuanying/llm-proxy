package usage

import (
	"fmt"
	"net/http"
)

func (e *Exporter) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /metrics", e.metrics)
	return mux
}

func (e *Exporter) metrics(w http.ResponseWriter, _ *http.Request) {
	e.mu.Lock()
	s := e.latest
	e.mu.Unlock()
	now := e.now()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	success := 0
	if s.success {
		success = 1
	}
	last := int64(0)
	if !s.lastSuccess.IsZero() {
		last = s.lastSuccess.Unix()
	}
	_, _ = fmt.Fprintf(w, "# TYPE llm_proxy_chatgpt_fetch_success gauge\nllm_proxy_chatgpt_fetch_success %d\n", success)
	_, _ = fmt.Fprintf(w, "# TYPE llm_proxy_chatgpt_last_success_timestamp_seconds gauge\nllm_proxy_chatgpt_last_success_timestamp_seconds %d\n", last)
	if now.Sub(s.lastSuccess) >= 3*e.interval {
		return
	}
	_, _ = fmt.Fprintln(w, "# TYPE llm_proxy_chatgpt_usage_ratio gauge")
	for _, v := range s.windows {
		if v.reset == 0 || v.reset > now.Unix() {
			_, _ = fmt.Fprintf(w, "llm_proxy_chatgpt_usage_ratio{window=%q} %g\n", v.label, v.ratio)
		}
	}
	_, _ = fmt.Fprintln(w, "# TYPE llm_proxy_chatgpt_reset_timestamp_seconds gauge")
	for _, v := range s.windows {
		if v.reset > now.Unix() {
			_, _ = fmt.Fprintf(w, "llm_proxy_chatgpt_reset_timestamp_seconds{window=%q} %d\n", v.label, v.reset)
		}
	}
}
