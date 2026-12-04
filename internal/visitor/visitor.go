// Package visitor issues and verifies the session tokens of anonymous website
// visitors who chat through the embeddable widget. They are signed by the
// orchestrator, not by Supabase, so they can never pass as a user's token.
package visitor

import (
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	issuer   = "cloud-orchestrator"
	audience = "widget-visitor"
)

// Session is a verified visitor.
type Session struct {
	VisitorID string
	TenantID  string
	// Origin is the website the session was issued to. Requests must come
	// from it.
	Origin  string
	Expires time.Time
}

type claims struct {
	Tenant string `json:"tid"`
	Origin string `json:"org"`
	jwt.RegisteredClaims
}

// Issuer signs and checks visitor tokens with one secret.
type Issuer struct {
	secret []byte
	ttl    time.Duration
	parser *jwt.Parser
	now    func() time.Time
}

// NewIssuer returns an issuer. A secret shorter than 32 bytes is refused.
func NewIssuer(secret []byte, ttl time.Duration) (*Issuer, error) {
	if len(secret) < 32 {
		return nil, errors.New("the visitor token secret must have at least 32 bytes")
	}
	return &Issuer{
		secret: secret, ttl: ttl, now: time.Now,
		parser: jwt.NewParser(jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(issuer),
			jwt.WithAudience(audience), jwt.WithExpirationRequired(), jwt.WithLeeway(5*time.Second)),
	}, nil
}

// RandomSecret returns a new secret. Tokens signed with it stop working when
// the process restarts.
func RandomSecret() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

// NewVisitorID returns a random UUID.
func NewVisitorID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Issue signs a token for a visitor.
func (i *Issuer) Issue(s Session) (string, Session, error) {
	now := i.now()
	s.Expires = now.Add(i.ttl).Truncate(time.Second)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		Tenant: s.TenantID, Origin: s.Origin,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: issuer, Audience: jwt.ClaimStrings{audience}, Subject: s.VisitorID,
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(s.Expires),
		},
	}).SignedString(i.secret)
	return token, s, err
}

// Verify checks a token. With allowExpired, a token that is otherwise valid is
// accepted after it expired, so that a returning visitor keeps their id.
func (i *Issuer) Verify(token string, allowExpired bool) (Session, error) {
	var c claims
	_, err := i.parser.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return i.secret, nil })
	if err != nil && !(allowExpired && errors.Is(err, jwt.ErrTokenExpired) && onlyExpired(err)) {
		return Session{}, err
	}
	if c.Subject == "" || c.Tenant == "" || c.ExpiresAt == nil {
		return Session{}, errors.New("token is missing claims")
	}
	return Session{VisitorID: c.Subject, TenantID: c.Tenant, Origin: c.Origin, Expires: c.ExpiresAt.Time}, nil
}

// onlyExpired reports whether expiry is the token's only problem: the
// signature, issuer and audience were all fine.
func onlyExpired(err error) bool {
	for _, other := range []error{jwt.ErrTokenSignatureInvalid, jwt.ErrTokenMalformed, jwt.ErrTokenUnverifiable,
		jwt.ErrTokenInvalidIssuer, jwt.ErrTokenInvalidAudience, jwt.ErrTokenNotValidYet, jwt.ErrTokenUsedBeforeIssued} {
		if errors.Is(err, other) {
			return false
		}
	}
	return true
}
