package tokens

import (
	"bytes"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// The proof of work is ALTCHA v2: the browser runs PBKDF2-SHA-256 at
// ChallengeCost iterations for counter after counter until the derived key
// matches the one the server picked. The server chooses the counter, so it
// signs the expected key up front and checks a solution without re-deriving.
//
// WebCrypto's PBKDF2 is native code, so a browser derives about as fast as a
// script would: some 13M iterations per second per core on a laptop. At 5,000
// iterations a counter of 3,000 to 6,000 is about 22M iterations, under two
// seconds on a laptop core and several on a phone, and the same CPU time for
// every link a script wants to solve. That is roughly four times what the old
// SHA-256 challenge cost a native solver.
const (
	ChallengeAlgorithm = "PBKDF2/SHA-256"
	ChallengeCost      = 5_000
	challengeCounterLo = 3_000
	challengeCounterHi = 6_000
	challengeTTL       = 10 * time.Minute

	challengeKeyLength       = 32
	challengeKeyPrefixLength = challengeKeyLength / 2
	challengeSaltLength      = 16
	challengeNonceLength     = 16
)

// Challenge is an ALTCHA v2 proof-of-work challenge.
type Challenge struct {
	Parameters ChallengeParameters `json:"parameters"`
	Signature  string              `json:"signature,omitempty"`
}

// ChallengeParameters holds the KDF parameters for an ALTCHA v2 challenge.
type ChallengeParameters struct {
	Algorithm    string         `json:"algorithm"`
	Nonce        string         `json:"nonce"`
	Salt         string         `json:"salt"`
	Cost         int            `json:"cost"`
	KeyLength    int            `json:"keyLength"`
	KeyPrefix    string         `json:"keyPrefix"`
	KeySignature string         `json:"keySignature,omitempty"`
	MemoryCost   int            `json:"memoryCost,omitempty"`
	Parallelism  int            `json:"parallelism,omitempty"`
	ExpiresAt    int64          `json:"expiresAt,omitempty"`
	Data         map[string]any `json:"data,omitempty"`
}

// Solution holds the browser widget's solved counter and derived key.
type Solution struct {
	Counter    int     `json:"counter"`
	DerivedKey string  `json:"derivedKey"`
	Time       float64 `json:"time,omitempty"`
}

// Payload is the JSON structure the ALTCHA v2 widget base64-encodes.
type Payload struct {
	Challenge Challenge `json:"challenge"`
	Solution  Solution  `json:"solution"`
}

// challengeSecrets derives the two ALTCHA HMAC keys from the JWT secret, so
// the deployment needs only one secret and none of the three share a key.
func (t *Tokens) challengeSecrets() (sig, keySig string) {
	derive := func(label string) string {
		mac := hmac.New(sha256.New, t.Secret)
		mac.Write([]byte(label))
		return hex.EncodeToString(mac.Sum(nil))
	}
	return derive("altcha"), derive("altcha-key")
}

func hmacSHA256Hex(secret string, data []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

func constantTimeHexEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func derivePBKDF2(salt, nonce []byte, counter uint32, cost, keyLength int) ([]byte, error) {
	pw := make([]byte, len(nonce)+4)
	copy(pw, nonce)
	binary.BigEndian.PutUint32(pw[len(nonce):], counter)
	return pbkdf2.Key(sha256.New, string(pw), salt, cost, keyLength)
}

// canonicalParamsJSON marshals ChallengeParameters with sorted keys and no HTML
// escaping, matching ALTCHA v2's canonical JSON signing input.
func canonicalParamsJSON(p ChallengeParameters) ([]byte, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// NewChallenge returns a challenge bound to one link: the link's ID is signed
// into it, so a solution only ever unlocks the link it was fetched for.
func (t *Tokens) NewChallenge(linkID string) (Challenge, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(challengeCounterHi-challengeCounterLo))
	if err != nil {
		return Challenge{}, err
	}
	counter := uint32(challengeCounterLo + int(n.Int64()))

	salt := make([]byte, challengeSaltLength)
	if _, err := rand.Read(salt); err != nil {
		return Challenge{}, err
	}
	nonce := make([]byte, challengeNonceLength)
	if _, err := rand.Read(nonce); err != nil {
		return Challenge{}, err
	}

	dk, err := derivePBKDF2(salt, nonce, counter, ChallengeCost, challengeKeyLength)
	if err != nil {
		return Challenge{}, err
	}

	sigSecret, keySigSecret := t.challengeSecrets()
	params := ChallengeParameters{
		Algorithm:    ChallengeAlgorithm,
		Nonce:        hex.EncodeToString(nonce),
		Salt:         hex.EncodeToString(salt),
		Cost:         ChallengeCost,
		KeyLength:    challengeKeyLength,
		KeyPrefix:    hex.EncodeToString(dk[:challengeKeyPrefixLength]),
		KeySignature: hmacSHA256Hex(keySigSecret, dk),
		ExpiresAt:    time.Now().Add(challengeTTL).Unix(),
		Data:         map[string]any{"jti": linkID},
	}

	paramsJSON, err := canonicalParamsJSON(params)
	if err != nil {
		return Challenge{}, err
	}
	return Challenge{
		Parameters: params,
		Signature:  hmacSHA256Hex(sigSecret, paramsJSON),
	}, nil
}

// CheckSolution reports whether payload, the widget's base64 JSON, solves a
// live challenge that was issued for linkID.
func (t *Tokens) CheckSolution(payload, linkID string) bool {
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	var p Payload
	if json.Unmarshal(raw, &p) != nil {
		return false
	}
	params := p.Challenge.Parameters
	if id, _ := params.Data["jti"].(string); id != linkID {
		return false
	}
	if params.Algorithm != ChallengeAlgorithm || params.ExpiresAt <= 0 {
		return false
	}
	now := time.Now()
	if params.ExpiresAt < now.Unix() || (params.ExpiresAt == now.Unix() && now.Nanosecond() > 0) {
		return false
	}
	if p.Challenge.Signature == "" || params.KeySignature == "" {
		return false
	}

	sigSecret, keySigSecret := t.challengeSecrets()
	paramsJSON, err := canonicalParamsJSON(params)
	if err != nil {
		return false
	}
	expectedSig := hmacSHA256Hex(sigSecret, paramsJSON)
	if !constantTimeHexEqual(expectedSig, p.Challenge.Signature) {
		return false
	}

	dk, err := hex.DecodeString(p.Solution.DerivedKey)
	if err != nil || len(dk) == 0 {
		return false
	}
	expectedKeySig := hmacSHA256Hex(keySigSecret, dk)
	if !constantTimeHexEqual(expectedKeySig, params.KeySignature) {
		return false
	}

	// A solution is single-use: replaying it would let one proof of work
	// buy any number of requests until the challenge expires.
	return t.Spend(p.Challenge.Signature)
}

// SolveChallenge brute-forces an ALTCHA v2 PBKDF2/SHA-256 challenge.
// Intended for tests simulating the browser widget.
func SolveChallenge(ch Challenge) (Solution, error) {
	params := ch.Parameters
	if params.Algorithm != ChallengeAlgorithm {
		return Solution{}, fmt.Errorf("unsupported algorithm: %s", params.Algorithm)
	}
	if params.Cost <= 0 || params.KeyLength <= 0 {
		return Solution{}, errors.New("invalid challenge cost or keyLength")
	}
	salt, err := hex.DecodeString(params.Salt)
	if err != nil {
		return Solution{}, fmt.Errorf("invalid salt hex: %w", err)
	}
	nonce, err := hex.DecodeString(params.Nonce)
	if err != nil {
		return Solution{}, fmt.Errorf("invalid nonce hex: %w", err)
	}
	prefix, err := hex.DecodeString(params.KeyPrefix)
	if err != nil {
		return Solution{}, fmt.Errorf("invalid keyPrefix hex: %w", err)
	}

	start := time.Now()
	for counter := uint32(0); ; counter++ {
		if time.Since(start) > 90*time.Second {
			return Solution{}, errors.New("solve timeout")
		}
		dk, err := derivePBKDF2(salt, nonce, counter, params.Cost, params.KeyLength)
		if err != nil {
			return Solution{}, err
		}
		if bytes.HasPrefix(dk, prefix) {
			return Solution{
				Counter:    int(counter),
				DerivedKey: hex.EncodeToString(dk),
				Time:       float64(time.Since(start).Milliseconds()),
			}, nil
		}
	}
}

// Spend records a solved challenge and reports whether it was fresh.
func (t *Tokens) Spend(sig string) bool {
	return t.SpendUntil(sig, time.Now().Add(challengeTTL+time.Minute))
}

// SpendUntil records a one-time key, remembered until the given time, and
// reports whether it was fresh.
func (t *Tokens) SpendUntil(sig string, until time.Time) bool {
	if sig == "" {
		return false
	}
	t.spentMu.Lock()
	defer t.spentMu.Unlock()
	now := time.Now()
	for k, exp := range t.spent {
		if now.After(exp) {
			delete(t.spent, k)
		}
	}
	if _, dup := t.spent[sig]; dup {
		return false
	}
	t.spent[sig] = until
	return true
}
