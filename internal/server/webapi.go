package server

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"google-oauth-proxy/internal/config"
	"google-oauth-proxy/internal/interactions"
	"google-oauth-proxy/internal/oauth"
)

type statusResponse struct {
	oauth.Status
	Version           string   `json:"version"`
	APIBase           string   `json:"api_base"`
	APIRevision       string   `json:"api_revision"`
	CustomHeaderNames []string `json:"custom_header_names"`
	Models            []string `json:"models"`
	ThinkingLevel     string   `json:"thinking_level"`
	Timeout           int      `json:"timeout"`
	LoopbackPort      int      `json:"loopback_port"`
	ProxyConfigured   bool     `json:"proxy_configured"`
	APIKeyConfigured  bool     `json:"api_key_configured"`
}

func (s *Server) buildStatus() statusResponse {
	cfg := s.cfg.Get()
	st := s.oauth.Status()
	names := make([]string, 0, len(cfg.CustomHeaders))
	for name := range cfg.CustomHeaders {
		names = append(names, name)
	}
	sort.Strings(names)
	return statusResponse{
		Status:            st,
		Version:           s.version,
		APIBase:           cfg.APIBase,
		APIRevision:       cfg.APIRevision,
		CustomHeaderNames: names,
		Models:            cfg.Models,
		ThinkingLevel:     cfg.ThinkingLevel,
		Timeout:           cfg.Timeout,
		LoopbackPort:      cfg.LoopbackPort,
		ProxyConfigured:   strings.TrimSpace(cfg.Proxy) != "",
		APIKeyConfigured:  cfg.EffectiveAPIKey() != "",
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.buildStatus())
}

type configView struct {
	ClientID               string            `json:"client_id"`
	ClientIDFromEnv        bool              `json:"client_id_from_env"`
	ClientSecretConfigured bool              `json:"client_secret_configured"`
	ClientSecretFromEnv    bool              `json:"client_secret_from_env"`
	Scope                  string            `json:"scope"`
	CustomHeaders          map[string]string `json:"custom_headers"`
	APIBase                string            `json:"api_base"`
	APIRevision            string            `json:"api_revision"`
	LoopbackPort           int               `json:"loopback_port"`
	Proxy                  string            `json:"proxy"`
	Timeout                int               `json:"timeout"`
	ThinkingLevel          string            `json:"thinking_level"`
	Models                 []string          `json:"models"`
	APIKeyConfigured       bool              `json:"api_key_configured"`
	APIKeyFromEnv          bool              `json:"api_key_from_env"`
}

func buildConfigView(cfg config.Config) configView {
	idFromEnv := strings.TrimSpace(cfg.ClientID) == "" && strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_CLIENT_ID")) != ""
	secretFromEnv := strings.TrimSpace(cfg.ClientSecret) == "" && strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET")) != ""
	apiKeyFromEnv := strings.TrimSpace(cfg.APIKey) == "" && strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_PROXY_API_KEY")) != ""
	headers := make(map[string]string, len(cfg.CustomHeaders))
	for k, v := range cfg.CustomHeaders {
		headers[k] = v
	}
	return configView{
		ClientID:               cfg.ClientID,
		ClientIDFromEnv:        idFromEnv,
		ClientSecretConfigured: cfg.EffectiveClientSecret() != "",
		ClientSecretFromEnv:    secretFromEnv,
		Scope:                  cfg.Scope,
		CustomHeaders:          headers,
		APIBase:                cfg.APIBase,
		APIRevision:            cfg.APIRevision,
		LoopbackPort:           cfg.LoopbackPort,
		Proxy:                  cfg.Proxy,
		Timeout:                cfg.Timeout,
		ThinkingLevel:          cfg.ThinkingLevel,
		Models:                 append([]string(nil), cfg.Models...),
		APIKeyConfigured:       cfg.EffectiveAPIKey() != "",
		APIKeyFromEnv:          apiKeyFromEnv,
	}
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, buildConfigView(s.cfg.Get()))
}

type configUpdateRequest struct {
	ClientID          *string            `json:"client_id"`
	ClientSecret      *string            `json:"client_secret"`
	ClearClientSecret bool               `json:"clear_client_secret"`
	Scope             *string            `json:"scope"`
	CustomHeaders     *map[string]string `json:"custom_headers"`
	APIBase           *string            `json:"api_base"`
	APIRevision       *string            `json:"api_revision"`
	LoopbackPort      *int               `json:"loopback_port"`
	Proxy             *string            `json:"proxy"`
	Timeout           *int               `json:"timeout"`
	ThinkingLevel     *string            `json:"thinking_level"`
	Models            *[]string          `json:"models"`
	APIKey            *string            `json:"api_key"`
	ClearAPIKey       bool               `json:"clear_api_key"`
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var req configUpdateRequest
	if !decodeJSONBody(w, r, &req, false) {
		return
	}
	next := s.cfg.Get()

	if req.ClientID != nil {
		next.ClientID = strings.TrimSpace(*req.ClientID)
	}
	if req.ClearClientSecret {
		next.ClientSecret = ""
	} else if req.ClientSecret != nil && strings.TrimSpace(*req.ClientSecret) != "" {
		next.ClientSecret = strings.TrimSpace(*req.ClientSecret)
	}
	if req.Scope != nil {
		scope := strings.TrimSpace(*req.Scope)
		if scope == "" {
			scope = config.DefaultScope
		}
		normalized, err := oauth.ValidateConfiguredScope(scope)
		if err != nil {
			writeServerError(w, http.StatusBadRequest, "invalid_request_error", oauth.ErrorCode(err), err.Error())
			return
		}
		next.Scope = normalized
	}
	if req.CustomHeaders != nil {
		cleaned := make(map[string]string, len(*req.CustomHeaders))
		for rawName, rawValue := range *req.CustomHeaders {
			name := strings.TrimSpace(rawName)
			if name == "" {
				continue
			}
			cleaned[name] = strings.TrimSpace(rawValue)
		}
		next.CustomHeaders = cleaned
	}
	apiBase := next.APIBase
	if req.APIBase != nil {
		apiBase = *req.APIBase
	}
	normalizedBase, err := interactions.NormalizeAndValidateAPIBase(apiBase)
	if err != nil {
		writeServerError(w, http.StatusBadRequest, "invalid_request_error", "invalid_api_base", err.Error())
		return
	}
	next.APIBase = normalizedBase
	if req.APIRevision != nil {
		next.APIRevision = strings.TrimSpace(*req.APIRevision)
	}
	if req.LoopbackPort != nil {
		port := *req.LoopbackPort
		if port != 0 && (port < 1024 || port > 65535) {
			writeServerError(w, http.StatusBadRequest, "invalid_request_error", "invalid_loopback_port", "loopback_port must be 0 (ephemeral) or between 1024 and 65535.")
			return
		}
		next.LoopbackPort = port
	}
	if req.Proxy != nil {
		proxy := strings.TrimSpace(*req.Proxy)
		if proxy != "" {
			parsed, parseErr := url.Parse(proxy)
			if parseErr != nil || parsed.Host == "" {
				writeServerError(w, http.StatusBadRequest, "invalid_request_error", "invalid_proxy", "proxy must be a valid http(s):// or socks5(h):// URL.")
				return
			}
			scheme := strings.ToLower(parsed.Scheme)
			if scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h" {
				writeServerError(w, http.StatusBadRequest, "invalid_request_error", "invalid_proxy", "proxy must be a valid http(s):// or socks5(h):// URL.")
				return
			}
		}
		next.Proxy = proxy
	}
	if req.Timeout != nil {
		if *req.Timeout <= 0 || *req.Timeout > 86400 {
			writeServerError(w, http.StatusBadRequest, "invalid_request_error", "invalid_timeout", "timeout must be between 1 and 86400 seconds.")
			return
		}
		next.Timeout = *req.Timeout
	}
	if req.ThinkingLevel != nil {
		level := strings.ToLower(strings.TrimSpace(*req.ThinkingLevel))
		switch level {
		case "", "minimal", "low", "medium", "high", "xhigh":
			next.ThinkingLevel = level
		default:
			writeServerError(w, http.StatusBadRequest, "invalid_request_error", "invalid_thinking_level", "thinking_level must be one of: (empty), minimal, low, medium, high, xhigh.")
			return
		}
	}
	if req.Models != nil {
		models := make([]string, 0, len(*req.Models))
		for _, m := range *req.Models {
			m = strings.TrimSpace(m)
			if m != "" {
				models = append(models, m)
			}
		}
		if len(models) == 0 {
			models = append(models, config.DefaultModels...)
		}
		next.Models = models
	}
	if req.ClearAPIKey {
		next.APIKey = ""
	} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		next.APIKey = strings.TrimSpace(*req.APIKey)
	}

	if err := s.cfg.Update(next); err != nil {
		writeServerError(w, http.StatusInternalServerError, "api_error", "storage_error", "Failed to save configuration: "+err.Error())
		return
	}
	saved := s.cfg.Get()
	s.oauth.Configure(oauth.Config{
		ClientID:     saved.ClientID,
		ClientSecret: saved.ClientSecret,
		Scope:        saved.Scope,
		LoopbackPort: saved.LoopbackPort,
		Proxy:        saved.Proxy,
	})
	writeJSON(w, http.StatusOK, buildConfigView(saved))
}

func (s *Server) handleLoginStart(w http.ResponseWriter, _ *http.Request) {
	started, err := s.oauth.StartLogin()
	if err != nil {
		s.writeActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, started)
}

type loginCallbackRequest struct {
	CallbackURL string `json:"callback_url"`
}

func (s *Server) handleLoginCallback(w http.ResponseWriter, r *http.Request) {
	var req loginCallbackRequest
	if !decodeJSONBody(w, r, &req, false) {
		return
	}
	if err := s.oauth.SubmitCallbackURL(req.CallbackURL); err != nil {
		s.writeActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.buildStatus())
}

func (s *Server) handleLoginCancel(w http.ResponseWriter, _ *http.Request) {
	s.oauth.CancelLogin()
	writeJSON(w, http.StatusOK, s.buildStatus())
}

func (s *Server) handleRefresh(w http.ResponseWriter, _ *http.Request) {
	if _, err := s.oauth.GetValidAccessToken(true, ""); err != nil {
		s.writeActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.buildStatus())
}

type testInferenceRequest struct {
	Model string `json:"model"`
}

func (s *Server) handleTestInference(w http.ResponseWriter, r *http.Request) {
	var req testInferenceRequest
	if !decodeJSONBody(w, r, &req, true) {
		return
	}
	cfg := s.cfg.Get()
	model := strings.TrimSpace(req.Model)
	if model == "" {
		if len(cfg.Models) > 0 {
			model = cfg.Models[0]
		} else {
			model = config.DefaultModels[0]
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	preview, err := s.openai.TestInference(ctx, model)
	if err != nil {
		s.writeActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"model":   model,
		"preview": preview,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, _ *http.Request) {
	result := s.oauth.RevokeAndLogout()
	if !result.LocalDeleted {
		writeServerError(w, http.StatusInternalServerError, "api_error", "storage_error", result.Detail)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"result": result,
		"status": s.buildStatus(),
	})
}
