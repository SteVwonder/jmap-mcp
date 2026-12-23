package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoad_DefaultsAndFastmailFallback(t *testing.T) {
	cfg, err := Load(nil, envMap(map[string]string{
		"FASTMAIL_API_TOKEN":   "fm-secret",
		"JMAP_ALLOWED_FOLDERS": "Agent, Work/Receipts",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.JMAPAPIToken != "fm-secret" {
		t.Fatalf("got token %q, want fm-secret", cfg.JMAPAPIToken)
	}
	if cfg.JMAPSessionURL != DefaultSessionURL {
		t.Fatalf("got session URL %q, want %q", cfg.JMAPSessionURL, DefaultSessionURL)
	}
	if len(cfg.AllowedFolders) != 2 || cfg.AllowedFolders[0] != "Agent" || cfg.AllowedFolders[1] != "Work/Receipts" {
		t.Fatalf("unexpected allowed folders: %#v", cfg.AllowedFolders)
	}
	if cfg.CacheTTL != 60*time.Second {
		t.Fatalf("got cache TTL %s, want 60s", cfg.CacheTTL)
	}
	if cfg.Transport != "http" {
		t.Fatalf("got transport %q, want http", cfg.Transport)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Fatalf("got log level %v, want info", cfg.LogLevel)
	}
}

func TestLoad_JMAPTokenTakesPrecedenceAndFlagsOverride(t *testing.T) {
	cfg, err := Load(
		[]string{"--transport=stdio", "--cache-ttl=2m", "--log-level=debug"},
		envMap(map[string]string{
			"JMAP_API_TOKEN":       "jmap-primary",
			"FASTMAIL_API_TOKEN":   "fm-fallback",
			"JMAP_ALLOWED_FOLDERS": "Agent,Agent,Work/Receipts",
			"MCP_TRANSPORT":        "http",
		}),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.JMAPAPIToken != "jmap-primary" {
		t.Fatalf("got token %q, want jmap-primary", cfg.JMAPAPIToken)
	}
	if cfg.Transport != "stdio" {
		t.Fatalf("got transport %q, want stdio", cfg.Transport)
	}
	if cfg.CacheTTL != 2*time.Minute {
		t.Fatalf("got cache TTL %s, want 2m", cfg.CacheTTL)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("got log level %v, want debug", cfg.LogLevel)
	}
	if len(cfg.AllowedFolders) != 2 {
		t.Fatalf("expected deduplicated folders, got %#v", cfg.AllowedFolders)
	}
}

func TestParseAllowedFolders_RejectsInvalidAndWildcards(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{"empty", "", "required"},
		{"whitespace", "   ", "required"},
		{"trailing comma", "Agent,", "empty entry"},
		{"leading slash", "/Agent", "leading or trailing slash"},
		{"trailing slash", "Agent/", "leading or trailing slash"},
		{"empty segment", "Work//Receipts", "empty path segment"},
		{"asterisk wildcard", "Work/*", "wildcard"},
		{"question wildcard", "Work/?", "wildcard"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseAllowedFolders(tc.raw)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestLoad_ValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "missing token",
			env:  map[string]string{"JMAP_ALLOWED_FOLDERS": "Agent"},
		},
		{
			name: "invalid session URL",
			env: map[string]string{
				"JMAP_API_TOKEN":       "tok",
				"JMAP_SESSION_URL":     "ftp://example.com",
				"JMAP_ALLOWED_FOLDERS": "Agent",
			},
		},
		{
			name: "invalid cache ttl",
			env: map[string]string{
				"JMAP_API_TOKEN":       "tok",
				"JMAP_ALLOWED_FOLDERS": "Agent",
				"JMAP_CACHE_TTL":       "0s",
			},
		},
		{
			name: "invalid transport",
			env: map[string]string{
				"JMAP_API_TOKEN":       "tok",
				"JMAP_ALLOWED_FOLDERS": "Agent",
				"MCP_TRANSPORT":        "websocket",
			},
		},
		{
			name: "invalid endpoint path",
			env: map[string]string{
				"JMAP_API_TOKEN":       "tok",
				"JMAP_ALLOWED_FOLDERS": "Agent",
				"MCP_ENDPOINT_PATH":    "mcp",
			},
		},
		{
			name: "invalid allow archive bool",
			env: map[string]string{
				"JMAP_API_TOKEN":       "tok",
				"JMAP_ALLOWED_FOLDERS": "Agent",
				"JMAP_ALLOW_ARCHIVE":   "maybe",
			},
		},
		{
			name: "archive folder without allow archive",
			env: map[string]string{
				"JMAP_API_TOKEN":       "tok",
				"JMAP_ALLOWED_FOLDERS": "Agent",
				"JMAP_ARCHIVE_FOLDER":  "Archive",
			},
		},
		{
			name: "archive folder wildcard",
			env: map[string]string{
				"JMAP_API_TOKEN":       "tok",
				"JMAP_ALLOWED_FOLDERS": "Agent",
				"JMAP_ALLOW_ARCHIVE":   "true",
				"JMAP_ARCHIVE_FOLDER":  "Archive/*",
			},
		},
		{
			name: "archive folder leading slash",
			env: map[string]string{
				"JMAP_API_TOKEN":       "tok",
				"JMAP_ALLOWED_FOLDERS": "Agent",
				"JMAP_ALLOW_ARCHIVE":   "true",
				"JMAP_ARCHIVE_FOLDER":  "/Archive",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(nil, envMap(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestLoad_ArchiveOptionsEnvAndFlags(t *testing.T) {
	cfg, err := Load(nil, envMap(map[string]string{
		"JMAP_API_TOKEN":       "tok",
		"JMAP_ALLOWED_FOLDERS": "Agent",
		"JMAP_ALLOW_ARCHIVE":   "true",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.AllowArchive {
		t.Fatal("expected AllowArchive=true")
	}
	if cfg.ArchiveFolder != "" {
		t.Fatalf("expected empty ArchiveFolder, got %q", cfg.ArchiveFolder)
	}

	cfg, err = Load(
		[]string{"--allow-archive", "--archive-folder=Agent/Done"},
		envMap(map[string]string{
			"JMAP_API_TOKEN":       "tok",
			"JMAP_ALLOWED_FOLDERS": "Agent",
		}),
	)
	if err != nil {
		t.Fatalf("unexpected error with archive flags: %v", err)
	}
	if !cfg.AllowArchive || cfg.ArchiveFolder != "Agent/Done" {
		t.Fatalf("unexpected archive config: allow=%v folder=%q", cfg.AllowArchive, cfg.ArchiveFolder)
	}
}
