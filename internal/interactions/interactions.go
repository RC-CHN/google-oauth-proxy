// Package interactions implements the Google Interactions per-user-quota protocol:
// API base validation, inference headers, SSE framing, stream state, and error formatting.
package interactions

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
)

const (
	AllowedAPIHost    = "generativelanguage.googleapis.com"
	DefaultAPIBase    = "https://generativelanguage.googleapis.com/v1beta"
	MaxSSEFrameBytes  = 8 * 1024 * 1024
	MaxErrorBodyBytes = 4 * 1024 * 1024
	UpgradeURL        = "https://ai.dev/ultra"
)

var allowedAPIPaths = map[string]bool{
	"/v1beta":  true,
	"/v1":      true,
	"/v1alpha": true,
}

// NormalizeAndValidateAPIBase strictly validates that api_base targets the
// official HTTPS Google AI origin and normalizes its version path.
func NormalizeAndValidateAPIBase(apiBase string) (string, error) {
	raw := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if raw == "" {
		raw = DefaultAPIBase
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid api_base URL: %w", err)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", errors.New("api_base must use https://")
	}
	if parsed.User != nil {
		return "", errors.New("api_base must not include userinfo")
	}
	if !strings.EqualFold(parsed.Hostname(), AllowedAPIHost) {
		return "", fmt.Errorf("api_base must target %s to protect bearer tokens", AllowedAPIHost)
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return "", errors.New("api_base must use the default HTTPS port (443)")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("api_base must not contain query or fragment")
	}
	path := strings.TrimRight(parsed.Path, "/")
	if path == "" {
		path = "/v1beta"
	}
	if !allowedAPIPaths[path] {
		return "", fmt.Errorf("unsupported api_base path '%s'; expected one of [/v1 /v1alpha /v1beta]", path)
	}
	return "https://" + AllowedAPIHost + path, nil
}

var forbiddenInferenceHeaders = map[string]bool{
	"x-goog-api-key":      true,
	"x-goog-user-project": true,
	"dpop":                true,
	"authorization":       true,
	"content-type":        true,
	"host":                true,
	"content-length":      true,
	"transfer-encoding":   true,
	"connection":          true,
	"te":                  true,
	"upgrade":             true,
}

// BuildInferenceHeaders builds validated HTTP headers for the Interactions
// request. Custom headers merge case-insensitively; an empty value removes a
// header and an empty User-Agent suppresses net/http's default. Authorization
// and Content-Type are enforced last.
func BuildInferenceHeaders(accessToken, apiRevision string, customHeaders map[string]string) http.Header {
	byLower := map[string][2]string{}
	if rev := strings.TrimSpace(apiRevision); rev != "" {
		byLower["api-revision"] = [2]string{"Api-Revision", rev}
	}
	for rawName, rawValue := range customHeaders {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		lower := strings.ToLower(name)
		if forbiddenInferenceHeaders[lower] {
			continue
		}
		value := strings.TrimSpace(rawValue)
		if value == "" {
			if lower == "user-agent" {
				// Preserve an explicit empty User-Agent so net/http omits it.
				byLower[lower] = [2]string{"User-Agent", ""}
			} else {
				delete(byLower, lower)
			}
			continue
		}
		byLower[lower] = [2]string{name, value}
	}
	byLower["authorization"] = [2]string{"Authorization", "Bearer " + accessToken}
	byLower["content-type"] = [2]string{"Content-Type", "application/json"}

	headers := make(http.Header, len(byLower))
	for _, pair := range byLower {
		key := textproto.CanonicalMIMEHeaderKey(pair[0])
		if pair[1] == "" {
			headers[key] = []string{""}
			continue
		}
		headers.Set(key, pair[1])
	}
	return headers
}

// APIError is a formatted interactions failure. StatusCode is zero for
// stream-level protocol errors that have no HTTP status.
type APIError struct {
	StatusCode int
	Message    string
	RetryAfter string
}

func (e *APIError) Error() string { return e.Message }

// ReadErrorBody reads a bounded error response body.
func ReadErrorBody(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
	return string(data)
}

// FrameReader incrementally parses SSE frames without breaking CRLF pairs
// split across reads, and caps individual frames at MaxSSEFrameBytes.
type FrameReader struct {
	br  io.Reader
	buf []byte
	max int
	err error
}

// ErrFrameTooLarge is returned when an SSE frame exceeds MaxSSEFrameBytes.
var ErrFrameTooLarge = errors.New("interactions SSE frame exceeded maximum allowed size")

// NewFrameReader wraps r with an SSE frame reader.
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{br: r, max: MaxSSEFrameBytes}
}

// Next returns the next frame (lines joined with "\n"), or io.EOF at stream end.
func (f *FrameReader) Next() (string, error) {
	var lines []string
	var cur []byte
	pendingCR := false
	totalBytes := 0
	readBuf := make([]byte, 4096)

	for {
		if len(f.buf) == 0 {
			if f.err != nil {
				if f.err == io.EOF {
					if len(cur) > 0 {
						lines = append(lines, string(cur))
					}
					if len(lines) > 0 {
						return strings.Join(lines, "\n"), nil
					}
					return "", io.EOF
				}
				return "", f.err
			}
			n, readErr := f.br.Read(readBuf)
			if n > 0 {
				// buffer may be a slice of readBuf; copy it so the next Read cannot clobber it.
				if cap(f.buf) < n {
					f.buf = make([]byte, n)
				} else {
					f.buf = f.buf[:n]
				}
				copy(f.buf, readBuf[:n])
			}
			if readErr != nil {
				f.err = readErr
			}
			if len(f.buf) == 0 {
				continue
			}
		}
		b := f.buf[0]
		f.buf = f.buf[1:]

		if pendingCR {
			pendingCR = false
			if b == '\n' {
				continue
			}
		}
		if b == '\r' || b == '\n' {
			if b == '\r' {
				pendingCR = true
			}
			line := string(cur)
			cur = cur[:0]
			if line == "" {
				if len(lines) > 0 {
					return strings.Join(lines, "\n"), nil
				}
				continue
			}
			totalBytes += len(line) + 1
			if totalBytes > f.max {
				return "", ErrFrameTooLarge
			}
			lines = append(lines, line)
			continue
		}
		cur = append(cur, b)
		if totalBytes+len(cur) > f.max {
			return "", ErrFrameTooLarge
		}
	}
}

// FrameData joins "data:" lines of an SSE frame the same way the reference does.
func FrameData(frame string) string {
	var dataLines []string
	for _, line := range strings.Split(frame, "\n") {
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimLeft(line[len("data:"):], " "))
		}
	}
	return strings.TrimSpace(strings.Join(dataLines, "\n"))
}
