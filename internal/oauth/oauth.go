// Package oauth implements Google OAuth 2.0 (PKCE + OIDC + RFC 9449 DPoP)
// credential management for the Interactions per-user-quota API.
package oauth

import "fmt"

const (
	GoogleAuthURL   = "https://accounts.google.com/o/oauth2/v2/auth"
	GoogleTokenURL  = "https://oauth2.googleapis.com/token"
	GoogleRevokeURL = "https://oauth2.googleapis.com/revoke"

	PlanScope    = "https://www.googleapis.com/auth/generative-language.peruserquota"
	DefaultScope = "openid email profile " + PlanScope

	DefaultLoopbackPort = 8787
)

// Error carries a stable machine-readable code alongside a user-facing message.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// NewError builds an Error with a code and message.
func NewError(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// ErrorCode extracts the code from an *Error, defaulting to "oauth_error".
func ErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return "oauth_error"
}

// Credential is the persisted Google OAuth credential bound to a single P-256 DPoP key.
type Credential struct {
	ClientID              string   `json:"client_id"`
	AccountID             string   `json:"account_id"`
	Email                 *string  `json:"email"`
	AccessToken           string   `json:"access_token"`
	RefreshToken          string   `json:"refresh_token"`
	ExpiresAt             float64  `json:"expires_at"`
	Scope                 string   `json:"scope"`
	PlanScopeGranted      bool     `json:"plan_scope_granted"`
	DPoPJWK               DPoPJWK  `json:"dpop_jwk"`
	DPoPNonce             *string  `json:"dpop_nonce"`
	RefreshExpiresAt      *float64 `json:"refresh_expires_at"`
	UpdatedAt             float64  `json:"updated_at"`
	LastInferenceTestedAt *float64 `json:"last_inference_tested_at"`
}

// AccountStatus is the sanitized account block returned to the dashboard.
type AccountStatus struct {
	Sub          string  `json:"sub"`
	Email        *string `json:"email"`
	ExpiresAt    int64   `json:"expires_at"`
	ExpiresIn    int64   `json:"expires_in"`
	DPoPBound    bool    `json:"dpop_bound"`
	HasDPoPNonce bool    `json:"has_dpop_nonce"`
	Scope        string  `json:"scope"`
}

// AttemptStatus is the sanitized sign-in attempt block returned to the dashboard.
type AttemptStatus struct {
	AttemptID         string  `json:"attempt_id"`
	Status            string  `json:"status"`
	RedirectURI       string  `json:"redirect_uri"`
	AuthorizeURL      *string `json:"authorize_url"`
	LoopbackListening bool    `json:"loopback_listening"`
	ExpiresIn         int64   `json:"expires_in"`
	Error             *string `json:"error"`
}

// Status is the public OAuth status snapshot.
type Status struct {
	Configured             bool           `json:"configured"`
	ClientIDConfigured     bool           `json:"client_id_configured"`
	ClientSecretConfigured bool           `json:"client_secret_configured"`
	Scope                  string         `json:"scope"`
	Authenticated          bool           `json:"authenticated"`
	HasStoredCredential    bool           `json:"has_stored_credential"`
	PlanScopeGranted       bool           `json:"plan_scope_granted"`
	InferenceTested        bool           `json:"inference_tested"`
	LastInferenceTestedAt  *int64         `json:"last_inference_tested_at"`
	ClientIDMismatch       bool           `json:"client_id_mismatch"`
	Account                *AccountStatus `json:"account"`
	Attempt                *AttemptStatus `json:"attempt"`
}

// LoginStarted is the result of beginning a new OAuth sign-in attempt.
type LoginStarted struct {
	AttemptID         string `json:"attempt_id"`
	AuthorizeURL      string `json:"authorize_url"`
	RedirectURI       string `json:"redirect_uri"`
	LoopbackListening bool   `json:"loopback_listening"`
	ExpiresIn         int    `json:"expires_in"`
}

// LogoutResult reports local credential deletion and remote revocation separately.
type LogoutResult struct {
	LoggedOut       bool   `json:"logged_out"`
	LocalDeleted    bool   `json:"local_deleted"`
	RevokedRemotely bool   `json:"revoked_remotely"`
	Detail          string `json:"detail"`
}

// Config holds runtime OAuth settings passed to Store.Configure.
type Config struct {
	ClientID     string
	ClientSecret string
	Scope        string
	LoopbackPort int
	Proxy        string
}
