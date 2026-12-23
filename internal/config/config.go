package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultSessionURL         = "https://api.fastmail.com/jmap/session"
	DefaultCacheTTL           = 60 * time.Second
	DefaultHTTPTimeout        = 30 * time.Second
	DefaultMaxAttachmentBytes = 5 * 1024 * 1024 // 5 MiB
	DefaultTransport          = "http"
	DefaultListenAddr         = ":8080"
	DefaultEndpointPath       = "/mcp"
	DefaultLogLevel           = "info"
)

// Config holds all runtime configuration for jmap-mcp.
type Config struct {
	JMAPAPIToken       string
	JMAPSessionURL     string
	JMAPAccountID      string
	AllowedFolders     []string
	AllowArchive       bool
	ArchiveFolder      string
	CacheTTL           time.Duration
	HTTPTimeout        time.Duration
	MaxAttachmentBytes int64

	Transport    string
	ListenAddr   string
	EndpointPath string
	AuthToken    string
	LogLevel     slog.Level
}

// Load parses configuration from environment variables (via getenv) with optional
// CLI flag overrides.
func Load(args []string, getenv func(string) string) (Config, error) {
	cfg := Config{
		JMAPAPIToken:       strings.TrimSpace(firstNonEmpty(getenv("JMAP_API_TOKEN"), getenv("FASTMAIL_API_TOKEN"))),
		JMAPSessionURL:     strings.TrimSpace(firstNonEmpty(getenv("JMAP_SESSION_URL"), DefaultSessionURL)),
		JMAPAccountID:      strings.TrimSpace(getenv("JMAP_ACCOUNT_ID")),
		ArchiveFolder:      strings.TrimSpace(getenv("JMAP_ARCHIVE_FOLDER")),
		CacheTTL:           DefaultCacheTTL,
		HTTPTimeout:        DefaultHTTPTimeout,
		MaxAttachmentBytes: DefaultMaxAttachmentBytes,
		Transport:          strings.ToLower(strings.TrimSpace(firstNonEmpty(getenv("MCP_TRANSPORT"), DefaultTransport))),
		ListenAddr:         strings.TrimSpace(firstNonEmpty(getenv("MCP_LISTEN_ADDR"), DefaultListenAddr)),
		EndpointPath:       strings.TrimSpace(firstNonEmpty(getenv("MCP_ENDPOINT_PATH"), DefaultEndpointPath)),
		AuthToken:          strings.TrimSpace(getenv("MCP_AUTH_TOKEN")),
	}

	if v := strings.TrimSpace(getenv("JMAP_ALLOW_ARCHIVE")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("invalid JMAP_ALLOW_ARCHIVE %q: %w", v, err)
		}
		cfg.AllowArchive = b
	}

	if v := strings.TrimSpace(getenv("JMAP_CACHE_TTL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("invalid JMAP_CACHE_TTL %q: %w", v, err)
		}
		cfg.CacheTTL = d
	}

	if v := strings.TrimSpace(getenv("JMAP_HTTP_TIMEOUT")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("invalid JMAP_HTTP_TIMEOUT %q: %w", v, err)
		}
		cfg.HTTPTimeout = d
	}

	if v := strings.TrimSpace(getenv("JMAP_MAX_ATTACHMENT_BYTES")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("invalid JMAP_MAX_ATTACHMENT_BYTES %q: %w", v, err)
		}
		cfg.MaxAttachmentBytes = n
	}

	rawFolders := getenv("JMAP_ALLOWED_FOLDERS")
	logLevelStr := firstNonEmpty(getenv("LOG_LEVEL"), DefaultLogLevel)

	fs := flag.NewFlagSet("jmap-mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	fs.StringVar(&cfg.Transport, "transport", cfg.Transport, "MCP transport: http or stdio")
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address (http transport)")
	fs.StringVar(&cfg.EndpointPath, "endpoint", cfg.EndpointPath, "Streamable HTTP endpoint path")
	fs.StringVar(&cfg.JMAPSessionURL, "jmap-session-url", cfg.JMAPSessionURL, "JMAP session URL")
	fs.StringVar(&cfg.JMAPAccountID, "jmap-account-id", cfg.JMAPAccountID, "JMAP account ID override")
	fs.StringVar(&rawFolders, "allowed-folders", rawFolders, "Comma-separated exact folder paths")
	fs.BoolVar(&cfg.AllowArchive, "allow-archive", cfg.AllowArchive, "Enable opt-in archive_email tool (requires read-write Mail JMAP token)")
	fs.StringVar(&cfg.ArchiveFolder, "archive-folder", cfg.ArchiveFolder, "Optional exact folder path for archive destination (defaults to JMAP role \"archive\")")
	fs.DurationVar(&cfg.CacheTTL, "cache-ttl", cfg.CacheTTL, "Mailbox allowlist cache TTL")
	fs.DurationVar(&cfg.HTTPTimeout, "http-timeout", cfg.HTTPTimeout, "Upstream JMAP HTTP timeout")
	fs.Int64Var(&cfg.MaxAttachmentBytes, "max-attachment-bytes", cfg.MaxAttachmentBytes, "Maximum attachment download size in bytes")
	fs.StringVar(&logLevelStr, "log-level", logLevelStr, "Log level: debug, info, warn, error")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}

	cfg.Transport = strings.ToLower(strings.TrimSpace(cfg.Transport))
	cfg.JMAPSessionURL = strings.TrimSpace(cfg.JMAPSessionURL)
	cfg.JMAPAccountID = strings.TrimSpace(cfg.JMAPAccountID)
	cfg.ArchiveFolder = strings.TrimSpace(cfg.ArchiveFolder)
	cfg.ListenAddr = strings.TrimSpace(cfg.ListenAddr)
	cfg.EndpointPath = strings.TrimSpace(cfg.EndpointPath)

	folders, err := ParseAllowedFolders(rawFolders)
	if err != nil {
		return Config{}, err
	}
	cfg.AllowedFolders = folders

	level, err := parseLogLevel(logLevelStr)
	if err != nil {
		return Config{}, err
	}
	cfg.LogLevel = level

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ParseAllowedFolders parses a comma-separated list of exact folder paths.
func ParseAllowedFolders(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("JMAP_ALLOWED_FOLDERS is required and must contain at least one folder path")
	}

	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	folders := make([]string, 0, len(parts))

	for _, part := range parts {
		folder := strings.TrimSpace(part)
		if folder == "" {
			return nil, errors.New("JMAP_ALLOWED_FOLDERS contains an empty entry")
		}
		if err := validateFolderPath(folder); err != nil {
			return nil, err
		}
		if _, dup := seen[folder]; dup {
			continue
		}
		seen[folder] = struct{}{}
		folders = append(folders, folder)
	}

	if len(folders) == 0 {
		return nil, errors.New("JMAP_ALLOWED_FOLDERS must contain at least one folder path")
	}
	return folders, nil
}

func validateFolderPath(folder string) error {
	if strings.ContainsAny(folder, "*?") {
		return fmt.Errorf("folder path %q contains wildcard characters; only exact folder paths are supported", folder)
	}
	if strings.HasPrefix(folder, "/") || strings.HasSuffix(folder, "/") {
		return fmt.Errorf("folder path %q must not have a leading or trailing slash", folder)
	}
	for _, seg := range strings.Split(folder, "/") {
		if strings.TrimSpace(seg) == "" {
			return fmt.Errorf("folder path %q contains an empty path segment", folder)
		}
	}
	return nil
}

// Validate checks that all configuration values are safe and well-formed.
func (c Config) Validate() error {
	if c.JMAPAPIToken == "" {
		return errors.New("JMAP_API_TOKEN (or FASTMAIL_API_TOKEN) is required")
	}

	u, err := url.Parse(c.JMAPSessionURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("invalid JMAP_SESSION_URL %q: must be an http or https URL with a host", c.JMAPSessionURL)
	}

	if len(c.AllowedFolders) == 0 {
		return errors.New("JMAP_ALLOWED_FOLDERS must contain at least one folder path")
	}

	if c.ArchiveFolder != "" {
		if !c.AllowArchive {
			return errors.New("JMAP_ARCHIVE_FOLDER requires JMAP_ALLOW_ARCHIVE=true")
		}
		if err := validateFolderPath(c.ArchiveFolder); err != nil {
			return fmt.Errorf("invalid JMAP_ARCHIVE_FOLDER: %w", err)
		}
	}

	if c.CacheTTL <= 0 {
		return fmt.Errorf("JMAP_CACHE_TTL must be positive, got %s", c.CacheTTL)
	}

	if c.HTTPTimeout <= 0 {
		return fmt.Errorf("JMAP_HTTP_TIMEOUT must be positive, got %s", c.HTTPTimeout)
	}

	if c.MaxAttachmentBytes <= 0 {
		return fmt.Errorf("JMAP_MAX_ATTACHMENT_BYTES must be positive, got %d", c.MaxAttachmentBytes)
	}

	switch c.Transport {
	case "http", "stdio":
	default:
		return fmt.Errorf("invalid MCP_TRANSPORT %q: must be \"http\" or \"stdio\"", c.Transport)
	}

	if c.Transport == "http" {
		if c.ListenAddr == "" {
			return errors.New("MCP_LISTEN_ADDR must not be empty in http mode")
		}
		if !strings.HasPrefix(c.EndpointPath, "/") {
			return fmt.Errorf("MCP_ENDPOINT_PATH %q must start with '/'", c.EndpointPath)
		}
	}

	return nil
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid LOG_LEVEL %q: must be debug, info, warn, or error", raw)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
