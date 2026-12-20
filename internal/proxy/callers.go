package proxy

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/yuanying/llm-proxy/internal/assertion"
)

// CallerTokensDir verifies Bearer tokens against files named after callers (ADR 0008).
type CallerTokensDir string

var bearer = regexp.MustCompile(`^(?i:Bearer) +([A-Za-z0-9._~+/-]+=*)$`)

// VerifyRequest reads the current files and requires exactly one matching caller.
func (dir CallerTokensDir) VerifyRequest(r *http.Request) (string, *assertion.Refusal) {
	invalid := &assertion.Refusal{Status: http.StatusUnauthorized, Reason: "missing or invalid caller token"}
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", invalid
	}
	match := bearer.FindStringSubmatch(values[0])
	if match == nil {
		return "", invalid
	}
	presented := sha256.Sum256([]byte(match[1]))

	unreadable := func(err error) *assertion.Refusal {
		return &assertion.Refusal{Status: http.StatusUnauthorized, Reason: "cannot read caller tokens: " + err.Error()}
	}
	root, err := os.OpenRoot(string(dir))
	if err != nil {
		return "", unreadable(err)
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return "", unreadable(err)
	}
	var subject string
	var matches int
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || entry.IsDir() {
			continue
		}
		info, err := root.Stat(name)
		if err != nil {
			return "", unreadable(err)
		}
		if !info.Mode().IsRegular() {
			return "", unreadable(fmt.Errorf("%s is not a regular file", name))
		}
		data, err := root.ReadFile(name)
		if err != nil {
			return "", unreadable(err)
		}
		stored := sha256.Sum256(bytes.TrimSpace(data))
		if subtle.ConstantTimeCompare(presented[:], stored[:]) == 1 {
			subject = name
			matches++
		}
	}
	if matches != 1 {
		return "", invalid
	}
	return subject, nil
}
