package oauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func quietLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func makeIDToken(claims map[string]any) string {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	return b64url(header) + "." + b64url(payload) + ".sig"
}

func decodeJWT(t *testing.T, token string) (map[string]any, map[string]any, []byte) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	var header map[string]any
	var payload map[string]any
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return header, payload, sig
}

func verifyDPoPProof(t *testing.T, proof string) (map[string]any, map[string]any) {
	t.Helper()
	header, payload, sig := decodeJWT(t, proof)
	if header["typ"] != "dpop+jwt" {
		t.Fatalf("unexpected typ: %v", header["typ"])
	}
	if header["alg"] != "ES256" {
		t.Fatalf("unexpected alg: %v", header["alg"])
	}
	jwk, ok := header["jwk"].(map[string]any)
	if !ok {
		t.Fatalf("missing jwk: %v", header)
	}
	if len(jwk) != 4 {
		t.Fatalf("expected exactly kty/crv/x/y in jwk, got %v", jwk)
	}
	for _, key := range []string{"kty", "crv", "x", "y"} {
		if _, ok := jwk[key]; !ok {
			t.Fatalf("missing jwk field %s", key)
		}
	}
	if _, hasD := jwk["d"]; hasD {
		t.Fatal("jwk must not contain private key d")
	}
	if len(sig) != 64 {
		t.Fatalf("expected 64-byte raw R||S signature, got %d", len(sig))
	}
	xBytes, err := base64.RawURLEncoding.DecodeString(jwk["x"].(string))
	if err != nil {
		t.Fatalf("decode jwk.x: %v", err)
	}
	yBytes, err := base64.RawURLEncoding.DecodeString(jwk["y"].(string))
	if err != nil {
		t.Fatalf("decode jwk.y: %v", err)
	}
	pub := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}
	parts := strings.Split(proof, ".")
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("DPoP ES256 signature verification failed")
	}
	return header, payload
}

func TestPKCEDPoPAndOIDCValidation(t *testing.T) {
	verifier, challenge, err := GeneratePKCEPair()
	if err != nil {
		t.Fatalf("GeneratePKCEPair: %v", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	if b64url(sum[:]) != challenge {
		t.Fatal("PKCE challenge does not match S256(verifier)")
	}

	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey: %v", err)
	}
	proof, err := BuildDPoPProof(key, "jti-123", GoogleTokenURL, http.MethodPost, "nonce-abc", 0)
	if err != nil {
		t.Fatalf("BuildDPoPProof: %v", err)
	}
	_, payload := verifyDPoPProof(t, proof)
	if payload["jti"] != "jti-123" {
		t.Fatalf("unexpected jti: %v", payload["jti"])
	}
	if payload["htm"] != "POST" {
		t.Fatalf("unexpected htm: %v", payload["htm"])
	}
	if payload["htu"] != GoogleTokenURL {
		t.Fatalf("unexpected htu: %v", payload["htu"])
	}
	if payload["nonce"] != "nonce-abc" {
		t.Fatalf("unexpected nonce: %v", payload["nonce"])
	}

	goodToken := makeIDToken(map[string]any{
		"sub":   "user-123",
		"email": "alice@example.com",
		"iss":   "https://accounts.google.com",
		"aud":   "client-1",
		"nonce": "n-1",
		"exp":   time.Now().Unix() + 3600,
	})
	sub, email, err := ValidateIDTokenClaims(goodToken, "client-1", "n-1", float64(time.Now().Unix()))
	if err != nil {
		t.Fatalf("ValidateIDTokenClaims(good): %v", err)
	}
	if sub != "user-123" || email == nil || *email != "alice@example.com" {
		t.Fatalf("unexpected claims: sub=%q email=%v", sub, email)
	}
	if _, _, err := ValidateIDTokenClaims(goodToken, "client-1", "wrong-nonce", float64(time.Now().Unix())); err == nil {
		t.Fatal("expected nonce mismatch rejection")
	}
	if _, _, err := ValidateIDTokenClaims(goodToken, "other-client", "n-1", float64(time.Now().Unix())); err == nil {
		t.Fatal("expected audience mismatch rejection")
	}

	// JWK export/load round trip.
	jwk := ExportDPoPJWK(key)
	loaded, err := LoadDPoPJWK(jwk)
	if err != nil {
		t.Fatalf("LoadDPoPJWK: %v", err)
	}
	if loaded.D.Cmp(key.D) != 0 || loaded.X.Cmp(key.X) != 0 || loaded.Y.Cmp(key.Y) != 0 {
		t.Fatal("DPoP JWK round trip mismatch")
	}
	badJWK := jwk
	badJWK.Kty = "RSA"
	if _, err := LoadDPoPJWK(badJWK); err == nil {
		t.Fatal("expected invalid JWK type error")
	}
}

func TestLoopbackExchangeDPoPRefreshNonceAndRevoke(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "oauth_data")

	var mu sync.Mutex
	refreshCalls := 0
	var refreshJTIs []string
	nonceForIDToken := ""
	lastRefreshIAT := int64(0)

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse token form: %v", err)
			http.Error(w, "bad form", 400)
			return
		}
		dpopHeader := r.Header.Get("DPoP")
		if dpopHeader == "" {
			t.Errorf("missing DPoP header")
			http.Error(w, "missing dpop", 400)
			return
		}
		_, dpopPayload := verifyDPoPProof(t, dpopHeader)
		grantType := r.Form.Get("grant_type")
		if grantType == "authorization_code" {
			code := r.Form.Get("code")
			sum := sha256.Sum256([]byte(code))
			if dpopPayload["jti"] != b64url(sum[:]) {
				t.Errorf("exchange jti mismatch: got %v", dpopPayload["jti"])
			}
			if _, hasNonce := dpopPayload["nonce"]; hasNonce {
				t.Errorf("exchange DPoP proof must not carry a nonce")
			}
			mu.Lock()
			nonce := nonceForIDToken
			mu.Unlock()
			idToken := makeIDToken(map[string]any{
				"sub":   "google-sub-42",
				"email": "tester@example.com",
				"iss":   "https://accounts.google.com",
				"aud":   "my-client-id",
				"nonce": nonce,
				"exp":   time.Now().Unix() + 3600,
			})
			w.Header().Set("DPoP-Nonce", "exchange-nonce-should-be-discarded")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-1",
				"refresh_token": "refresh-1",
				"expires_in":    3600,
				"token_type":    "Bearer",
				"scope":         "openid email " + PlanScope,
				"id_token":      idToken,
			})
			return
		}
		if grantType == "refresh_token" {
			mu.Lock()
			refreshCalls++
			call := refreshCalls
			if jti, ok := dpopPayload["jti"].(string); ok {
				refreshJTIs = append(refreshJTIs, jti)
			}
			mu.Unlock()
			if iat, ok := dpopPayload["iat"].(float64); ok {
				mu.Lock()
				lastRefreshIAT = int64(iat)
				mu.Unlock()
			}
			switch call {
			case 1:
				if _, hasNonce := dpopPayload["nonce"]; hasNonce {
					t.Errorf("first refresh must not send a nonce claim")
				}
				w.Header().Set("DPoP-Nonce", "refresh-nonce-1")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "use_dpop_nonce"})
			case 2:
				if dpopPayload["nonce"] != "refresh-nonce-1" {
					t.Errorf("second refresh should send refresh-nonce-1, got %v", dpopPayload["nonce"])
				}
				w.Header().Set("DPoP-Nonce", "refresh-nonce-2")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "access-2",
					"expires_in":   3600,
					"token_type":   "Bearer",
					"scope":        "openid email " + PlanScope,
				})
			case 3:
				w.Header().Set("Date", time.Now().Add(120*time.Second).UTC().Format(http.TimeFormat))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_dpop_proof"})
			default:
				if dpopPayload["nonce"] != "refresh-nonce-2" {
					t.Errorf("clock-skew retry should keep refresh-nonce-2, got %v", dpopPayload["nonce"])
				}
				w.Header().Set("DPoP-Nonce", "refresh-nonce-3")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "access-3",
					"expires_in":   3600,
					"token_type":   "Bearer",
					"scope":        "openid email " + PlanScope,
				})
			}
			return
		}
		http.Error(w, "unexpected grant", 400)
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("DPoP") != "" {
			t.Errorf("revoke request must not carry DPoP")
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse revoke form: %v", err)
		}
		if r.Form.Get("token") != "refresh-1" {
			t.Errorf("unexpected revoke token: %q", r.Form.Get("token"))
		}
		w.WriteHeader(200)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	opts := Options{TokenURL: srv.URL + "/token", RevokeURL: srv.URL + "/revoke", Logger: quietLogger()}
	store := NewStore(dataDir, opts)
	store.Configure(Config{ClientID: "my-client-id", ClientSecret: "my-client-secret", LoopbackPort: 0})

	started, err := store.StartLogin()
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	authURL, err := url.Parse(started.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorize url: %v", err)
	}
	qs := authURL.Query()
	state := qs.Get("state")
	mu.Lock()
	nonceForIDToken = qs.Get("nonce")
	mu.Unlock()
	if state == "" || qs.Get("code_challenge") == "" || qs.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorize URL missing PKCE/state parameters: %s", started.AuthorizeURL)
	}

	loopbackClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := loopbackClient.Get(fmt.Sprintf("%s?state=%s&code=auth-code-xyz", started.RedirectURI, url.QueryEscape(state)))
	if err != nil {
		t.Fatalf("loopback callback: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "tester@example.com") {
		t.Fatalf("unexpected loopback response: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Second manual submission must fail because the attempt is atomically claimed.
	if err := store.SubmitCallbackURL(fmt.Sprintf("%s?state=%s&code=auth-code-xyz", started.RedirectURI, url.QueryEscape(state))); err == nil {
		t.Fatal("expected second callback submission to fail")
	}

	// Loopback listener must be closed once the attempt is claimed, releasing the port.
	parsedRedirect, err := url.Parse(started.RedirectURI)
	if err != nil {
		t.Fatalf("parse redirect uri: %v", err)
	}
	rebound, err := net.Listen("tcp", parsedRedirect.Host)
	if err != nil {
		t.Fatalf("loopback listener leaked on %s: %v", parsedRedirect.Host, err)
	}
	_ = rebound.Close()

	credPath := filepath.Join(dataDir, "credentials.json")
	info, err := os.Stat(credPath)
	if err != nil {
		t.Fatalf("credential file missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("credential file mode = %o, want 0600", info.Mode().Perm())
	}
	store.mu.Lock()
	if store.credential == nil {
		store.mu.Unlock()
		t.Fatal("credential not stored in memory")
	}
	if store.credential.DPoPNonce != nil {
		store.mu.Unlock()
		t.Fatalf("exchange DPoP nonce must be discarded, got %q", *store.credential.DPoPNonce)
	}
	store.mu.Unlock()

	token2, err := store.GetValidAccessToken(true, "")
	if err != nil {
		t.Fatalf("force refresh #1: %v", err)
	}
	if token2 != "access-2" {
		t.Fatalf("token2 = %q, want access-2", token2)
	}
	store.mu.Lock()
	if store.credential.DPoPNonce == nil || *store.credential.DPoPNonce != "refresh-nonce-2" {
		store.mu.Unlock()
		t.Fatalf("expected rotated nonce refresh-nonce-2, got %v", store.credential.DPoPNonce)
	}
	if store.credential.RefreshToken != "refresh-1" {
		store.mu.Unlock()
		t.Fatalf("refresh token should remain refresh-1, got %q", store.credential.RefreshToken)
	}
	store.mu.Unlock()

	// Reopen from disk as a fresh instance and reuse cached token without network.
	store.Shutdown()
	fresh := NewStore(dataDir, opts)
	fresh.Configure(Config{ClientID: "my-client-id", ClientSecret: "my-client-secret"})
	if !fresh.Status().Authenticated {
		t.Fatal("fresh store should report authenticated")
	}
	cached, err := fresh.GetValidAccessToken(false, "")
	if err != nil {
		t.Fatalf("cached token: %v", err)
	}
	if cached != "access-2" {
		t.Fatalf("cached token = %q, want access-2", cached)
	}

	// Force refresh again: invalid_dpop_proof retries once using the Date header skew.
	muxTokenCallsBefore := 0
	mu.Lock()
	muxTokenCallsBefore = refreshCalls
	mu.Unlock()
	if muxTokenCallsBefore != 2 {
		t.Fatalf("expected 2 token refresh HTTP calls before second refresh, got %d", muxTokenCallsBefore)
	}
	nowBefore := time.Now().Unix()
	token3, err := fresh.GetValidAccessToken(true, "")
	if err != nil {
		t.Fatalf("force refresh #2: %v", err)
	}
	if token3 != "access-3" {
		t.Fatalf("token3 = %q, want access-3", token3)
	}
	fresh.mu.Lock()
	if fresh.credential.DPoPNonce == nil || *fresh.credential.DPoPNonce != "refresh-nonce-3" {
		fresh.mu.Unlock()
		t.Fatalf("expected nonce refresh-nonce-3, got %v", fresh.credential.DPoPNonce)
	}
	fresh.mu.Unlock()
	mu.Lock()
	iat := lastRefreshIAT
	jtis := append([]string(nil), refreshJTIs...)
	mu.Unlock()
	if iat < nowBefore+90 || iat > nowBefore+180 {
		t.Fatalf("clock-skew retry iat = %d, expected around now+120 (%d)", iat, nowBefore+120)
	}
	seenJTIs := map[string]bool{}
	for _, jti := range jtis {
		if jti == "" || seenJTIs[jti] {
			t.Fatalf("expected unique non-empty DPoP jti per refresh attempt, got %v", jtis)
		}
		seenJTIs[jti] = true
	}

	result := fresh.RevokeAndLogout()
	if !result.LoggedOut || !result.LocalDeleted || !result.RevokedRemotely {
		t.Fatalf("unexpected logout result: %+v", result)
	}
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Fatalf("credential file should be deleted, stat err=%v", err)
	}
}

func TestCancelDuringExchangeFailedDeleteAndScopeValidation(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "cancel_data")

	exchangeStarted := make(chan struct{})
	allowExchangeFinish := make(chan struct{})
	var nonceMu sync.Mutex
	attemptNonce := ""

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", 400)
			return
		}
		if r.Form.Get("grant_type") == "authorization_code" {
			close(exchangeStarted)
			<-allowExchangeFinish
			nonceMu.Lock()
			nonce := attemptNonce
			nonceMu.Unlock()
			idToken := makeIDToken(map[string]any{
				"sub": "sub-cancelled", "email": "cancelled@example.com",
				"iss": "https://accounts.google.com", "aud": "cid",
				"nonce": nonce, "exp": time.Now().Unix() + 3600,
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok", "refresh_token": "ref", "expires_in": 3600,
				"token_type": "Bearer", "scope": "openid " + PlanScope,
				"id_token": idToken,
			})
			return
		}
		w.WriteHeader(200)
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	opts := Options{TokenURL: srv.URL + "/token", RevokeURL: srv.URL + "/revoke", Logger: quietLogger()}
	store := NewStore(dataDir, opts)
	// Missing required plan scope must fail before starting sign-in.
	store.Configure(Config{ClientID: "cid", ClientSecret: "csec", Scope: "openid email"})
	if _, err := store.StartLogin(); err == nil || !strings.Contains(err.Error(), "peruserquota") {
		t.Fatalf("expected missing-scope error containing peruserquota, got %v", err)
	}

	store.Configure(Config{ClientID: "cid", ClientSecret: "csec", Scope: "openid email " + PlanScope, LoopbackPort: 0})

	started, err := store.StartLogin()
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	authURL, _ := url.Parse(started.AuthorizeURL)
	state := authURL.Query().Get("state")
	nonceMu.Lock()
	attemptNonce = authURL.Query().Get("nonce")
	nonceMu.Unlock()
	cbURL := fmt.Sprintf("%s?state=%s&code=code-1", started.RedirectURI, url.QueryEscape(state))

	errCh := make(chan error, 1)
	go func() {
		errCh <- store.SubmitCallbackURL(cbURL)
	}()
	<-exchangeStarted
	store.CancelLogin()
	close(allowExchangeFinish)
	err = <-errCh
	if err == nil || !strings.Contains(err.Error(), "cancelled or superseded") {
		t.Fatalf("expected cancelled-or-superseded error, got %v", err)
	}
	store.mu.Lock()
	if store.credential != nil {
		store.mu.Unlock()
		t.Fatal("credential must stay nil after cancelled exchange")
	}
	store.mu.Unlock()

	// Failed disk unlink during logout must report local_deleted=false and not reload on status.
	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey: %v", err)
	}
	cred := &Credential{
		ClientID: "cid", AccountID: "sub-del", Email: strPtr("del@example.com"),
		AccessToken: "tok-del", RefreshToken: "ref-del",
		ExpiresAt: float64(time.Now().Unix()) + 3600,
		Scope:     "openid " + PlanScope, PlanScopeGranted: true,
		DPoPJWK: ExportDPoPJWK(key),
	}
	store.mu.Lock()
	if err := store.saveCredentialToDiskLocked(cred); err != nil {
		store.mu.Unlock()
		t.Fatalf("save credential: %v", err)
	}
	store.credential = cred
	store.diskLoaded = true
	store.mu.Unlock()

	// Replace the file with a non-empty directory so os.Remove fails deterministically.
	credPath := filepath.Join(dataDir, "credentials.json")
	if err := os.Remove(credPath); err != nil {
		t.Fatalf("remove cred file: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(credPath, "blocker"), 0o700); err != nil {
		t.Fatalf("create blocking dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(credPath) })

	res := store.RevokeAndLogout()
	if res.LocalDeleted || res.LoggedOut {
		t.Fatalf("expected failed local delete, got %+v", res)
	}
	if store.Status().Authenticated {
		t.Fatal("status must be authenticated=false after logout attempt")
	}
}

func TestConcurrentRefreshCoalescingAndLogoutRace(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "race_data")

	var mu sync.Mutex
	refreshCount := 0
	startedCh := make(chan int, 4)
	blocks := []chan struct{}{make(chan struct{}), make(chan struct{})}

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", 400)
			return
		}
		if r.Form.Get("grant_type") != "refresh_token" {
			http.Error(w, "unexpected grant", 400)
			return
		}
		mu.Lock()
		refreshCount++
		call := refreshCount
		mu.Unlock()
		startedCh <- call
		if call-1 < len(blocks) {
			<-blocks[call-1]
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("DPoP-Nonce", "n-1")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("fresh-%d", call),
			"expires_in":   3600,
			"token_type":   "Bearer",
			"scope":        "openid " + PlanScope,
		})
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	store := NewStore(dataDir, Options{TokenURL: srv.URL + "/token", RevokeURL: srv.URL + "/revoke", Logger: quietLogger()})
	store.Configure(Config{ClientID: "cid-1", ClientSecret: "csec-1"})

	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey: %v", err)
	}
	store.mu.Lock()
	store.credential = &Credential{
		ClientID: "cid-1", AccountID: "sub-1", Email: strPtr("u@example.com"),
		AccessToken: "expired-token", RefreshToken: "ref-1",
		ExpiresAt: float64(time.Now().Unix()) - 10,
		Scope:     "openid " + PlanScope, PlanScopeGranted: true,
		DPoPJWK: ExportDPoPJWK(key),
	}
	store.mu.Unlock()

	type tokenResult struct {
		token string
		err   error
	}
	resCh := make(chan tokenResult, 2)
	for i := 0; i < 2; i++ {
		go func() {
			tok, err := store.GetValidAccessToken(true, "expired-token")
			resCh <- tokenResult{token: tok, err: err}
		}()
	}
	if first := <-startedCh; first != 1 {
		t.Fatalf("expected first token refresh call, got %d", first)
	}
	close(blocks[0])
	r1 := <-resCh
	r2 := <-resCh
	if r1.err != nil || r2.err != nil {
		t.Fatalf("concurrent refresh errors: %v / %v", r1.err, r2.err)
	}
	if r1.token != "fresh-1" || r2.token != "fresh-1" {
		t.Fatalf("expected both callers to receive fresh-1, got %q and %q", r1.token, r2.token)
	}
	mu.Lock()
	if refreshCount != 1 {
		mu.Unlock()
		t.Fatalf("expected coalesced single refresh, got %d", refreshCount)
	}
	mu.Unlock()

	// Logout happens while refresh is in flight -> refresh must NOT restore credential.
	raceErr := make(chan error, 1)
	go func() {
		_, err := store.GetValidAccessToken(true, "")
		raceErr <- err
	}()
	if second := <-startedCh; second != 2 {
		t.Fatalf("expected second token refresh call, got %d", second)
	}
	store.RevokeAndLogout()
	close(blocks[1])
	err = <-raceErr
	if err == nil || !strings.Contains(err.Error(), "changed while refreshing") {
		t.Fatalf("expected session-changed error, got %v", err)
	}
	store.mu.Lock()
	if store.credential != nil {
		store.mu.Unlock()
		t.Fatal("credential must stay nil after logout race")
	}
	store.mu.Unlock()
}

func strPtr(s string) *string { return &s }
