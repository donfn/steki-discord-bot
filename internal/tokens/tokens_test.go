package tokens

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var (
	internal = strings.Repeat("i", 32)
	jwtKey   = strings.Repeat("j", 32)
)

func TestWebAcceptsWhatOtherServicesIssue(t *testing.T) {
	issuer, web := NewIssuer(internal), New(jwtKey, internal)
	exp := time.Now().Add(time.Hour)
	link, err := issuer.IssueLink("u", "g", "id", exp)
	if err != nil {
		t.Fatal(err)
	}
	guard, err := issuer.Issue("u", "g", ReasonMedia, "id", exp)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{link, guard} {
		if _, err := web.Parse(raw); err != nil {
			t.Errorf("web refused it: %v", err)
		}
	}
}

// A taken-over registration or moderation service holds INTERNAL_SECRET. It must
// not be able to forge the links that open members' study rooms.
func TestThePageKeyCannotForgeWebTokens(t *testing.T) {
	web := New(jwtKey, internal)
	// The attacker's Tokens: JWT_SECRET's slot filled with the key they do have.
	attacker := New(string(pageKey(internal)), internal)
	exp := time.Now().Add(time.Hour)
	forge := map[string]func() (string, error){
		ReasonMaterials: func() (string, error) { return attacker.IssueMaterials("u", "g", "c", "id", "", exp) },
		ReasonSocket:    func() (string, error) { return attacker.IssueSocket("u", "g", "c", "id", exp) },
		ReasonMCPGuide:  func() (string, error) { return attacker.IssueGuide("u", "g", "id", exp) },
	}
	for reason, f := range forge {
		raw, err := f()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := web.Parse(raw); err == nil {
			t.Errorf("%s token signed with the page key was accepted", reason)
		}
	}
}

// Links already out when the keys were split were signed with JWT_SECRET.
func TestLinksFromBeforeTheSplitStillWork(t *testing.T) {
	before := New(jwtKey, internal)
	before.page = []byte(jwtKey)
	raw, err := before.IssueLink("u", "g", "id", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(jwtKey, internal).Parse(raw); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

func TestIssuerCannotCheckWebTokens(t *testing.T) {
	raw, err := New(jwtKey, internal).IssueGuide("u", "g", "id", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewIssuer(internal).Parse(raw); err == nil {
		t.Fatal("an issuer accepted a token it holds no key for")
	}
}

func TestCaptchaRoundTripAndHardening(t *testing.T) {
	tk := New(jwtKey, internal)
	ch, err := tk.NewChallenge("link-42")
	if err != nil {
		t.Fatalf("NewChallenge: %v", err)
	}
	if ch.Parameters.Algorithm != ChallengeAlgorithm || ch.Parameters.Cost != ChallengeCost || ch.Parameters.KeyLength != 32 {
		t.Fatalf("unexpected challenge params: %+v", ch.Parameters)
	}
	if ch.Signature == "" || ch.Parameters.KeySignature == "" {
		t.Fatalf("missing signatures: %+v", ch)
	}

	sol, err := SolveChallenge(ch)
	if err != nil {
		t.Fatalf("SolveChallenge: %v", err)
	}
	encode := func(p Payload) string {
		b, _ := json.Marshal(p)
		return base64.StdEncoding.EncodeToString(b)
	}

	// Wrong linkID is rejected (and does not spend the challenge).
	validPayload := encode(Payload{Challenge: ch, Solution: sol})
	if tk.CheckSolution(validPayload, "other-link") {
		t.Fatal("accepted solution for wrong linkID")
	}

	// Tampered derivedKey is rejected.
	badKeySol := sol
	badKeySol.DerivedKey = strings.Repeat("00", 32)
	if tk.CheckSolution(encode(Payload{Challenge: ch, Solution: badKeySol}), "link-42") {
		t.Fatal("accepted solution with wrong derivedKey")
	}

	// Tampered parameters (e.g. expiresAt) fails HMAC signature check.
	tamperedCh := ch
	tamperedCh.Parameters.ExpiresAt += 3600
	if tk.CheckSolution(encode(Payload{Challenge: tamperedCh, Solution: sol}), "link-42") {
		t.Fatal("accepted challenge with tampered expiresAt")
	}

	// Valid solution succeeds once, then replay is rejected.
	if !tk.CheckSolution(validPayload, "link-42") {
		t.Fatal("rejected valid solution")
	}
	if tk.CheckSolution(validPayload, "link-42") {
		t.Fatal("accepted replayed solution")
	}

	// Expired challenge (even if legitimately signed) is rejected.
	expCh := ch
	expCh.Parameters.ExpiresAt = time.Now().Add(-time.Minute).Unix()
	sigSecret, _ := tk.challengeSecrets()
	paramsJSON, err := canonicalParamsJSON(expCh.Parameters)
	if err != nil {
		t.Fatal(err)
	}
	expCh.Signature = hmacSHA256Hex(sigSecret, paramsJSON)
	if tk.CheckSolution(encode(Payload{Challenge: expCh, Solution: sol}), "link-42") {
		t.Fatal("accepted expired challenge")
	}
}
