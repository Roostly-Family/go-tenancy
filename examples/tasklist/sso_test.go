package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// token mints an id token with the IdP's key, as idpToken does, with the
// claims given.
func token(s *sso, claims map[string]any) string {
	payload, _ := json.Marshal(claims)
	mac := hmac.New(sha256.New, s.idpKey)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// TestVerifyIDToken: a token is accepted only from the configured issuer,
// for this client, with the nonce this sign-in asked for, unexpired.
func TestVerifyIDToken(t *testing.T) {
	s := newSSO("https://idp.example")
	good := func() map[string]any {
		return map[string]any{"iss": "https://idp.example", "aud": "tasklist", "sub": "alice", "nonce": "n1", "exp": time.Now().Add(time.Hour).Unix()}
	}
	if user, err := s.verifyIDToken(token(s, good()), "n1"); err != nil || user != "alice" {
		t.Fatalf("a good token: %q, %v", user, err)
	}
	for name, change := range map[string]func(map[string]any){
		"another issuer": func(c map[string]any) { c["iss"] = "https://evil.example" },
		"another client": func(c map[string]any) { c["aud"] = "other" },
		"another nonce":  func(c map[string]any) { c["nonce"] = "n2" },
		"expired":        func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
		"no subject":     func(c map[string]any) { c["sub"] = "" },
	} {
		claims := good()
		change(claims)
		if _, err := s.verifyIDToken(token(s, claims), "n1"); err == nil {
			t.Fatalf("%s: the token was accepted", name)
		}
	}
	if _, err := s.verifyIDToken(token(s, good()), ""); err == nil {
		t.Fatal("a token was accepted with no nonce to match")
	}
}

// TestSessionCookie: a session round-trips for a username with dots and
// bars in it, and an edited, re-signed-elsewhere or expired one does not
// authenticate.
func TestSessionCookie(t *testing.T) {
	s := newSSO("http://localhost")
	read := func(value string) (string, bool) {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: value})
		return s.sessionUser(r)
	}

	for _, user := range []string{"alice", "a.b.c", "x|y"} {
		c := s.sessionCookie(user, true)
		if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge <= 0 {
			t.Fatalf("session cookie flags %+v", c)
		}
		if got, ok := read(c.Value); !ok || got != user {
			t.Fatalf("session for %q reads as %q, %v", user, got, ok)
		}
	}

	value := s.sessionCookie("bob", false).Value
	if _, ok := read(strings.Replace(value, "bob", "eve", 1)); ok {
		t.Fatal("an edited session authenticated")
	}
	if _, ok := read(newSSO("http://localhost").sessionCookie("bob", false).Value); ok {
		t.Fatal("a session signed with another key authenticated")
	}
	expired := "bob|" + strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	if _, ok := read(expired + "." + base64.RawURLEncoding.EncodeToString(s.sign(expired))); ok {
		t.Fatal("an expired session authenticated")
	}
}
