package interactions

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeAndValidateAPIBase(t *testing.T) {
	got, err := NormalizeAndValidateAPIBase("https://generativelanguage.googleapis.com")
	if err != nil || got != "https://generativelanguage.googleapis.com/v1beta" {
		t.Fatalf("unexpected normalize result: %q err=%v", got, err)
	}
	got, err = NormalizeAndValidateAPIBase("https://generativelanguage.googleapis.com/v1alpha/")
	if err != nil || got != "https://generativelanguage.googleapis.com/v1alpha" {
		t.Fatalf("unexpected normalize result: %q err=%v", got, err)
	}
	for _, bad := range []string{
		"http://generativelanguage.googleapis.com/v1beta",
		"https://evil.example.com/v1beta",
		"https://user:pass@generativelanguage.googleapis.com/v1beta",
		"https://generativelanguage.googleapis.com:8443/v1beta",
		"https://generativelanguage.googleapis.com/v1beta?foo=bar",
		"https://generativelanguage.googleapis.com/v2beta",
	} {
		if _, err := NormalizeAndValidateAPIBase(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestInferenceHeadersApplyCustomDefaults(t *testing.T) {
	headers := BuildInferenceHeaders("tok-default", "", map[string]string{
		"User-Agent": "test-agent/1.0",
		"Accept":     "text/event-stream",
	})
	lower := map[string]string{}
	for k, values := range headers {
		lower[strings.ToLower(k)] = strings.Join(values, ",")
	}
	if lower["user-agent"] != "test-agent/1.0" {
		t.Fatalf("user-agent = %q", lower["user-agent"])
	}
	if lower["accept"] != "text/event-stream" {
		t.Fatalf("accept = %q", lower["accept"])
	}
	if lower["authorization"] != "Bearer tok-default" {
		t.Fatalf("authorization = %q", lower["authorization"])
	}
	if lower["content-type"] != "application/json" {
		t.Fatalf("content-type = %q", lower["content-type"])
	}
	if _, ok := lower["x-goog-api-client"]; ok {
		t.Fatal("default headers must not include x-goog-api-client")
	}
	if _, ok := lower["api-revision"]; ok {
		t.Fatal("default headers must not include api-revision")
	}
}

func TestInferenceHeaderOverridesAndEmptyUserAgent(t *testing.T) {
	headers := BuildInferenceHeaders("real-oauth-token", "2026-05-20", map[string]string{
		"User-Agent":          "plugin-agent/1.0",
		"X-Plugin":            "p1",
		"x-goog-api-key":      "must-strip",
		"DPoP":                "must-strip",
		"Authorization":       "Bearer spoofed",
		"Content-Type":        "text/plain",
		"X-Goog-User-Project": "must-strip",
	})
	lower := map[string]string{}
	for k, values := range headers {
		lower[strings.ToLower(k)] = strings.Join(values, ",")
	}
	if lower["authorization"] != "Bearer real-oauth-token" {
		t.Fatalf("authorization = %q", lower["authorization"])
	}
	if lower["content-type"] != "application/json" {
		t.Fatalf("content-type = %q", lower["content-type"])
	}
	if lower["user-agent"] != "plugin-agent/1.0" {
		t.Fatalf("user-agent = %q", lower["user-agent"])
	}
	if lower["api-revision"] != "2026-05-20" {
		t.Fatalf("api-revision = %q", lower["api-revision"])
	}
	if lower["x-plugin"] != "p1" {
		t.Fatalf("x-plugin = %q", lower["x-plugin"])
	}
	for _, forbidden := range []string{"x-goog-api-key", "dpop", "x-goog-user-project"} {
		if _, ok := lower[forbidden]; ok {
			t.Fatalf("forbidden header %q must be stripped", forbidden)
		}
	}

	// Clearing User-Agent via empty string removes the header from the wire request.
	cleared := BuildInferenceHeaders("tok-2", "", map[string]string{"User-Agent": ""})
	var receivedUA string
	var uaPresent bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, uaPresent = r.Header["User-Agent"]
		receivedUA = r.Header.Get("User-Agent")
		w.WriteHeader(200)
	}))
	defer srv.Close()
	req, err := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, values := range cleared {
		req.Header[k] = values
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	resp.Body.Close()
	if uaPresent || receivedUA != "" {
		t.Fatalf("expected User-Agent to be omitted, present=%v value=%q", uaPresent, receivedUA)
	}
}

func TestFrameReaderFragmentedCRLFAndMultiline(t *testing.T) {
	frames := []string{
		"data: {\"event_type\":\"step.start\",\"step\":{\"type\":\"thought\",\"signature\":\"sig-xyz\"}}\r\n\r\n",
		"data: {\"event_type\":\"step.delta\",\"delta\":{\"type\":\"thought\",\"text\":\"thinking...\"}}\r\n\r\n",
		"data: {\"event_type\":\"step.start\",\r\ndata: \"step\":{\"type\":\"model_output\",\"content\":[{\"type\":\"text\",\"text\":\"Hello \"}]}}\r\n\r\n",
		"data: {\"event_type\":\"step.delta\",\"delta\":{\"type\":\"text\",\"text\":\"world\"}}\r\n\r\n",
	}
	stream := strings.Join(frames, "")
	// Split every chunk at awkward boundaries, including mid-CRLF.
	reader := &chunkedReader{data: []byte(stream), chunkSize: 17}
	fr := NewFrameReader(reader)

	var collected []string
	for {
		frame, err := fr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		data := FrameData(frame)
		if data == "" {
			t.Fatal("empty frame data")
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("frame data %q is not valid JSON: %v", data, err)
		}
		collected = append(collected, data)
	}
	if len(collected) != len(frames) {
		t.Fatalf("got %d frames, want %d: %v", len(collected), len(frames), collected)
	}
}

type chunkedReader struct {
	data      []byte
	chunkSize int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := c.chunkSize
	if n > len(c.data) {
		n = len(c.data)
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func TestFrameDataStripsAndJoins(t *testing.T) {
	frame := "event: message\ndata: {\"a\":\ndata: 1}\nid: 5"
	if got := FrameData(frame); got != "{\"a\":\n1}" {
		t.Fatalf("FrameData = %q", got)
	}
}

func TestFormatHTTPErrorAllowanceAndLimits(t *testing.T) {
	mustContain := func(name, got string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s: missing %q in %q", name, want, got)
			}
		}
	}
	mustNotContain := func(name, got string, unwanted ...string) {
		t.Helper()
		for _, bad := range unwanted {
			if strings.Contains(got, bad) {
				t.Errorf("%s: unexpected %q in %q", name, bad, got)
			}
		}
	}

	monthly := FormatHTTPError(429, `{"error":{"message":"You've reached your monthly Google AI Ultra allowance in third-party apps."}}`, "gemini-4-hydrogen", "277200")
	mustContain("monthly", monthly, "monthly Google AI Ultra allowance", "It resets in 3d 5h.", "https://antigravity.google/")
	mustNotContain("monthly", monthly, "Switch to another Gemini model")

	short := FormatHTTPError(429, `{"error":{"message":"You've reached your monthly Google AI Ultra allowance in third-party apps."}}`, "gemini-4-hydrogen", "30")
	mustContain("short", short, "monthly Google AI Ultra allowance")
	mustNotContain("short", short, "It resets in")

	structured := FormatHTTPError(429, `{"error":{"message":"Resource exhausted.","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"TokensPer30DaysPerUser","quotaValue":"1000"}]},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"19104s"}]}}`, "gemini-4-hydrogen", "")
	mustContain("structured", structured, "monthly Google AI Ultra allowance", "It resets in 5h 18m.")

	zeroQuota := FormatHTTPError(429, `{"error":{"message":"Resource exhausted.","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerUser","quotaValue":"0"}]}]}}`, "gemini-4-hydrogen", "")
	mustContain("zero-quota", zeroQuota, "isn't available on the Google AI Ultra plan")

	upgradeOnly := FormatHTTPError(429, `{"error":{"message":"This feature needs more quota. Please upgrade your tier."}}`, "gemini-4-hydrogen", "")
	mustContain("upgrade-only", upgradeOnly, "isn't available on the Google AI Ultra plan")

	burst := FormatHTTPError(429, `{"error":{"message":"Quota exceeded for requests per minute."}}`, "gemini-4-hydrogen", "15")
	mustContain("burst", burst, "Google is limiting requests right now.")
	mustNotContain("burst", burst, "monthly Google AI Ultra allowance")

	region := FormatHTTPError(400, `{"error":{"message":"User location is not supported for the API use."}}`, "gemini-4-hydrogen", "")
	mustContain("region", region, "available-regions")

	planErr := FormatHTTPError(403, `{"error":{"message":"Active subscription required."}}`, "gemini-4-hydrogen", "")
	mustContain("plan", planErr, "https://ai.dev/ultra")

	configErr := FormatHTTPError(403, `{"error":{"message":"Request had insufficient authentication scopes (ACCESS_TOKEN_SCOPE_INSUFFICIENT)."}}`, "gemini-4-hydrogen", "")
	mustContain("config", configErr, "HTTP 403")
	mustNotContain("config", configErr, "ai.dev/ultra")

	unavailable := FormatHTTPError(400, `{"error":{"message":"Model gemini-9 is not supported for per-user quota."}}`, "gemini-9", "")
	mustContain("unavailable", unavailable, "isn't available on the Google AI Ultra plan")
}

func TestSanitizeToolSchemaRefsDeterministicAndImmutability(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"CityFilter": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"city": map[string]any{"type": "string"}},
				"additionalProperties": false,
			},
		},
		"properties": map[string]any{
			"filter": map[string]any{"$ref": "#/$defs/CityFilter"},
			"labels": map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "string"},
			},
		},
		"required": []any{"units", "city"},
	}
	cleaned, err := SanitizeToolSchema(params, "lookup")
	if err != nil {
		t.Fatalf("SanitizeToolSchema: %v", err)
	}
	if _, hasDefs := cleaned["$defs"]; hasDefs {
		t.Fatal("$defs must be removed")
	}
	props := cleaned["properties"].(map[string]any)
	filter := props["filter"].(map[string]any)
	if filter["type"] != "object" {
		t.Fatalf("$ref should resolve to object schema, got %v", filter)
	}
	city := filter["properties"].(map[string]any)["city"].(map[string]any)
	if !reflect.DeepEqual(city, map[string]any{"type": "string"}) {
		t.Fatalf("resolved city schema = %v", city)
	}
	if _, hasAdditional := filter["additionalProperties"]; hasAdditional {
		t.Fatalf("boolean additionalProperties must be dropped: %v", filter)
	}
	labels := props["labels"].(map[string]any)
	if !reflect.DeepEqual(labels["additionalProperties"], map[string]any{"type": "string"}) {
		t.Fatalf("typed additionalProperties must be preserved: %v", labels)
	}
	if !reflect.DeepEqual(cleaned["required"], []string{"city", "units"}) {
		t.Fatalf("required must be sorted: %v", cleaned["required"])
	}
	// Original caller input must not be mutated.
	if !reflect.DeepEqual(params["required"], []any{"units", "city"}) {
		t.Fatalf("input schema required was mutated: %v", params["required"])
	}
	if _, hasRequired := params["properties"].(map[string]any)["filter"].(map[string]any)["required"]; hasRequired {
		t.Fatal("input schema was mutated")
	}

	// Cyclic refs and unresolvable refs must error.
	cyclic := map[string]any{
		"type":       "object",
		"properties": map[string]any{"self": map[string]any{"$ref": "#/$defs/Node"}},
		"$defs": map[string]any{
			"Node": map[string]any{
				"type":       "object",
				"properties": map[string]any{"next": map[string]any{"$ref": "#/$defs/Node"}},
			},
		},
	}
	if _, err := SanitizeToolSchema(cyclic, "node"); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected cyclic $ref error, got %v", err)
	}
	unresolvable := map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"$ref": "#/$defs/Missing"}}}
	if _, err := SanitizeToolSchema(unresolvable, "broken"); err == nil || !strings.Contains(err.Error(), "unresolvable") {
		t.Fatalf("expected unresolvable $ref error, got %v", err)
	}
	// Exponential DAG expansion via $ref (10 levels, 3-way fanout -> 3^10 > 4096 nodes) must hit node budget.
	defs := map[string]any{
		"L0": map[string]any{"type": "string"},
	}
	for i := 1; i <= 10; i++ {
		prev := "#/$defs/L" + string(rune('0'+i-1))
		name := "L" + string(rune('0'+i))
		if i == 10 {
			name = "L10"
		}
		defs[name] = map[string]any{
			"type": "object",
			"properties": map[string]any{
				"a": map[string]any{"$ref": prev},
				"b": map[string]any{"$ref": prev},
				"c": map[string]any{"$ref": prev},
			},
		}
	}
	dag := map[string]any{
		"type":       "object",
		"$defs":      defs,
		"properties": map[string]any{"root": map[string]any{"$ref": "#/$defs/L10"}},
	}
	if _, err := SanitizeToolSchema(dag, "bomb"); err == nil || !strings.Contains(err.Error(), "maximum expanded size") {
		t.Fatalf("expected expanded size limit error, got %v", err)
	}
	if cleaned, err := SanitizeToolSchema("not-a-map", "weird"); err != nil || cleaned["type"] != "object" {
		t.Fatalf("non-map schema should fall back to object schema: %v err=%v", cleaned, err)
	}
}

func decodeEvent(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode event %q: %v", raw, err)
	}
	return m
}

func TestStreamSessionUsageOnStepStopAndCompletion(t *testing.T) {
	var deltas []Delta
	session := NewStreamSession("gemini-test", func(d Delta) error {
		deltas = append(deltas, d)
		return nil
	})
	events := []string{
		`{"event_type":"step.delta","delta":{"type":"text","text":"first"}}`,
		`{"event_type":"step.stop","usage":{"total_input_tokens":5,"total_cached_tokens":2}}`,
		`{"event_type":"step.delta","delta":{"type":"text","text":"second"}}`,
		`{"event_type":"interaction.completed","interaction":{"status":"completed"}}`,
	}
	for _, raw := range events {
		if err := session.FeedEvent(decodeEvent(t, raw)); err != nil {
			t.Fatalf("FeedEvent(%s): %v", raw, err)
		}
	}
	result, err := session.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(deltas) != 2 || deltas[0].Text != "first" || deltas[1].Text != "second" {
		t.Fatalf("unexpected text deltas: %+v", deltas)
	}
	if result.Text != "firstsecond" {
		t.Fatalf("result text = %q", result.Text)
	}
	if result.Usage == nil || result.Usage.TotalInputTokens != 5 || result.Usage.TotalCachedTokens != 2 {
		t.Fatalf("usage snapshot lost: %+v", result.Usage)
	}
	if result.TerminalStatus != "completed" {
		t.Fatalf("terminal status = %q", result.TerminalStatus)
	}
}

func TestStreamSessionFragmentedEventsAndContextUsage(t *testing.T) {
	var deltas []Delta
	session := NewStreamSession("gemini-4-hydrogen", func(d Delta) error {
		deltas = append(deltas, d)
		return nil
	})
	events := []string{
		`{"event_type":"step.start","step":{"type":"thought","signature":"sig-xyz"}}`,
		`{"event_type":"step.delta","delta":{"type":"thought","text":"thinking..."}}`,
		`{"event_type":"step.start","step":{"type":"model_output","content":[{"type":"text","text":"Hello "}]}}`,
		`{"event_type":"step.delta","delta":{"type":"text","text":"world"}}`,
		`{"event_type":"step.start","step":{"type":"function_call","id":"call_1","name":"lookup","arguments":{}}}`,
		`{"event_type":"step.delta","delta":{"type":"arguments_delta","arguments":"{\"filter\":{\"city\":\"Tokyo\"}}"}}`,
		`{"event_type":"step.stop"}`,
		`{"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":100,"total_cached_tokens":20,"total_output_tokens":15,"total_thought_tokens":5,"total_tool_use_tokens":10}}}`,
	}
	for _, raw := range events {
		if err := session.FeedEvent(decodeEvent(t, raw)); err != nil {
			t.Fatalf("FeedEvent: %v", err)
		}
	}
	result, err := session.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if result.Text != "Hello world" {
		t.Fatalf("text = %q", result.Text)
	}
	if result.Thinking != "thinking..." {
		t.Fatalf("thinking = %q", result.Thinking)
	}
	if len(result.Tools) != 1 {
		t.Fatalf("tools = %+v", result.Tools)
	}
	tool := result.Tools[0]
	if tool.ID != "call_1" || tool.Name != "lookup" || tool.Signature != "sig-xyz" {
		t.Fatalf("tool metadata = %+v", tool)
	}
	if !reflect.DeepEqual(tool.Arguments, map[string]any{"filter": map[string]any{"city": "Tokyo"}}) {
		t.Fatalf("tool arguments = %#v", tool.Arguments)
	}
	if result.Usage == nil || result.Usage.TotalInputTokens != 100 || result.Usage.TotalCachedTokens != 20 ||
		result.Usage.TotalOutputTokens != 15 || result.Usage.TotalThoughtTokens != 5 || result.Usage.TotalToolUseTokens != 10 {
		t.Fatalf("usage = %+v", result.Usage)
	}
	if result.ContextTokenUsage == nil || *result.ContextTokenUsage != 125 {
		t.Fatalf("context token usage = %v, want 125", result.ContextTokenUsage)
	}
	// Final tool_call delta emitted at Finish with full JSON arguments.
	var toolDelta *Delta
	for i := range deltas {
		if deltas[i].Kind == "tool_call" {
			toolDelta = &deltas[i]
		}
	}
	if toolDelta == nil || toolDelta.ToolName != "lookup" || toolDelta.Signature != "sig-xyz" {
		t.Fatalf("tool_call delta missing: %+v", deltas)
	}
	if !strings.Contains(toolDelta.ArgumentsJSON, `"city":"Tokyo"`) {
		t.Fatalf("tool_call delta arguments = %q", toolDelta.ArgumentsJSON)
	}
}

func TestStreamSessionErrors(t *testing.T) {
	// Non-object tool arguments must fail when the active tool is finalized.
	session := NewStreamSession("gemini-test", nil)
	if err := session.FeedEvent(decodeEvent(t, `{"event_type":"step.start","step":{"type":"function_call","id":"c1","name":"lookup","arguments":{}}}`)); err != nil {
		t.Fatalf("unexpected FeedEvent error: %v", err)
	}
	if err := session.FeedEvent(decodeEvent(t, `{"event_type":"step.delta","delta":{"type":"arguments_delta","arguments":"[1,2,3]"}}`)); err != nil {
		t.Fatalf("unexpected FeedEvent error: %v", err)
	}
	err := session.FeedEvent(decodeEvent(t, `{"event_type":"interaction.completed","interaction":{"status":"completed"}}`))
	if err == nil || !strings.Contains(err.Error(), "JSON object") {
		t.Fatalf("expected JSON object error, got %v", err)
	}

	// Incomplete status suppresses tool dispatch and errors when no text/thinking.
	session2 := NewStreamSession("gemini-test", nil)
	for _, raw := range []string{
		`{"event_type":"step.start","step":{"type":"function_call","id":"c1","name":"lookup","arguments":{"a":1}}}`,
		`{"event_type":"interaction.completed","interaction":{"status":"incomplete"}}`,
	} {
		if err := session2.FeedEvent(decodeEvent(t, raw)); err != nil {
			t.Fatalf("unexpected FeedEvent error: %v", err)
		}
	}
	if _, err := session2.Finish(); err == nil || !strings.Contains(err.Error(), "empty output") || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("expected empty output error, got %v", err)
	}

	// Stream ending without a terminal completion event must error.
	session3 := NewStreamSession("gemini-test", nil)
	if err := session3.FeedEvent(decodeEvent(t, `{"event_type":"step.delta","delta":{"type":"text","text":"partial"}}`)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := session3.Finish(); err == nil || !strings.Contains(err.Error(), "before a terminal completion event") {
		t.Fatalf("expected missing completion error, got %v", err)
	}

	// Error event surfaces upstream message.
	session4 := NewStreamSession("gemini-test", nil)
	err = session4.FeedEvent(decodeEvent(t, `{"event_type":"error","error":{"message":"boom"}}`))
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected stream error boom, got %v", err)
	}

	// Failed terminal status raises.
	session5 := NewStreamSession("gemini-test", nil)
	if err := session5.FeedEvent(decodeEvent(t, `{"event_type":"step.delta","delta":{"type":"text","text":"x"}}`)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	err = session5.FeedEvent(decodeEvent(t, `{"event_type":"interaction.completed","interaction":{"status":"failed"}}`))
	if err == nil || !strings.Contains(err.Error(), "status: failed") {
		t.Fatalf("expected failed status error, got %v", err)
	}
}
