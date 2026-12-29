package openai

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google-oauth-proxy/internal/config"
	"google-oauth-proxy/internal/interactions"
	"google-oauth-proxy/internal/jsonx"
	"google-oauth-proxy/internal/oauth"
)

const (
	maxRequestBodyBytes = 64 << 20
	maxImageBytes       = 10 << 20
	maxImageRedirects   = 3
	imageFetchTimeout   = 20 * time.Second
)

// TokenSource provides fresh OAuth access tokens for inference requests.
type TokenSource interface {
	GetValidAccessToken(forceRefresh bool, failedToken string) (string, error)
	MarkInferenceTested() error
}

// HandlerOptions configures the OpenAI-compatible HTTP handler.
type HandlerOptions struct {
	HTTPClientFactory func(proxy string) *http.Client
	Now               func() time.Time
	Logger            *log.Logger
}

// Handler serves /v1/models and /v1/chat/completions.
type Handler struct {
	cfg              *config.Manager
	tokens           TokenSource
	factory          func(proxy string) *http.Client
	clientsMu        sync.Mutex
	clients          map[string]*http.Client
	now              func() time.Time
	log              *log.Logger
	apiBaseValidator func(string) (string, error)
}

// NewHandler builds an OpenAI-compatible handler.
func NewHandler(cfg *config.Manager, tokens TokenSource, opts HandlerOptions) *Handler {
	h := &Handler{
		cfg:              cfg,
		tokens:           tokens,
		clients:          map[string]*http.Client{},
		now:              time.Now,
		log:              log.Default(),
		apiBaseValidator: interactions.NormalizeAndValidateAPIBase,
	}
	if opts.HTTPClientFactory != nil {
		h.factory = opts.HTTPClientFactory
	}
	if opts.Now != nil {
		h.now = opts.Now
	}
	if opts.Logger != nil {
		h.log = opts.Logger
	}
	return h
}

// Register wires the OpenAI-compatible routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/models", h.handleModels)
	mux.HandleFunc("POST /v1/chat/completions", h.handleChatCompletions)
}

func (h *Handler) handleModels(w http.ResponseWriter, _ *http.Request) {
	cfg := h.cfg.Get()
	created := h.now().Unix()
	models := make([]ModelInfo, 0, len(cfg.Models))
	for _, id := range cfg.Models {
		models = append(models, ModelInfo{
			ID:      id,
			Object:  "model",
			Created: created,
			OwnedBy: "google-oauth-proxy",
		})
	}
	writeJSON(w, http.StatusOK, ModelList{Object: "list", Data: models})
}

func (h *Handler) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body is too large.")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Failed to read request body: "+err.Error())
		return
	}
	var req ChatRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON request body: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "messages is required and must be a non-empty array.")
		return
	}

	cfg := h.cfg.Get()
	body, targetModel, err := BuildPayload(r.Context(), &req, cfg, h.fetchImage)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		return
	}
	payloadBytes, err := json.Marshal(body)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "api_error", "internal_error", "Failed to encode upstream request: "+err.Error())
		return
	}

	id := newChatID()
	created := h.now().Unix()

	if !req.Stream {
		res, err := h.execute(r.Context(), cfg, payloadBytes, targetModel, nil)
		if err != nil {
			h.writeExecuteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, buildChatResponse(id, created, targetModel, res))
		return
	}

	includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	var sw *streamWriter
	onDelta := func(d interactions.Delta) error {
		if sw == nil {
			sw = newStreamWriter(w, id, created, targetModel)
		}
		return sw.WriteDelta(d)
	}
	res, err := h.execute(r.Context(), cfg, payloadBytes, targetModel, onDelta)
	if err != nil {
		if sw != nil {
			sw.WriteError(err.Error())
			return
		}
		h.writeExecuteError(w, err)
		return
	}
	if sw == nil {
		sw = newStreamWriter(w, id, created, targetModel)
	}
	if err := sw.WriteFinish(res, includeUsage); err != nil {
		h.log.Printf("openai stream finish write failed: %v", err)
	}
}

// TestInference runs a minimal prompt against the configured default model.
func (h *Handler) TestInference(ctx context.Context, model string) (string, error) {
	cfg := h.cfg.Get()
	if strings.TrimSpace(model) == "" {
		model = defaultModel(cfg)
	}
	content, _ := json.Marshal("Reply with OK.")
	req := &ChatRequest{
		Model:    model,
		Messages: []InputMessage{{Role: "user", Content: content}},
	}
	body, targetModel, err := BuildPayload(ctx, req, cfg, h.fetchImage)
	if err != nil {
		return "", err
	}
	payloadBytes, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	res, err := h.execute(ctx, cfg, payloadBytes, targetModel, nil)
	if err != nil {
		return "", err
	}
	if err := h.tokens.MarkInferenceTested(); err != nil {
		h.log.Printf("mark inference tested failed: %v", err)
	}
	return strings.TrimSpace(res.Text), nil
}

type callError struct {
	apiErr    *interactions.APIError
	transport bool
	emitted   bool
}

func (e *callError) Error() string { return e.apiErr.Message }
func (e *callError) Unwrap() error { return e.apiErr }

func (h *Handler) execute(ctx context.Context, cfg config.Config, payload []byte, targetModel string, onDelta func(interactions.Delta) error) (*interactions.StreamResult, error) {
	maxAttempts := 2
	token, err := h.tokens.GetValidAccessToken(false, "")
	if err != nil {
		return nil, err
	}
	refreshedAfter401 := false
	var lastErr *callError
	for attemptIdx := 0; attemptIdx < maxAttempts; attemptIdx++ {
		if ctx.Err() != nil {
			return nil, &interactions.APIError{StatusCode: 499, Message: "request canceled"}
		}
		res, cErr := h.callOnce(ctx, cfg, payload, targetModel, token, onDelta)
		if cErr == nil {
			return res, nil
		}
		lastErr = cErr
		if ctx.Err() != nil {
			return nil, &interactions.APIError{StatusCode: 499, Message: "client disconnected"}
		}
		hasMore := attemptIdx+1 < maxAttempts
		if cErr.emitted || !hasMore {
			return nil, cErr
		}
		if cErr.apiErr.StatusCode == http.StatusUnauthorized && !refreshedAfter401 {
			refreshedAfter401 = true
			newToken, tokErr := h.tokens.GetValidAccessToken(true, token)
			if tokErr != nil {
				return nil, tokErr
			}
			token = newToken
			continue
		}
		if cErr.apiErr.StatusCode >= 500 {
			if !sleepCtx(ctx, retryBackoff(attemptIdx)) {
				return nil, lastErr
			}
			continue
		}
		if cErr.transport {
			if !sleepCtx(ctx, retryBackoff(attemptIdx)) {
				return nil, lastErr
			}
			continue
		}
		return nil, cErr
	}
	return nil, lastErr
}

func (h *Handler) callOnce(ctx context.Context, cfg config.Config, payload []byte, targetModel, token string, onDelta func(interactions.Delta) error) (*interactions.StreamResult, *callError) {
	base, err := h.apiBaseValidator(cfg.APIBase)
	if err != nil {
		return nil, &callError{apiErr: &interactions.APIError{Message: err.Error()}}
	}
	endpoint := base + "/interactions:createPerUserQuota"

	idle := time.Duration(cfg.Timeout) * time.Second
	if idle <= 0 {
		idle = config.DefaultTimeout * time.Second
	}

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var timedOut atomic.Bool
	idleTimer := time.AfterFunc(idle, func() {
		timedOut.Store(true)
		cancel()
	})
	defer idleTimer.Stop()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, &callError{apiErr: &interactions.APIError{Message: "failed to build upstream request: " + err.Error()}}
	}
	headers := interactions.BuildInferenceHeaders(token, cfg.APIRevision, cfg.CustomHeaders)
	for key, values := range headers {
		httpReq.Header[key] = values
	}

	client := h.getHTTPClient(cfg.Proxy, false, false)
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &callError{apiErr: &interactions.APIError{StatusCode: 499, Message: "client disconnected"}}
		}
		if timedOut.Load() {
			return nil, &callError{
				apiErr: &interactions.APIError{
					StatusCode: http.StatusGatewayTimeout,
					Message:    fmt.Sprintf("Google Interactions API timed out after %s waiting for response", idle),
				},
			}
		}
		return nil, &callError{
			apiErr:    &interactions.APIError{Message: "network error contacting Google Interactions API: " + err.Error()},
			transport: true,
		}
	}
	idleTimer.Reset(idle)
	if resp.StatusCode >= 400 {
		bodyText := interactions.ReadErrorBody(resp)
		resp.Body.Close()
		retryAfter := resp.Header.Get("Retry-After")
		return nil, &callError{
			apiErr: &interactions.APIError{
				StatusCode: resp.StatusCode,
				RetryAfter: retryAfter,
				Message:    interactions.FormatHTTPError(resp.StatusCode, bodyText, targetModel, retryAfter),
			},
		}
	}

	body := newIdleTimeoutBody(resp.Body, idle, idleTimer)
	defer body.Close()

	session := interactions.NewStreamSession(targetModel, onDelta)
	reader := interactions.NewFrameReader(body)
	for {
		frame, readErr := reader.Next()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if errors.Is(readErr, interactions.ErrFrameTooLarge) {
				return nil, &callError{
					apiErr:  &interactions.APIError{Message: readErr.Error()},
					emitted: session.EmittedAny(),
				}
			}
			if timedOut.Load() {
				return nil, &callError{
					apiErr: &interactions.APIError{
						StatusCode: http.StatusGatewayTimeout,
						Message:    fmt.Sprintf("Google Interactions stream timed out after %s of inactivity", idle),
					},
					emitted: session.EmittedAny(),
				}
			}
			return nil, &callError{
				apiErr:    &interactions.APIError{Message: "Google Interactions stream read failed: " + readErr.Error()},
				transport: true,
				emitted:   session.EmittedAny(),
			}
		}
		data := interactions.FrameData(frame)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		decoded, jsonErr := jsonx.Decode([]byte(data))
		if jsonErr != nil {
			return nil, &callError{
				apiErr:  &interactions.APIError{Message: "Malformed JSON in Google Interactions SSE stream: " + jsonErr.Error()},
				emitted: session.EmittedAny(),
			}
		}
		event, ok := decoded.(map[string]any)
		if !ok {
			continue
		}
		if feedErr := session.FeedEvent(event); feedErr != nil {
			return nil, &callError{apiErr: asAPIError(feedErr), emitted: session.EmittedAny()}
		}
	}
	result, finishErr := session.Finish()
	if finishErr != nil {
		return nil, &callError{apiErr: asAPIError(finishErr), emitted: session.EmittedAny()}
	}
	return result, nil
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func isDisallowedImageIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	return !addr.IsGlobalUnicast() ||
		addr.IsPrivate() ||
		addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		cgnatPrefix.Contains(addr)
}

func validateImageURL(u *url.URL) error {
	if u == nil {
		return errors.New("image URL is empty")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("image URL scheme %q is not allowed", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return errors.New("image URL host is empty")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errors.New("remote image URL must not target localhost")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isDisallowedImageIP(addr) {
			return errors.New("remote image URL must not target a private or loopback IP address")
		}
	}
	return nil
}

func safeImageDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no IP addresses resolved for %q", host)
	}
	allowed := make([]string, 0, len(ips))
	for _, ip := range ips {
		parsed, ok := netip.AddrFromSlice(ip.IP)
		if !ok || isDisallowedImageIP(parsed) {
			return nil, errors.New("remote image URL resolved to a disallowed private or loopback IP address")
		}
		allowed = append(allowed, net.JoinHostPort(parsed.Unmap().String(), port))
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, target := range allowed {
		conn, dialErr := dialer.DialContext(ctx, network, target)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func (h *Handler) getHTTPClient(proxy string, allowRedirects, directImageDial bool) *http.Client {
	if h.factory != nil {
		return h.factory(proxy)
	}
	key := proxy
	if allowRedirects {
		if directImageDial {
			key = "redirects:direct"
		} else {
			key = "redirects:" + proxy
		}
	}
	h.clientsMu.Lock()
	defer h.clientsMu.Unlock()
	if client, ok := h.clients[key]; ok {
		return client
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 0
	if directImageDial {
		transport.Proxy = nil
		transport.DialContext = safeImageDialContext
	} else if proxy != "" {
		if u, err := url.Parse(proxy); err == nil {
			transport.Proxy = http.ProxyURL(u)
		} else {
			transport.Proxy = http.ProxyFromEnvironment
		}
	} else {
		transport.Proxy = http.ProxyFromEnvironment
	}
	client := &http.Client{Transport: transport}
	if !allowRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	} else {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) > maxImageRedirects {
				return errors.New("too many image redirects")
			}
			return validateImageURL(req.URL)
		}
	}
	h.clients[key] = client
	return client
}

func (h *Handler) fetchImage(ctx context.Context, rawURL string) (string, string, error) {
	cfg := h.cfg.Get()
	fetchCtx, cancel := context.WithTimeout(ctx, imageFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	if err := validateImageURL(req.URL); err != nil {
		return "", "", err
	}
	directDial := false
	if cfg.Proxy == "" {
		if proxyURL, proxyErr := http.ProxyFromEnvironment(req); proxyErr == nil && proxyURL == nil {
			directDial = true
		}
	}
	client := h.getHTTPClient(cfg.Proxy, true, directDial)
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return "", "", err
	}
	if len(data) > maxImageBytes {
		return "", "", fmt.Errorf("image exceeds the %d MB limit", maxImageBytes>>20)
	}
	mimeType := ""
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		if parsed, _, parseErr := mime.ParseMediaType(ct); parseErr == nil {
			mimeType = parsed
		}
	}
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	if !strings.HasPrefix(mimeType, "image/") {
		return "", "", fmt.Errorf("remote URL returned non-image content type %q", mimeType)
	}
	return mimeType, base64.StdEncoding.EncodeToString(data), nil
}

func (h *Handler) writeExecuteError(w http.ResponseWriter, err error) {
	var oauthErr *oauth.Error
	if errors.As(err, &oauthErr) {
		status := http.StatusInternalServerError
		typ := "api_error"
		switch oauthErr.Code {
		case "not_authenticated", "not_configured", "grant_rejected", "invalid_grant", "invalid_token_response":
			status = http.StatusUnauthorized
			typ = "authentication_error"
		case "invalid_scope", "scope_missing":
			status = http.StatusForbidden
			typ = "permission_error"
		case "network_error":
			status = http.StatusBadGateway
		case "superseded":
			status = http.StatusServiceUnavailable
		}
		writeOpenAIError(w, status, typ, oauthErr.Code, oauthErr.Message)
		return
	}
	var apiErr *interactions.APIError
	if errors.As(err, &apiErr) {
		status := apiErr.StatusCode
		if status == 0 {
			status = http.StatusBadGateway
		}
		code := any("upstream_error")
		if apiErr.StatusCode > 0 {
			code = "upstream_http_" + strconv.Itoa(apiErr.StatusCode)
		}
		if apiErr.StatusCode == http.StatusPaymentRequired {
			writeOpenAIErrorAny(w, status, "insufficient_quota", "insufficient_quota", apiErr.Message)
			return
		}
		writeOpenAIErrorAny(w, status, errorTypeForStatus(status), code, apiErr.Message)
		return
	}
	writeOpenAIError(w, http.StatusInternalServerError, "api_error", "internal_error", err.Error())
}

func errorTypeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusPaymentRequired:
		return "insufficient_quota"
	default:
		if status >= 500 {
			return "api_error"
		}
		return "api_error"
	}
}

func writeOpenAIError(w http.ResponseWriter, status int, typ, code, message string) {
	writeOpenAIErrorAny(w, status, typ, code, message)
}

func writeOpenAIErrorAny(w http.ResponseWriter, status int, typ string, code any, message string) {
	writeJSON(w, status, ErrorResponse{Error: ErrorBody{
		Message: message,
		Type:    typ,
		Param:   nil,
		Code:    code,
	}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newChatID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	return "chatcmpl-" + hex.EncodeToString(raw[:])
}

func buildChatResponse(id string, created int64, model string, res *interactions.StreamResult) ChatResponse {
	msg := ResponseMessage{
		Role:               "assistant",
		ReasoningContent:   res.Thinking,
		ReasoningSignature: res.LatestSignature,
	}
	if res.Text != "" || len(res.Tools) == 0 {
		text := res.Text
		msg.Content = &text
	}
	for _, tc := range res.Tools {
		args, _ := json.Marshal(tc.Arguments)
		out := ResponseToolCall{
			ID:   tc.ID,
			Type: "function",
			Function: ResponseFunctionCall{
				Name:      tc.Name,
				Arguments: string(args),
			},
		}
		if tc.Signature != "" {
			out.ExtraContent = map[string]any{
				"google": map[string]any{"thought_signature": tc.Signature},
			}
		}
		msg.ToolCalls = append(msg.ToolCalls, out)
	}
	finishReason := "stop"
	if res.TerminalStatus == "incomplete" {
		finishReason = "length"
	} else if len(res.Tools) > 0 {
		finishReason = "tool_calls"
	}
	return ChatResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []ResponseChoice{{
			Index:        0,
			Message:      msg,
			FinishReason: finishReason,
			Logprobs:     nil,
		}},
		Usage: usageFromInteractions(res.Usage),
	}
}

func usageFromInteractions(u *interactions.Usage) *Usage {
	if u == nil {
		return nil
	}
	inputOther := maxInt64(0, u.TotalInputTokens-u.TotalCachedTokens) + u.TotalToolUseTokens
	promptTokens := inputOther + u.TotalCachedTokens
	completionTokens := u.TotalOutputTokens + u.TotalThoughtTokens
	return &Usage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
		PromptTokensDetails: &PromptTokensDetails{
			CachedTokens: u.TotalCachedTokens,
		},
		CompletionTokensDetails: &CompletionTokensDetails{
			ReasoningTokens: u.TotalThoughtTokens,
		},
	}
}

func asAPIError(err error) *interactions.APIError {
	var apiErr *interactions.APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return &interactions.APIError{Message: err.Error()}
}

func retryBackoff(attemptIdx int) time.Duration {
	delay := 0.5 * float64(attemptIdx+1)
	if delay > 2.0 {
		delay = 2.0
	}
	return time.Duration(delay * float64(time.Second))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

type idleTimeoutBody struct {
	io.ReadCloser
	timer *time.Timer
	d     time.Duration
}

func newIdleTimeoutBody(body io.ReadCloser, d time.Duration, timer *time.Timer) io.ReadCloser {
	return &idleTimeoutBody{ReadCloser: body, d: d, timer: timer}
}

func (b *idleTimeoutBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.timer != nil {
		b.timer.Reset(b.d)
	}
	return n, err
}

func (b *idleTimeoutBody) Close() error {
	if b.timer != nil {
		b.timer.Stop()
	}
	return b.ReadCloser.Close()
}

type streamWriter struct {
	w           http.ResponseWriter
	flusher     http.Flusher
	id          string
	created     int64
	model       string
	headersSent bool
	roleSent    bool
}

func newStreamWriter(w http.ResponseWriter, id string, created int64, model string) *streamWriter {
	flusher, _ := w.(http.Flusher)
	return &streamWriter{w: w, flusher: flusher, id: id, created: created, model: model}
}

func (s *streamWriter) ensureHeaders() error {
	if s.headersSent {
		return nil
	}
	s.headersSent = true
	header := s.w.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	s.w.WriteHeader(http.StatusOK)
	return nil
}

func (s *streamWriter) writeChunk(chunk ChatChunk) error {
	if err := s.ensureHeaders(); err != nil {
		return err
	}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", encoded); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func (s *streamWriter) writeRoleChunk() error {
	return s.writeChunk(ChatChunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []ChunkChoice{{
			Index:        0,
			Delta:        map[string]any{"role": "assistant", "content": ""},
			FinishReason: nil,
			Logprobs:     nil,
		}},
	})
}

func (s *streamWriter) ensureRole() error {
	if s.roleSent {
		return nil
	}
	s.roleSent = true
	return s.writeRoleChunk()
}

// WriteDelta translates an Interactions delta into an OpenAI chunk.
func (s *streamWriter) WriteDelta(d interactions.Delta) error {
	if err := s.ensureRole(); err != nil {
		return err
	}
	switch d.Kind {
	case "text":
		return s.writeDeltaChunk(map[string]any{"content": d.Text})
	case "reasoning":
		return s.writeDeltaChunk(map[string]any{"reasoning_content": d.Text})
	case "tool_call":
		toolCall := map[string]any{
			"index":    d.ToolIndex,
			"id":       d.ToolID,
			"type":     "function",
			"function": map[string]any{"name": d.ToolName, "arguments": d.ArgumentsJSON},
		}
		if d.Signature != "" {
			toolCall["extra_content"] = map[string]any{
				"google": map[string]any{"thought_signature": d.Signature},
			}
		}
		return s.writeDeltaChunk(map[string]any{"tool_calls": []any{toolCall}})
	}
	return nil
}

func (s *streamWriter) writeDeltaChunk(delta map[string]any) error {
	return s.writeChunk(ChatChunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []ChunkChoice{{
			Index:        0,
			Delta:        delta,
			FinishReason: nil,
			Logprobs:     nil,
		}},
	})
}

// WriteFinish emits the finish chunk, optional usage chunk, and [DONE].
func (s *streamWriter) WriteFinish(res *interactions.StreamResult, includeUsage bool) error {
	if err := s.ensureRole(); err != nil {
		return err
	}
	finishReason := "stop"
	if res.TerminalStatus == "incomplete" {
		finishReason = "length"
	} else if len(res.Tools) > 0 {
		finishReason = "tool_calls"
	}
	delta := map[string]any{}
	if res.LatestSignature != "" && len(res.Tools) == 0 {
		delta["reasoning_signature"] = res.LatestSignature
	}
	fr := finishReason
	if err := s.writeChunk(ChatChunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []ChunkChoice{{
			Index:        0,
			Delta:        delta,
			FinishReason: &fr,
			Logprobs:     nil,
		}},
	}); err != nil {
		return err
	}
	if includeUsage {
		if usage := usageFromInteractions(res.Usage); usage != nil {
			if err := s.writeChunk(ChatChunk{
				ID:      s.id,
				Object:  "chat.completion.chunk",
				Created: s.created,
				Model:   s.model,
				Choices: []ChunkChoice{},
				Usage:   usage,
			}); err != nil {
				return err
			}
		}
	}
	if err := s.ensureHeaders(); err != nil {
		return err
	}
	if _, err := io.WriteString(s.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

// WriteError emits an in-band SSE error event after streaming has started.
func (s *streamWriter) WriteError(message string) {
	encoded, _ := json.Marshal(ErrorResponse{Error: ErrorBody{
		Message: message,
		Type:    "api_error",
		Param:   nil,
		Code:    "upstream_error",
	}})
	if err := s.ensureHeaders(); err != nil {
		return
	}
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", encoded)
	if s.flusher != nil {
		s.flusher.Flush()
	}
}
