package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/yuanying/llm-proxy/internal/auth"
	chatgpt "github.com/yuanying/llm-proxy/internal/usage"
)

func runUsage(ctx context.Context, args []string, stdout io.Writer, logger *slog.Logger) error {
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	dir := fs.String("data-dir", "", "dedicated directory for the usage credential (required)")
	var listen string
	var interval time.Duration
	if args[0] == "usage" {
		fs.StringVar(&listen, "listen", "127.0.0.1:9090", "address for /metrics and /healthz")
		fs.DurationVar(&interval, "interval", 5*time.Minute, "time between usage polls (1m to 24h)")
	}
	if err := parseFlags(fs, args[1:], os.Getenv); err != nil {
		return err
	}
	if *dir == "" || fs.NArg() != 0 {
		return errors.New("--data-dir is required and positional arguments are not accepted")
	}
	client := chatgpt.NewClient(version)
	if args[0] == "usage-login" {
		return client.Login(ctx, *dir, stdout)
	}
	if interval < time.Minute || interval > 24*time.Hour {
		return errors.New("--interval must be between 1m and 24h")
	}
	unlock, err := auth.LockDir(*dir)
	if err != nil {
		return err
	}
	defer unlock()
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	exporter := client.NewExporter(*dir, interval, logger)
	server := &http.Server{
		Handler:           exporter.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
	}
	logger.Info("serving ChatGPT usage", "listen", listener.Addr().String(), "interval", interval.String())
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- server.Serve(listener)
		cancel()
	}()
	exporter.Run(ctx)
	_ = server.Close()
	if err := <-result; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
