// Command llm-proxy serves one ChatGPT or xAI subscription to trusted callers
// on the Responses API.
//
//	llm-proxy serve    run the proxy
//	llm-proxy login    sign in and write the token file
//	llm-proxy usage    export ChatGPT usage for Prometheus
//	llm-proxy usage-login  sign in for usage collection
//	llm-proxy version  print the version
//
// Every flag can also be set by an environment variable: LLM_PROXY_ followed
// by the flag's name in upper case, with - as _. A flag on the command line
// wins over the environment.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/yuanying/llm-proxy/internal/assertion"
	"github.com/yuanying/llm-proxy/internal/auth"
	"github.com/yuanying/llm-proxy/internal/login"
	"github.com/yuanying/llm-proxy/internal/oauth"
	"github.com/yuanying/llm-proxy/internal/proxy"
)

// version is set by the build (-X main.version).
var version = "dev"

const usage = `usage: llm-proxy <command> [flags]

commands:
  serve        run the proxy
  login        sign in and write the token file
  usage        export ChatGPT usage for Prometheus
  usage-login  sign in for usage collection
  version      print the version

Run "llm-proxy <command> -h" for the flags of a command.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewJSONHandler(stderr, nil))

	var err error
	switch args[0] {
	case "version":
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	case "usage", "usage-login":
		err = runUsage(ctx, args, stdout, logger)
	case "serve":
		var cfg serveConfig
		if cfg, err = parseServe(args[1:], os.Getenv); err == nil {
			err = serve(ctx, cfg, logger)
		}
	case "login":
		var cfg loginConfig
		if cfg, err = parseLogin(args[1:], os.Getenv); err == nil {
			err = runLogin(ctx, cfg, stdin, stdout)
		}
	default:
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "llm-proxy %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

// parseFlags parses args after taking each flag's default from the
// environment.
func parseFlags(fs *flag.FlagSet, args []string, getenv func(string) string) error {
	var envErr error
	fs.VisitAll(func(f *flag.Flag) {
		name := "LLM_PROXY_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if value := getenv(name); value != "" && envErr == nil {
			if err := f.Value.Set(value); err != nil {
				envErr = fmt.Errorf("%s: %w", name, err)
			}
		}
	})
	if envErr != nil {
		return envErr
	}
	return fs.Parse(args)
}

func splitList(s string) []string {
	var out []string
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

const providerOpenAI = "openai"

func providerFlag(fs *flag.FlagSet) *string {
	return fs.String("provider", providerOpenAI, "subscription provider: openai or xai")
}

func validateProvider(provider string) error {
	if provider != providerOpenAI && provider != auth.ProviderXAI {
		return errors.New("--provider must be openai or xai")
	}
	return nil
}

type serveConfig struct {
	provider        string
	listen          string
	dataDir         string
	upstream        *url.URL
	routes          []proxy.Route
	headerTimeout   time.Duration
	refreshBefore   time.Duration
	oauthIssuer     string
	issuer          string
	jwksURL         string
	audience        string
	allowedSubjects []string
	callerTokensDir proxy.CallerTokensDir
	skipAssertion   bool
}

func parseServe(args []string, getenv func(string) string) (serveConfig, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	provider := providerFlag(fs)
	listen := fs.String("listen", ":8080", "address to listen on")
	dataDir := fs.String("data-dir", "", "directory holding the token file (required)")
	var upstream *string
	fs.Func("upstream", "upstream URL that stands for /v1 (default https://api.openai.com/v1 or https://api.x.ai/v1)", func(value string) error {
		upstream = &value
		return nil
	})
	routes := fs.String("routes", proxy.DefaultRoutes, `comma-separated "METHOD /v1/path" entries that pass`)
	headerTimeout := fs.Duration("upstream-header-timeout", 10*time.Minute, "how long the upstream may take to send the response headers")
	refreshBefore := fs.Duration("refresh-before", 10*time.Minute, "how long before expiry the access token is refreshed")
	oauthIssuer := fs.String("oauth-issuer", "", "origin of the OAuth token endpoint (default depends on provider)")
	issuer := fs.String("gated-issuer", "", "gated's central authentication host, as an https origin")
	jwksURL := fs.String("gated-jwks-url", "", "where gated publishes its keys (default <gated-issuer>/__gated/jwks.json)")
	audience := fs.String("gated-audience", "", "this proxy's public host name, as gated puts it in the assertion's aud")
	subjects := fs.String("allowed-subjects", "", "comma-separated subjects allowed through, e.g. system:serviceaccount:<namespace>:<name>")
	callerTokensDir := fs.String("caller-tokens-dir", "", "directory of Bearer token files named after callers, instead of gated")
	skip := fs.Bool("insecure-skip-assertion", false, "do not authenticate callers; anyone who reaches the proxy can use it")
	if err := parseFlags(fs, args, getenv); err != nil {
		return serveConfig{}, err
	}

	if err := validateProvider(*provider); err != nil {
		return serveConfig{}, err
	}
	cfg := serveConfig{
		provider:        *provider,
		listen:          *listen,
		dataDir:         *dataDir,
		headerTimeout:   *headerTimeout,
		refreshBefore:   *refreshBefore,
		oauthIssuer:     *oauthIssuer,
		issuer:          strings.TrimRight(*issuer, "/"),
		jwksURL:         *jwksURL,
		audience:        strings.ToLower(*audience),
		allowedSubjects: splitList(*subjects),
		callerTokensDir: proxy.CallerTokensDir(*callerTokensDir),
		skipAssertion:   *skip,
	}
	if cfg.dataDir == "" {
		return serveConfig{}, errors.New("--data-dir is required")
	}
	upstreamURL := oauth.Resource
	if upstream != nil {
		upstreamURL = *upstream
	} else if cfg.provider == auth.ProviderXAI {
		upstreamURL = "https://api.x.ai/v1"
	}
	u, err := url.Parse(upstreamURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return serveConfig{}, fmt.Errorf("--upstream %q is not an http(s) URL", upstreamURL)
	}
	cfg.upstream = u
	if cfg.routes, err = proxy.ParseRoutes(*routes); err != nil {
		return serveConfig{}, fmt.Errorf("--routes: %w", err)
	}

	gated := *issuer != "" || *audience != "" || *subjects != "" || *jwksURL != ""
	switch {
	case cfg.callerTokensDir != "" && (gated || cfg.skipAssertion):
		return serveConfig{}, errors.New("--caller-tokens-dir cannot be combined with gated settings or --insecure-skip-assertion")
	case cfg.skipAssertion && gated:
		return serveConfig{}, errors.New("--insecure-skip-assertion cannot be combined with the gated settings")
	case cfg.callerTokensDir != "":
		if filepath.Clean(*callerTokensDir) == filepath.Clean(cfg.dataDir) {
			return serveConfig{}, errors.New("--caller-tokens-dir must be separate from --data-dir")
		}
		if _, err := os.ReadDir(*callerTokensDir); err != nil {
			return serveConfig{}, fmt.Errorf("--caller-tokens-dir: %w", err)
		}
		return cfg, nil
	case cfg.skipAssertion:
		return cfg, nil
	case cfg.issuer == "":
		return serveConfig{}, errors.New("set --gated-issuer for gated or --caller-tokens-dir for Bearer tokens")
	case cfg.audience == "":
		return serveConfig{}, errors.New("--gated-audience is required")
	case len(cfg.allowedSubjects) == 0:
		return serveConfig{}, errors.New("--allowed-subjects is required")
	}
	if cfg.jwksURL == "" {
		cfg.jwksURL = cfg.issuer + "/__gated/jwks.json"
	}
	return cfg, nil
}

func newTokenSource(cfg serveConfig, store *auth.FileStore, logger *slog.Logger) *auth.Source {
	var refresher auth.Refresher = &oauth.Client{Issuer: cfg.oauthIssuer}
	var provider string // legacy OpenAI credentials have no provider marker
	if cfg.provider == auth.ProviderXAI {
		refresher = &oauth.XAIClient{Issuer: cfg.oauthIssuer}
		provider = auth.ProviderXAI
	}
	return auth.NewSource(auth.SourceConfig{
		Store:         store,
		Refresher:     refresher,
		Provider:      provider,
		RefreshBefore: cfg.refreshBefore,
		Logger:        logger,
	})
}

func newHandler(cfg serveConfig, tokens *auth.Source, logger *slog.Logger) (http.Handler, error) {
	var verifier proxy.Verifier
	switch {
	case cfg.callerTokensDir != "":
		verifier = cfg.callerTokensDir
	case cfg.skipAssertion:
		logger.Warn("callers are not authenticated: anyone who reaches the proxy can use the subscription")
	default:
		verifier = assertion.New(assertion.Config{
			Issuer:          cfg.issuer,
			JWKSURL:         cfg.jwksURL,
			Audience:        cfg.audience,
			AllowedSubjects: cfg.allowedSubjects,
			Logger:          logger,
		})
	}

	return proxy.New(proxy.Config{
		Upstream:             cfg.upstream,
		Routes:               cfg.routes,
		Tokens:               tokens,
		Verifier:             verifier,
		Logger:               logger,
		HeaderTimeout:        cfg.headerTimeout,
		PassThroughResponses: cfg.provider == auth.ProviderXAI,
	})
}

func serve(ctx context.Context, cfg serveConfig, logger *slog.Logger) error {
	unlock, err := auth.LockDir(cfg.dataDir)
	if err != nil {
		return err
	}
	defer unlock()

	store := auth.NewFileStore(cfg.dataDir)
	tokens := newTokenSource(cfg, store, logger)
	if _, _, err := store.Load(); errors.Is(err, os.ErrNotExist) {
		logger.Warn("no token file yet; requests get 503 until `llm-proxy login` writes one", "path", store.Path())
	}
	go tokens.Run(ctx, time.Minute)

	handler, err := newHandler(cfg, tokens, logger)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	errs := make(chan error, 1)
	go func() { errs <- srv.ListenAndServe() }()
	logger.Info("serving", "version", version, "listen", cfg.listen, "upstream", cfg.upstream.String())

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	// Give running turns a while to finish before cutting them.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
	}
	return nil
}

type loginConfig struct {
	provider       string
	dataDir        string
	oauthIssuer    string
	xaiClientID    string
	agentName      string
	callbackListen string
	timeout        time.Duration
}

func parseLogin(args []string, getenv func(string) string) (loginConfig, error) {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	provider := providerFlag(fs)
	dataDir := fs.String("data-dir", "", "directory holding the token file (required)")
	oauthIssuer := fs.String("oauth-issuer", "", "origin of the OAuth endpoints (default depends on provider)")
	xaiClientID := fs.String("xai-client-id", oauth.DefaultXAIClientID, "public OAuth client ID for xAI login")
	agentName := fs.String("agent-name", "llm-proxy", "name the login introduces itself with")
	callbackListen := fs.String("callback-listen", "127.0.0.1:1455", "where to listen for the browser's callback; empty to only take a pasted URL")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to wait for the login")
	if err := parseFlags(fs, args, getenv); err != nil {
		return loginConfig{}, err
	}
	if *dataDir == "" {
		return loginConfig{}, errors.New("--data-dir is required")
	}
	if err := validateProvider(*provider); err != nil {
		return loginConfig{}, err
	}
	if *provider == auth.ProviderXAI && strings.TrimSpace(*xaiClientID) == "" {
		return loginConfig{}, errors.New("--xai-client-id cannot be blank in xai mode")
	}
	return loginConfig{
		provider:       *provider,
		dataDir:        *dataDir,
		oauthIssuer:    *oauthIssuer,
		xaiClientID:    *xaiClientID,
		agentName:      *agentName,
		callbackListen: *callbackListen,
		timeout:        *timeout,
	}, nil
}

func runLogin(ctx context.Context, cfg loginConfig, stdin io.Reader, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.timeout)
	defer cancel()
	store := auth.NewFileStore(cfg.dataDir)
	if cfg.provider == auth.ProviderXAI {
		return login.RunXAI(ctx, &oauth.XAIClient{Issuer: cfg.oauthIssuer}, cfg.xaiClientID, store, stdout)
	}
	flow := &login.Flow{
		OAuth:        &oauth.Client{Issuer: cfg.oauthIssuer},
		Store:        store,
		AgentName:    cfg.agentName,
		CallbackAddr: cfg.callbackListen,
		In:           stdin,
		Out:          stdout,
	}
	_, err := flow.Run(ctx)
	return err
}
