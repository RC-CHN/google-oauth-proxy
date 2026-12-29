package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"google-oauth-proxy/internal/config"
	"google-oauth-proxy/internal/oauth"
	"google-oauth-proxy/internal/openai"
)

func quietLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func setTestBuildDefaults(t *testing.T) {
	t.Helper()
	prevID, prevSecret := config.DefaultClientID, config.DefaultClientSecret
	prevUA, prevAccept := config.DefaultUserAgent, config.DefaultAccept
	config.DefaultClientID = "preset-client-id"
	config.DefaultClientSecret = "preset-client-secret"
	config.DefaultUserAgent = "test-agent/1.0"
	config.DefaultAccept = "text/event-stream"
	t.Cleanup(func() {
		config.DefaultClientID = prevID
		config.DefaultClientSecret = prevSecret
		config.DefaultUserAgent = prevUA
		config.DefaultAccept = prevAccept
	})
}

func newTestServer(t *testing.T) (*httptest.Server, *config.Manager, *oauth.Store) {
	t.Helper()
	setTestBuildDefaults(t)
	dir := t.TempDir()
	mgr, err := config.Open(dir)
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	store := oauth.NewStore(dir, oauth.Options{
		Logger:    quietLogger(),
		TokenURL:  "http://127.0.0.1:1/token",
		RevokeURL: "http://127.0.0.1:1/revoke",
	})
	cfg := mgr.Get()
	store.Configure(oauth.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		Scope:        cfg.Scope,
		LoopbackPort: cfg.LoopbackPort,
		Proxy:        cfg.Proxy,
	})
	handler := openai.NewHandler(mgr, store, openai.HandlerOptions{Logger: quietLogger()})
	webFS := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("<!doctype html><html><body>google-oauth-proxy webui</body></html>")},
		"assets/app.js": &fstest.MapFile{Data: []byte("console.log('ok');")},
	}
	srv := New(Deps{
		Cfg:     mgr,
		OAuth:   store,
		OpenAI:  handler,
		WebFS:   webFS,
		Logger:  quietLogger(),
		Version: "v0.0.0-test",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		store.Shutdown()
	})
	return ts, mgr, store
}

func doJSON(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var decoded map[string]any
	if len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&decoded); err != nil {
			t.Fatalf("decode response %s: %v (body=%s)", url, err, string(raw))
		}
	}
	return resp, decoded
}

func errMessage(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		if m, ok := e["message"].(string); ok {
			return m
		}
	}
	return ""
}

func errCode(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		if c, ok := e["code"].(string); ok {
			return c
		}
	}
	return ""
}

func TestStatusConfigAndStatic(t *testing.T) {
	ts, mgr, _ := newTestServer(t)

	resp, status := doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status code = %d", resp.StatusCode)
	}
	if status["configured"] != true || status["client_id_configured"] != true || status["client_secret_configured"] != true {
		t.Fatalf("expected preset fx client credentials, got %v", status)
	}
	if status["authenticated"] != false {
		t.Fatalf("unexpected initial status: %v", status)
	}
	if status["version"] != "v0.0.0-test" {
		t.Fatalf("version = %v", status["version"])
	}
	if status["api_base"] != config.DefaultAPIBase {
		t.Fatalf("api_base = %v", status["api_base"])
	}
	models, _ := status["models"].([]any)
	if len(models) != len(config.DefaultModels) {
		t.Fatalf("models = %v", status["models"])
	}

	// Static WebUI and SPA fallback.
	indexResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	indexBody, _ := io.ReadAll(indexResp.Body)
	indexResp.Body.Close()
	if indexResp.StatusCode != 200 || !strings.Contains(string(indexBody), "google-oauth-proxy webui") {
		t.Fatalf("index response: status=%d body=%s", indexResp.StatusCode, string(indexBody))
	}
	spaResp, err := http.Get(ts.URL + "/settings/profile")
	if err != nil {
		t.Fatalf("GET spa route: %v", err)
	}
	spaBody, _ := io.ReadAll(spaResp.Body)
	spaResp.Body.Close()
	if spaResp.StatusCode != 200 || !strings.Contains(string(spaBody), "google-oauth-proxy webui") {
		t.Fatalf("SPA fallback failed: status=%d body=%s", spaResp.StatusCode, string(spaBody))
	}
	unknownResp, unknownBody := doJSON(t, http.MethodGet, ts.URL+"/api/unknown", nil, nil)
	if unknownResp.StatusCode != 404 || errCode(unknownBody) != "not_found" {
		t.Fatalf("unknown api route: status=%d body=%v", unknownResp.StatusCode, unknownBody)
	}

	// Config view omits secret fields but reports readiness.
	resp, cfgView := doJSON(t, http.MethodGet, ts.URL+"/api/config", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/config status = %d", resp.StatusCode)
	}
	if _, hasSecret := cfgView["client_secret"]; hasSecret {
		t.Fatal("config view must not expose client_secret")
	}
	if cfgView["client_id"] != config.DefaultClientID {
		t.Fatalf("default client_id = %v", cfgView["client_id"])
	}
	headers, _ := cfgView["custom_headers"].(map[string]any)
	if headers["User-Agent"] != config.DefaultUserAgent || headers["Accept"] != config.DefaultAccept {
		t.Fatalf("default custom_headers = %v", cfgView["custom_headers"])
	}

	// Validation failures.
	badUpdates := []struct {
		name string
		body map[string]any
		code string
	}{
		{"evil api base", map[string]any{"api_base": "https://evil.example.com/v1beta"}, "invalid_api_base"},
		{"bad scope", map[string]any{"scope": "openid email"}, "invalid_scope"},
		{"bad loopback port", map[string]any{"loopback_port": 80}, "invalid_loopback_port"},
		{"bad timeout", map[string]any{"timeout": 0}, "invalid_timeout"},
		{"bad thinking", map[string]any{"thinking_level": "turbo"}, "invalid_thinking_level"},
		{"bad proxy", map[string]any{"proxy": "ftp://example.com"}, "invalid_proxy"},
		{"malformed proxy url", map[string]any{"proxy": "://bad"}, "invalid_proxy"},
	}
	for _, tc := range badUpdates {
		resp, body := doJSON(t, http.MethodPut, ts.URL+"/api/config", tc.body, nil)
		if resp.StatusCode != 400 || errCode(body) != tc.code {
			t.Errorf("%s: status=%d body=%v (want code %s)", tc.name, resp.StatusCode, body, tc.code)
		}
	}

	// Valid update.
	validUpdate := map[string]any{
		"client_id":      "cid",
		"client_secret":  "csec",
		"scope":          config.DefaultScope,
		"custom_headers": map[string]string{"User-Agent": "ua/1", "X-Test": "1"},
		"api_base":       "https://generativelanguage.googleapis.com/v1beta/",
		"api_revision":   "rev-1",
		"loopback_port":  0,
		"proxy":          "",
		"timeout":        120,
		"thinking_level": "high",
		"models":         []string{"m1", "m2"},
	}
	resp, updated := doJSON(t, http.MethodPut, ts.URL+"/api/config", validUpdate, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("PUT /api/config status = %d body=%v", resp.StatusCode, updated)
	}
	if updated["client_id"] != "cid" || updated["client_secret_configured"] != true {
		t.Fatalf("updated config = %v", updated)
	}
	if updated["api_base"] != "https://generativelanguage.googleapis.com/v1beta" {
		t.Fatalf("api_base not normalized: %v", updated["api_base"])
	}
	if updated["thinking_level"] != "high" {
		t.Fatalf("thinking_level = %v", updated["thinking_level"])
	}

	// Persisted config file must exist with 0600 permissions and contain the secret.
	info, err := os.Stat(mgr.Path())
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config file mode = %o, want 0600", info.Mode().Perm())
	}
	persisted, err := os.ReadFile(mgr.Path())
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(persisted), `"client_secret": "csec"`) {
		t.Fatalf("config file missing secret: %s", string(persisted))
	}

	// Status reflects the new runtime config.
	resp, status = doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET status: %d", resp.StatusCode)
	}
	if status["configured"] != true {
		t.Fatalf("configured = %v", status["configured"])
	}
	if jsonInt(status["timeout"]) != 120 || jsonInt(status["loopback_port"]) != 0 {
		t.Fatalf("status timeout/loopback = %v/%v", status["timeout"], status["loopback_port"])
	}
	if status["thinking_level"] != "high" {
		t.Fatalf("status thinking_level = %v", status["thinking_level"])
	}
	models, _ = status["models"].([]any)
	if len(models) != 2 || models[0] != "m1" || models[1] != "m2" {
		t.Fatalf("status models = %v", status["models"])
	}

	// /api/test without a connected account returns not_connected error.
	resp, testBody := doJSON(t, http.MethodPost, ts.URL+"/api/test", map[string]any{"model": "m1"}, nil)
	if resp.StatusCode != 400 || !strings.Contains(errMessage(testBody), "not connected") {
		t.Fatalf("test inference: status=%d body=%v", resp.StatusCode, testBody)
	}

	// Logout when disconnected is a clean no-op.
	resp, logoutBody := doJSON(t, http.MethodPost, ts.URL+"/api/logout", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("logout status = %d body=%v", resp.StatusCode, logoutBody)
	}
	result, _ := logoutBody["result"].(map[string]any)
	if result["local_deleted"] != true {
		t.Fatalf("logout result = %v", logoutBody)
	}
}

func jsonInt(v any) int64 {
	switch n := v.(type) {
	case json.Number:
		i, _ := n.Int64()
		return i
	case float64:
		return int64(n)
	case int64:
		return n
	}
	return 0
}

func TestLoginStartCallbackValidationAndCancel(t *testing.T) {
	ts, _, _ := newTestServer(t)

	// Clear the preset fx client credentials: unconfigured start must fail cleanly.
	resp, cleared := doJSON(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"client_id":           "",
		"clear_client_secret": true,
		"loopback_port":       0,
	}, nil)
	if resp.StatusCode != 200 || cleared["client_secret_configured"] != false {
		t.Fatalf("clear preset credentials: status=%d body=%v", resp.StatusCode, cleared)
	}
	resp, body := doJSON(t, http.MethodPost, ts.URL+"/api/login/start", nil, nil)
	if resp.StatusCode != 400 || errCode(body) != "not_configured" {
		t.Fatalf("unconfigured start: status=%d body=%v", resp.StatusCode, body)
	}

	// Configure with ephemeral loopback port.
	resp, cfgBody := doJSON(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"client_id":     "test-cid",
		"client_secret": "test-csec",
		"loopback_port": 0,
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("configure failed: status=%d body=%v", resp.StatusCode, cfgBody)
	}

	resp, started := doJSON(t, http.MethodPost, ts.URL+"/api/login/start", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("login start: status=%d body=%v", resp.StatusCode, started)
	}
	authURL, _ := started["authorize_url"].(string)
	if !strings.HasPrefix(authURL, "https://accounts.google.com/o/oauth2/v2/auth?") {
		t.Fatalf("authorize_url = %q", authURL)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorize_url: %v", err)
	}
	qs := parsed.Query()
	if qs.Get("state") == "" || qs.Get("nonce") == "" || qs.Get("code_challenge") == "" || qs.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorize URL missing parameters: %s", authURL)
	}
	if qs.Get("client_id") != "test-cid" || qs.Get("response_type") != "code" {
		t.Fatalf("authorize URL params: %s", authURL)
	}
	if !strings.Contains(qs.Get("scope"), oauth.PlanScope) {
		t.Fatalf("authorize scope = %q", qs.Get("scope"))
	}
	redirectURI, _ := started["redirect_uri"].(string)
	if !strings.HasPrefix(redirectURI, "http://127.0.0.1:") || !strings.HasSuffix(redirectURI, "/oauth2callback") {
		t.Fatalf("redirect_uri = %q", redirectURI)
	}
	if started["loopback_listening"] != true {
		t.Fatalf("loopback_listening = %v", started["loopback_listening"])
	}

	// Status exposes the pending attempt and authorize URL.
	resp, status := doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	attempt, _ := status["attempt"].(map[string]any)
	if attempt == nil || attempt["status"] != "pending" || attempt["authorize_url"] != authURL {
		t.Fatalf("pending attempt = %v", status["attempt"])
	}

	// Malformed port in callback URL returns clean invalid_callback error envelope.
	resp, badCb := doJSON(t, http.MethodPost, ts.URL+"/api/login/callback", map[string]any{
		"callback_url": "http://127.0.0.1:notaport/oauth2callback?state=x&code=y",
	}, nil)
	if resp.StatusCode != 400 || errCode(badCb) != "invalid_callback" {
		t.Fatalf("malformed port: status=%d body=%v", resp.StatusCode, badCb)
	}

	// Wrong host/path callback URL rejected.
	resp, wrongCb := doJSON(t, http.MethodPost, ts.URL+"/api/login/callback", map[string]any{
		"callback_url": "http://127.0.0.1:1/wrong?state=x&code=y",
	}, nil)
	if resp.StatusCode != 400 || errCode(wrongCb) != "invalid_callback" {
		t.Fatalf("wrong callback URL: status=%d body=%v", resp.StatusCode, wrongCb)
	}

	// Matching redirect URI but wrong state rejected.
	resp, wrongState := doJSON(t, http.MethodPost, ts.URL+"/api/login/callback", map[string]any{
		"callback_url": redirectURI + "?state=wrong&code=abc",
	}, nil)
	if resp.StatusCode != 400 || errCode(wrongState) != "invalid_state" {
		t.Fatalf("wrong state: status=%d body=%v", resp.StatusCode, wrongState)
	}

	// Cancel marks the attempt cancelled and hides the authorize URL.
	resp, cancelled := doJSON(t, http.MethodPost, ts.URL+"/api/login/cancel", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("cancel: status=%d body=%v", resp.StatusCode, cancelled)
	}
	attempt, _ = cancelled["attempt"].(map[string]any)
	if attempt == nil || attempt["status"] != "cancelled" || attempt["authorize_url"] != nil {
		t.Fatalf("cancelled attempt = %v", cancelled["attempt"])
	}

	// Starting again yields a fresh attempt id.
	resp, started2 := doJSON(t, http.MethodPost, ts.URL+"/api/login/start", nil, nil)
	if resp.StatusCode != 200 || started2["attempt_id"] == started["attempt_id"] {
		t.Fatalf("second login start: status=%d body=%v", resp.StatusCode, started2)
	}
	doJSON(t, http.MethodPost, ts.URL+"/api/login/cancel", nil, nil)
}

func TestAPIKeyProtection(t *testing.T) {
	ts, _, _ := newTestServer(t)

	// Enable API key protection. This request itself is still unauthenticated (key unset before).
	resp, body := doJSON(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"client_id":     "cid",
		"client_secret": "csec",
		"loopback_port": 0,
		"api_key":       "sekret-token",
	}, nil)
	if resp.StatusCode != 200 || body["api_key_configured"] != true {
		t.Fatalf("enable api key: status=%d body=%v", resp.StatusCode, body)
	}

	// /api/status without key -> 401.
	resp, unauthorized := doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, nil)
	if resp.StatusCode != 401 || errCode(unauthorized) != "invalid_api_key" {
		t.Fatalf("no key: status=%d body=%v", resp.StatusCode, unauthorized)
	}
	// Wrong key -> 401.
	resp, _ = doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, map[string]string{"Authorization": "Bearer nope"})
	if resp.StatusCode != 401 {
		t.Fatalf("wrong key status=%d", resp.StatusCode)
	}
	// Correct Bearer key -> 200.
	resp, _ = doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, map[string]string{"Authorization": "Bearer sekret-token"})
	if resp.StatusCode != 200 {
		t.Fatalf("bearer key status=%d", resp.StatusCode)
	}
	// X-Api-Key header also accepted.
	resp, _ = doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, map[string]string{"X-Api-Key": "sekret-token"})
	if resp.StatusCode != 200 {
		t.Fatalf("x-api-key status=%d", resp.StatusCode)
	}

	// /v1/models protected as well.
	resp, _ = doJSON(t, http.MethodGet, ts.URL+"/v1/models", nil, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("/v1/models without key status=%d", resp.StatusCode)
	}
	resp, models := doJSON(t, http.MethodGet, ts.URL+"/v1/models", nil, map[string]string{"Authorization": "Bearer sekret-token"})
	if resp.StatusCode != 200 || models["object"] != "list" {
		t.Fatalf("/v1/models with key: status=%d body=%v", resp.StatusCode, models)
	}

	// Static assets remain reachable without a key.
	staticResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	staticResp.Body.Close()
	if staticResp.StatusCode != 200 {
		t.Fatalf("static index status=%d", staticResp.StatusCode)
	}

	// Clearing the key re-opens the API.
	resp, cleared := doJSON(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"clear_api_key": true,
	}, map[string]string{"Authorization": "Bearer sekret-token"})
	if resp.StatusCode != 200 || cleared["api_key_configured"] != false {
		t.Fatalf("clear api key: status=%d body=%v", resp.StatusCode, cleared)
	}
	resp, _ = doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("after clearing key status=%d", resp.StatusCode)
	}
}

func TestConfigClientSecretKeepAndClear(t *testing.T) {
	ts, _, _ := newTestServer(t)

	doJSON(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"client_id":     "cid",
		"client_secret": "first-secret",
	}, nil)

	// Omitting client_secret keeps the stored secret.
	resp, body := doJSON(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"client_id": "cid-2",
	}, nil)
	if resp.StatusCode != 200 || body["client_secret_configured"] != true {
		t.Fatalf("secret should be preserved: status=%d body=%v", resp.StatusCode, body)
	}

	// clear_client_secret removes it.
	resp, body = doJSON(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"clear_client_secret": true,
	}, nil)
	if resp.StatusCode != 200 || body["client_secret_configured"] != false {
		t.Fatalf("secret should be cleared: status=%d body=%v", resp.StatusCode, body)
	}
}

func TestCrossOriginCSRFProtection(t *testing.T) {
	ts, _, _ := newTestServer(t)

	// Cross-site POST (simple request without preflight) must be rejected with 403.
	resp, body := doJSON(t, http.MethodPost, ts.URL+"/api/logout", nil, map[string]string{
		"Origin":         "https://evil.example",
		"Sec-Fetch-Site": "cross-site",
	})
	if resp.StatusCode != http.StatusForbidden || errCode(body) != "cross_origin_forbidden" {
		t.Fatalf("cross-site POST /api/logout: status=%d body=%v", resp.StatusCode, body)
	}

	// Mismatched Origin alone (e.g. different local port) must also be rejected on /v1/*.
	resp, body = doJSON(t, http.MethodPost, ts.URL+"/v1/chat/completions", map[string]any{}, map[string]string{
		"Origin": "http://127.0.0.1:9999",
	})
	if resp.StatusCode != http.StatusForbidden || errCode(body) != "cross_origin_forbidden" {
		t.Fatalf("mismatched origin POST /v1/chat/completions: status=%d body=%v", resp.StatusCode, body)
	}

	// Same-origin browser request succeeds.
	resp, _ = doJSON(t, http.MethodPost, ts.URL+"/api/logout", nil, map[string]string{
		"Origin":         ts.URL,
		"Sec-Fetch-Site": "same-origin",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("same-origin POST /api/logout: status=%d", resp.StatusCode)
	}
}
