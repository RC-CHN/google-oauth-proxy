package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google-oauth-proxy/internal/config"
	"google-oauth-proxy/internal/interactions"
	"google-oauth-proxy/internal/jsonx"
)

type fakeTokens struct {
	mu           sync.Mutex
	token        string
	fresh        string
	refreshCalls int
}

func (f *fakeTokens) GetValidAccessToken(forceRefresh bool, failedToken string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if forceRefresh {
		f.refreshCalls++
		if f.fresh != "" {
			return f.fresh, nil
		}
		return f.token, nil
	}
	return f.token, nil
}

func (f *fakeTokens) MarkInferenceTested() error { return nil }

func (f *fakeTokens) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshCalls
}

func newTestManager(t *testing.T, update func(*config.Config)) *config.Manager {
	t.Helper()
	mgr, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	cfg := mgr.Get()
	if update != nil {
		update(&cfg)
	}
	if err := mgr.Update(cfg); err != nil {
		t.Fatalf("config.Update: %v", err)
	}
	return mgr
}

func newTestHandler(t *testing.T, mgr *config.Manager, tokens TokenSource) *http.ServeMux {
	t.Helper()
	h := NewHandler(mgr, tokens, HandlerOptions{
		Logger: log.New(io.Discard, "", 0),
		Now:    func() time.Time { return time.Unix(1700000000, 0) },
	})
	h.apiBaseValidator = func(s string) (string, error) { return strings.TrimRight(s, "/"), nil }
	mux := http.NewServeMux()
	h.Register(mux)
	return mux
}

type capturedRequest struct {
	Path   string
	Header http.Header
	Body   []byte
}

func sseBody(events ...string) string {
	var b strings.Builder
	for _, event := range events {
		b.WriteString("data: ")
		b.WriteString(event)
		b.WriteString("\n\n")
	}
	return b.String()
}

func postChat(t *testing.T, url string, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func decodeJSONMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode JSON: %v (body=%s)", err, string(data))
	}
	return m
}

func TestChatCompletionsStreamingFragmentedSSERefsAndRetries(t *testing.T) {
	fragmentedChunks := []string{
		"data: {\"event_type\":\"step.start\",\"step\":{\"type\":\"thought\",\"signature\":\"sig-xyz\"}}\r",
		"\n\r\ndata: {\"event_type\":\"step.delta\",\"delta\":{\"type\":\"thought\",\"text\":\"thinking...\"}}\r\n\r\n",
		"data: {\"event_type\":\"step.start\",\r\ndata: \"step\":{\"type\":\"model_output\",\"content\":[{\"type\":\"text\",\"text\":\"Hello \"}]}}\r\n\r\n",
		"data: {\"event_type\":\"step.delta\",\"delta\":{\"type\":\"text\",\"text\":\"world\"}}\r\n\r\n",
		"data: {\"event_type\":\"step.start\",\"step\":{\"type\":\"function_call\",\"id\":\"call_1\",\"name\":\"lookup\",\"arguments\":{}}}\r\n\r\n",
		"data: {\"event_type\":\"step.delta\",\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"filter\\\":{\\\"city\\\":\\\"Tokyo\\\"}}\"}}\r\n\r\n",
		"data: {\"event_type\":\"step.stop\"}\r\n\r\n",
		"data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"status\":\"completed\",\"usage\":{\"total_input_tokens\":100,\"total_cached_tokens\":20,\"total_output_tokens\":15,\"total_thought_tokens\":5,\"total_tool_use_tokens\":10}}}\r\n\r\n",
	}
	fragmentedBody := strings.Join(fragmentedChunks, "")

	var mu sync.Mutex
	var captured []capturedRequest
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedRequest{
			Path:   r.URL.Path,
			Header: r.Header.Clone(),
			Body:   bodyBytes,
		})
		mu.Unlock()
		if r.Header.Get("Authorization") == "Bearer stale-token" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte("token expired"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, fragmentedBody)
	}))
	defer upstream.Close()

	tokens := &fakeTokens{token: "stale-token", fresh: "fresh-token"}
	mgr := newTestManager(t, func(cfg *config.Config) {
		cfg.APIBase = upstream.URL + "/v1beta"
		cfg.APIRevision = "2026-05-20"
		cfg.CustomHeaders = map[string]string{"User-Agent": "custom-test/1.0"}
	})
	mux := newTestHandler(t, mgr, tokens)
	proxy := httptest.NewServer(mux)
	defer proxy.Close()

	reqBody := `{
		"model": "gemini-4-hydrogen",
		"stream": true,
		"stream_options": {"include_usage": true},
		"tool_choice": "required",
		"reasoning_effort": "minimal",
		"messages": [
			{"role": "system", "content": "Be concise."},
			{"role": "user", "content": "Check weather"},
			{"role": "assistant", "content": [
				{"type": "think", "think": "foreign", "encrypted": "{\"type\":\"openai_responses\",\"items\":[]}"},
				{"type": "text", "text": "Checking..."}
			]},
			{"role": "tool", "tool_call_id": "orphan_id", "content": "ignored"},
			{
				"role": "assistant",
				"reasoning_content": "prior thought",
				"reasoning_signature": "prior-sig",
				"tool_calls": [{
					"id": "prev_call",
					"type": "function",
					"function": {"name": "lookup", "arguments": "{\"filter\":{\"city\":\"Osaka\"}}"},
					"extra_content": {"google": {"thought_signature": "prior-sig"}}
				}]
			},
			{"role": "tool", "tool_call_id": "prev_call", "content": "20C"}
		],
		"tools": [{
			"type": "function",
			"function": {
				"name": "lookup",
				"description": "Fetch weather",
				"parameters": {
					"type": "object",
					"$defs": {
						"CityFilter": {
							"type": "object",
							"properties": {"city": {"type": "string"}},
							"additionalProperties": false
						}
					},
					"properties": {
						"filter": {"$ref": "#/$defs/CityFilter"},
						"labels": {"type": "object", "additionalProperties": {"type": "string"}}
					}
				}
			}
		}]
	}`

	resp := postChat(t, proxy.URL+"/v1/chat/completions", reqBody)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d body=%s", resp.StatusCode, string(raw))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("unexpected content-type %q", ct)
	}

	// Verify retry and captured requests.
	if tokens.refreshCount() != 1 {
		t.Fatalf("expected exactly one forced refresh, got %d", tokens.refreshCount())
	}
	mu.Lock()
	if len(captured) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 upstream requests, got %d", len(captured))
	}
	first := captured[0]
	second := captured[1]
	mu.Unlock()
	if first.Header.Get("Authorization") != "Bearer stale-token" {
		t.Fatalf("first auth = %q", first.Header.Get("Authorization"))
	}
	if second.Path != "/v1beta/interactions:createPerUserQuota" {
		t.Fatalf("second path = %q", second.Path)
	}
	if got := second.Header.Get("Authorization"); got != "Bearer fresh-token" {
		t.Fatalf("second auth = %q", got)
	}
	if got := second.Header.Get("User-Agent"); got != "custom-test/1.0" {
		t.Fatalf("user-agent = %q", got)
	}
	if got := second.Header.Get("Api-Revision"); got != "2026-05-20" {
		t.Fatalf("api-revision = %q", got)
	}

	upstreamBody := decodeJSONMap(t, second.Body)
	if upstreamBody["model"] != "gemini-4-hydrogen" {
		t.Fatalf("model = %v", upstreamBody["model"])
	}
	if upstreamBody["store"] != false || upstreamBody["stream"] != true {
		t.Fatalf("store/stream = %v/%v", upstreamBody["store"], upstreamBody["stream"])
	}
	if upstreamBody["system_instruction"] != "Be concise." {
		t.Fatalf("system_instruction = %v", upstreamBody["system_instruction"])
	}
	genCfg := upstreamBody["generation_config"].(map[string]any)
	if genCfg["thinking_level"] != "low" {
		t.Fatalf("thinking_level = %v", genCfg["thinking_level"])
	}
	if genCfg["thinking_summaries"] != "auto" {
		t.Fatalf("thinking_summaries = %v", genCfg["thinking_summaries"])
	}
	if genCfg["tool_choice"] != "any" {
		t.Fatalf("tool_choice = %v", genCfg["tool_choice"])
	}
	tools := upstreamBody["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", tools)
	}
	toolParams := tools[0].(map[string]any)["parameters"].(map[string]any)
	if _, hasDefs := toolParams["$defs"]; hasDefs {
		t.Fatal("$defs must be removed from tool schema")
	}
	filterSchema := toolParams["properties"].(map[string]any)["filter"].(map[string]any)
	filterProps := filterSchema["properties"].(map[string]any)
	if city := filterProps["city"].(map[string]any); city["type"] != "string" || len(city) != 1 {
		t.Fatalf("resolved filter.city = %v", city)
	}
	labelsSchema := toolParams["properties"].(map[string]any)["labels"].(map[string]any)
	ap := labelsSchema["additionalProperties"].(map[string]any)
	if ap["type"] != "string" {
		t.Fatalf("labels additionalProperties = %v", ap)
	}

	inputSteps := upstreamBody["input"].([]any)
	var thoughtSigs []string
	var functionResults []map[string]any
	for _, rawStep := range inputSteps {
		step := rawStep.(map[string]any)
		switch step["type"] {
		case "thought":
			thoughtSigs = append(thoughtSigs, step["signature"].(string))
		case "function_result":
			functionResults = append(functionResults, step)
		}
	}
	if len(thoughtSigs) != 1 || thoughtSigs[0] != "prior-sig" {
		t.Fatalf("thought signatures = %v", thoughtSigs)
	}
	if len(functionResults) != 1 || functionResults[0]["call_id"] != "prev_call" {
		t.Fatalf("function_results = %v", functionResults)
	}

	// Parse OpenAI SSE chunks.
	var content, reasoning strings.Builder
	var toolCalls []map[string]any
	var finishReason string
	var usage map[string]any
	sawDone := false
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			sawDone = true
			continue
		}
		chunk := decodeJSONMap(t, []byte(data))
		if u, ok := chunk["usage"].(map[string]any); ok {
			usage = u
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice := choices[0].(map[string]any)
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			finishReason = fr
		}
		delta, _ := choice["delta"].(map[string]any)
		if c, ok := delta["content"].(string); ok {
			content.WriteString(c)
		}
		if r, ok := delta["reasoning_content"].(string); ok {
			reasoning.WriteString(r)
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, tc := range tcs {
				toolCalls = append(toolCalls, tc.(map[string]any))
			}
		}
	}
	if !sawDone {
		t.Fatal("missing [DONE] terminator")
	}
	if content.String() != "Hello world" {
		t.Fatalf("content = %q", content.String())
	}
	if reasoning.String() != "thinking..." {
		t.Fatalf("reasoning = %q", reasoning.String())
	}
	if finishReason != "tool_calls" {
		t.Fatalf("finish_reason = %q", finishReason)
	}
	if len(toolCalls) != 1 {
		t.Fatalf("tool_calls = %v", toolCalls)
	}
	tc := toolCalls[0]
	fn := tc["function"].(map[string]any)
	if tc["id"] != "call_1" || fn["name"] != "lookup" {
		t.Fatalf("tool call = %v", tc)
	}
	argsObj := decodeJSONMap(t, []byte(fn["arguments"].(string)))
	argsFilter := argsObj["filter"].(map[string]any)
	if argsFilter["city"] != "Tokyo" {
		t.Fatalf("tool arguments = %v", argsObj)
	}
	extra := tc["extra_content"].(map[string]any)["google"].(map[string]any)
	if extra["thought_signature"] != "sig-xyz" {
		t.Fatalf("tool call signature = %v", extra)
	}
	if usage == nil {
		t.Fatal("missing usage chunk")
	}
	expectInt := func(m map[string]any, key string, want int64) {
		t.Helper()
		if got := jsonx.ToInt64(m[key]); got != want {
			t.Errorf("usage.%s = %d, want %d", key, got, want)
		}
	}
	expectInt(usage, "prompt_tokens", 110)
	expectInt(usage, "completion_tokens", 20)
	expectInt(usage, "total_tokens", 130)
	ptd := usage["prompt_tokens_details"].(map[string]any)
	if jsonx.ToInt64(ptd["cached_tokens"]) != 20 {
		t.Errorf("cached_tokens = %v", ptd["cached_tokens"])
	}
	ctd := usage["completion_tokens_details"].(map[string]any)
	if jsonx.ToInt64(ctd["reasoning_tokens"]) != 5 {
		t.Errorf("reasoning_tokens = %v", ctd["reasoning_tokens"])
	}
}

func TestChatCompletionsNonStreamDeterministicSerialization(t *testing.T) {
	responseBody := sseBody(
		`{"event_type":"step.start","step":{"type":"model_output","content":[{"type":"text","text":"ok"}]}}`,
		`{"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":50,"total_cached_tokens":40}}}`,
	)

	var mu sync.Mutex
	var capturedBodies [][]byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, responseBody)
	}))
	defer upstream.Close()

	tokens := &fakeTokens{token: "tok-cache"}
	mgr := newTestManager(t, func(cfg *config.Config) {
		cfg.APIBase = upstream.URL + "/v1beta"
	})
	mux := newTestHandler(t, mgr, tokens)
	proxy := httptest.NewServer(mux)
	defer proxy.Close()

	req1 := `{
		"model": "gemini-4-hydrogen",
		"stream": false,
		"messages": [
			{"role": "user", "content": "check"},
			{"role": "assistant", "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "search", "arguments": {"values": ["z", "a"], "2": "two"}}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "ok"}
		],
		"tools": [
			{"type": "function", "function": {"name": "weather", "description": "Fetch weather", "parameters": {"type": "object", "properties": {"units": {"type": "string", "enum": ["metric", "imperial"]}, "city": {"type": "string"}}, "required": ["units", "city"]}}},
			{"type": "function", "function": {"name": "search", "description": "Search", "parameters": {"type": "object"}}}
		]
	}`
	req2 := `{
		"model": "gemini-4-hydrogen",
		"stream": false,
		"messages": [
			{"role": "user", "content": "check"},
			{"role": "assistant", "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "search", "arguments": "{\"2\":\"two\",\"values\":[\"z\",\"a\"]}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "ok"}
		],
		"tools": [
			{"type": "function", "function": {"name": "search", "description": "Search", "parameters": {"type": "object"}}},
			{"type": "function", "function": {"name": "weather", "description": "Fetch weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}, "units": {"type": "string", "enum": ["metric", "imperial"]}}, "required": ["city", "units"]}}}
		]
	}`

	for i, reqBody := range []string{req1, req2} {
		resp := postChat(t, proxy.URL+"/v1/chat/completions", reqBody)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("request %d status = %d body=%s", i, resp.StatusCode, string(raw))
		}
		result := decodeJSONMap(t, raw)
		if result["object"] != "chat.completion" {
			t.Fatalf("object = %v", result["object"])
		}
		choices := result["choices"].([]any)
		msg := choices[0].(map[string]any)["message"].(map[string]any)
		if msg["content"] != "ok" {
			t.Fatalf("content = %v", msg["content"])
		}
		usage := result["usage"].(map[string]any)
		if jsonx.ToInt64(usage["prompt_tokens"]) != 50 {
			t.Fatalf("prompt_tokens = %v", usage["prompt_tokens"])
		}
		ptd := usage["prompt_tokens_details"].(map[string]any)
		if jsonx.ToInt64(ptd["cached_tokens"]) != 40 {
			t.Fatalf("cached_tokens = %v", ptd["cached_tokens"])
		}
	}

	mu.Lock()
	if len(capturedBodies) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 captured bodies, got %d", len(capturedBodies))
	}
	body1 := append([]byte(nil), capturedBodies[0]...)
	body2 := append([]byte(nil), capturedBodies[1]...)
	mu.Unlock()
	if !bytes.Equal(body1, body2) {
		t.Fatalf("upstream payload bytes differ:\n%s\n---\n%s", string(body1), string(body2))
	}

	body := decodeJSONMap(t, body1)
	tools := body["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools = %v", tools)
	}
	if tools[0].(map[string]any)["name"] != "search" || tools[1].(map[string]any)["name"] != "weather" {
		t.Fatalf("tools not sorted: %v", tools)
	}
	weatherSchema := tools[1].(map[string]any)["parameters"].(map[string]any)
	required := weatherSchema["required"].([]any)
	if len(required) != 2 || required[0] != "city" || required[1] != "units" {
		t.Fatalf("required not sorted: %v", required)
	}
	unitsEnum := weatherSchema["properties"].(map[string]any)["units"].(map[string]any)["enum"].([]any)
	if len(unitsEnum) != 2 || unitsEnum[0] != "metric" || unitsEnum[1] != "imperial" {
		t.Fatalf("units enum = %v", unitsEnum)
	}
	inputSteps := body["input"].([]any)
	if len(inputSteps) != 3 {
		t.Fatalf("input steps = %v", inputSteps)
	}
	typeOf := func(i int) string { return inputSteps[i].(map[string]any)["type"].(string) }
	if typeOf(0) != "user_input" || typeOf(1) != "function_call" || typeOf(2) != "function_result" {
		t.Fatalf("input step types = [%s, %s, %s]", typeOf(0), typeOf(1), typeOf(2))
	}
	args := inputSteps[1].(map[string]any)["arguments"].(map[string]any)
	if len(args) != 2 || args["2"] != "two" {
		t.Fatalf("function_call arguments = %v", args)
	}
	values := args["values"].([]any)
	if len(values) != 2 || values[0] != "z" || values[1] != "a" {
		t.Fatalf("function_call arguments values = %v", values)
	}

	// Invalid JSON (NaN literal) must be rejected cleanly by the HTTP layer.
	badResp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}],"temperature":NaN}`)
	badRaw, _ := io.ReadAll(badResp.Body)
	badResp.Body.Close()
	if badResp.StatusCode != 400 || !strings.Contains(string(badRaw), "Invalid JSON") {
		t.Fatalf("NaN request: status=%d body=%s", badResp.StatusCode, string(badRaw))
	}
}

func TestChatCompletionsErrorHandlingAndRetryCaps(t *testing.T) {
	newProxy := func(t *testing.T, tokens TokenSource, upstream http.HandlerFunc) (*httptest.Server, *httptest.Server) {
		t.Helper()
		up := httptest.NewServer(upstream)
		mgr := newTestManager(t, func(cfg *config.Config) {
			cfg.APIBase = up.URL + "/v1beta"
		})
		mux := newTestHandler(t, mgr, tokens)
		proxy := httptest.NewServer(mux)
		return up, proxy
	}

	t.Run("persistent 401 stops after one refresh and two attempts", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		tokens := &fakeTokens{token: "tok", fresh: "fresh"}
		up, proxy := newProxy(t, tokens, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			w.WriteHeader(401)
			_, _ = io.WriteString(w, "token expired")
		})
		defer up.Close()
		defer proxy.Close()

		resp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("status = %d body=%s", resp.StatusCode, string(raw))
		}
		body := decodeJSONMap(t, raw)
		msg := body["error"].(map[string]any)["message"].(string)
		if !strings.Contains(msg, "HTTP 401") || !strings.Contains(msg, "token expired") {
			t.Fatalf("error message = %q", msg)
		}
		mu.Lock()
		if calls != 2 {
			mu.Unlock()
			t.Fatalf("expected 2 upstream calls, got %d", calls)
		}
		mu.Unlock()
		if tokens.refreshCount() != 1 {
			t.Fatalf("expected 1 forced refresh, got %d", tokens.refreshCount())
		}
	})

	t.Run("429 rate limit is not retried and keeps formatted message", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		up, proxy := newProxy(t, &fakeTokens{token: "tok"}, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			w.Header().Set("Retry-After", "15")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":{"message":"Quota exceeded for requests per minute."}}`)
		})
		defer up.Close()
		defer proxy.Close()

		resp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 429 {
			t.Fatalf("status = %d body=%s", resp.StatusCode, string(raw))
		}
		body := decodeJSONMap(t, raw)
		errObj := body["error"].(map[string]any)
		if errObj["type"] != "rate_limit_error" {
			t.Fatalf("error type = %v", errObj["type"])
		}
		if msg, _ := errObj["message"].(string); !strings.Contains(msg, "Google is limiting requests right now.") {
			t.Fatalf("error message = %q", msg)
		}
		mu.Lock()
		if calls != 1 {
			mu.Unlock()
			t.Fatalf("expected 1 upstream call, got %d", calls)
		}
		mu.Unlock()
	})

	t.Run("503 is retried once then succeeds", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		up, proxy := newProxy(t, &fakeTokens{token: "tok"}, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()
			if call == 1 {
				w.WriteHeader(503)
				_, _ = io.WriteString(w, "overloaded")
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sseBody(
				`{"event_type":"step.start","step":{"type":"model_output","content":[{"type":"text","text":"ok"}]}}`,
				`{"event_type":"interaction.completed","interaction":{"status":"completed"}}`,
			))
		})
		defer up.Close()
		defer proxy.Close()

		resp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status = %d body=%s", resp.StatusCode, string(raw))
		}
		if !strings.Contains(string(raw), `"content":"ok"`) {
			t.Fatalf("unexpected response body: %s", string(raw))
		}
		mu.Lock()
		if calls != 2 {
			mu.Unlock()
			t.Fatalf("expected 2 upstream calls, got %d", calls)
		}
		mu.Unlock()
	})

	t.Run("non-object tool arguments fail", func(t *testing.T) {
		up, proxy := newProxy(t, &fakeTokens{token: "tok"}, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sseBody(
				`{"event_type":"step.start","step":{"type":"function_call","id":"c1","name":"lookup","arguments":{}}}`,
				`{"event_type":"step.delta","delta":{"type":"arguments_delta","arguments":"[1,2,3]"}}`,
				`{"event_type":"interaction.completed","interaction":{"status":"completed"}}`,
			))
		})
		defer up.Close()
		defer proxy.Close()

		resp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 502 || !strings.Contains(string(raw), "JSON object") {
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(raw))
		}
	})

	t.Run("incomplete status suppresses tool dispatch", func(t *testing.T) {
		up, proxy := newProxy(t, &fakeTokens{token: "tok"}, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sseBody(
				`{"event_type":"step.start","step":{"type":"function_call","id":"c1","name":"lookup","arguments":{"a":1}}}`,
				`{"event_type":"interaction.completed","interaction":{"status":"incomplete"}}`,
			))
		})
		defer up.Close()
		defer proxy.Close()

		resp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 502 {
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(raw))
		}
		if !strings.Contains(string(raw), "empty output") || !strings.Contains(string(raw), "incomplete") {
			t.Fatalf("unexpected error body: %s", string(raw))
		}
	})

	t.Run("request validation errors", func(t *testing.T) {
		up, proxy := newProxy(t, &fakeTokens{token: "tok"}, func(w http.ResponseWriter, r *http.Request) {
			t.Error("upstream must not be called for invalid requests")
			w.WriteHeader(500)
		})
		defer up.Close()
		defer proxy.Close()

		cases := []struct {
			name string
			body string
			want string
		}{
			{"n>1", `{"model":"gemini-4-hydrogen","n":2,"messages":[{"role":"user","content":"hi"}]}`, "n > 1"},
			{"missing messages", `{"model":"gemini-4-hydrogen"}`, "messages is required"},
			{"audio unsupported", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":[{"type":"audio_url","audio_url":{"url":"data:audio/wav;base64,AA=="}}]}]}`, "audio"},
			{"unresolvable ref", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"broken","parameters":{"type":"object","properties":{"x":{"$ref":"#/$defs/Missing"}}}}}]}`, "unresolvable $ref"},
			{"malformed json", `{"model": "gemini-4-hydrogen",`, "Invalid JSON"},
		}
		for _, tc := range cases {
			resp := postChat(t, proxy.URL+"/v1/chat/completions", tc.body)
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			message := string(raw)
			if parsed := decodeJSONMap(t, raw); parsed["error"] != nil {
				if m, ok := parsed["error"].(map[string]any)["message"].(string); ok {
					message = m
				}
			}
			if resp.StatusCode != 400 || !strings.Contains(message, tc.want) {
				t.Errorf("%s: status=%d message=%s (want %q)", tc.name, resp.StatusCode, message, tc.want)
			}
		}
	})

	t.Run("malformed SSE JSON and missing terminal event", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			want string
		}{
			{"malformed json", "data: {broken\n\n", "Malformed JSON"},
			{"missing terminal", sseBody(`{"event_type":"step.delta","delta":{"type":"text","text":"hi"}}`), "before a terminal completion event"},
		} {
			up, proxy := newProxy(t, &fakeTokens{token: "tok"}, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			})
			resp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 502 || !strings.Contains(string(raw), tc.want) {
				t.Errorf("%s: status=%d body=%s (want %q)", tc.name, resp.StatusCode, string(raw), tc.want)
			}
			up.Close()
			proxy.Close()
		}
	})
}

func TestStreamUsageOnStepStopAndCompletion(t *testing.T) {
	upstreamBody := sseBody(
		`{"event_type":"step.delta","delta":{"type":"text","text":"first"}}`,
		`{"event_type":"step.stop","usage":{"total_input_tokens":5,"total_cached_tokens":2}}`,
		`{"event_type":"step.delta","delta":{"type":"text","text":"second"}}`,
		`{"event_type":"interaction.completed","interaction":{"status":"completed"}}`,
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, upstreamBody)
	}))
	defer upstream.Close()

	mgr := newTestManager(t, func(cfg *config.Config) {
		cfg.APIBase = upstream.URL + "/v1beta"
	})
	mux := newTestHandler(t, mgr, &fakeTokens{token: "tok"})
	proxy := httptest.NewServer(mux)
	defer proxy.Close()

	// Streaming: deltas and final usage chunk.
	resp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"test"}]}`)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d body=%s", resp.StatusCode, string(raw))
	}
	var textParts []string
	var usage map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			continue
		}
		chunk := decodeJSONMap(t, []byte(data))
		if u, ok := chunk["usage"].(map[string]any); ok {
			usage = u
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		if c, ok := delta["content"].(string); ok && c != "" {
			textParts = append(textParts, c)
		}
	}
	if len(textParts) != 2 || textParts[0] != "first" || textParts[1] != "second" {
		t.Fatalf("text deltas = %v", textParts)
	}
	if usage == nil {
		t.Fatal("missing usage chunk")
	}
	if jsonx.ToInt64(usage["total_tokens"]) != 5 {
		t.Fatalf("total_tokens = %v, want 5", usage["total_tokens"])
	}
	if jsonx.ToInt64(usage["prompt_tokens_details"].(map[string]any)["cached_tokens"]) != 2 {
		t.Fatalf("cached_tokens = %v", usage["prompt_tokens_details"])
	}

	// Non-streaming equivalent.
	resp2 := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"test"}]}`)
	raw2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("status = %d body=%s", resp2.StatusCode, string(raw2))
	}
	result := decodeJSONMap(t, raw2)
	msg := result["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "firstsecond" {
		t.Fatalf("content = %v", msg["content"])
	}
	usage2 := result["usage"].(map[string]any)
	if jsonx.ToInt64(usage2["total_tokens"]) != 5 {
		t.Fatalf("total_tokens = %v, want 5", usage2["total_tokens"])
	}
}

func TestModelsEndpoint(t *testing.T) {
	mgr := newTestManager(t, nil)
	mux := newTestHandler(t, mgr, &fakeTokens{token: "tok"})
	proxy := httptest.NewServer(mux)
	defer proxy.Close()

	resp, err := http.Get(proxy.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d body=%s", resp.StatusCode, string(raw))
	}
	body := decodeJSONMap(t, raw)
	if body["object"] != "list" {
		t.Fatalf("object = %v", body["object"])
	}
	data := body["data"].([]any)
	if len(data) != len(config.DefaultModels) {
		t.Fatalf("model count = %d, want %d", len(data), len(config.DefaultModels))
	}
	first := data[0].(map[string]any)
	if first["id"] != "gemini-4-hydrogen" || first["object"] != "model" || first["owned_by"] != "google-oauth-proxy" {
		t.Fatalf("first model = %v", first)
	}
}

func TestBuildPayloadDetails(t *testing.T) {
	cfg := config.Default()
	rawMessages := `[
		{"role":"system","content":"sys one"},
		{"role":"developer","content":[{"type":"text","text":"sys two"}]},
		{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}}]}
	]`
	var req ChatRequest
	if err := json.Unmarshal([]byte(`{
		"model": "google/gemini-4-neon",
		"messages": `+rawMessages+`,
		"reasoning_effort": "minimal",
		"stop": ["END", "STOP"],
		"max_tokens": 100,
		"max_completion_tokens": 50,
		"temperature": 0.5,
		"top_p": 0.9,
		"top_k": 40,
		"seed": 7,
		"tool_choice": "required",
		"tools": [{"type":"function","function":{"name":"zeta","description":"Z","parameters":{"type":"object"}}},{"type":"function","function":{"name":"alpha","description":"A","parameters":{"type":"object"}}}]
	}`), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	body, model, err := BuildPayload(context.Background(), &req, cfg, nil)
	if err != nil {
		t.Fatalf("BuildPayload: %v", err)
	}
	if model != "gemini-4-neon" {
		t.Fatalf("model = %q, want stripped google/ prefix", model)
	}
	if body["system_instruction"] != "sys one\n\nsys two" {
		t.Fatalf("system_instruction = %v", body["system_instruction"])
	}
	input := body["input"].([]any)
	userContent := input[0].(map[string]any)["content"].([]any)
	if len(userContent) != 2 {
		t.Fatalf("user content = %v", userContent)
	}
	imagePart := userContent[1].(map[string]any)
	if imagePart["type"] != "image" || imagePart["mime_type"] != "image/png" || imagePart["data"] != "QUJD" {
		t.Fatalf("image part = %v", imagePart)
	}
	gen := body["generation_config"].(map[string]any)
	if gen["thinking_level"] != "low" || gen["thinking_summaries"] != "auto" {
		t.Fatalf("thinking config = %v", gen)
	}
	if gen["tool_choice"] != "any" {
		t.Fatalf("tool_choice = %v", gen["tool_choice"])
	}
	if gen["max_output_tokens"] != 50 {
		t.Fatalf("max_output_tokens = %v, want max_completion_tokens precedence", gen["max_output_tokens"])
	}
	if f, _ := jsonx.ToFloat(gen["temperature"]); f != 0.5 {
		t.Fatalf("temperature = %v", gen["temperature"])
	}
	if f, _ := jsonx.ToFloat(gen["top_p"]); f != 0.9 {
		t.Fatalf("top_p = %v", gen["top_p"])
	}
	if jsonx.ToInt64(gen["top_k"]) != 40 || jsonx.ToInt64(gen["seed"]) != 7 {
		t.Fatalf("generation params = %v", gen)
	}
	stopsRaw := gen["stop_sequences"]
	var stops []string
	switch v := stopsRaw.(type) {
	case []string:
		stops = v
	case []any:
		for _, item := range v {
			stops = append(stops, item.(string))
		}
	}
	if len(stops) != 2 || stops[0] != "END" || stops[1] != "STOP" {
		t.Fatalf("stop sequences = %v", stopsRaw)
	}
	tools := body["tools"].([]any)
	if tools[0].(map[string]any)["name"] != "alpha" || tools[1].(map[string]any)["name"] != "zeta" {
		t.Fatalf("tools not sorted: %v", tools)
	}

	// minimal is preserved for non-gemini-4 models; auto/off omit thinking config.
	req2 := &ChatRequest{
		Model:           "gemini-3.5-flash-lite",
		Messages:        []InputMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		ReasoningEffort: "minimal",
	}
	body2, model2, err := BuildPayload(context.Background(), req2, cfg, nil)
	if err != nil {
		t.Fatalf("BuildPayload minimal: %v", err)
	}
	if model2 != "gemini-3.5-flash-lite" {
		t.Fatalf("model2 = %q", model2)
	}
	gen2 := body2["generation_config"].(map[string]any)
	if gen2["thinking_level"] != "minimal" {
		t.Fatalf("thinking_level = %v, want minimal", gen2["thinking_level"])
	}
	req3 := &ChatRequest{
		Model:           "gemini-4-hydrogen",
		Messages:        []InputMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		ReasoningEffort: "off",
	}
	body3, _, err := BuildPayload(context.Background(), req3, cfg, nil)
	if err != nil {
		t.Fatalf("BuildPayload off: %v", err)
	}
	if _, has := body3["generation_config"]; has {
		t.Fatalf("generation_config should be omitted when no options set: %v", body3["generation_config"])
	}

	// Unanswered tool call gets a synthetic interrupted function_result before the next user turn.
	raw4 := `{
		"model": "gemini-4-hydrogen",
		"messages": [
			{"role":"user","content":"ask"},
			{"role":"assistant","tool_calls":[{"id":"pending_1","type":"function","function":{"name":"lookup","arguments":"{\"a\":1}"}}]},
			{"role":"user","content":"next"}
		]
	}`
	var req4 ChatRequest
	if err := json.Unmarshal([]byte(raw4), &req4); err != nil {
		t.Fatalf("unmarshal req4: %v", err)
	}
	body4, _, err := BuildPayload(context.Background(), &req4, cfg, nil)
	if err != nil {
		t.Fatalf("BuildPayload unanswered: %v", err)
	}
	input4 := body4["input"].([]any)
	if len(input4) != 4 {
		t.Fatalf("input4 = %v", input4)
	}
	types4 := make([]string, 0, 4)
	for _, s := range input4 {
		types4 = append(types4, s.(map[string]any)["type"].(string))
	}
	want4 := []string{"user_input", "function_call", "function_result", "user_input"}
	for i := range want4 {
		if types4[i] != want4[i] {
			t.Fatalf("input4 types = %v, want %v", types4, want4)
		}
	}
	interrupted := input4[2].(map[string]any)
	if interrupted["call_id"] != "pending_1" || interrupted["is_error"] != true {
		t.Fatalf("interrupted function_result = %v", interrupted)
	}

	// Invalid JSON arguments fall back to {"raw": ...}; non-object falls back to {}.
	raw5 := `{
		"model": "gemini-4-hydrogen",
		"messages": [
			{"role":"user","content":"ask"},
			{"role":"assistant","tool_calls":[
				{"id":"c1","type":"function","function":{"name":"a","arguments":"{not json"}},
				{"id":"c2","type":"function","function":{"name":"b","arguments":"[1,2]"}}
			]},
			{"role":"tool","tool_call_id":"c1","content":"x"},
			{"role":"tool","tool_call_id":"c2","content":"y"}
		]
	}`
	var req5 ChatRequest
	if err := json.Unmarshal([]byte(raw5), &req5); err != nil {
		t.Fatalf("unmarshal req5: %v", err)
	}
	body5, _, err := BuildPayload(context.Background(), &req5, cfg, nil)
	if err != nil {
		t.Fatalf("BuildPayload args fallback: %v", err)
	}
	input5 := body5["input"].([]any)
	c1Args := input5[1].(map[string]any)["arguments"].(map[string]any)
	if c1Args["raw"] != "{not json" {
		t.Fatalf("c1 arguments = %v", c1Args)
	}
	c2Args := input5[2].(map[string]any)["arguments"].(map[string]any)
	if len(c2Args) != 0 {
		t.Fatalf("c2 arguments = %v", c2Args)
	}

	// Remote image fetch via MediaFetcher.
	fetchedURL := ""
	fetch := func(_ context.Context, rawURL string) (string, string, error) {
		fetchedURL = rawURL
		return "image/jpeg", "ZGF0YQ==", nil
	}
	req6 := &ChatRequest{
		Model: "gemini-4-hydrogen",
		Messages: []InputMessage{{
			Role:    "user",
			Content: json.RawMessage(`[{"type":"image_url","image_url":{"url":"https://example.com/cat.jpg"}}]`),
		}},
	}
	body6, _, err := BuildPayload(context.Background(), req6, cfg, fetch)
	if err != nil {
		t.Fatalf("BuildPayload remote image: %v", err)
	}
	if fetchedURL != "https://example.com/cat.jpg" {
		t.Fatalf("fetchedURL = %q", fetchedURL)
	}
	part6 := body6["input"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if part6["mime_type"] != "image/jpeg" || part6["data"] != "ZGF0YQ==" {
		t.Fatalf("remote image part = %v", part6)
	}

	// Tool result with data URL image and omitted tool result id cleanup.
	req7 := &ChatRequest{
		Model: "gemini-4-hydrogen",
		Messages: []InputMessage{
			{Role: "user", Content: json.RawMessage(`"ask"`)},
			{Role: "assistant", ToolCalls: []InputToolCall{{
				ID: "call_img",
				Function: InputToolCallFunction{
					Name:      "shot",
					Arguments: json.RawMessage(`"{}"`),
				},
			}}},
			{Role: "tool", ToolCallID: "call_img", Content: json.RawMessage(`[{"type":"image_url","image_url":{"url":"data:image/gif;base64,R0lG"}},{"type":"text","text":"done"}]`)},
		},
	}
	body7, _, err := BuildPayload(context.Background(), req7, cfg, nil)
	if err != nil {
		t.Fatalf("BuildPayload tool image: %v", err)
	}
	fr := body7["input"].([]any)[2].(map[string]any)
	resultParts := fr["result"].([]any)
	if len(resultParts) != 2 {
		t.Fatalf("tool result parts = %v", resultParts)
	}
	img := resultParts[0].(map[string]any)
	if img["type"] != "image" || img["mime_type"] != "image/gif" || img["data"] != "R0lG" {
		t.Fatalf("tool result image = %v", img)
	}
	txt := resultParts[1].(map[string]any)
	if txt["text"] != "done" {
		t.Fatalf("tool result text = %v", txt)
	}

	// Errors: audio, bad tool schema JSON, bad tool choice? (audio covered via handler test too).
	audioReq := &ChatRequest{
		Model:    "gemini-4-hydrogen",
		Messages: []InputMessage{{Role: "user", Content: json.RawMessage(`[{"type":"audio_url","audio_url":{"url":"x"}}]`)}},
	}
	if _, _, err := BuildPayload(context.Background(), audioReq, cfg, nil); err == nil || !strings.Contains(err.Error(), "audio") {
		t.Fatalf("expected audio error, got %v", err)
	}
	badToolReq := &ChatRequest{
		Model:    "gemini-4-hydrogen",
		Messages: []InputMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools: []InputTool{{
			Type: "function",
			Function: InputToolFunction{
				Name:       "broken",
				Parameters: json.RawMessage(`{not valid`),
			},
		}},
	}
	if _, _, err := BuildPayload(context.Background(), badToolReq, cfg, nil); err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("expected tool parameters JSON error, got %v", err)
	}
}

func TestSanitizeToolSchemaViaBuildPayloadPreservesInputForCallers(t *testing.T) {
	// Guard against regressions where BuildPayload or SanitizeToolSchema mutates caller maps.
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a": map[string]any{"type": "string"},
		},
		"required": []any{"b", "a"},
	}
	cleaned, err := interactions.SanitizeToolSchema(params, "t")
	if err != nil {
		t.Fatalf("SanitizeToolSchema: %v", err)
	}
	if _, ok := cleaned["properties"].(map[string]any)["a"]; !ok {
		t.Fatal("properties missing")
	}
	origReq := params["required"].([]any)
	if origReq[0] != "b" || origReq[1] != "a" {
		t.Fatalf("caller required slice mutated: %v", origReq)
	}
}

func TestHeaderWaitTimeoutAndImageFetchSecurity(t *testing.T) {
	// Upstream hanging before sending response headers must hit cfg.Timeout -> 504.
	unblock := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		up.Close()
	}()

	mgr := newTestManager(t, func(cfg *config.Config) {
		cfg.APIBase = up.URL + "/v1beta"
		cfg.Timeout = 1
	})
	mux := newTestHandler(t, mgr, &fakeTokens{token: "tok"})
	proxy := httptest.NewServer(mux)
	defer proxy.Close()

	resp := postChat(t, proxy.URL+"/v1/chat/completions", `{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(raw), "timed out") {
		t.Fatalf("expected 504 timeout, got status=%d body=%s", resp.StatusCode, string(raw))
	}

	// fetchImage must block loopback, private, metadata, and localhost targets.
	h := NewHandler(mgr, &fakeTokens{token: "tok"}, HandlerOptions{Logger: log.New(io.Discard, "", 0)})
	for _, blocked := range []string{
		"http://127.0.0.1:8080/api/config",
		"http://localhost:8080/api/config",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/secret.png",
		"http://[::1]:8080/",
		"http://100.64.0.1/internal.png",
	} {
		if _, _, err := h.fetchImage(context.Background(), blocked); err == nil {
			t.Errorf("fetchImage(%q) should have been blocked", blocked)
		}
	}

	// Missing Content-Type header with non-image body must be rejected (no image/jpeg default).
	fakeClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{"secret":"not-an-image"}`)),
			}, nil
		}),
	}
	hMock := NewHandler(mgr, &fakeTokens{token: "tok"}, HandlerOptions{
		Logger:            log.New(io.Discard, "", 0),
		HTTPClientFactory: func(string) *http.Client { return fakeClient },
	})
	if _, _, err := hMock.fetchImage(context.Background(), "https://example.com/secret"); err == nil || !strings.Contains(err.Error(), "non-image") {
		t.Fatalf("expected non-image rejection for missing Content-Type text body, got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
