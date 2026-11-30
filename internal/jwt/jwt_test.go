package jwt

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type testClaims struct {
	Role string `json:"role,omitempty"`
	RegisteredClaims
}

func TestHS256RoundTrip(t *testing.T) {
	key := []byte("super-secret-hs256-key")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	in := testClaims{
		Role: "member",
		RegisteredClaims: RegisteredClaims{
			Issuer:    "steki-bot",
			Subject:   "user-1",
			Audience:  ClaimStrings{"web", "api"},
			ID:        "jti-1",
			IssuedAt:  NewNumericDate(now),
			ExpiresAt: NewNumericDate(now.Add(time.Hour)),
		},
	}

	raw, err := SignHS256(in, key)
	if err != nil {
		t.Fatalf("SignHS256: %v", err)
	}

	hdr, err := ParseHeader(raw)
	if err != nil {
		t.Fatalf("ParseHeader: %v", err)
	}
	if hdr.Alg != AlgHS256 || hdr.Typ != "JWT" || hdr.Kid != "" {
		t.Fatalf("header = %+v", hdr)
	}

	var out testClaims
	err = Verify(raw, &out, VerifyOptions{
		Alg:      AlgHS256,
		Typ:      "JWT",
		Issuer:   "steki-bot",
		Audience: "api",
		Now:      func() time.Time { return now.Add(30 * time.Minute) },
		Keys:     []any{key},
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if out.Role != "member" || out.Subject != "user-1" || out.ID != "jti-1" {
		t.Fatalf("claims = %+v", out)
	}
}

func TestEdDSARoundTripWithHeaders(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	in := testClaims{
		RegisteredClaims: RegisteredClaims{
			Issuer:    "https://mcp.example",
			Subject:   "u42",
			Audience:  ClaimStrings{"https://mcp.example/mcp"},
			ExpiresAt: NewNumericDate(now.Add(10 * time.Minute)),
		},
	}

	raw, err := SignEdDSA(in, priv, SignOptions{Typ: "at+jwt", Kid: "kid-123"})
	if err != nil {
		t.Fatalf("SignEdDSA: %v", err)
	}

	hdr, err := ParseHeader(raw)
	if err != nil {
		t.Fatalf("ParseHeader: %v", err)
	}
	if hdr.Alg != AlgEdDSA || hdr.Typ != "at+jwt" || hdr.Kid != "kid-123" {
		t.Fatalf("header = %+v", hdr)
	}

	var out testClaims
	err = Verify(raw, &out, VerifyOptions{
		Alg:      AlgEdDSA,
		Typ:      "at+jwt",
		Issuer:   "https://mcp.example",
		Audience: "https://mcp.example/mcp",
		Now:      func() time.Time { return now },
		Keys:     []any{pub},
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if out.Subject != "u42" {
		t.Fatalf("subject = %q", out.Subject)
	}
}

func TestRejectsAlgNoneAndAlgConfusion(t *testing.T) {
	key := []byte("secret-key")
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	claims := testClaims{RegisteredClaims: RegisteredClaims{
		Issuer:    "iss",
		ExpiresAt: NewNumericDate(now.Add(time.Hour)),
	}}

	// Unsigned alg=none token with empty signature.
	hNone := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	pBytes, _ := json.Marshal(claims)
	pB64 := base64.RawURLEncoding.EncodeToString(pBytes)
	noneTok := hNone + "." + pB64 + "."
	if err := Verify(noneTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Now: func() time.Time { return now }}); err == nil {
		t.Error("accepted alg=none token with empty signature")
	}

	// alg=none with non-empty bogus signature.
	noneTok2 := hNone + "." + pB64 + ".AAAA"
	if err := Verify(noneTok2, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Now: func() time.Time { return now }}); !errors.Is(err, ErrInvalidAlgorithm) {
		t.Errorf("alg=none err = %v, want ErrInvalidAlgorithm", err)
	}

	// Caller passing Alg="none" in VerifyOptions is rejected.
	if err := Verify(noneTok2, &testClaims{}, VerifyOptions{Alg: "none", Keys: []any{key}}); !errors.Is(err, ErrInvalidAlgorithm) {
		t.Errorf("opts Alg=none err = %v, want ErrInvalidAlgorithm", err)
	}

	// Algorithm confusion: HS256 token presented to EdDSA verifier (even with pub bytes).
	hsTok, err := SignHS256(claims, pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(hsTok, &testClaims{}, VerifyOptions{Alg: AlgEdDSA, Keys: []any{pub}, Now: func() time.Time { return now }}); !errors.Is(err, ErrInvalidAlgorithm) {
		t.Errorf("HS256->EdDSA err = %v, want ErrInvalidAlgorithm", err)
	}

	// EdDSA token presented to HS256 verifier.
	edTok, err := SignEdDSA(claims, priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(edTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Now: func() time.Time { return now }}); !errors.Is(err, ErrInvalidAlgorithm) {
		t.Errorf("EdDSA->HS256 err = %v, want ErrInvalidAlgorithm", err)
	}
}

func TestValidationChecks(t *testing.T) {
	key := []byte("secret-key")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fixedNow := func() time.Time { return now }

	// Missing exp is always rejected.
	noExp, _ := SignHS256(testClaims{RegisteredClaims: RegisteredClaims{Issuer: "iss"}}, key)
	if err := Verify(noExp, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Now: fixedNow}); !errors.Is(err, ErrMissingExpiration) {
		t.Errorf("missing exp err = %v, want ErrMissingExpiration", err)
	}

	// Expired token without leeway is rejected; with leeway is accepted.
	expTok, _ := SignHS256(testClaims{RegisteredClaims: RegisteredClaims{
		Issuer:    "iss",
		Audience:  ClaimStrings{"aud1"},
		ExpiresAt: NewNumericDate(now.Add(-3 * time.Second)),
	}}, key)
	if err := Verify(expTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Now: fixedNow}); !errors.Is(err, ErrTokenExpired) {
		t.Errorf("expired err = %v, want ErrTokenExpired", err)
	}
	if err := Verify(expTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Leeway: 5 * time.Second, Now: fixedNow}); err != nil {
		t.Errorf("expired within leeway err = %v, want nil", err)
	}

	// NotBefore in future without leeway is rejected; with leeway is accepted.
	nbfTok, _ := SignHS256(testClaims{RegisteredClaims: RegisteredClaims{
		NotBefore: NewNumericDate(now.Add(3 * time.Second)),
		ExpiresAt: NewNumericDate(now.Add(time.Hour)),
	}}, key)
	if err := Verify(nbfTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Now: fixedNow}); !errors.Is(err, ErrTokenNotYetValid) {
		t.Errorf("nbf err = %v, want ErrTokenNotYetValid", err)
	}
	if err := Verify(nbfTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Leeway: 5 * time.Second, Now: fixedNow}); err != nil {
		t.Errorf("nbf within leeway err = %v, want nil", err)
	}

	// Wrong typ, iss, aud.
	validTok, _ := SignHS256(testClaims{RegisteredClaims: RegisteredClaims{
		Issuer:    "iss-a",
		Audience:  ClaimStrings{"aud-a"},
		ExpiresAt: NewNumericDate(now.Add(time.Hour)),
	}}, key, SignOptions{Typ: "custom+jwt"})

	if err := Verify(validTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Typ: "other+jwt", Keys: []any{key}, Now: fixedNow}); !errors.Is(err, ErrInvalidType) {
		t.Errorf("wrong typ err = %v, want ErrInvalidType", err)
	}
	if err := Verify(validTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Issuer: "iss-b", Keys: []any{key}, Now: fixedNow}); !errors.Is(err, ErrInvalidIssuer) {
		t.Errorf("wrong iss err = %v, want ErrInvalidIssuer", err)
	}
	if err := Verify(validTok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Audience: "aud-b", Keys: []any{key}, Now: fixedNow}); !errors.Is(err, ErrInvalidAudience) {
		t.Errorf("wrong aud err = %v, want ErrInvalidAudience", err)
	}
}

func TestMultipleCandidateKeysAndKeyFunc(t *testing.T) {
	k1 := []byte("key-one")
	k2 := []byte("key-two")
	k3 := []byte("key-three")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	tok, err := SignHS256(testClaims{
		Role:             "admin",
		RegisteredClaims: RegisteredClaims{ExpiresAt: NewNumericDate(now.Add(time.Hour))},
	}, k2)
	if err != nil {
		t.Fatal(err)
	}

	// Static Keys list with second key matching.
	if err := Verify(tok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{k1, k2}, Now: func() time.Time { return now }}); err != nil {
		t.Fatalf("multi-key verify failed: %v", err)
	}
	// None matching.
	if err := Verify(tok, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{k1, k3}, Now: func() time.Time { return now }}); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("wrong keys err = %v, want ErrInvalidSignature", err)
	}

	// Dynamic KeyFunc reading decoded claims.
	var c testClaims
	err = Verify(tok, &c, VerifyOptions{
		Alg: AlgHS256,
		Now: func() time.Time { return now },
		KeyFunc: func(Header) ([]any, error) {
			if c.Role == "admin" {
				return []any{k1, k2}, nil
			}
			return []any{k1}, nil
		},
	})
	if err != nil {
		t.Fatalf("KeyFunc verify failed: %v", err)
	}
}

func TestAudienceSingleStringAndMalformedTokens(t *testing.T) {
	key := []byte("key")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// RFC 7519 allows aud to be a single JSON string.
	raw, err := SignHS256(map[string]any{
		"aud": "single-aud",
		"exp": now.Add(time.Hour).Unix(),
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	var c testClaims
	if err := Verify(raw, &c, VerifyOptions{Alg: AlgHS256, Audience: "single-aud", Keys: []any{key}, Now: func() time.Time { return now }}); err != nil {
		t.Fatalf("single-string aud failed: %v", err)
	}

	// Tampered payload fails signature verification.
	parts := strings.Split(raw, ".")
	tampered := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"aud":"other","exp":9999999999}`)) + "." + parts[2]
	if err := Verify(tampered, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}, Now: func() time.Time { return now }}); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("tampered err = %v, want ErrInvalidSignature", err)
	}

	// Malformed token strings.
	for _, bad := range []string{"", "a.b", "a.b.c.d", "..", "a..c", "not-base64!.not-base64!.not-base64!"} {
		if err := Verify(bad, &testClaims{}, VerifyOptions{Alg: AlgHS256, Keys: []any{key}}); err == nil {
			t.Errorf("accepted malformed token %q", bad)
		}
	}
}

func TestSignRejectsInvalidKeys(t *testing.T) {
	if _, err := SignHS256(testClaims{}, nil); err == nil {
		t.Error("SignHS256 accepted nil key")
	}
	if _, err := SignEdDSA(testClaims{}, ed25519.PrivateKey("short")); err == nil {
		t.Error("SignEdDSA accepted short key")
	}
}
