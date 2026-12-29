package interactions

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"google-oauth-proxy/internal/jsonx"
)

var (
	reUnavailable     = regexp.MustCompile(`(?i)not supported for per-user quota|(?:isn't|aren't) supported for this request`)
	reRegion          = regexp.MustCompile(`(?i)location is not supported|not available in your current location`)
	reAllowanceQuota  = regexp.MustCompile(`Month|Per30Days|Week|PerDay`)
	reAllowanceMsg    = regexp.MustCompile(`(?i)reached (?:your monthly|today's) .*?(?:allowance|limit)`)
	reSanitizedLimit  = regexp.MustCompile(`(?i)rate limit exceeded(?: for model \S+)? \((?:limit: (\d+) )?(?:tokens|requests|usage|allowance) per (?:month|day)\)`)
	reUpgradeOnly     = regexp.MustCompile(`(?i)please upgrade your tier`)
	rePleaseRetryIn   = regexp.MustCompile(`(?i)please retry in`)
	reHMS             = regexp.MustCompile(`(?i)^((?:\d+(?:\.\d+)?[hms])+)$|retry in ((?:\d+(?:\.\d+)?[hms])+)`)
	reHMSParts        = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)([hms])`)
	reConfigScopeLike = regexp.MustCompile(`(?i)scope|SERVICE_DISABLED|serviceusage|oauth client is not authorized`)
)

// FormatHTTPError formats Google AI plan / Interactions HTTP errors into
// actionable OpenAI-facing messages, mirroring the reference plugin logic.
func FormatHTTPError(statusCode int, bodyText, modelID, retryAfter string) string {
	_ = modelID
	unavailableCopy := "This model or feature isn't available on the Google AI Ultra plan. " +
		"Switch to another Gemini model or use a Gemini API key."

	message := bodyText
	var details []map[string]any
	if parsed, err := jsonx.Decode([]byte(bodyText)); err == nil {
		if parsedBody, ok := parsed.(map[string]any); ok {
			switch errField := parsedBody["error"].(type) {
			case string:
				if strings.TrimSpace(errField) != "" {
					message = errField
				}
			case map[string]any:
				if msg, ok := errField["message"].(string); ok {
					message = msg
				}
				if rawDetails, ok := errField["details"].([]any); ok {
					for _, d := range rawDetails {
						if dm, ok := d.(map[string]any); ok {
							details = append(details, dm)
						}
					}
				}
			}
		}
	}

	if statusCode == 400 {
		if reUnavailable.MatchString(message) {
			return unavailableCopy
		}
		if reRegion.MatchString(message) {
			return "Gemini API access isn't available in your region. " +
				"See https://ai.google.dev/gemini-api/docs/available-regions."
		}
	}

	if statusCode == 429 {
		var violations []map[string]any
		retryDelayStr := ""
		for _, detail := range details {
			detailType := jsonx.ToString(detail["@type"])
			if strings.HasSuffix(detailType, "google.rpc.QuotaFailure") {
				if rawViolations, ok := detail["violations"].([]any); ok {
					for _, v := range rawViolations {
						if vm, ok := v.(map[string]any); ok {
							violations = append(violations, vm)
						}
					}
				}
			} else if strings.HasSuffix(detailType, "google.rpc.RetryInfo") && retryDelayStr == "" {
				if s, ok := detail["retryDelay"].(string); ok {
					retryDelayStr = s
				}
			}
		}

		waitSeconds := 0.0
		if rawRA := strings.TrimSpace(retryAfter); rawRA != "" {
			if v, err := parseFloat(rawRA); err == nil {
				if v > 0 {
					waitSeconds = v
				}
			} else if t, err := parseHTTPDate(rawRA); err == nil {
				if diff := t.Sub(nowTime()).Seconds(); diff > 0 {
					waitSeconds = diff
				}
			}
		}
		if waitSeconds <= 0 {
			for _, candidate := range []string{retryDelayStr, message} {
				if candidate == "" {
					continue
				}
				trimmed := strings.TrimSpace(candidate)
				m := reHMS.FindStringSubmatch(trimmed)
				if m == nil {
					continue
				}
				hms := m[1]
				if hms == "" {
					hms = m[2]
				}
				if hms == "" {
					continue
				}
				total := 0.0
				for _, part := range reHMSParts.FindAllStringSubmatch(hms, -1) {
					num, err := parseFloat(part[1])
					if err != nil {
						continue
					}
					switch strings.ToLower(part[2]) {
					case "h":
						total += num * 3600
					case "m":
						total += num * 60
					case "s":
						total += num
					}
				}
				if total > 0 {
					waitSeconds = total
					break
				}
			}
		}

		var primaryViolation map[string]any
		for _, v := range violations {
			if reAllowanceQuota.MatchString(jsonx.ToString(v["quotaId"])) {
				primaryViolation = v
				break
			}
		}
		if primaryViolation == nil && len(violations) > 0 {
			primaryViolation = violations[0]
		}
		isAllowanceQuotaID := primaryViolation != nil &&
			reAllowanceQuota.MatchString(jsonx.ToString(primaryViolation["quotaId"]))
		allowanceMsg := reAllowanceMsg.MatchString(message)
		sanitizedMatch := reSanitizedLimit.FindStringSubmatch(message)
		upgradeOnly := reUpgradeOnly.MatchString(message) &&
			!rePleaseRetryIn.MatchString(message) &&
			waitSeconds <= 0
		zeroQuotaVal := primaryViolation != nil && jsonx.ToString(primaryViolation["quotaValue"]) == "0"

		if (sanitizedMatch != nil && sanitizedMatch[1] == "0") ||
			(!allowanceMsg && (zeroQuotaVal || upgradeOnly)) {
			return unavailableCopy
		}

		if !allowanceMsg && sanitizedMatch == nil && !isAllowanceQuotaID && waitSeconds < 300 {
			retryNote := ""
			if retryAfter != "" {
				retryNote = " (Retry-After: " + retryAfter + ")"
			}
			return "Google is limiting requests right now." + retryNote + " Please retry shortly."
		}

		resetNote := ""
		if waitSeconds >= 300 {
			totalMins := int64(waitSeconds/60 + 0.5)
			if totalMins < 1 {
				totalMins = 1
			}
			var formattedWait string
			switch {
			case totalMins >= 1440:
				formattedWait = itoa(totalMins/1440) + "d " + itoa((totalMins%1440)/60) + "h"
			case totalMins >= 60:
				formattedWait = itoa(totalMins/60) + "h " + itoa(totalMins%60) + "m"
			default:
				formattedWait = itoa(totalMins) + "m"
			}
			resetNote = " It resets in " + formattedWait + "."
		}

		return "You've reached your monthly Google AI Ultra allowance in third-party apps." +
			resetNote +
			" Switch to a Gemini API key (https://aistudio.google.com/apikey), " +
			"continue in Antigravity (https://antigravity.google/) for weekly Ultra limits, " +
			"or wait for it to reset."
	}

	if (statusCode == 402 || statusCode == 403) && !reConfigScopeLike.MatchString(bodyText) {
		return "Your Google account doesn't have an eligible Google AI Ultra plan. " +
			"Upgrade to Google AI Ultra at " + UpgradeURL + " or use a Gemini API key."
	}

	snippet := strings.TrimSpace(bodyText)
	if len(snippet) > 500 {
		snippet = snippet[:500]
	}
	retryNote := ""
	if retryAfter != "" {
		retryNote = " (Retry-After: " + retryAfter + ")"
	}
	return "Google Interactions API error HTTP " + itoa(int64(statusCode)) + retryNote + ": " + snippet
}

const (
	maxSchemaDepth = 32
	maxSchemaNodes = 4096
)

// SanitizeToolSchema resolves local JSON Schema $ref pointers and removes
// keywords unsupported by Google Interactions.
func SanitizeToolSchema(schema any, toolName string) (map[string]any, error) {
	nodes := 0
	return sanitizeSchema(schema, toolName, nil, map[string]bool{}, 0, &nodes)
}

func sanitizeSchema(schema any, toolName string, root map[string]any, seen map[string]bool, depth int, nodes *int) (map[string]any, error) {
	if depth > maxSchemaDepth {
		return nil, fmt.Errorf("tool '%s' schema exceeds maximum nesting depth (%d)", toolName, maxSchemaDepth)
	}
	*nodes++
	if *nodes > maxSchemaNodes {
		return nil, fmt.Errorf("tool '%s' schema exceeds maximum expanded size (%d nodes)", toolName, maxSchemaNodes)
	}
	m, ok := schema.(map[string]any)
	if !ok {
		return map[string]any{"type": "object", "properties": map[string]any{}}, nil
	}
	if root == nil {
		root = m
	}
	if refVal, hasRef := m["$ref"]; hasRef {
		ref := toStringAny(refVal)
		if seen[ref] {
			return nil, fmt.Errorf("tool '%s' schema contains a cyclic $ref ('%s') unsupported by Google Interactions", toolName, ref)
		}
		target := resolveJSONPointer(root, ref)
		targetMap, ok := target.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tool '%s' schema contains unresolvable $ref '%s'", toolName, ref)
		}
		merged := make(map[string]any, len(targetMap)+len(m))
		for k, v := range targetMap {
			merged[k] = v
		}
		for k, v := range m {
			if k != "$ref" {
				merged[k] = v
			}
		}
		nextSeen := make(map[string]bool, len(seen)+1)
		for k, v := range seen {
			nextSeen[k] = v
		}
		nextSeen[ref] = true
		return sanitizeSchema(merged, toolName, root, nextSeen, depth+1, nodes)
	}

	cleaned := make(map[string]any, len(m))
	for key, value := range m {
		switch key {
		case "$schema", "$defs", "definitions":
			continue
		case "additionalProperties":
			// Drop boolean additionalProperties, but preserve typed dict schemas.
			if vm, ok := value.(map[string]any); ok {
				s, err := sanitizeSchema(vm, toolName, root, seen, depth+1, nodes)
				if err != nil {
					return nil, err
				}
				cleaned[key] = s
			}
		case "properties":
			if props, ok := value.(map[string]any); ok {
				out := make(map[string]any, len(props))
				for name, val := range props {
					s, err := sanitizeSchema(val, toolName, root, seen, depth+1, nodes)
					if err != nil {
						return nil, err
					}
					out[name] = s
				}
				cleaned[key] = out
			} else {
				cleaned[key] = value
			}
		case "required":
			if arr, ok := value.([]any); ok {
				strs := make([]string, 0, len(arr))
				for _, item := range arr {
					strs = append(strs, toStringAny(item))
				}
				sort.Strings(strs)
				cleaned[key] = strs
			} else {
				cleaned[key] = value
			}
		case "items":
			if vm, ok := value.(map[string]any); ok {
				s, err := sanitizeSchema(vm, toolName, root, seen, depth+1, nodes)
				if err != nil {
					return nil, err
				}
				cleaned[key] = s
			} else {
				cleaned[key] = value
			}
		case "anyOf", "oneOf", "allOf":
			if arr, ok := value.([]any); ok {
				out := make([]any, 0, len(arr))
				for _, item := range arr {
					if vm, ok := item.(map[string]any); ok {
						s, err := sanitizeSchema(vm, toolName, root, seen, depth+1, nodes)
						if err != nil {
							return nil, err
						}
						out = append(out, s)
					} else {
						out = append(out, item)
					}
				}
				cleaned[key] = out
			} else {
				cleaned[key] = value
			}
		default:
			cleaned[key] = value
		}
	}
	return cleaned, nil
}

func resolveJSONPointer(root map[string]any, ref string) any {
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}
	var current any = root
	for _, segment := range strings.Split(ref[2:], "/") {
		decoded := strings.ReplaceAll(strings.ReplaceAll(segment, "~1", "/"), "~0", "~")
		m, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		next, ok := m[decoded]
		if !ok {
			return nil
		}
		current = next
	}
	return current
}

func toStringAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func parseFloat(raw string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(raw), 64)
}

func parseHTTPDate(raw string) (time.Time, error) {
	return http.ParseTime(strings.TrimSpace(raw))
}

func nowTime() time.Time { return time.Now() }

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
