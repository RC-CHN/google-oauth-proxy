package oauth

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google-oauth-proxy/internal/jsonx"
)

const (
	signInTimeoutSeconds      = 600
	tokenTimeoutSeconds       = 30
	tokenRefreshBufferSeconds = 60
	maxTokenResponseBodyBytes = 1 << 20
)

// Options overrides OAuth endpoints and HTTP behavior (used by tests).
type Options struct {
	AuthURL           string
	TokenURL          string
	RevokeURL         string
	HTTPClientFactory func(proxy string) *http.Client
	Now               func() time.Time
	Logger            *log.Logger
}

type tokenResponse struct {
	AccessToken      string
	ExpiresAt        time.Time
	RefreshToken     string
	RefreshExpiresAt *time.Time
	Scope            string
	IDToken          string
	DPoPNonce        *string
}

type loginAttempt struct {
	AttemptID         string
	ClientID          string
	Scope             string
	RedirectURI       string
	Verifier          string
	State             string
	Nonce             string
	AuthorizeURL      string
	CreatedAt         time.Time
	ExpiresAt         time.Time
	LoopbackListening bool
	Status            string
	Error             string
	Claimed           bool
	listener          net.Listener
	timer             *time.Timer
}

// Store owns OAuth credentials, login attempts, refresh locking, and the loopback callback listener.
type Store struct {
	mu        sync.Mutex
	refreshMu sync.Mutex

	generation uint64
	dataDir    string
	credPath   string

	credential *Credential
	diskLoaded bool
	attempt    *loginAttempt

	clientID     string
	clientSecret string
	scope        string
	loopbackPort int
	proxy        string

	authURL           string
	tokenURL          string
	revokeURL         string
	httpClientFactory func(proxy string) *http.Client
	now               func() time.Time
	logger            *log.Logger
}

// NewStore creates an OAuth store rooted at dataDir.
func NewStore(dataDir string, opts Options) *Store {
	s := &Store{
		dataDir:           dataDir,
		credPath:          filepath.Join(dataDir, "credentials.json"),
		scope:             DefaultScope,
		loopbackPort:      DefaultLoopbackPort,
		authURL:           GoogleAuthURL,
		tokenURL:          GoogleTokenURL,
		revokeURL:         GoogleRevokeURL,
		httpClientFactory: defaultTokenHTTPClient,
		now:               time.Now,
		logger:            log.Default(),
	}
	if strings.TrimSpace(opts.AuthURL) != "" {
		s.authURL = opts.AuthURL
	}
	if strings.TrimSpace(opts.TokenURL) != "" {
		s.tokenURL = opts.TokenURL
	}
	if strings.TrimSpace(opts.RevokeURL) != "" {
		s.revokeURL = opts.RevokeURL
	}
	if opts.HTTPClientFactory != nil {
		s.httpClientFactory = opts.HTTPClientFactory
	}
	if opts.Now != nil {
		s.now = opts.Now
	}
	if opts.Logger != nil {
		s.logger = opts.Logger
	}
	return s
}

func defaultTokenHTTPClient(proxy string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if proxy != "" {
		if u, err := url.Parse(proxy); err == nil {
			transport.Proxy = http.ProxyURL(u)
		} else {
			transport.Proxy = http.ProxyFromEnvironment
		}
	} else {
		transport.Proxy = http.ProxyFromEnvironment
	}
	return &http.Client{
		Timeout:   tokenTimeoutSeconds * time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Configure updates runtime OAuth settings and invalidates pending attempts if client_id changed.
func (s *Store) Configure(cfg Config) {
	cid := strings.TrimSpace(cfg.ClientID)
	if cid == "" {
		cid = strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_CLIENT_ID"))
	}
	csec := strings.TrimSpace(cfg.ClientSecret)
	if csec == "" {
		csec = strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET"))
	}
	scope := strings.TrimSpace(cfg.Scope)
	if scope == "" {
		scope = DefaultScope
	}
	port := cfg.LoopbackPort
	if port != 0 && (port < 1024 || port > 65535) {
		port = DefaultLoopbackPort
	}

	s.mu.Lock()
	oldID := s.clientID
	s.clientID = cid
	s.clientSecret = csec
	s.scope = scope
	s.loopbackPort = port
	s.proxy = strings.TrimSpace(cfg.Proxy)
	if !s.diskLoaded {
		s.loadCredentialFromDiskLocked()
	}
	var toClose net.Listener
	if oldID != "" && oldID != cid {
		s.generation++
		if s.attempt != nil {
			toClose = s.detachAttemptLocked(s.attempt, "cancelled", "OAuth Client ID changed; please start sign-in again.")
		}
	}
	s.mu.Unlock()
	closeListener(toClose)
}

// GetValidAccessToken returns a fresh OAuth access token, serializing refreshes.
// FailedToken may be set to the token that just received HTTP 401; when another
// caller already rotated it, the newer token is reused.
func (s *Store) GetValidAccessToken(forceRefresh bool, failedToken string) (string, error) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	s.mu.Lock()
	cred := s.getMatchingCredentialLocked()
	if cred == nil {
		s.mu.Unlock()
		return "", NewError("not_authenticated", "Google OAuth is not connected (or Client ID changed). Please sign in on the dashboard.")
	}
	if s.clientID == "" || s.clientSecret == "" {
		s.mu.Unlock()
		return "", NewError("not_configured", "Google OAuth client_id / client_secret is missing in settings.")
	}
	nowSec := float64(s.now().UnixNano()) / 1e9
	if failedToken != "" && cred.AccessToken != failedToken && cred.ExpiresAt > nowSec+tokenRefreshBufferSeconds {
		token := cred.AccessToken
		s.mu.Unlock()
		return token, nil
	}
	if !forceRefresh && cred.ExpiresAt > nowSec+tokenRefreshBufferSeconds {
		token := cred.AccessToken
		s.mu.Unlock()
		return token, nil
	}
	refreshGen := s.generation
	clientID := s.clientID
	clientSecret := s.clientSecret
	credCopy := *cred
	key, keyErr := LoadDPoPJWK(cred.DPoPJWK)
	s.mu.Unlock()
	if keyErr != nil {
		return "", keyErr
	}
	nonce := ""
	if credCopy.DPoPNonce != nil {
		nonce = *credCopy.DPoPNonce
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", credCopy.RefreshToken)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	token, err := s.requestToken(form, key, true, nonce)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != refreshGen || s.clientID != clientID {
		return "", NewError("superseded", "OAuth session changed while refreshing token.")
	}
	returnedScope := token.Scope
	if returnedScope != "" && !scopeContainsPlan(returnedScope) {
		return "", NewError("invalid_scope", "Google sign-in no longer grants generative-language.peruserquota. Please sign in again.")
	}
	scope := returnedScope
	if scope == "" {
		scope = credCopy.Scope
	}
	refreshToken := token.RefreshToken
	if refreshToken == "" {
		refreshToken = credCopy.RefreshToken
	}
	var refreshExpiresAt *float64
	if token.RefreshExpiresAt != nil {
		v := unixFloat(*token.RefreshExpiresAt)
		refreshExpiresAt = &v
	} else if credCopy.RefreshExpiresAt != nil {
		v := *credCopy.RefreshExpiresAt
		refreshExpiresAt = &v
	}
	updated := Credential{
		ClientID:              credCopy.ClientID,
		AccountID:             credCopy.AccountID,
		Email:                 credCopy.Email,
		AccessToken:           token.AccessToken,
		RefreshToken:          refreshToken,
		ExpiresAt:             unixFloat(token.ExpiresAt),
		Scope:                 scope,
		PlanScopeGranted:      scopeContainsPlan(scope),
		DPoPJWK:               credCopy.DPoPJWK,
		DPoPNonce:             token.DPoPNonce,
		RefreshExpiresAt:      refreshExpiresAt,
		UpdatedAt:             unixFloat(s.now()),
		LastInferenceTestedAt: credCopy.LastInferenceTestedAt,
	}
	if err := s.saveCredentialToDiskLocked(&updated); err != nil {
		return "", NewError("storage_error", "Failed to persist refreshed OAuth credential: %v", err)
	}
	s.credential = &updated
	return updated.AccessToken, nil
}

// MarkInferenceTested records a successful inference test against the stored credential.
func (s *Store) MarkInferenceTested() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cred := s.getMatchingCredentialLocked()
	if cred == nil {
		return nil
	}
	updated := *cred
	now := unixFloat(s.now())
	updated.LastInferenceTestedAt = &now
	if err := s.saveCredentialToDiskLocked(&updated); err != nil {
		return NewError("storage_error", "Failed to persist OAuth credential: %v", err)
	}
	s.credential = &updated
	return nil
}

// Status returns the sanitized dashboard status snapshot.
func (s *Store) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	cred := s.getMatchingCredentialLocked()
	now := s.now()
	staleClientMismatch := s.credential != nil && s.clientID != "" && s.credential.ClientID != s.clientID

	var attemptInfo *AttemptStatus
	if s.attempt != nil {
		effective := s.attempt.Status
		if s.attempt.Status == "pending" && !now.Before(s.attempt.ExpiresAt) {
			effective = "expired"
		}
		info := &AttemptStatus{
			AttemptID:         s.attempt.AttemptID,
			Status:            effective,
			RedirectURI:       s.attempt.RedirectURI,
			LoopbackListening: s.attempt.LoopbackListening,
			ExpiresIn:         maxInt64(0, int64(s.attempt.ExpiresAt.Sub(now).Seconds())),
		}
		if effective == "pending" {
			u := s.attempt.AuthorizeURL
			info.AuthorizeURL = &u
		}
		if s.attempt.Error != "" {
			e := s.attempt.Error
			info.Error = &e
		}
		attemptInfo = info
	}

	status := Status{
		Configured:             s.clientID != "" && s.clientSecret != "",
		ClientIDConfigured:     s.clientID != "",
		ClientSecretConfigured: s.clientSecret != "",
		Scope:                  s.scope,
		Authenticated:          cred != nil,
		HasStoredCredential:    s.credential != nil,
		ClientIDMismatch:       staleClientMismatch,
		Attempt:                attemptInfo,
	}
	if cred != nil {
		status.PlanScopeGranted = cred.PlanScopeGranted
		status.InferenceTested = cred.LastInferenceTestedAt != nil
		if cred.LastInferenceTestedAt != nil {
			v := int64(*cred.LastInferenceTestedAt)
			status.LastInferenceTestedAt = &v
		}
		emailCopy := cred.Email
		status.Account = &AccountStatus{
			Sub:          cred.AccountID,
			Email:        emailCopy,
			ExpiresAt:    int64(cred.ExpiresAt),
			ExpiresIn:    maxInt64(0, int64(cred.ExpiresAt-float64(now.UnixNano())/1e9)),
			DPoPBound:    cred.DPoPJWK.Kty != "",
			HasDPoPNonce: cred.DPoPNonce != nil && *cred.DPoPNonce != "",
			Scope:        cred.Scope,
		}
	}
	return status
}

// StartLogin begins a new single-use PKCE sign-in attempt and binds the loopback listener.
func (s *Store) StartLogin() (*LoginStarted, error) {
	s.mu.Lock()
	clientID := s.clientID
	clientSecret := s.clientSecret
	scope := s.scope
	loopbackPort := s.loopbackPort
	s.mu.Unlock()

	if clientID == "" || clientSecret == "" {
		return nil, NewError("not_configured", "Please configure Google OAuth client_id and client_secret first.")
	}
	validatedScope, err := ValidateConfiguredScope(scope)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.generation++
	prev := s.detachAttemptLocked(s.attempt, "cancelled", "")
	s.attempt = nil
	s.mu.Unlock()
	closeListener(prev)

	verifier, challenge, err := GeneratePKCEPair()
	if err != nil {
		return nil, err
	}
	state, err := RandomTokenURLSafe(32)
	if err != nil {
		return nil, err
	}
	nonce, err := RandomTokenURLSafe(32)
	if err != nil {
		return nil, err
	}
	attemptID, err := RandomTokenURLSafe(16)
	if err != nil {
		return nil, err
	}

	var listener net.Listener
	boundPort := loopbackPort
	loopbackListening := false
	if ln, listenErr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", loopbackPort)); listenErr == nil {
		listener = ln
		boundPort = ln.Addr().(*net.TCPAddr).Port
		loopbackListening = true
	} else if ln, fallbackErr := net.Listen("tcp", "127.0.0.1:0"); fallbackErr == nil {
		listener = ln
		boundPort = ln.Addr().(*net.TCPAddr).Port
		loopbackListening = true
	} else {
		s.logf("unable to bind loopback port %d; falling back to paste-only mode: %v", loopbackPort, listenErr)
		if boundPort == 0 {
			boundPort = DefaultLoopbackPort
		}
	}

	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/oauth2callback", boundPort)
	authorizeURL := buildAuthorizeURL(s.authURL, clientID, redirectURI, validatedScope, challenge, state, nonce)
	now := s.now()
	attempt := &loginAttempt{
		AttemptID:         attemptID,
		ClientID:          clientID,
		Scope:             validatedScope,
		RedirectURI:       redirectURI,
		Verifier:          verifier,
		State:             state,
		Nonce:             nonce,
		AuthorizeURL:      authorizeURL,
		CreatedAt:         now,
		ExpiresAt:         now.Add(signInTimeoutSeconds * time.Second),
		LoopbackListening: loopbackListening,
		Status:            "pending",
		listener:          listener,
	}

	s.mu.Lock()
	attempt.timer = time.AfterFunc(signInTimeoutSeconds*time.Second, func() {
		s.expireAttempt(attempt)
	})
	s.attempt = attempt
	s.mu.Unlock()

	if listener != nil {
		go s.serveLoopback(listener, attemptID)
	}

	return &LoginStarted{
		AttemptID:         attemptID,
		AuthorizeURL:      authorizeURL,
		RedirectURI:       redirectURI,
		LoopbackListening: loopbackListening,
		ExpiresIn:         signInTimeoutSeconds,
	}, nil
}

// SubmitCallbackURL completes an active login attempt using a pasted loopback callback URL.
func (s *Store) SubmitCallbackURL(rawURL string) error {
	cleaned := strings.TrimSpace(rawURL)
	if cleaned == "" {
		return NewError("invalid_callback", "Please paste the callback URL.")
	}
	if strings.HasPrefix(cleaned, "127.0.0.1:") {
		cleaned = "http://" + cleaned
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return NewError("invalid_callback", "Malformed callback URL. Please paste the full http://127.0.0.1:... address.")
	}
	parsedPort := parsed.Port()

	s.mu.Lock()
	attempt := s.attempt
	if attempt == nil || attempt.Status != "pending" {
		s.mu.Unlock()
		return NewError("no_active_attempt", "No active Google sign-in attempt. Start sign-in first.")
	}
	expected, expErr := url.Parse(attempt.RedirectURI)
	if expErr != nil {
		s.mu.Unlock()
		return NewError("invalid_callback", "Stored redirect URI is invalid. Start sign-in again.")
	}
	if !strings.EqualFold(parsed.Scheme, expected.Scheme) ||
		!strings.EqualFold(parsed.Hostname(), expected.Hostname()) ||
		parsedPort != expected.Port() ||
		parsed.Path != expected.Path {
		s.mu.Unlock()
		return NewError("invalid_callback", "Callback URL must match %s.", attempt.RedirectURI)
	}
	attemptID := attempt.AttemptID
	s.mu.Unlock()

	_, err = s.completeAttemptFromParams(attemptID, parsed.Query())
	return err
}

// CancelLogin cancels any active sign-in attempt and stops its loopback listener.
func (s *Store) CancelLogin() {
	s.mu.Lock()
	s.generation++
	ln := s.detachAttemptLocked(s.attempt, "cancelled", "")
	s.mu.Unlock()
	closeListener(ln)
}

// RevokeAndLogout deletes local credentials and revokes the refresh token at Google.
func (s *Store) RevokeAndLogout() *LogoutResult {
	localDeleted := true
	localError := ""

	s.mu.Lock()
	s.generation++
	var cred *Credential
	if s.credential != nil {
		copyCred := *s.credential
		cred = &copyCred
	}
	ln := s.detachAttemptLocked(s.attempt, "cancelled", "")
	s.attempt = nil
	if err := s.deleteCredentialFromDiskLocked(); err != nil {
		localDeleted = false
		localError = err.Error()
	}
	s.credential = nil
	s.diskLoaded = true
	s.mu.Unlock()
	closeListener(ln)

	if cred == nil || cred.RefreshToken == "" {
		detail := "Already disconnected."
		if !localDeleted {
			detail = fmt.Sprintf("Failed to remove local credential file: %s", localError)
		}
		return &LogoutResult{
			LoggedOut:       localDeleted,
			LocalDeleted:    localDeleted,
			RevokedRemotely: true,
			Detail:          detail,
		}
	}

	revokedRemotely := false
	remoteDetail := ""
	form := url.Values{}
	form.Set("token", cred.RefreshToken)
	client := s.httpClientFactory(s.currentProxy())
	req, err := http.NewRequest(http.MethodPost, s.revokeURL, strings.NewReader(form.Encode()))
	if err == nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		var resp *http.Response
		resp, err = client.Do(req)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBodyBytes))
			resp.Body.Close()
			switch resp.StatusCode {
			case 200:
				revokedRemotely = true
				remoteDetail = "Google grant revoked."
			case 400:
				parsed, _ := jsonx.Decode(body)
				if m, ok := parsed.(map[string]any); ok && jsonx.ToString(m["error"]) == "invalid_token" {
					revokedRemotely = true
					remoteDetail = "Google grant was already revoked."
				} else {
					remoteDetail = fmt.Sprintf("Google revoke returned HTTP %d.", resp.StatusCode)
				}
			default:
				remoteDetail = fmt.Sprintf("Google revoke returned HTTP %d.", resp.StatusCode)
			}
		} else {
			remoteDetail = "Could not contact Google revoke endpoint."
		}
	} else {
		remoteDetail = "Could not contact Google revoke endpoint."
	}

	var detail string
	switch {
	case !localDeleted:
		detail = fmt.Sprintf("Failed to delete local credential file (%s). Remote revoke status: %s", localError, remoteDetail)
	case !revokedRemotely:
		detail = fmt.Sprintf("Local credentials deleted, but Google could not revoke access (%s). You can remove access at https://myaccount.google.com/connections.", remoteDetail)
	default:
		detail = remoteDetail
	}
	return &LogoutResult{
		LoggedOut:       localDeleted,
		LocalDeleted:    localDeleted,
		RevokedRemotely: revokedRemotely,
		Detail:          detail,
	}
}

// Shutdown invalidates in-flight exchanges/refreshes and closes any loopback listener.
func (s *Store) Shutdown() {
	s.mu.Lock()
	s.generation++
	ln := s.detachAttemptLocked(s.attempt, "cancelled", "")
	s.attempt = nil
	s.mu.Unlock()
	closeListener(ln)
}

func (s *Store) expireAttempt(attempt *loginAttempt) {
	s.mu.Lock()
	var ln net.Listener
	if s.attempt == attempt && attempt.Status == "pending" {
		ln = s.detachAttemptLocked(attempt, "expired", "Sign-in timed out after 10 minutes. Start sign-in again.")
	}
	s.mu.Unlock()
	closeListener(ln)
}

// detachAttemptLocked marks an attempt closed and stops listening under lock.
// The caller closes the returned listener outside the lock.
func (s *Store) detachAttemptLocked(a *loginAttempt, status, errMsg string) net.Listener {
	if a == nil {
		return nil
	}
	if status != "" && (a.Status == "pending" || a.Status == "exchanging") {
		a.Status = status
	}
	if errMsg != "" {
		a.Error = errMsg
	}
	a.Claimed = true
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	ln := a.listener
	a.listener = nil
	return ln
}

func closeListener(ln net.Listener) {
	if ln != nil {
		_ = ln.Close()
	}
}

func (s *Store) serveLoopback(ln net.Listener, attemptID string) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go s.handleLoopbackConn(conn, attemptID)
	}
}

func (s *Store) handleLoopbackConn(conn net.Conn, attemptID string) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(io.LimitReader(conn, 64*1024))

	statusLine := "400 Bad Request"
	title := "Google Sign-In Error"
	bodyText := "Invalid OAuth callback request."

	requestLine, readErr := reader.ReadString('\n')
	if readErr == nil {
		for {
			line, err := reader.ReadString('\n')
			if err != nil || strings.TrimSpace(line) == "" {
				break
			}
		}
		_ = conn.SetReadDeadline(time.Time{})
		parts := strings.Fields(strings.TrimSpace(requestLine))
		if len(parts) < 2 || !strings.EqualFold(parts[0], "GET") {
			statusLine = "405 Method Not Allowed"
			bodyText = "Only GET requests are accepted."
		} else if parsed, err := url.ParseRequestURI(parts[1]); err != nil {
			statusLine = "400 Bad Request"
			bodyText = "Invalid OAuth callback request."
		} else if parsed.Path != "/oauth2callback" {
			statusLine = "404 Not Found"
			bodyText = "Unknown callback path."
		} else {
			cred, err := s.completeAttemptFromParams(attemptID, parsed.Query())
			if err != nil {
				statusLine = "400 Bad Request"
				bodyText = err.Error()
			} else {
				statusLine = "200 OK"
				title = "Google Sign-In Complete"
				acct := cred.AccountID
				if cred.Email != nil && *cred.Email != "" {
					acct = *cred.Email
				}
				bodyText = fmt.Sprintf("Connected Google account (%s). You can close this tab and return to the proxy dashboard.", acct)
			}
		}
	}

	page := "<!doctype html><html><head><meta charset='utf-8'>" +
		"<title>" + html.EscapeString(title) + "</title></head>" +
		"<body style='font-family:system-ui,sans-serif;max-width:560px;margin:48px auto;padding:0 20px;'>" +
		"<h2>" + html.EscapeString(title) + "</h2><p>" + html.EscapeString(bodyText) + "</p></body></html>"
	response := fmt.Sprintf(
		"HTTP/1.1 %s\r\nContent-Type: text/html; charset=utf-8\r\nCache-Control: no-store\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		statusLine, len(page), page,
	)
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, _ = conn.Write([]byte(response))
}

func (s *Store) completeAttemptFromParams(attemptID string, params url.Values) (*Credential, error) {
	states := params["state"]
	if len(states) != 1 || strings.TrimSpace(states[0]) == "" {
		return nil, NewError("invalid_state", "Callback URL is missing a valid OAuth state parameter.")
	}
	state := strings.TrimSpace(states[0])
	errorsList := params["error"]
	codes := params["code"]

	var expiredErr *Error
	var claimErr *Error
	var code, clientID, clientSecret, verifier, redirectURI, nonce string
	var exchangeGen uint64
	var attempt *loginAttempt
	var toClose net.Listener

	s.mu.Lock()
	attempt = s.attempt
	if attempt == nil || attempt.AttemptID != attemptID || attempt.Claimed || attempt.Status != "pending" {
		s.mu.Unlock()
		return nil, NewError("attempt_closed", "This Google sign-in attempt has already completed or expired.")
	}
	if !s.now().Before(attempt.ExpiresAt) {
		// Detach the listener now; close after releasing the lock.
		toClose = s.detachAttemptLocked(attempt, "expired", "Sign-in attempt expired.")
		expiredErr = NewError("expired", "Sign-in attempt expired.")
	} else if subtle.ConstantTimeCompare([]byte(state), []byte(attempt.State)) != 1 {
		s.mu.Unlock()
		return nil, NewError("invalid_state", "OAuth state mismatch. Please start a fresh sign-in.")
	} else {
		// Atomically claim the attempt before performing any network exchange.
		toClose = s.detachAttemptLocked(attempt, "", "")
		switch {
		case len(errorsList) > 0:
			errCode := strings.TrimSpace(errorsList[0])
			if errCode == "" {
				errCode = "access_denied"
			}
			attempt.Status = "failed"
			attempt.Error = fmt.Sprintf("Google sign-in denied (%s).", errCode)
			claimErr = NewError("grant_rejected", "%s", attempt.Error)
		case len(codes) != 1 || strings.TrimSpace(codes[0]) == "":
			attempt.Status = "failed"
			attempt.Error = "Callback URL did not contain a single authorization code."
			claimErr = NewError("invalid_callback", "%s", attempt.Error)
		default:
			attempt.Status = "exchanging"
			code = strings.TrimSpace(codes[0])
			exchangeGen = s.generation
			clientID = attempt.ClientID
			clientSecret = s.clientSecret
			verifier = attempt.Verifier
			redirectURI = attempt.RedirectURI
			nonce = attempt.Nonce
		}
	}
	s.mu.Unlock()
	closeListener(toClose)

	if expiredErr != nil {
		return nil, expiredErr
	}
	if claimErr != nil {
		return nil, claimErr
	}

	cred, err := s.exchangeCode(code, verifier, redirectURI, nonce, clientID, clientSecret)
	if err != nil {
		s.mu.Lock()
		if s.attempt == attempt && attempt.Status == "exchanging" {
			attempt.Status = "failed"
			attempt.Error = err.Error()
		}
		s.mu.Unlock()
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempt != attempt || attempt.Status != "exchanging" || s.generation != exchangeGen || s.clientID != clientID {
		if attempt.Status == "exchanging" {
			attempt.Status = "cancelled"
			attempt.Error = "Sign-in was superseded by another operation."
		}
		return nil, NewError("superseded", "Sign-in was cancelled or superseded by another operation.")
	}
	if err := s.saveCredentialToDiskLocked(cred); err != nil {
		attempt.Status = "failed"
		attempt.Error = fmt.Sprintf("Failed to persist OAuth credential: %v", err)
		return nil, NewError("storage_error", "%s", attempt.Error)
	}
	s.generation++
	s.credential = cred
	s.diskLoaded = true
	attempt.Status = "completed"
	attempt.Error = ""
	return cred, nil
}

func (s *Store) exchangeCode(code, verifier, redirectURI, nonce, clientID, clientSecret string) (*Credential, error) {
	key, err := GenerateDPoPKey()
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	token, err := s.requestToken(form, key, false, "")
	if err != nil {
		return nil, err
	}
	if !scopeContainsPlan(token.Scope) {
		return nil, NewError("scope_missing", "Google sign-in finished without the generative-language.peruserquota permission. When signing in again, keep \"Use your Google Account to access generative AI capabilities\" checked.")
	}
	if token.RefreshToken == "" {
		return nil, NewError("grant_rejected", "Google returned no refresh_token for this sign-in.")
	}
	sub, email, err := ValidateIDTokenClaims(token.IDToken, clientID, nonce, float64(s.now().Unix()))
	if err != nil {
		return nil, err
	}
	var refreshExpiresAt *float64
	if token.RefreshExpiresAt != nil {
		v := unixFloat(*token.RefreshExpiresAt)
		refreshExpiresAt = &v
	}
	// Sign-in and refresh use separate server DPoP nonces, so discard the exchange nonce.
	return &Credential{
		ClientID:         clientID,
		AccountID:        sub,
		Email:            email,
		AccessToken:      token.AccessToken,
		RefreshToken:     token.RefreshToken,
		ExpiresAt:        unixFloat(token.ExpiresAt),
		Scope:            token.Scope,
		PlanScopeGranted: true,
		DPoPJWK:          ExportDPoPJWK(key),
		DPoPNonce:        nil,
		RefreshExpiresAt: refreshExpiresAt,
		UpdatedAt:        unixFloat(s.now()),
	}, nil
}

func (s *Store) requestToken(form url.Values, key *ecdsa.PrivateKey, refreshing bool, dpopNonce string) (*tokenResponse, error) {
	exchangeJTI := ""
	if !refreshing {
		sum := sha256.Sum256([]byte(form.Get("code")))
		exchangeJTI = b64url(sum[:])
	}

	nonce := dpopNonce
	skewSeconds := 0.0
	usedNonceRetry := false
	usedSkewRetry := false

	var resp *http.Response
	var payload map[string]any
	var lastErr error
	for retry := 0; retry < 3; retry++ {
		jti := exchangeJTI
		proofNonce := ""
		if refreshing {
			random, err := RandomTokenURLSafe(24)
			if err != nil {
				return nil, err
			}
			jti = random
			proofNonce = nonce
		}
		proof, err := BuildDPoPProof(key, jti, s.tokenURL, http.MethodPost, proofNonce, skewSeconds)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, NewError("network_error", "Network error contacting Google OAuth token endpoint: %v", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("DPoP", proof)

		client := s.httpClientFactory(s.currentProxy())
		resp, lastErr = client.Do(req)
		if lastErr != nil {
			return nil, NewError("network_error", "Network error contacting Google OAuth token endpoint: %v", lastErr)
		}
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBodyBytes))
		resp.Body.Close()
		payload = nil
		if decoded, err := jsonx.Decode(rawBody); err == nil {
			if m, ok := decoded.(map[string]any); ok {
				payload = m
			}
		}

		if refreshing && resp.StatusCode == 400 && payload != nil {
			errStr := jsonx.ToString(payload["error"])
			if errStr == "use_dpop_nonce" && !usedNonceRetry {
				if retryNonce := strings.TrimSpace(resp.Header.Get("DPoP-Nonce")); retryNonce != "" {
					nonce = retryNonce
					usedNonceRetry = true
					continue
				}
			}
			if errStr == "invalid_dpop_proof" && !usedSkewRetry {
				if dateHeader := strings.TrimSpace(resp.Header.Get("Date")); dateHeader != "" {
					if serverTime, err := http.ParseTime(dateHeader); err == nil {
						skewSeconds = serverTime.Sub(s.now()).Seconds()
						usedSkewRetry = true
						continue
					}
				}
			}
		}
		break
	}
	if resp == nil {
		return nil, NewError("network_error", "Network error contacting Google OAuth token endpoint: %v", lastErr)
	}
	if resp.StatusCode >= 400 || payload == nil {
		errCode := ""
		errDesc := ""
		if payload != nil {
			errCode = jsonx.ToString(payload["error"])
			errDesc = jsonx.ToString(payload["error_description"])
		}
		if errCode == "" {
			errCode = fmt.Sprintf("http_%d", resp.StatusCode)
		}
		detail := errCode
		if errDesc != "" {
			detail = errCode + ": " + errDesc
		}
		return nil, NewError(errCode, "Google token request failed (%s).", detail)
	}

	tokenType := jsonx.ToString(payload["token_type"])
	if tokenType != "" && strings.ToLower(strings.TrimSpace(tokenType)) != "bearer" {
		return nil, NewError("invalid_token_response", "Unsupported OAuth token_type returned by Google: %s", tokenType)
	}
	accessToken := strings.TrimSpace(jsonx.ToString(payload["access_token"]))
	expiresIn, hasExpires := jsonx.ToFloat(payload["expires_in"])
	if accessToken == "" || !hasExpires || expiresIn <= 0 {
		return nil, NewError("invalid_token_response", "Google token response had no usable access_token or expires_in.")
	}
	now := s.now()
	var refreshExpiresAt *time.Time
	if rawRefreshExpires, ok := jsonx.ToFloat(payload["refresh_token_expires_in"]); ok && rawRefreshExpires > 0 {
		t := now.Add(time.Duration(rawRefreshExpires * float64(time.Second)))
		refreshExpiresAt = &t
	}
	var noncePtr *string
	if headerNonce := strings.TrimSpace(resp.Header.Get("DPoP-Nonce")); headerNonce != "" {
		noncePtr = &headerNonce
	} else if nonce != "" {
		n := nonce
		noncePtr = &n
	}
	return &tokenResponse{
		AccessToken:      accessToken,
		ExpiresAt:        now.Add(time.Duration(expiresIn * float64(time.Second))),
		RefreshToken:     strings.TrimSpace(jsonx.ToString(payload["refresh_token"])),
		RefreshExpiresAt: refreshExpiresAt,
		Scope:            strings.TrimSpace(jsonx.ToString(payload["scope"])),
		IDToken:          strings.TrimSpace(jsonx.ToString(payload["id_token"])),
		DPoPNonce:        noncePtr,
	}, nil
}

func (s *Store) currentProxy() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proxy
}

func (s *Store) getMatchingCredentialLocked() *Credential {
	if !s.diskLoaded {
		s.loadCredentialFromDiskLocked()
	}
	cred := s.credential
	if cred == nil {
		return nil
	}
	if s.clientID != "" && cred.ClientID != s.clientID {
		return nil
	}
	return cred
}

func (s *Store) assertSafeStorageLocked(create bool) error {
	if info, err := os.Lstat(s.dataDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return NewError("storage_error", "Refusing to access symlinked data directory.")
		}
		if !info.IsDir() {
			return NewError("storage_error", "Data path is not a directory.")
		}
	} else if os.IsNotExist(err) {
		if create {
			if err := os.MkdirAll(s.dataDir, 0o700); err != nil {
				return NewError("storage_error", "Failed to create data directory: %v", err)
			}
		}
	} else {
		return NewError("storage_error", "Failed to inspect data directory: %v", err)
	}
	if create {
		_ = os.Chmod(s.dataDir, 0o700)
	}
	if info, err := os.Lstat(s.credPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return NewError("storage_error", "Refusing to access symlinked credential file.")
		}
	}
	return nil
}

func (s *Store) loadCredentialFromDiskLocked() {
	s.diskLoaded = true
	if err := s.assertSafeStorageLocked(false); err != nil {
		s.logf("%v", err)
		s.credential = nil
		return
	}
	data, err := os.ReadFile(s.credPath)
	if err != nil {
		if !os.IsNotExist(err) {
			s.logf("failed to read persisted Google OAuth credential: %v", err)
		}
		s.credential = nil
		return
	}
	var cred Credential
	if err := json.Unmarshal(data, &cred); err != nil {
		s.logf("failed to load persisted Google OAuth credential: %v", err)
		s.credential = nil
		return
	}
	s.credential = &cred
}

func (s *Store) saveCredentialToDiskLocked(cred *Credential) error {
	if err := s.assertSafeStorageLocked(true); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(cred, "", "  ")
	if err != nil {
		return err
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(s.dataDir, ".credentials."+hex.EncodeToString(nonce[:])+".tmp")
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(encoded); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.credPath); err != nil {
		return err
	}
	cleanup = false
	_ = os.Chmod(s.credPath, 0o600)
	return nil
}

func (s *Store) deleteCredentialFromDiskLocked() error {
	if err := s.assertSafeStorageLocked(false); err != nil {
		return err
	}
	if err := os.Remove(s.credPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *Store) logf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Printf(format, args...)
	}
}

func buildAuthorizeURL(authURL, clientID, redirectURI, scope, challenge, state, nonce string) string {
	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", scope)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("nonce", nonce)
	return authURL + "?" + q.Encode()
}

func scopeContainsPlan(scope string) bool {
	for _, token := range strings.Fields(scope) {
		if token == PlanScope {
			return true
		}
	}
	return false
}

func unixFloat(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
