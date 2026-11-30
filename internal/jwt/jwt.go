// Package jwt implements a minimal, security-hardened JWT signer and verifier
// supporting only HS256 and EdDSA.
package jwt

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	AlgHS256 = "HS256"
	AlgEdDSA = "EdDSA"
)

var (
	ErrInvalidToken      = errors.New("jwt: invalid token")
	ErrInvalidAlgorithm  = errors.New("jwt: invalid algorithm")
	ErrInvalidType       = errors.New("jwt: invalid token type")
	ErrInvalidSignature  = errors.New("jwt: invalid signature")
	ErrMissingExpiration = errors.New("jwt: missing expiration")
	ErrTokenExpired      = errors.New("jwt: token expired")
	ErrTokenNotYetValid  = errors.New("jwt: token not yet valid")
	ErrInvalidIssuer     = errors.New("jwt: invalid issuer")
	ErrInvalidAudience   = errors.New("jwt: invalid audience")
)

var b64Strict = base64.RawURLEncoding.Strict()

// Header represents the JWS protected header fields used by this package.
type Header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid,omitempty"`
}

// SignOptions optionally customizes JWS header fields when signing.
type SignOptions struct {
	// Typ overrides the "typ" header. Defaults to "JWT" if empty.
	Typ string
	// Kid sets the optional "kid" header.
	Kid string
}

// NumericDate represents a JSON numeric date value (seconds since Unix epoch,
// RFC 7519 Section 2).
type NumericDate struct {
	time.Time
}

// NewNumericDate returns a NumericDate truncated to whole seconds.
func NewNumericDate(t time.Time) *NumericDate {
	return &NumericDate{Time: t.Truncate(time.Second)}
}

// MarshalJSON encodes d as a Unix timestamp integer.
func (d NumericDate) MarshalJSON() ([]byte, error) {
	return strconv.AppendInt(nil, d.Unix(), 10), nil
}

// UnmarshalJSON decodes a JSON number (integer or fractional seconds since
// epoch) into d.
func (d *NumericDate) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" {
		return nil
	}
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil {
		d.Time = time.Unix(sec, 0).UTC()
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("%w: invalid numeric date", ErrInvalidToken)
	}
	sec, frac := math.Modf(f)
	d.Time = time.Unix(int64(sec), int64(math.Round(frac*1e9))).UTC()
	return nil
}

// ClaimStrings represents a JWT claim that may be serialized as either a
// single string or an array of strings (RFC 7519 Section 4.1.3).
type ClaimStrings []string

// MarshalJSON encodes s as a JSON array of strings.
func (s ClaimStrings) MarshalJSON() ([]byte, error) {
	return json.Marshal([]string(s))
}

// UnmarshalJSON accepts either a JSON string or an array of strings.
func (s *ClaimStrings) UnmarshalJSON(b []byte) error {
	if strings.TrimSpace(string(b)) == "null" {
		*s = nil
		return nil
	}
	var single string
	if err := json.Unmarshal(b, &single); err == nil {
		*s = ClaimStrings{single}
		return nil
	}
	var multi []string
	if err := json.Unmarshal(b, &multi); err != nil {
		return err
	}
	*s = ClaimStrings(multi)
	return nil
}

// Claims is implemented by any struct embedding RegisteredClaims.
type Claims interface {
	registeredClaims() *RegisteredClaims
}

// RegisteredClaims holds standard RFC 7519 registered JWT claims.
type RegisteredClaims struct {
	Issuer    string       `json:"iss,omitempty"`
	Subject   string       `json:"sub,omitempty"`
	Audience  ClaimStrings `json:"aud,omitempty"`
	ExpiresAt *NumericDate `json:"exp,omitempty"`
	NotBefore *NumericDate `json:"nbf,omitempty"`
	IssuedAt  *NumericDate `json:"iat,omitempty"`
	ID        string       `json:"jti,omitempty"`
}

func (r *RegisteredClaims) registeredClaims() *RegisteredClaims { return r }

// VerifyOptions configures JWT verification.
type VerifyOptions struct {
	// Alg is required and must be AlgHS256 or AlgEdDSA.
	Alg string
	// Typ, if non-empty, requires the JWT "typ" header to match exactly.
	Typ string
	// Issuer, if non-empty, requires the "iss" claim to match exactly.
	Issuer string
	// Audience, if non-empty, requires the "aud" claim to contain it.
	Audience string
	// Leeway is optional clock-skew tolerance applied to exp and nbf checks.
	Leeway time.Duration
	// Now overrides time.Now when non-nil (for testing).
	Now func() time.Time
	// Keys is a static list of candidate verification keys ([]byte for HS256,
	// ed25519.PublicKey for EdDSA). Ignored if KeyFunc is non-nil.
	Keys []any
	// KeyFunc dynamically selects candidate verification keys after decoding
	// the header and payload. Signature verification runs immediately after
	// KeyFunc returns.
	KeyFunc func(Header) ([]any, error)
}

// SignHS256 signs claims as a compact JWT using HMAC-SHA256.
func SignHS256(claims any, key []byte, opts ...SignOptions) (string, error) {
	if len(key) == 0 {
		return "", errors.New("jwt: empty HS256 key")
	}
	signingInput, err := encodeSigningInput(AlgHS256, claims, opts...)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig, nil
}

// SignEdDSA signs claims as a compact JWT using Ed25519.
func SignEdDSA(claims any, key ed25519.PrivateKey, opts ...SignOptions) (string, error) {
	if len(key) != ed25519.PrivateKeySize {
		return "", errors.New("jwt: invalid Ed25519 private key")
	}
	signingInput, err := encodeSigningInput(AlgEdDSA, claims, opts...)
	if err != nil {
		return "", err
	}
	sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(signingInput)))
	return signingInput + "." + sig, nil
}

func encodeSigningInput(alg string, claims any, opts ...SignOptions) (string, error) {
	hdr := Header{Alg: alg, Typ: "JWT"}
	if len(opts) > 0 {
		if opts[0].Typ != "" {
			hdr.Typ = opts[0].Typ
		}
		hdr.Kid = opts[0].Kid
	}
	hdrJSON, err := json.Marshal(hdr)
	if err != nil {
		return "", err
	}
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(hdrJSON) + "." +
		base64.RawURLEncoding.EncodeToString(payloadJSON), nil
}

// ParseHeader decodes the unverified JWS header from a compact JWT.
func ParseHeader(raw string) (Header, error) {
	hdrB64, _, _, err := splitToken(raw)
	if err != nil {
		return Header{}, err
	}
	hdrJSON, err := b64Strict.DecodeString(hdrB64)
	if err != nil {
		return Header{}, fmt.Errorf("%w: header base64: %v", ErrInvalidToken, err)
	}
	var hdr Header
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		return Header{}, fmt.Errorf("%w: header json: %v", ErrInvalidToken, err)
	}
	return hdr, nil
}

// Verify checks raw's structure, algorithm, optional typ header, signature,
// and standard claims (exp required, optional nbf, iss, aud), populating claims.
func Verify(raw string, claims Claims, opts VerifyOptions) error {
	if opts.Alg != AlgHS256 && opts.Alg != AlgEdDSA {
		return fmt.Errorf("%w: %q", ErrInvalidAlgorithm, opts.Alg)
	}
	if claims == nil {
		return fmt.Errorf("%w: nil claims", ErrInvalidToken)
	}

	hdrB64, payloadB64, sigB64, err := splitToken(raw)
	if err != nil {
		return err
	}

	hdrJSON, err := b64Strict.DecodeString(hdrB64)
	if err != nil {
		return fmt.Errorf("%w: header base64: %v", ErrInvalidToken, err)
	}
	var hdr Header
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		return fmt.Errorf("%w: header json: %v", ErrInvalidToken, err)
	}
	if hdr.Alg != opts.Alg {
		return fmt.Errorf("%w: got %q, want %q", ErrInvalidAlgorithm, hdr.Alg, opts.Alg)
	}
	if opts.Typ != "" && hdr.Typ != opts.Typ {
		return fmt.Errorf("%w: got %q, want %q", ErrInvalidType, hdr.Typ, opts.Typ)
	}

	payloadJSON, err := b64Strict.DecodeString(payloadB64)
	if err != nil {
		return fmt.Errorf("%w: payload base64: %v", ErrInvalidToken, err)
	}
	if err := json.Unmarshal(payloadJSON, claims); err != nil {
		return fmt.Errorf("%w: payload json: %v", ErrInvalidToken, err)
	}

	sig, err := b64Strict.DecodeString(sigB64)
	if err != nil {
		return fmt.Errorf("%w: signature base64: %v", ErrInvalidToken, err)
	}

	keys := opts.Keys
	if opts.KeyFunc != nil {
		keys, err = opts.KeyFunc(hdr)
		if err != nil {
			return err
		}
	}
	if len(keys) == 0 {
		return ErrInvalidSignature
	}

	signingInput := []byte(raw[:len(hdrB64)+1+len(payloadB64)])
	if !verifyAnyKey(opts.Alg, signingInput, sig, keys) {
		return ErrInvalidSignature
	}

	return validateRegistered(claims.registeredClaims(), opts)
}

func splitToken(raw string) (hdr, payload, sig string, err error) {
	dot1 := strings.IndexByte(raw, '.')
	if dot1 <= 0 {
		return "", "", "", ErrInvalidToken
	}
	rest := raw[dot1+1:]
	dot2 := strings.IndexByte(rest, '.')
	if dot2 <= 0 {
		return "", "", "", ErrInvalidToken
	}
	sig = rest[dot2+1:]
	if sig == "" || strings.IndexByte(sig, '.') >= 0 {
		return "", "", "", ErrInvalidToken
	}
	return raw[:dot1], rest[:dot2], sig, nil
}

func verifyAnyKey(alg string, signingInput, sig []byte, keys []any) bool {
	for _, k := range keys {
		switch alg {
		case AlgHS256:
			secret, ok := k.([]byte)
			if !ok || len(secret) == 0 {
				continue
			}
			mac := hmac.New(sha256.New, secret)
			mac.Write(signingInput)
			if subtle.ConstantTimeCompare(mac.Sum(nil), sig) == 1 {
				return true
			}
		case AlgEdDSA:
			pub, ok := k.(ed25519.PublicKey)
			if !ok || len(pub) != ed25519.PublicKeySize {
				continue
			}
			if len(sig) == ed25519.SignatureSize && ed25519.Verify(pub, signingInput, sig) {
				return true
			}
		}
	}
	return false
}

func validateRegistered(rc *RegisteredClaims, opts VerifyOptions) error {
	now := time.Now()
	if opts.Now != nil {
		now = opts.Now()
	}

	if rc.ExpiresAt == nil {
		return ErrMissingExpiration
	}
	if !now.Before(rc.ExpiresAt.Add(opts.Leeway)) {
		return ErrTokenExpired
	}
	if rc.NotBefore != nil && now.Add(opts.Leeway).Before(rc.NotBefore.Time) {
		return ErrTokenNotYetValid
	}
	if opts.Issuer != "" && subtle.ConstantTimeCompare([]byte(rc.Issuer), []byte(opts.Issuer)) != 1 {
		return ErrInvalidIssuer
	}
	if opts.Audience != "" {
		found := false
		for _, a := range rc.Audience {
			if subtle.ConstantTimeCompare([]byte(a), []byte(opts.Audience)) == 1 {
				found = true
				break
			}
		}
		if !found {
			return ErrInvalidAudience
		}
	}
	return nil
}
