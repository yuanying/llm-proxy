package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/yuanying/llm-proxy/internal/auth"
)

func TestUsageRefusesToRunBesideAnotherWriter(t *testing.T) {
	dir := t.TempDir()
	unlock, err := auth.LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	var stderr bytes.Buffer
	if code := run([]string{"usage", "--data-dir", dir, "--listen", "127.0.0.1:0"}, nil, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "another process") {
		t.Errorf("expected the second writer to fail: exit %d, %s", code, &stderr)
	}
}

func TestUsageCommandsRequireAnExplicitDataDirectory(t *testing.T) {
	t.Setenv("LLM_PROXY_DATA_DIR", "")
	for _, command := range []string{"usage", "usage-login"} {
		var stderr bytes.Buffer
		if code := run([]string{command}, nil, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "--data-dir") {
			t.Errorf("%s without a data directory: exit %d, %s", command, code, &stderr)
		}
	}
}
