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
	"strconv"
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
//
// Every URL of the handshake is built from the configured issuer and base
// URL, never from the request's Host header: a client chooses that header,
// and a redirect_uri or token endpoint built from it sends the code, or
// the client secret, wherever the client says.
type sso struct {
	idpKey       []byte // signs id tokens
	appKey       []byte // signs session cookies
	issuer       string // the IdP's base URL; its tokens carry it as iss
	clientID     string
	clientSecret string

	mu    sync.Mutex
	codes map[string]grant // authorization code -> what it grants
}

// grant is what an authorization code stands for: who signed in, and the
// nonce the application asked the token to carry.
type grant struct {
	user, nonce string
}

// sessionTTL is how long a session lasts, in the cookie and in its signed
// value alike.
const sessionTTL = 12 * time.Hour

func newSSO(issuer string) *sso {
	return &sso{
		idpKey:       randomKey(),
		appKey:       randomKey(),
		issuer:       issuer,
		clientID:     "tasklist",
		clientSecret: "tasklist-secret",
		codes:        map[string]grant{},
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
	nonce := r.URL.Query().Get("nonce")
	if user == "" || redirectURI == "" || state == "" || nonce == "" {
		http.Error(w, "missing login_hint, redirect_uri, state or nonce", http.StatusBadRequest)
		return
	}

	back, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	code := randomHex()
	s.mu.Lock()
	s.codes[code] = grant{user: user, nonce: nonce}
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
	g, ok := s.codes[code]
	delete(s.codes, code) // codes are single use
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown or used code", http.StatusBadRequest)
		return
	}

	payload, err := json.Marshal(map[string]any{
		"iss":   s.issuer,
		"aud":   s.clientID,
		"sub":   g.user,
		"nonce": g.nonce,
		"iat":   time.Now().Unix(),
		"exp":   time.Now().Add(time.Hour).Unix(),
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

// verifyIDToken checks the id token's signature, its issuer, that it was
// issued to this client, that it carries the nonce this sign-in asked for
// — so a token minted for another sign-in cannot be replayed into this
// one — and its expiry, and returns the subject: the identity the IdP
// vouches for.
func (s *sso) verifyIDToken(token, nonce string) (string, error) {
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
		Iss   string `json:"iss"`
		Aud   string `json:"aud"`
		Sub   string `json:"sub"`
		Nonce string `json:"nonce"`
		Exp   int64  `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("id token claims: %w", err)
	}
	switch {
	case claims.Iss != s.issuer:
		return "", fmt.Errorf("id token issued by %q, want %q", claims.Iss, s.issuer)
	case claims.Aud != s.clientID:
		return "", fmt.Errorf("id token issued to %q, want %q", claims.Aud, s.clientID)
	case nonce == "" || !hmac.Equal([]byte(claims.Nonce), []byte(nonce)):
		return "", fmt.Errorf("id token nonce mismatch")
	case time.Now().Unix() >= claims.Exp:
		return "", fmt.Errorf("id token expired")
	case claims.Sub == "":
		return "", fmt.Errorf("id token has no subject")
	}
	return claims.Sub, nil
}

// ---- application side of the handshake ----

// sessionCookie is the signed session minted after a successful callback.
// The signature is over the username and the session's expiry with the
// application's key: a client cannot forge, edit or extend a session by
// editing the cookie. In production the value would typically be an opaque
// session id into a store instead.
func (s *sso) sessionCookie(user string, secure bool) *http.Cookie {
	payload := user + "|" + strconv.FormatInt(time.Now().Add(sessionTTL).Unix(), 10)
	value := payload + "." + base64.RawURLEncoding.EncodeToString(s.sign(payload))
	return &http.Cookie{
		Name: sessionCookieName, Value: value, Path: "/",
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode, MaxAge: int(sessionTTL.Seconds()),
	}
}

// sessionUser verifies the session cookie's signature and expiry. The
// value is split at its last dot and its last bar: a username may hold
// either, the signature and the expiry never do.
func (s *sso) sessionUser(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return "", false
	}
	dot := strings.LastIndexByte(c.Value, '.')
	if dot < 0 {
		return "", false
	}
	payload, sigB64 := c.Value[:dot], c.Value[dot+1:]
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || !hmac.Equal(sig, s.sign(payload)) {
		return "", false
	}
	bar := strings.LastIndexByte(payload, '|')
	if bar <= 0 {
		return "", false
	}
	exp, err := strconv.ParseInt(payload[bar+1:], 10, 64)
	if err != nil || time.Now().Unix() >= exp {
		return "", false
	}
	return payload[:bar], true
}

// sign is the application's signature over a session's value.
func (s *sso) sign(payload string) []byte {
	mac := hmac.New(sha256.New, s.appKey)
	mac.Write([]byte(payload))
	return mac.Sum(nil)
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
