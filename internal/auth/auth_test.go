package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func claims(iss, aud string, ttl time.Duration) jwt.RegisteredClaims {
	return jwt.RegisteredClaims{Subject: "u1", Issuer: iss + "/auth/v1", Audience: jwt.ClaimStrings{aud},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(ttl))}
}

func sign(t *testing.T, m jwt.SigningMethod, kid string, key any, c jwt.Claims) string {
	t.Helper()
	tok := jwt.NewWithClaims(m, c)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerifyAsymmetric(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	b64 := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
	downloads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads++
		if r.URL.Path != "/auth/v1/.well-known/jwks.json" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{
			"kid": "k1", "kty": "EC", "crv": "P-256", "alg": "ES256",
			"x": b64(key.X.FillBytes(make([]byte, 32))), "y": b64(key.Y.FillBytes(make([]byte, 32))),
		}}})
	}))
	defer srv.Close()
	v := New(srv.URL, "")
	good := claims(srv.URL, "authenticated", time.Hour)

	u, err := v.Verify(context.Background(), sign(t, jwt.SigningMethodES256, "k1", key, good))
	if err != nil || u.ID != "u1" || u.Expires.Before(time.Now()) {
		t.Fatalf("valid token: %+v, %v", u, err)
	}
	noSubject := good
	noSubject.Subject = ""
	noExpiry := good
	noExpiry.ExpiresAt = nil
	for name, tok := range map[string]string{
		"wrong key":      sign(t, jwt.SigningMethodES256, "k1", other, good),
		"unknown kid":    sign(t, jwt.SigningMethodES256, "k2", key, good),
		"expired":        sign(t, jwt.SigningMethodES256, "k1", key, claims(srv.URL, "authenticated", -time.Hour)),
		"other project":  sign(t, jwt.SigningMethodES256, "k1", key, claims("https://evil.example", "authenticated", time.Hour)),
		"other audience": sign(t, jwt.SigningMethodES256, "k1", key, claims(srv.URL, "anon", time.Hour)),
		"no subject":     sign(t, jwt.SigningMethodES256, "k1", key, noSubject),
		"no expiry":      sign(t, jwt.SigningMethodES256, "k1", key, noExpiry),
		"HS256":          sign(t, jwt.SigningMethodHS256, "k1", []byte("k1"), good),
		"alg none":       sign(t, jwt.SigningMethodNone, "k1", jwt.UnsafeAllowNoneSignatureType, good),
		"garbage":        "x.y.z",
	} {
		if _, err := v.Verify(context.Background(), tok); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if downloads != 1 {
		t.Errorf("keys downloaded %d times", downloads)
	}
}

func TestVerifyLegacySecret(t *testing.T) {
	v := New("https://p.supabase.co", "secret")
	c := claims("https://p.supabase.co", "authenticated", time.Hour)
	if _, err := v.Verify(context.Background(), sign(t, jwt.SigningMethodHS256, "", []byte("secret"), c)); err != nil {
		t.Error(err)
	}
	if _, err := v.Verify(context.Background(), sign(t, jwt.SigningMethodHS256, "", []byte("guess"), c)); err == nil {
		t.Error("wrong secret was accepted")
	}
}
