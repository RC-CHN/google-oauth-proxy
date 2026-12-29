package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"google-oauth-proxy/internal/config"
	"google-oauth-proxy/internal/interactions"
	"google-oauth-proxy/internal/jsonx"
)

// MediaFetcher downloads a remote image URL and returns (mimeType, base64Data).
type MediaFetcher func(ctx context.Context, rawURL string) (mimeType string, dataB64 string, err error)

func defaultModel(cfg config.Config) string {
	if len(cfg.Models) > 0 && strings.TrimSpace(cfg.Models[0]) != "" {
		return cfg.Models[0]
	}
	return config.DefaultModels[0]
}

// BuildPayload converts an OpenAI chat completion request into an Interactions
// createPerUserQuota request body. It returns the body map and target model id.
func BuildPayload(ctx context.Context, req *ChatRequest, cfg config.Config, fetchImage MediaFetcher) (map[string]any, string, error) {
	if req == nil {
		return nil, "", fmt.Errorf("request is required")
	}
	if req.N != nil && *req.N != 1 {
		return nil, "", fmt.Errorf("n > 1 is not supported by this proxy")
	}
	steps, mergedSystem, err := convertMessages(ctx, req.Messages, fetchImage)
	if err != nil {
		return nil, "", err
	}
	if len(steps) == 0 {
		steps = []any{map[string]any{
			"type":    "user_input",
			"content": []any{map[string]any{"type": "text", "text": " "}},
		}}
	}

	targetModel := strings.TrimSpace(req.Model)
	if targetModel == "" {
		targetModel = defaultModel(cfg)
	}
	targetModel = strings.TrimPrefix(targetModel, "google/")

	generationConfig := map[string]any{}
	if req.Temperature != nil {
		generationConfig["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		generationConfig["top_p"] = *req.TopP
	}
	if req.TopK != nil {
		generationConfig["top_k"] = *req.TopK
	}
	if req.Seed != nil {
		generationConfig["seed"] = *req.Seed
	}
	if stop := parseStop(req.Stop); len(stop) > 0 {
		generationConfig["stop_sequences"] = stop
	}
	if req.MaxCompletionTokens != nil {
		generationConfig["max_output_tokens"] = *req.MaxCompletionTokens
	} else if req.MaxTokens != nil {
		generationConfig["max_output_tokens"] = *req.MaxTokens
	}

	rawThinking := strings.TrimSpace(req.ThinkingLevel)
	if rawThinking == "" {
		rawThinking = strings.TrimSpace(req.ReasoningEffort)
	}
	if rawThinking == "" {
		rawThinking = strings.TrimSpace(cfg.ThinkingLevel)
	}
	if level := normalizeThinkingLevel(rawThinking, targetModel); level != "" {
		generationConfig["thinking_level"] = level
		generationConfig["thinking_summaries"] = "auto"
	}

	toolsPayload := make([]any, 0, len(req.Tools))
	for _, tool := range req.Tools {
		if tool.Type != "" && tool.Type != "function" {
			continue
		}
		name := strings.TrimSpace(tool.Function.Name)
		if name == "" {
			continue
		}
		var rawSchema any
		if len(tool.Function.Parameters) > 0 && string(tool.Function.Parameters) != "null" {
			decoded, err := jsonx.Decode(tool.Function.Parameters)
			if err != nil {
				return nil, "", fmt.Errorf("tool '%s' parameters are not valid JSON: %w", name, err)
			}
			rawSchema = decoded
		}
		parameters, err := interactions.SanitizeToolSchema(rawSchema, name)
		if err != nil {
			return nil, "", err
		}
		toolsPayload = append(toolsPayload, map[string]any{
			"type":        "function",
			"name":        name,
			"description": tool.Function.Description,
			"parameters":  parameters,
		})
	}
	if len(toolsPayload) > 0 {
		sort.SliceStable(toolsPayload, func(i, j int) bool {
			return jsonx.ToString(toolsPayload[i].(map[string]any)["name"]) <
				jsonx.ToString(toolsPayload[j].(map[string]any)["name"])
		})
		generationConfig["tool_choice"] = mapToolChoice(req.ToolChoice)
	}

	body := map[string]any{
		"model":  targetModel,
		"input":  steps,
		"store":  false,
		"stream": true,
	}
	if mergedSystem != "" {
		body["system_instruction"] = mergedSystem
	}
	if len(toolsPayload) > 0 {
		body["tools"] = toolsPayload
	}
	if len(generationConfig) > 0 {
		body["generation_config"] = generationConfig
	}
	return body, targetModel, nil
}

func convertMessages(ctx context.Context, messages []InputMessage, fetchImage MediaFetcher) ([]any, string, error) {
	if len(messages) == 0 {
		return nil, "", fmt.Errorf("messages is required")
	}
	steps := make([]any, 0, len(messages))
	systemChunks := make([]string, 0)

	callIDToName := map[string]string{}
	pendingOrder := make([]string, 0)
	pending := map[string]string{}

	removePending := func(id string) {
		delete(pending, id)
		for i, existing := range pendingOrder {
			if existing == id {
				pendingOrder = append(pendingOrder[:i], pendingOrder[i+1:]...)
				break
			}
		}
	}
	flushUnanswered := func() {
		for _, missingID := range pendingOrder {
			missingName := pending[missingID]
			steps = append(steps, map[string]any{
				"type":    "function_result",
				"call_id": missingID,
				"name":    missingName,
				"result": []any{map[string]any{
					"type": "text",
					"text": "Tool call was interrupted before returning a result.",
				}},
				"is_error": true,
			})
		}
		pending = map[string]string{}
		pendingOrder = pendingOrder[:0]
	}

	for _, msg := range messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "system", "developer":
			text, err := joinTextContent(msg.Content)
			if err != nil {
				return nil, "", err
			}
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				systemChunks = append(systemChunks, trimmed)
			}

		case "user":
			flushUnanswered()
			userParts, err := buildUserParts(ctx, msg.Content, fetchImage)
			if err != nil {
				return nil, "", err
			}
			if len(userParts) == 0 {
				userParts = []any{map[string]any{"type": "text", "text": " "}}
			}
			steps = append(steps, map[string]any{
				"type":    "user_input",
				"content": userParts,
			})

		case "assistant":
			flushUnanswered()
			emittedSignatures := map[string]bool{}
			textChunks := make([]string, 0)

			reasoningText := strings.TrimSpace(msg.ReasoningContent)
			reasoningSig := strings.TrimSpace(msg.ReasoningSignature)
			if isUsableGoogleSignature(reasoningSig) {
				thoughtStep := map[string]any{"type": "thought", "signature": reasoningSig}
				if reasoningText != "" {
					thoughtStep["summary"] = []any{map[string]any{"type": "text", "text": reasoningText}}
				}
				steps = append(steps, thoughtStep)
				emittedSignatures[reasoningSig] = true
			}

			if len(msg.Content) > 0 && string(msg.Content) != "null" {
				decoded, err := jsonx.Decode(msg.Content)
				if err != nil {
					return nil, "", fmt.Errorf("invalid assistant message content: %w", err)
				}
				switch content := decoded.(type) {
				case string:
					if strings.TrimSpace(content) != "" {
						textChunks = append(textChunks, content)
					}
				case []any:
					for _, item := range content {
						part, ok := item.(map[string]any)
						if !ok {
							continue
						}
						switch jsonx.ToString(part["type"]) {
						case "think":
							sig := strings.TrimSpace(jsonx.ToString(part["encrypted"]))
							thinkText := strings.TrimSpace(jsonx.ToString(part["think"]))
							if isUsableGoogleSignature(sig) && !emittedSignatures[sig] {
								step := map[string]any{"type": "thought", "signature": sig}
								if thinkText != "" {
									step["summary"] = []any{map[string]any{"type": "text", "text": thinkText}}
								}
								steps = append(steps, step)
								emittedSignatures[sig] = true
							}
						case "text", "output_text":
							if t := jsonx.ToString(part["text"]); strings.TrimSpace(t) != "" {
								textChunks = append(textChunks, t)
							}
						}
					}
				}
			}
			if len(textChunks) > 0 {
				steps = append(steps, map[string]any{
					"type": "model_output",
					"content": []any{map[string]any{
						"type": "text",
						"text": strings.Join(textChunks, "\n\n"),
					}},
				})
			}

			for idx, tc := range msg.ToolCalls {
				sig := extractThoughtSignature(tc)
				if sig != "" && !emittedSignatures[sig] {
					steps = append(steps, map[string]any{"type": "thought", "signature": sig})
					emittedSignatures[sig] = true
				}
				callID := strings.TrimSpace(tc.ID)
				if callID == "" {
					callID = fmt.Sprintf("call_%d", len(callIDToName)+1)
				}
				callName := strings.TrimSpace(tc.Function.Name)
				if callName == "" {
					callName = strings.TrimSpace(tc.Name)
				}
				if callName == "" {
					callName = "tool"
				}
				rawArgs := tc.Function.Arguments
				if len(rawArgs) == 0 || string(rawArgs) == "null" {
					rawArgs = tc.Arguments
				}
				parsedArgs := parseToolArguments(rawArgs)
				callIDToName[callID] = callName
				pending[callID] = callName
				pendingOrder = append(pendingOrder, callID)
				steps = append(steps, map[string]any{
					"type":      "function_call",
					"id":        callID,
					"name":      callName,
					"arguments": parsedArgs,
				})
				_ = idx
			}

		case "tool":
			callID := strings.TrimSpace(msg.ToolCallID)
			if callID == "" {
				continue
			}
			knownName, known := callIDToName[callID]
			if !known {
				// Drop orphan tool results whose call_id was truncated from history.
				continue
			}
			toolName := strings.TrimSpace(msg.Name)
			if toolName == "" {
				toolName = knownName
			}
			removePending(callID)
			resultItems, err := buildToolResultParts(ctx, msg.Content, fetchImage)
			if err != nil {
				return nil, "", err
			}
			if len(resultItems) == 0 {
				resultItems = []any{map[string]any{"type": "text", "text": ""}}
			}
			steps = append(steps, map[string]any{
				"type":     "function_result",
				"call_id":  callID,
				"name":     toolName,
				"result":   resultItems,
				"is_error": msg.IsError,
			})
		}
	}
	flushUnanswered()

	mergedSystem := ""
	if len(systemChunks) > 0 {
		mergedSystem = strings.Join(systemChunks, "\n\n")
	}
	return steps, mergedSystem, nil
}

func buildUserParts(ctx context.Context, raw json.RawMessage, fetchImage MediaFetcher) ([]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	decoded, err := jsonx.Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid message content: %w", err)
	}
	switch content := decoded.(type) {
	case string:
		text := content
		if text == "" {
			text = " "
		}
		return []any{map[string]any{"type": "text", "text": text}}, nil
	case []any:
		parts := make([]any, 0, len(content))
		for _, item := range content {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			itemType := jsonx.ToString(part["type"])
			switch itemType {
			case "text", "input_text":
				text := jsonx.ToString(part["text"])
				if text == "" {
					text = " "
				}
				parts = append(parts, map[string]any{"type": "text", "text": text})
			case "image_url", "input_image":
				rawURL := extractImageURL(part)
				if rawURL == "" {
					continue
				}
				imagePart, err := resolveImagePart(ctx, rawURL, fetchImage)
				if err != nil {
					return nil, err
				}
				if imagePart != nil {
					parts = append(parts, imagePart)
				}
			case "audio_url", "input_audio", "audio":
				return nil, fmt.Errorf("audio input is not supported by the Interactions per-user-quota API")
			}
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("unsupported message content type")
	}
}

func buildToolResultParts(ctx context.Context, raw json.RawMessage, fetchImage MediaFetcher) ([]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return []any{map[string]any{"type": "text", "text": ""}}, nil
	}
	decoded, err := jsonx.Decode(raw)
	if err != nil {
		return []any{map[string]any{"type": "text", "text": string(raw)}}, nil
	}
	switch content := decoded.(type) {
	case string:
		return []any{map[string]any{"type": "text", "text": content}}, nil
	case []any:
		items := make([]any, 0, len(content))
		for _, element := range content {
			part, ok := element.(map[string]any)
			if !ok {
				items = append(items, map[string]any{"type": "text", "text": fmt.Sprint(element)})
				continue
			}
			if jsonx.ToString(part["type"]) == "image_url" || jsonx.ToString(part["type"]) == "input_image" {
				rawURL := extractImageURL(part)
				if rawURL != "" {
					imagePart, err := resolveImagePart(ctx, rawURL, fetchImage)
					if err != nil {
						return nil, err
					}
					if imagePart != nil {
						items = append(items, imagePart)
					}
				}
				continue
			}
			if text, ok := part["text"].(string); ok {
				items = append(items, map[string]any{"type": "text", "text": text})
				continue
			}
			items = append(items, map[string]any{"type": "text", "text": fmt.Sprint(part)})
		}
		return items, nil
	default:
		return []any{map[string]any{"type": "text", "text": fmt.Sprint(content)}}, nil
	}
}

func extractImageURL(part map[string]any) string {
	switch raw := part["image_url"].(type) {
	case map[string]any:
		return jsonx.ToString(raw["url"])
	case string:
		return raw
	}
	if s := jsonx.ToString(part["url"]); s != "" {
		return s
	}
	return ""
}

func parseDataURL(dataURL string) (mimeType, payload string, ok bool) {
	if !strings.HasPrefix(dataURL, "data:") {
		return "", "", false
	}
	comma := strings.Index(dataURL, ",")
	if comma < 0 {
		return "", "", false
	}
	meta := dataURL[len("data:"):comma]
	payload = dataURL[comma+1:]
	mimeType = strings.TrimSpace(strings.Split(meta, ";")[0])
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	return mimeType, payload, true
}

func resolveImagePart(ctx context.Context, rawURL string, fetchImage MediaFetcher) (map[string]any, error) {
	if mimeType, payload, ok := parseDataURL(rawURL); ok {
		return map[string]any{"type": "image", "mime_type": mimeType, "data": payload}, nil
	}
	if strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://") {
		if fetchImage == nil {
			return nil, fmt.Errorf("remote image URLs are not supported in this context: %s", rawURL)
		}
		mimeType, data, err := fetchImage(ctx, rawURL)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch image URL: %w", err)
		}
		return map[string]any{"type": "image", "mime_type": mimeType, "data": data}, nil
	}
	return nil, nil
}

func joinTextContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	decoded, err := jsonx.Decode(raw)
	if err != nil {
		return "", fmt.Errorf("invalid message content: %w", err)
	}
	return joinTextParts(decoded), nil
}

func joinTextParts(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, item := range v {
			switch part := item.(type) {
			case string:
				b.WriteString(part)
			case map[string]any:
				if text, ok := part["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		return b.String()
	case map[string]any:
		if text, ok := v["text"].(string); ok {
			return text
		}
		return ""
	default:
		return ""
	}
}

func parseToolArguments(raw json.RawMessage) map[string]any {
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]any{}
	}
	var argText string
	if err := json.Unmarshal(raw, &argText); err == nil {
		if strings.TrimSpace(argText) == "" {
			return map[string]any{}
		}
		decoded, err := jsonx.Decode([]byte(argText))
		if err != nil {
			return map[string]any{"raw": argText}
		}
		if obj, ok := decoded.(map[string]any); ok {
			return obj
		}
		return map[string]any{}
	}
	decoded, err := jsonx.Decode(raw)
	if err != nil {
		return map[string]any{}
	}
	if obj, ok := decoded.(map[string]any); ok {
		return obj
	}
	return map[string]any{}
}

func extractThoughtSignature(tc InputToolCall) string {
	if tc.ExtraContent == nil {
		return ""
	}
	if google, ok := tc.ExtraContent["google"].(map[string]any); ok {
		if sig := strings.TrimSpace(jsonx.ToString(google["thought_signature"])); isUsableGoogleSignature(sig) {
			return sig
		}
	}
	if sig := strings.TrimSpace(jsonx.ToString(tc.ExtraContent["thought_signature"])); isUsableGoogleSignature(sig) {
		return sig
	}
	return ""
}

// isUsableGoogleSignature rejects identifiable foreign reasoning blobs.
func isUsableGoogleSignature(signature string) bool {
	stripped := strings.TrimSpace(signature)
	if stripped == "" {
		return false
	}
	if strings.HasPrefix(stripped, "{") && strings.HasSuffix(stripped, "}") {
		if parsed, err := jsonx.Decode([]byte(stripped)); err == nil {
			if _, ok := parsed.(map[string]any); ok {
				return false
			}
		}
	}
	return true
}

func parseStop(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single == "" {
			return nil
		}
		return []string{single}
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		out := make([]string, 0, len(list))
		for _, s := range list {
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func mapToolChoice(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "auto"
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "required":
			return "any"
		case "auto", "none", "any":
			return s
		default:
			return "auto"
		}
	}
	// Named function choice: request tool use; the Interactions API supports "any".
	return "any"
}

func normalizeThinkingLevel(rawLevel, modelID string) string {
	level := strings.ToLower(strings.TrimSpace(rawLevel))
	if level == "" || level == "auto" || level == "default" || level == "none" || level == "off" {
		return ""
	}
	if level == "minimal" && strings.HasPrefix(strings.ToLower(modelID), "gemini-4") {
		return "low"
	}
	return level
}
