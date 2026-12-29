// Package jsonx contains JSON decoding helpers that keep numbers as json.Number
// so upstream payloads round-trip without float64 precision loss.
package jsonx

import (
	"bytes"
	"encoding/json"
	"io"
)

// Decode parses JSON bytes into generic Go values with UseNumber enabled.
func Decode(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// DecodeReader parses JSON from r into generic Go values with UseNumber enabled.
func DecodeReader(r io.Reader) (any, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// ToFloat converts a decoded JSON number to float64.
func ToFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case int32:
		return float64(t), true
	case uint64:
		return float64(t), true
	default:
		return 0, false
	}
}

// ToInt64 converts a decoded JSON number to int64, defaulting to 0.
func ToInt64(v any) int64 {
	f, ok := ToFloat(v)
	if !ok {
		return 0
	}
	return int64(f)
}

// ToString returns v when it is a string, otherwise "".
func ToString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// ToMap returns v when it is a JSON object, otherwise nil.
func ToMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

// ToSlice returns v when it is a JSON array, otherwise nil.
func ToSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

// TruthyText reports whether a JSON "text"-style field is a non-empty string.
func TruthyText(v any) bool {
	s, ok := v.(string)
	return ok && s != ""
}
