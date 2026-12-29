// Package config loads, normalizes, persists, and exposes the proxy runtime configuration.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	DefaultScope        = "openid email profile https://www.googleapis.com/auth/generative-language.peruserquota"
	DefaultAPIBase      = "https://generativelanguage.googleapis.com/v1beta"
	DefaultLoopbackPort = 8787
	DefaultTimeout      = 300
)

// Build-time default credentials and header values. They are empty in source
// builds and can be injected with -ldflags, for example:
//
//	-X 'google-oauth-proxy/internal/config.DefaultClientID=...'
//	-X 'google-oauth-proxy/internal/config.DefaultClientSecret=...'
//	-X 'google-oauth-proxy/internal/config.DefaultUserAgent=...'
//	-X 'google-oauth-proxy/internal/config.DefaultAccept=...'
//
// Runtime settings in config.json and the WebUI remain fully editable.
var (
	DefaultClientID     = ""
	DefaultClientSecret = ""
	DefaultUserAgent    = ""
	DefaultAccept       = ""
)

// DefaultModels is the static model catalog returned by get_models(), because
// per-user-quota OAuth tokens cannot call the models.list endpoint.
var DefaultModels = []string{
	"gemini-4-hydrogen",
	"gemini-4-neon",
	"gemini-4-carbon",
	"gemini-3.5-flash-lite",
	"gemini-flash-lite-latest",
}

// Config mirrors the reference plugin's settings with a flat JSON layout.
type Config struct {
	ClientID      string            `json:"client_id"`
	ClientSecret  string            `json:"client_secret"`
	Scope         string            `json:"scope"`
	CustomHeaders map[string]string `json:"custom_headers"`
	APIBase       string            `json:"api_base"`
	APIRevision   string            `json:"api_revision"`
	LoopbackPort  int               `json:"loopback_port"`
	Proxy         string            `json:"proxy"`
	Timeout       int               `json:"timeout"`
	ThinkingLevel string            `json:"thinking_level"`
	Models        []string          `json:"models"`
	// APIKey optionally protects the /v1 and /api endpoints with a Bearer token.
	APIKey string `json:"api_key"`
}

// Default returns the built-in configuration defaults.
func Default() Config {
	return Config{
		ClientID:      DefaultClientID,
		ClientSecret:  DefaultClientSecret,
		Scope:         DefaultScope,
		CustomHeaders: defaultCustomHeaders(),
		APIBase:       DefaultAPIBase,
		LoopbackPort:  DefaultLoopbackPort,
		Timeout:       DefaultTimeout,
		Models:        append([]string(nil), DefaultModels...),
	}
}

func defaultCustomHeaders() map[string]string {
	headers := map[string]string{}
	if DefaultUserAgent != "" {
		headers["User-Agent"] = DefaultUserAgent
	}
	if DefaultAccept != "" {
		headers["Accept"] = DefaultAccept
	}
	return headers
}

// Normalize fills missing fields with defaults and trims user-provided strings.
func Normalize(c *Config) {
	c.ClientID = strings.TrimSpace(c.ClientID)
	c.ClientSecret = strings.TrimSpace(c.ClientSecret)
	c.Scope = strings.TrimSpace(c.Scope)
	if c.Scope == "" {
		c.Scope = DefaultScope
	}
	c.APIBase = strings.TrimSpace(c.APIBase)
	if c.APIBase == "" {
		c.APIBase = DefaultAPIBase
	}
	c.Proxy = strings.TrimSpace(c.Proxy)
	if c.Timeout <= 0 {
		c.Timeout = DefaultTimeout
	}
	c.ThinkingLevel = strings.ToLower(strings.TrimSpace(c.ThinkingLevel))
	if c.CustomHeaders == nil {
		c.CustomHeaders = defaultCustomHeaders()
	} else {
		cleaned := make(map[string]string, len(c.CustomHeaders))
		for name, value := range c.CustomHeaders {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			cleaned[name] = strings.TrimSpace(value)
		}
		c.CustomHeaders = cleaned
	}
	if c.LoopbackPort != 0 && (c.LoopbackPort < 1024 || c.LoopbackPort > 65535) {
		c.LoopbackPort = DefaultLoopbackPort
	}
	models := make([]string, 0, len(c.Models))
	for _, m := range c.Models {
		m = strings.TrimSpace(m)
		if m != "" {
			models = append(models, m)
		}
	}
	if len(models) == 0 {
		models = append(models, DefaultModels...)
	}
	c.Models = models
	c.APIKey = strings.TrimSpace(c.APIKey)
}

// EffectiveClientID resolves client_id from config with environment fallback.
func (c Config) EffectiveClientID() string {
	if v := strings.TrimSpace(c.ClientID); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_CLIENT_ID"))
}

// EffectiveClientSecret resolves client_secret from config with environment fallback.
func (c Config) EffectiveClientSecret() string {
	if v := strings.TrimSpace(c.ClientSecret); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET"))
}

// EffectiveAPIKey resolves the optional proxy API key with environment fallback.
func (c Config) EffectiveAPIKey() string {
	if v := strings.TrimSpace(c.APIKey); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_PROXY_API_KEY"))
}

// ResolveDataDir picks the data directory from the explicit override, env var,
// or the OS user config directory, falling back to ./data.
func ResolveDataDir(override string) string {
	if v := strings.TrimSpace(override); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_PROXY_DATA_DIR")); v != "" {
		return v
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "google-oauth-proxy")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "google-oauth-proxy")
	}
	return "data"
}

// Manager owns a thread-safe in-memory Config snapshot backed by config.json.
type Manager struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

// Open loads (or initializes) the config file under dataDir.
func Open(dataDir string) (*Manager, error) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return nil, errors.New("data directory is empty")
	}
	if info, err := os.Lstat(dataDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to use symlinked data directory: %s", dataDir)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("data path is not a directory: %s", dataDir)
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, err
		}
	} else {
		return nil, err
	}

	path := filepath.Join(dataDir, "config.json")
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to use symlinked config file: %s", path)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	cfg := Default()
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	Normalize(&cfg)
	return &Manager{path: path, cfg: cfg}, nil
}

// Get returns a deep copy of the current configuration.
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return clone(m.cfg)
}

// Update normalizes, persists, and activates a new configuration.
func (m *Manager) Update(next Config) error {
	Normalize(&next)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := saveAtomic(m.path, next); err != nil {
		return err
	}
	m.cfg = clone(next)
	return nil
}

// Path returns the config file path.
func (m *Manager) Path() string { return m.path }

func clone(c Config) Config {
	out := c
	out.CustomHeaders = make(map[string]string, len(c.CustomHeaders))
	for k, v := range c.CustomHeaders {
		out.CustomHeaders[k] = v
	}
	out.Models = append([]string(nil), c.Models...)
	return out
}

func saveAtomic(path string, cfg Config) error {
	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write into symlinked data directory: %s", dir)
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to overwrite symlinked config file: %s", path)
	}
	tmp := filepath.Join(dir, ".config."+hex.EncodeToString(nonce[:])+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(encoded); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	_ = os.Chmod(path, 0o600)
	return nil
}
