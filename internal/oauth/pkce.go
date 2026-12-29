package oauth

import (
	"crypto/rand"
	"crypto/sha256"
	"strings"

	"google-oauth-proxy/internal/jsonx"
)

var allowedIssuers = map[string]bool{
	"https://accounts.google.com": true,
	"accounts.google.com":         true,
}

// GeneratePKCEPair returns a PKCE S256 (verifier, challenge) pair.
func GeneratePKCEPair() (verifier, challenge string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	verifier = b64url(raw)
	sum := sha256.Sum256([]byte(verifier))
	challenge = b64url(sum[:])
	return verifier, challenge, nil
}

// RandomTokenURLSafe returns n random bytes encoded as unpadded base64url.
func RandomTokenURLSafe(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return b64url(raw), nil
}

// ValidateConfiguredScope verifies the configured scope contains openid and the
// generative-language.peruserquota permission, returning normalized whitespace.
func ValidateConfiguredScope(scope string) (string, error) {
	tokens := strings.Fields(scope)
	hasOpenID := false
	hasPlan := false
	for _, t := range tokens {
		if t == "openid" {
			hasOpenID = true
		}
		if t == PlanScope {
			hasPlan = true
		}
	}
	if !hasOpenID || !hasPlan {
		return "", NewError("invalid_scope", "OAuth scope must include both 'openid' and '%s'.", PlanScope)
	}
	return strings.Join(tokens, " "), nil
}

// ValidateIDTokenClaims validates OIDC ID token claims received directly over
// TLS from Google's token endpoint. Signature verification is intentionally
// omitted because the token was obtained from the token endpoint itself.
func ValidateIDTokenClaims(idToken, expectedClientID, expectedNonce string, now float64) (sub string, email *string, err error) {
	if idToken == "" || strings.Count(idToken, ".") != 2 {
		return "", nil, NewError("grant_rejected", "Google token response did not include a valid ID token.")
	}
	parts := strings.Split(idToken, ".")
	decoded, decodeErr := b64urlDecode(strings.TrimRight(parts[1], "="))
	if decodeErr != nil {
		return "", nil, NewError("grant_rejected", "Failed to decode Google ID token payload.")
	}
	parsed, jsonErr := jsonx.Decode(decoded)
	if jsonErr != nil {
		return "", nil, NewError("grant_rejected", "Failed to decode Google ID token payload.")
	}
	claims, ok := parsed.(map[string]any)
	if !ok {
		return "", nil, NewError("grant_rejected", "Invalid Google ID token claims.")
	}

	sub = strings.TrimSpace(jsonx.ToString(claims["sub"]))
	iss := jsonx.ToString(claims["iss"])
	nonce := jsonx.ToString(claims["nonce"])
	exp, hasExp := jsonx.ToFloat(claims["exp"])

	audOK := jsonx.ToString(claims["aud"]) == expectedClientID
	if !audOK {
		if audList, ok := claims["aud"].([]any); ok && strings.EqualFold(jsonx.ToString(claims["azp"]), expectedClientID) {
			for _, item := range audList {
				if jsonx.ToString(item) == expectedClientID {
					audOK = true
					break
				}
			}
		}
	}

	if sub == "" || !allowedIssuers[iss] || !audOK || nonce != expectedNonce || !hasExp || exp < now-60.0 {
		return "", nil, NewError("grant_rejected", "Google returned an ID token that does not match this sign-in attempt.")
	}
	if rawEmail := strings.TrimSpace(jsonx.ToString(claims["email"])); rawEmail != "" {
		email = &rawEmail
	}
	return sub, email, nil
}
