// Package server wires the dashboard Web API, optional API-key auth, and the embedded WebUI.
package server

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"google-oauth-proxy/internal/config"
	"google-oauth-proxy/internal/interactions"
	"google-oauth-proxy/internal/oauth"
	"google-oauth-proxy/internal/openai"
)

// Deps are the collaborators required by Server.
type Deps struct {
	Cfg     *config.Manager
	OAuth   *oauth.Store
	OpenAI  *openai.Handler
	WebFS   fs.FS
	Logger  *log.Logger
	Version string
}

// Server serves /api/*, /v1/*, and the embedded single-page WebUI.
type Server struct {
	cfg     *config.Manager
	oauth   *oauth.Store
	openai  *openai.Handler
	webFS   fs.FS
	log     *log.Logger
	version string
}

// New constructs a Server.
func New(deps Deps) *Server {
	logger := deps.Logger
	if logger == nil {
		logger = log.Default()
	}
	return &Server{
		cfg:     deps.Cfg,
		oauth:   deps.OAuth,
		openai:  deps.OpenAI,
		webFS:   deps.WebFS,
		log:     logger,
		version: deps.Version,
	}
}

// Handler returns the root HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("PUT /api/config", s.handleUpdateConfig)
	mux.HandleFunc("POST /api/login/start", s.handleLoginStart)
	mux.HandleFunc("POST /api/login/callback", s.handleLoginCallback)
	mux.HandleFunc("POST /api/login/cancel", s.handleLoginCancel)
	mux.HandleFunc("POST /api/refresh", s.handleRefresh)
	mux.HandleFunc("POST /api/test", s.handleTestInference)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	s.openai.Register(mux)
	mux.HandleFunc("/", s.handleStatic)
	return s.authMiddleware(mux)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/") {
			if !isAllowedOrigin(r) {
				writeServerError(w, http.StatusForbidden, "permission_error", "cross_origin_forbidden", "Cross-origin requests are not allowed.")
				return
			}
			if key := s.cfg.Get().EffectiveAPIKey(); key != "" {
				provided := bearerToken(r)
				if provided == "" {
					provided = strings.TrimSpace(r.Header.Get("X-Api-Key"))
				}
				if subtle.ConstantTimeCompare([]byte(provided), []byte(key)) != 1 {
					writeServerError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Invalid or missing API key.")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isAllowedOrigin(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return true
	}
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if strings.EqualFold(origin, "null") {
			return false
		}
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host == "" || !strings.EqualFold(parsed.Host, r.Host) {
			return false
		}
	}
	return true
}

func bearerToken(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) > 7 && strings.EqualFold(header[:7], "Bearer ") {
		return strings.TrimSpace(header[7:])
	}
	return ""
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	cleaned := path.Clean("/" + r.URL.Path)
	if strings.HasPrefix(cleaned, "/api/") || strings.HasPrefix(cleaned, "/v1/") {
		writeServerError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found.")
		return
	}
	if s.webFS == nil {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(cleaned, "/")
	if name == "" {
		name = "index.html"
	}
	if data, err := fs.ReadFile(s.webFS, name); err == nil {
		s.serveStaticFile(w, r, name, data)
		return
	}
	// SPA fallback to index.html for client-side routes.
	data, err := fs.ReadFile(s.webFS, "index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.serveStaticFile(w, r, "index.html", data)
}

func (s *Server) serveStaticFile(w http.ResponseWriter, r *http.Request, name string, data []byte) {
	if strings.HasSuffix(name, ".html") {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type serverErrorBody struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Param   any    `json:"param"`
	Code    any    `json:"code"`
}

type serverErrorResponse struct {
	Error serverErrorBody `json:"error"`
}

func writeServerError(w http.ResponseWriter, status int, typ, code, message string) {
	writeServerErrorAny(w, status, typ, code, message)
}

func writeServerErrorAny(w http.ResponseWriter, status int, typ string, code any, message string) {
	writeJSON(w, status, serverErrorResponse{Error: serverErrorBody{
		Message: message,
		Type:    typ,
		Param:   nil,
		Code:    code,
	}})
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, optional bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) && optional {
			return true
		}
		writeServerError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON request body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) writeActionError(w http.ResponseWriter, err error) {
	var oauthErr *oauth.Error
	if errors.As(err, &oauthErr) {
		status := http.StatusBadRequest
		switch oauthErr.Code {
		case "network_error":
			status = http.StatusBadGateway
		case "storage_error":
			status = http.StatusInternalServerError
		case "superseded":
			status = http.StatusConflict
		}
		writeServerError(w, status, "invalid_request_error", oauthErr.Code, oauthErr.Message)
		return
	}
	var apiErr *interactions.APIError
	if errors.As(err, &apiErr) {
		status := apiErr.StatusCode
		if status <= 0 {
			status = http.StatusBadGateway
		}
		code := any("upstream_error")
		if apiErr.StatusCode > 0 {
			code = "upstream_http_" + strconv.Itoa(apiErr.StatusCode)
		}
		writeServerErrorAny(w, status, "api_error", code, apiErr.Message)
		return
	}
	writeServerError(w, http.StatusInternalServerError, "api_error", "internal_error", err.Error())
}
