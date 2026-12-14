package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const userID = "0f8fad5b-d9cb-469f-a165-70867728950e"

func realm(t *testing.T) (*rsa.PrivateKey, *httptest.Server) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/realms/test/protocol/openid-connect/certs") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{
			{"kid": "enc", "kty": "RSA", "use": "enc", "n": enc(key.N.Bytes()), "e": "AQAB"},
			{"kid": "k1", "kty": "RSA", "use": "sig", "n": enc(key.N.Bytes()), "e": enc(big.NewInt(int64(key.E)).Bytes())},
		}})
	}))
	t.Cleanup(srv.Close)
	return key, srv
}

func sign(t *testing.T, key *rsa.PrivateKey, kid string, c jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerify(t *testing.T) {
	key, srv := realm(t)
	issuer := srv.URL + "/realms/test"
	v := New(issuer, "frontend", "orchestrator")
	base := func() jwt.MapClaims {
		return jwt.MapClaims{"iss": issuer, "sub": userID, "azp": "frontend", "aud": "account", "typ": "Bearer",
			"email": "a@example.com", "exp": time.Now().Add(time.Minute).Unix()}
	}
	with := func(k string, val any) jwt.MapClaims { c := base(); c[k] = val; return c }

	u, err := v.Verify(context.Background(), sign(t, key, "k1", base()))
	if err != nil || u.ID != userID || u.Email != "a@example.com" {
		t.Fatalf("valid token: %+v %v", u, err)
	}
	if _, err := v.Verify(context.Background(), sign(t, key, "k1", withAud(with("azp", "other"), "orchestrator"))); err != nil {
		t.Fatalf("audience mapper token rejected: %v", err)
	}

	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	bad := map[string]string{
		"other client":   sign(t, key, "k1", with("azp", "other")),
		"other issuer":   sign(t, key, "k1", with("iss", srv.URL+"/realms/evil")),
		"expired":        sign(t, key, "k1", with("exp", time.Now().Add(-time.Minute).Unix())),
		"id token":       sign(t, key, "k1", with("typ", "ID")),
		"refresh token":  sign(t, key, "k1", with("typ", "Refresh")),
		"non-uuid sub":   sign(t, key, "k1", with("sub", "f:123:alice")),
		"enc key id":     sign(t, key, "enc", base()),
		"wrong key":      sign(t, other, "k1", base()),
		"unknown key id": sign(t, key, "k2", base()),
	}
	for name, tok := range bad {
		if _, err := v.Verify(context.Background(), tok); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, base())
	hs.Header["kid"] = "k1"
	s, _ := hs.SignedString([]byte("secret"))
	if _, err := v.Verify(context.Background(), s); err == nil {
		t.Error("HS256 accepted")
	}
}

func withAud(c jwt.MapClaims, a string) jwt.MapClaims { c["aud"] = []string{"account", a}; return c }
