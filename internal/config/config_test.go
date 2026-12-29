package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultUsesBuildInjectedValues(t *testing.T) {
	prevID, prevSecret := DefaultClientID, DefaultClientSecret
	prevUA, prevAccept := DefaultUserAgent, DefaultAccept
	t.Cleanup(func() {
		DefaultClientID = prevID
		DefaultClientSecret = prevSecret
		DefaultUserAgent = prevUA
		DefaultAccept = prevAccept
	})

	DefaultClientID = "build-client-id"
	DefaultClientSecret = "build-client-secret"
	DefaultUserAgent = "test-agent/1.0"
	DefaultAccept = "text/event-stream"

	cfg := Default()
	if cfg.ClientID != "build-client-id" || cfg.ClientSecret != "build-client-secret" {
		t.Fatalf("injected credentials not applied: %q / %q", cfg.ClientID, cfg.ClientSecret)
	}
	if cfg.CustomHeaders["User-Agent"] != "test-agent/1.0" || cfg.CustomHeaders["Accept"] != "text/event-stream" {
		t.Fatalf("injected headers not applied: %v", cfg.CustomHeaders)
	}

	// Runtime edits survive normalization.
	cfg.ClientID = "runtime-client-id"
	cfg.CustomHeaders["User-Agent"] = "runtime-agent/2.0"
	cfg.CustomHeaders["Accept"] = ""
	Normalize(&cfg)
	if cfg.ClientID != "runtime-client-id" {
		t.Fatalf("runtime client_id overwritten: %q", cfg.ClientID)
	}
	if cfg.CustomHeaders["User-Agent"] != "runtime-agent/2.0" || cfg.CustomHeaders["Accept"] != "" {
		t.Fatalf("runtime headers overwritten: %v", cfg.CustomHeaders)
	}

	// Without build injection no default headers are seeded.
	DefaultUserAgent = ""
	DefaultAccept = ""
	empty := Default()
	if len(empty.CustomHeaders) != 0 {
		t.Fatalf("expected no default headers, got %v", empty.CustomHeaders)
	}
}

func TestOpenRejectsSymlinkedConfigFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{"client_id":"other"}`), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "config.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "symlinked config file") {
		t.Fatalf("expected symlinked config error, got %v", err)
	}
}
