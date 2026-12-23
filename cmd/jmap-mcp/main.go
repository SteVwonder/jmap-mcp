package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/SteVwonder/jmap-mcp/internal/config"
	"github.com/SteVwonder/jmap-mcp/internal/jmap"
	"github.com/SteVwonder/jmap-mcp/internal/mcp"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version", "-version", "version":
			fmt.Println(version)
			return
		case "--healthcheck":
			if err := runHealthcheck(os.Getenv); err != nil {
				fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}

	if err := run(os.Args[1:], os.Getenv); err != nil {
		fmt.Fprintf(os.Stderr, "jmap-mcp: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string) error {
	cfg, err := config.Load(args, getenv)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))

	client, err := jmap.NewClient(jmap.ClientOptions{
		SessionURL:   cfg.JMAPSessionURL,
		Token:        cfg.JMAPAPIToken,
		AccountID:    cfg.JMAPAccountID,
		AllowArchive: cfg.AllowArchive,
		Timeout:      cfg.HTTPTimeout,
	})
	if err != nil {
		return fmt.Errorf("configure jmap client: %w", err)
	}

	svc, err := jmap.NewService(jmap.ServiceOptions{
		Client:             client,
		AllowedFolders:     cfg.AllowedFolders,
		AllowArchive:       cfg.AllowArchive,
		ArchiveFolder:      cfg.ArchiveFolder,
		CacheTTL:           cfg.CacheTTL,
		MaxAttachmentBytes: cfg.MaxAttachmentBytes,
	})
	if err != nil {
		return fmt.Errorf("configure jmap service: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Eagerly fetch session and Mailbox/get at startup; fail fast on invalid
	// credentials or missing configured folders.
	initCtx, cancelInit := context.WithTimeout(ctx, cfg.HTTPTimeout)
	snap, err := svc.Initialize(initCtx)
	cancelInit()
	if err != nil {
		return fmt.Errorf("startup validation failed: %w", err)
	}

	logAttrs := []any{
		"version", version,
		"allowed_folder_count", len(snap.Folders),
		"archive_enabled", cfg.AllowArchive,
		"cache_ttl", cfg.CacheTTL.String(),
		"transport", cfg.Transport,
	}
	if snap.Archive != nil {
		logAttrs = append(logAttrs, "archive_folder", snap.Archive.Path)
	}
	logger.Info("validated JMAP session and folder allowlist", logAttrs...)

	instructions := "Read-only JMAP email server restricted to an explicit folder allowlist. Call list_folders first to discover permitted folder paths."
	if cfg.AllowArchive {
		instructions = "Folder-scoped JMAP email server restricted to an explicit folder allowlist, with archive-only support. Call list_folders first to discover permitted folder paths."
	}

	srv := mcp.NewServer(mcp.ServerOptions{
		Name:         "jmap-mcp",
		Version:      version,
		Instructions: instructions,
		Logger:       logger,
	})
	mcp.RegisterMailTools(srv, svc)
	if cfg.AllowArchive {
		mcp.RegisterArchiveTool(srv, svc)
	}

	switch cfg.Transport {
	case "stdio":
		logger.Info("serving MCP over stdio")
		if err := srv.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("stdio transport error: %w", err)
		}
		return nil

	case "http":
		return serveHTTP(ctx, srv, cfg, logger)

	default:
		return fmt.Errorf("unsupported transport %q", cfg.Transport)
	}
}

func serveHTTP(ctx context.Context, srv *mcp.Server, cfg config.Config, logger *slog.Logger) error {
	handler := mcp.NewHTTPHandler(srv, mcp.HTTPOptions{
		EndpointPath: cfg.EndpointPath,
		AuthToken:    cfg.AuthToken,
	})

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("serving MCP over Streamable HTTP",
			"listen", cfg.ListenAddr,
			"endpoint", cfg.EndpointPath,
			"auth_enabled", cfg.AuthToken != "",
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down HTTP server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutdownCtx)
	}
}

func runHealthcheck(getenv func(string) string) error {
	listen := strings.TrimSpace(getenv("MCP_LISTEN_ADDR"))
	if listen == "" {
		listen = config.DefaultListenAddr
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("parse MCP_LISTEN_ADDR %q: %w", listen, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	healthURL := fmt.Sprintf("http://%s/healthz", net.JoinHostPort(host, port))

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(healthURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}
