// Package openai exposes an OpenAI-compatible /v1/chat/completions and /v1/models
// layer backed by the Google Interactions per-user-quota API.
package openai

import "encoding/json"

// ChatRequest is the subset of the OpenAI Chat Completions request this proxy supports.
type ChatRequest struct {
	Model               string          `json:"model"`
	Messages            []InputMessage  `json:"messages"`
	Tools               []InputTool     `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	TopK                *float64        `json:"top_k,omitempty"`
	Seed                *int64          `json:"seed,omitempty"`
	Stop                json.RawMessage `json:"stop,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	ThinkingLevel       string          `json:"thinking_level,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	N                   *int            `json:"n,omitempty"`
	User                string          `json:"user,omitempty"`
}

// StreamOptions controls optional streaming behavior.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// InputMessage is an OpenAI chat message, tolerating both string and content-part arrays.
type InputMessage struct {
	Role               string          `json:"role"`
	Content            json.RawMessage `json:"content,omitempty"`
	Name               string          `json:"name,omitempty"`
	ToolCallID         string          `json:"tool_call_id,omitempty"`
	ToolCalls          []InputToolCall `json:"tool_calls,omitempty"`
	ReasoningContent   string          `json:"reasoning_content,omitempty"`
	ReasoningSignature string          `json:"reasoning_signature,omitempty"`
	IsError            bool            `json:"is_error,omitempty"`
}

// InputToolCall is an OpenAI assistant tool call, accepting string or object arguments.
type InputToolCall struct {
	ID           string                `json:"id,omitempty"`
	Type         string                `json:"type,omitempty"`
	Name         string                `json:"name,omitempty"`
	Arguments    json.RawMessage       `json:"arguments,omitempty"`
	Function     InputToolCallFunction `json:"function"`
	ExtraContent map[string]any        `json:"extra_content,omitempty"`
}

// InputToolCallFunction holds function-style tool call fields.
type InputToolCallFunction struct {
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// InputTool is an OpenAI function tool definition.
type InputTool struct {
	Type     string            `json:"type,omitempty"`
	Function InputToolFunction `json:"function"`
}

// InputToolFunction carries the JSON Schema parameters for a function tool.
type InputToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Usage is the OpenAI usage object mapped from Interactions token usage.
type Usage struct {
	PromptTokens            int64                    `json:"prompt_tokens"`
	CompletionTokens        int64                    `json:"completion_tokens"`
	TotalTokens             int64                    `json:"total_tokens"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
}

// PromptTokensDetails reports cached prompt tokens.
type PromptTokensDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

// CompletionTokensDetails reports thought/reasoning tokens.
type CompletionTokensDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

// ResponseToolCall is an emitted OpenAI tool call.
type ResponseToolCall struct {
	ID           string               `json:"id"`
	Type         string               `json:"type"`
	Function     ResponseFunctionCall `json:"function"`
	ExtraContent map[string]any       `json:"extra_content,omitempty"`
}

// ResponseFunctionCall is the function payload of an emitted tool call.
type ResponseFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ResponseMessage is the assistant message of a non-streaming response.
type ResponseMessage struct {
	Role               string             `json:"role"`
	Content            *string            `json:"content"`
	ReasoningContent   string             `json:"reasoning_content,omitempty"`
	ReasoningSignature string             `json:"reasoning_signature,omitempty"`
	ToolCalls          []ResponseToolCall `json:"tool_calls,omitempty"`
}

// ResponseChoice is one completion choice.
type ResponseChoice struct {
	Index        int             `json:"index"`
	Message      ResponseMessage `json:"message"`
	FinishReason string          `json:"finish_reason"`
	Logprobs     any             `json:"logprobs"`
}

// ChatResponse is a non-streaming chat completion response.
type ChatResponse struct {
	ID      string           `json:"id"`
	Object  string           `json:"object"`
	Created int64            `json:"created"`
	Model   string           `json:"model"`
	Choices []ResponseChoice `json:"choices"`
	Usage   *Usage           `json:"usage,omitempty"`
}

// ChunkChoice is one streaming chunk choice.
type ChunkChoice struct {
	Index        int            `json:"index"`
	Delta        map[string]any `json:"delta"`
	FinishReason *string        `json:"finish_reason"`
	Logprobs     any            `json:"logprobs"`
}

// ChatChunk is a streaming chat completion chunk.
type ChatChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage,omitempty"`
}

// ModelInfo describes a model entry for /v1/models.
type ModelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// ModelList is the /v1/models response payload.
type ModelList struct {
	Object string      `json:"object"`
	Data   []ModelInfo `json:"data"`
}

// ErrorBody is the OpenAI error object.
type ErrorBody struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Param   any    `json:"param"`
	Code    any    `json:"code"`
}

// ErrorResponse wraps ErrorBody as {"error": {...}}.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}
