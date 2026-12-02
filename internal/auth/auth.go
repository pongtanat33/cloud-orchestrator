// Package auth verifies the access tokens Supabase Auth issues to users.
package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// refreshEvery limits how often an unknown key id triggers a key download.
const refreshEvery = time.Minute

// User is a verified caller.
type User struct {
	ID      string
	Expires time.Time
}

// Verifier checks access tokens of one Supabase project.
type Verifier struct {
	parser *jwt.Parser
	secret []byte // legacy HS256 projects only

	jwksURL string
	http    *http.Client
	mu      sync.Mutex
	keys    map[string]any
	fetched time.Time
}

// New returns a verifier for the project at supabaseURL. With a legacy secret
// only HS256 is accepted, otherwise only the project's asymmetric keys.
func New(supabaseURL, legacySecret string) *Verifier {
	methods := []string{"ES256", "RS256"}
	if legacySecret != "" {
		methods = []string{"HS256"}
	}
	return &Verifier{
		parser: jwt.NewParser(jwt.WithValidMethods(methods), jwt.WithIssuer(supabaseURL+"/auth/v1"),
			jwt.WithAudience("authenticated"), jwt.WithExpirationRequired(), jwt.WithLeeway(5*time.Second)),
		secret:  []byte(legacySecret),
		jwksURL: supabaseURL + "/auth/v1/.well-known/jwks.json",
		http:    &http.Client{Timeout: 10 * time.Second},
	}
}

// Verify checks token and returns its user.
func (v *Verifier) Verify(ctx context.Context, token string) (User, error) {
	var claims jwt.RegisteredClaims
	_, err := v.parser.ParseWithClaims(token, &claims, func(t *jwt.Token) (any, error) {
		if len(v.secret) > 0 {
			return v.secret, nil
		}
		kid, _ := t.Header["kid"].(string)
		return v.key(ctx, kid)
	})
	if err != nil {
		return User{}, err
	}
	if claims.Subject == "" {
		return User{}, errors.New("token has no subject")
	}
	return User{ID: claims.Subject, Expires: claims.ExpiresAt.Time}, nil
}

func (v *Verifier) key(ctx context.Context, kid string) (any, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	if time.Since(v.fetched) < refreshEvery {
		return nil, errors.New("unknown signing key")
	}
	// One caller hanging up must not fail the download for everyone waiting.
	keys, err := v.download(context.WithoutCancel(ctx))
	if err != nil {
		// Retry soon, but do not let every bad token start a download.
		v.fetched = time.Now().Add(5*time.Second - refreshEvery)
		return nil, fmt.Errorf("download signing keys: %w", err)
	}
	v.keys, v.fetched = keys, time.Now()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, errors.New("unknown signing key")
}

func (v *Verifier) download(ctx context.Context) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct{ Kid, Kty, Crv, X, Y, N, E string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, err
	}
	keys := map[string]any{}
	for _, k := range set.Keys {
		switch {
		case k.Kty == "EC" && k.Crv == "P-256":
			x, y := number(k.X), number(k.Y)
			if elliptic.P256().IsOnCurve(x, y) {
				keys[k.Kid] = &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
			}
		case k.Kty == "RSA":
			n, e := number(k.N), number(k.E)
			if n.BitLen() >= 2048 && e.IsInt64() && e.Int64() > 1 && e.Int64() < 1<<31 {
				keys[k.Kid] = &rsa.PublicKey{N: n, E: int(e.Int64())}
			}
		}
	}
	return keys, nil
}

// number decodes a base64url integer; invalid input gives 0, which the callers
// reject.
func number(s string) *big.Int {
	b, _ := base64.RawURLEncoding.DecodeString(s)
	return new(big.Int).SetBytes(b)
}
