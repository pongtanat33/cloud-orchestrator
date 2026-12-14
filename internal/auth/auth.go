// Package auth verifies the access tokens Keycloak issues to users.
//
// Tokens are checked against the realm's public keys, downloaded from its JWKS
// endpoint and cached. A token is accepted when it was issued by the realm,
// has not expired, and was issued to this application: its "azp" is the
// frontend's client id, or its "aud" contains the configured audience.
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
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// refreshEvery limits how often an unknown key id triggers a key download.
const refreshEvery = time.Minute

// User is a verified caller.
type User struct {
	// ID is the Keycloak user id (the token's "sub"), a UUID.
	ID      string
	Email   string
	Expires time.Time
}

// Keycloak user ids are UUIDs; the database stores them as uuid.
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Verifier checks access tokens of one Keycloak realm.
type Verifier struct {
	parser   *jwt.Parser
	clientID string
	audience string

	jwksURL string
	http    *http.Client
	mu      sync.Mutex
	keys    map[string]any
	fetched time.Time
}

// New returns a verifier for the realm at issuer, such as
// https://auth.example.com/realms/aiwidget. clientID is the frontend's client;
// audience, when set, is also accepted in "aud" (for tokens with an audience
// mapper).
func New(issuer, clientID, audience string) *Verifier {
	return &Verifier{
		parser: jwt.NewParser(jwt.WithValidMethods([]string{"RS256", "RS384", "RS512", "PS256", "ES256"}),
			jwt.WithIssuer(issuer), jwt.WithExpirationRequired(), jwt.WithLeeway(5*time.Second)),
		clientID: clientID,
		audience: audience,
		jwksURL:  issuer + "/protocol/openid-connect/certs",
		http:     &http.Client{Timeout: 10 * time.Second},
	}
}

type claims struct {
	jwt.RegisteredClaims
	AuthorizedParty string `json:"azp"`
	Type            string `json:"typ"`
	Email           string `json:"email"`
}

// Verify checks token and returns its user.
func (v *Verifier) Verify(ctx context.Context, token string) (User, error) {
	var c claims
	_, err := v.parser.ParseWithClaims(token, &c, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return v.key(ctx, kid)
	})
	if err != nil {
		return User{}, err
	}
	// ID and refresh tokens are signed by the same keys.
	if c.Type != "" && c.Type != "Bearer" {
		return User{}, fmt.Errorf("token type %q is not an access token", c.Type)
	}
	if c.AuthorizedParty != v.clientID && (v.audience == "" || !slices.Contains(c.Audience, v.audience)) {
		return User{}, errors.New("token was issued to another client")
	}
	if !uuidPattern.MatchString(c.Subject) {
		return User{}, errors.New("token subject is not a Keycloak user id")
	}
	return User{ID: c.Subject, Email: c.Email, Expires: c.ExpiresAt.Time}, nil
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
		Keys []struct{ Kid, Kty, Crv, Use, X, Y, N, E string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, err
	}
	keys := map[string]any{}
	for _, k := range set.Keys {
		// Keycloak also publishes encryption keys ("use": "enc").
		if k.Use != "" && k.Use != "sig" {
			continue
		}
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
