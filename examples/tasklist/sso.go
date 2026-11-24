package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// sso implements a fake single-sign-on provider plus the application side
// of its handshake, so the example runs self-contained.
//
// The IdP half (the authorize and token endpoints) speaks the OIDC shapes:
// a redirect carrying an authorization code, and an exchange for a signed
// id token. The login_hint parameter stands in for real credentials. In
// production those two endpoints belong to your IdP — Auth0, Keycloak,
// Entra — and everything else here (the login redirect, the callback, the
// token verification, the signed session cookie) is what your application
// keeps.
//
// The two halves deliberately use different keys, the way the IdP's token
// key and the application's session key are different in reality.
type sso struct {
	idpKey       []byte // signs id tokens
	appKey       []byte // signs session cookies
	clientID     string
	clientSecret string

	mu    sync.Mutex
	codes map[string]string // authorization code -> username
}

func newSSO() *sso {
	return &sso{
		idpKey:       randomKey(),
		appKey:       randomKey(),
		clientID:     "tasklist",
		clientSecret: "tasklist-secret",
		codes:        map[string]string{},
	}
}

// ---- fake IdP ----

// idpAuthorize is the IdP's authorization endpoint: it "authenticates" the
// login_hint, mints a one-time code, and redirects back to the app. A real
// IdP validates the client and redirect_uri against its registration and
// shows a login page instead of trusting a hint.
func (s *sso) idpAuthorize(w http.ResponseWriter, r *http.Request) {
	user := r.URL.Query().Get("login_hint")
	redirectURI := r.URL.Query().Get("redirect_uri")
	state := r.URL.Query().Get("state")
	if user == "" || redirectURI == "" || state == "" {
		http.Error(w, "missing login_hint, redirect_uri or state", http.StatusBadRequest)
		return
	}

	back, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	code := randomHex()
	s.mu.Lock()
	s.codes[code] = user
	s.mu.Unlock()

	q := back.Query()
	q.Set("code", code)
	q.Set("state", state)
	back.RawQuery = q.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

// idpToken exchanges a one-time code for an id token, called by the
// application's callback.
func (s *sso) idpToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if r.PostFormValue("client_id") != s.clientID || r.PostFormValue("client_secret") != s.clientSecret {
		http.Error(w, "unauthorized client", http.StatusUnauthorized)
		return
	}

	code := r.PostFormValue("code")
	s.mu.Lock()
	user, ok := s.codes[code]
	delete(s.codes, code) // codes are single use
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown or used code", http.StatusBadRequest)
		return
	}

	payload, err := json.Marshal(map[string]any{
		"sub": user,
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}

	sig := hmac.New(sha256.New, s.idpKey)
	sig.Write(payload)
	idToken := base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(sig.Sum(nil))

	writeJSON(w, http.StatusOK, map[string]string{"token_type": "Bearer", "id_token": idToken})
}

// verifyIDToken checks the id token's signature and expiry and returns the
// subject: the identity the IdP vouches for.
func (s *sso) verifyIDToken(token string) (string, error) {
	payloadB64, sigB64, ok := strings.Cut(token, ".")
	if !ok {
		return "", fmt.Errorf("malformed id token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return "", fmt.Errorf("malformed id token payload: %w", err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return "", fmt.Errorf("malformed id token signature: %w", err)
	}
	mac := hmac.New(sha256.New, s.idpKey)
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return "", fmt.Errorf("id token signature mismatch")
	}

	var claims struct {
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("id token claims: %w", err)
	}
	if time.Now().Unix() >= claims.Exp {
		return "", fmt.Errorf("id token expired")
	}
	return claims.Sub, nil
}

// ---- application side of the handshake ----

// sessionCookie is the signed session minted after a successful callback.
// The signature is over the username with the application's key: a client
// cannot forge or edit a session by editing the cookie. In production the
// value would typically be an opaque session id into a store instead.
func (s *sso) sessionCookie(user string) *http.Cookie {
	mac := hmac.New(sha256.New, s.appKey)
	mac.Write([]byte(user))
	value := user + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return &http.Cookie{Name: "user", Value: value, Path: "/", HttpOnly: true}
}

// sessionUser verifies the session cookie's signature.
func (s *sso) sessionUser(r *http.Request) (string, bool) {
	c, err := r.Cookie("user")
	if err != nil {
		return "", false
	}
	user, sigB64, ok := strings.Cut(c.Value, ".")
	if !ok || user == "" {
		return "", false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return "", false
	}
	mac := hmac.New(sha256.New, s.appKey)
	mac.Write([]byte(user))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return "", false
	}
	return user, true
}

func randomHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("sso: rand: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

func randomKey() []byte {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("sso: rand: " + err.Error())
	}
	return b[:]
}
