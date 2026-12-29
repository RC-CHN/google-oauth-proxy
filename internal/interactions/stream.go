package interactions

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google-oauth-proxy/internal/jsonx"
)

// Usage is the cumulative token usage snapshot from Interactions events.
type Usage struct {
	TotalInputTokens   int64
	TotalCachedTokens  int64
	TotalOutputTokens  int64
	TotalThoughtTokens int64
	TotalToolUseTokens int64
}

// ToolCall is a finalized Interactions function_call with parsed arguments.
type ToolCall struct {
	ID        string
	Name      string
	Arguments map[string]any
	Signature string
}

// StreamResult is the aggregate of one completed Interactions SSE stream.
type StreamResult struct {
	Text              string
	Thinking          string
	LatestSignature   string
	Tools             []ToolCall
	Usage             *Usage
	TerminalStatus    string
	ContextTokenUsage *int64
}

// Delta is an incremental OpenAI-facing delta emitted while consuming a stream.
type Delta struct {
	Kind          string // "text" | "reasoning" | "tool_call"
	Text          string
	ToolIndex     int
	ToolID        string
	ToolName      string
	ArgumentsJSON string
	Signature     string
}

type toolAccum struct {
	ID          string
	Name        string
	Arguments   map[string]any
	Signature   string
	PartialJSON strings.Builder
}

// StreamSession consumes Interactions SSE events and emits text/thinking deltas
// as they arrive, finalizing tool calls only after a successful terminal event.
type StreamSession struct {
	modelID string
	onDelta func(Delta) error

	textParts       []string
	thinkingParts   []string
	latestSignature string
	activeTool      *toolAccum
	tools           []ToolCall
	usage           *Usage
	terminalStatus  string
	sawCompletion   bool
	contextUsage    *int64
	toolCounter     int
	emittedAny      bool
}

// NewStreamSession creates a stream state machine for modelID.
func NewStreamSession(modelID string, onDelta func(Delta) error) *StreamSession {
	return &StreamSession{modelID: modelID, onDelta: onDelta}
}

// EmittedAny reports whether any content delta was emitted so far.
func (s *StreamSession) EmittedAny() bool { return s.emittedAny }

func (s *StreamSession) emit(d Delta) error {
	if s.onDelta == nil {
		return nil
	}
	return s.onDelta(d)
}

func (s *StreamSession) emitText(text string) error {
	if text == "" {
		return nil
	}
	s.emittedAny = true
	s.textParts = append(s.textParts, text)
	return s.emit(Delta{Kind: "text", Text: text})
}

func (s *StreamSession) emitReasoning(text string) error {
	if text == "" {
		return nil
	}
	s.emittedAny = true
	s.thinkingParts = append(s.thinkingParts, text)
	return s.emit(Delta{Kind: "reasoning", Text: text})
}

// FeedEvent processes a single decoded SSE JSON event.
func (s *StreamSession) FeedEvent(event map[string]any) error {
	eventType := jsonx.ToString(event["event_type"])
	if eventType == "" {
		eventType = jsonx.ToString(event["type"])
	}
	switch eventType {
	case "error":
		msg := "Google Interactions stream failed."
		if errObj, ok := event["error"].(map[string]any); ok {
			if m := jsonx.ToString(errObj["message"]); m != "" {
				msg = m
			}
		}
		return &APIError{Message: msg}

	case "step.start":
		return s.handleStepStart(jsonx.ToMap(event["step"]))

	case "step.delta":
		return s.handleStepDelta(jsonx.ToMap(event["delta"]))

	case "step.stop", "interaction.completed", "interaction.complete":
		isTerminal := eventType != "step.stop"
		var details map[string]any
		if isTerminal {
			if interaction, ok := event["interaction"].(map[string]any); ok {
				details = interaction
			}
		}
		if details == nil {
			details = event
		}
		if rawUsage, ok := details["usage"].(map[string]any); ok && len(rawUsage) > 0 {
			usage := &Usage{
				TotalInputTokens:   jsonx.ToInt64(rawUsage["total_input_tokens"]),
				TotalCachedTokens:  jsonx.ToInt64(rawUsage["total_cached_tokens"]),
				TotalOutputTokens:  jsonx.ToInt64(rawUsage["total_output_tokens"]),
				TotalThoughtTokens: jsonx.ToInt64(rawUsage["total_thought_tokens"]),
				TotalToolUseTokens: jsonx.ToInt64(rawUsage["total_tool_use_tokens"]),
			}
			s.usage = usage
			if isTerminal && usage.TotalInputTokens > 0 {
				// Exclude hidden thought tokens from retained context size.
				value := usage.TotalInputTokens + usage.TotalToolUseTokens + usage.TotalOutputTokens
				s.contextUsage = &value
			}
		}
		if err := s.finalizeActiveTool(); err != nil {
			return err
		}
		if isTerminal {
			s.sawCompletion = true
			status := jsonx.ToString(details["status"])
			if status == "" {
				status = "completed"
			}
			s.terminalStatus = status
			switch status {
			case "failed", "cancelled", "budget_exceeded":
				return &APIError{Message: fmt.Sprintf("Google Interactions API completed with status: %s", status)}
			}
		}
	}
	return nil
}

func (s *StreamSession) handleStepStart(step map[string]any) error {
	if err := s.finalizeActiveTool(); err != nil {
		return err
	}
	if step == nil {
		return nil
	}
	switch jsonx.ToString(step["type"]) {
	case "thought":
		if sig := strings.TrimSpace(jsonx.ToString(step["signature"])); sig != "" {
			s.latestSignature = sig
		}
		if initialThink := JoinTextParts(step["summary"]); initialThink != "" {
			return s.emitReasoning(initialThink)
		}
	case "model_output":
		if initialText := JoinTextParts(step["content"]); initialText != "" {
			return s.emitText(initialText)
		}
	case "function_call":
		s.toolCounter++
		name := jsonx.ToString(step["name"])
		if name == "" {
			name = "tool"
		}
		id := jsonx.ToString(step["id"])
		if id == "" {
			id = fmt.Sprintf("%s_%d_%d", name, time.Now().UnixMilli(), s.toolCounter)
		}
		var args map[string]any
		if rawArgs, present := step["arguments"]; present && rawArgs != nil {
			m, ok := rawArgs.(map[string]any)
			if !ok {
				return &APIError{Message: fmt.Sprintf("Tool call '%s' initial arguments must be a JSON object.", name)}
			}
			args = m
		} else {
			args = map[string]any{}
		}
		s.activeTool = &toolAccum{
			ID:        id,
			Name:      name,
			Arguments: args,
			Signature: s.latestSignature,
		}
	}
	return nil
}

func (s *StreamSession) handleStepDelta(delta map[string]any) error {
	if delta == nil {
		return nil
	}
	deltaType := jsonx.ToString(delta["type"])
	switch deltaType {
	case "text":
		piece := jsonx.ToString(delta["text"])
		if piece != "" {
			return s.emitText(piece)
		}
		return nil
	case "thought", "thought_summary", "raw_thought":
		var piece string
		if text, ok := delta["text"].(string); ok {
			piece = text
		} else {
			piece = JoinTextParts(delta["content"])
		}
		if piece != "" {
			return s.emitReasoning(piece)
		}
		return nil
	}

	if deltaType == "thought_signature" || (isStringValue(delta["signature"]) && !jsonx.TruthyText(delta["text"])) {
		if sig := strings.TrimSpace(jsonx.ToString(delta["signature"])); sig != "" {
			s.latestSignature = sig
		}
		return nil
	}

	if deltaType == "arguments" || deltaType == "arguments_delta" {
		argChunk := ""
		if s2, ok := delta["arguments"].(string); ok {
			argChunk = s2
		} else if text, ok := delta["text"].(string); ok {
			argChunk = text
		}
		if s.activeTool == nil {
			s.toolCounter++
			name := jsonx.ToString(delta["name"])
			if name == "" {
				name = "tool"
			}
			id := jsonx.ToString(delta["id"])
			if id == "" {
				id = fmt.Sprintf("%s_%d_%d", name, time.Now().UnixMilli(), s.toolCounter)
			}
			s.activeTool = &toolAccum{
				ID:        id,
				Name:      name,
				Arguments: map[string]any{},
				Signature: s.latestSignature,
			}
		}
		if name := strings.TrimSpace(jsonx.ToString(delta["name"])); name != "" {
			if s.activeTool.Name == "" || s.activeTool.Name == "tool" {
				s.activeTool.Name = name
			}
		}
		if id := strings.TrimSpace(jsonx.ToString(delta["id"])); id != "" {
			s.activeTool.ID = id
		}
		s.activeTool.PartialJSON.WriteString(argChunk)
	}
	return nil
}

func (s *StreamSession) finalizeActiveTool() error {
	at := s.activeTool
	if at == nil {
		return nil
	}
	rawJSON := at.PartialJSON.String()
	if strings.TrimSpace(rawJSON) != "" {
		decoded, err := jsonx.Decode([]byte(rawJSON))
		if err != nil {
			return &APIError{Message: fmt.Sprintf("Invalid JSON arguments for tool call '%s': %v", at.Name, err)}
		}
		obj, ok := decoded.(map[string]any)
		if !ok {
			return &APIError{Message: fmt.Sprintf("Tool call '%s' arguments must be a JSON object.", at.Name)}
		}
		at.Arguments = obj
	}
	if at.Arguments == nil {
		at.Arguments = map[string]any{}
	}
	s.tools = append(s.tools, ToolCall{
		ID:        at.ID,
		Name:      at.Name,
		Arguments: at.Arguments,
		Signature: at.Signature,
	})
	s.activeTool = nil
	return nil
}

// Finish validates stream completion, emits final tool call deltas, and returns the aggregate result.
func (s *StreamSession) Finish() (*StreamResult, error) {
	if err := s.finalizeActiveTool(); err != nil {
		return nil, err
	}
	if !s.sawCompletion {
		return nil, &APIError{Message: "Google Interactions stream ended before a terminal completion event."}
	}
	status := s.terminalStatus
	if status == "" {
		status = "completed"
	}
	fullText := strings.Join(s.textParts, "")
	fullThinking := strings.Join(s.thinkingParts, "")
	var tools []ToolCall
	// Do not dispatch potentially truncated tool calls when status is incomplete.
	if status != "incomplete" {
		tools = append(tools, s.tools...)
	}
	if strings.TrimSpace(fullText) == "" && fullThinking == "" && len(tools) == 0 {
		return nil, &APIError{Message: fmt.Sprintf("Google Interactions returned empty output (model=%s, status=%s).", s.modelID, status)}
	}
	for i, tc := range tools {
		argBytes, err := json.Marshal(tc.Arguments)
		if err != nil {
			return nil, err
		}
		if err := s.emit(Delta{
			Kind:          "tool_call",
			ToolIndex:     i,
			ToolID:        tc.ID,
			ToolName:      tc.Name,
			ArgumentsJSON: string(argBytes),
			Signature:     tc.Signature,
		}); err != nil {
			return nil, err
		}
	}
	var usageCopy *Usage
	if s.usage != nil {
		u := *s.usage
		usageCopy = &u
	}
	return &StreamResult{
		Text:              fullText,
		Thinking:          fullThinking,
		LatestSignature:   s.latestSignature,
		Tools:             tools,
		Usage:             usageCopy,
		TerminalStatus:    status,
		ContextTokenUsage: s.contextUsage,
	}, nil
}

// JoinTextParts mirrors the reference helper for string/dict/list text fields.
func JoinTextParts(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case map[string]any:
		if text, ok := v["text"].(string); ok {
			return text
		}
		return ""
	case []any:
		var b strings.Builder
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if text, ok := m["text"].(string); ok {
					b.WriteString(text)
				}
			} else if s, ok := item.(string); ok {
				b.WriteString(s)
			}
		}
		return b.String()
	default:
		return ""
	}
}

func isStringValue(v any) bool {
	_, ok := v.(string)
	return ok
}
