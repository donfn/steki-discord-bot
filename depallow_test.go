package depallow_test

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

type depSpec struct {
	indirect bool
}

// allowedDeps is the explicit supply-chain allowlist for go.mod.
//
// This repository has zero external Go dependencies. Any direct or indirect
// module added to go.mod fails TestGoModAllowlist until it is intentionally
// reviewed and added here.
var allowedDeps = map[string]depSpec{}

func TestGoModAllowlist(t *testing.T) {
	raw, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	got, err := parseGoModRequires(string(raw))
	if err != nil {
		t.Fatalf("parse go.mod: %v", err)
	}

	for mod, spec := range got {
		want, ok := allowedDeps[mod]
		if !ok {
			t.Errorf("unallowlisted module in go.mod: %s (indirect=%v)", mod, spec.indirect)
			continue
		}
		if spec.indirect != want.indirect {
			t.Errorf("module %s indirect=%v in go.mod, want %v in allowlist", mod, spec.indirect, want.indirect)
		}
	}

	for mod := range allowedDeps {
		if _, ok := got[mod]; !ok {
			t.Errorf("stale module in allowlist (no longer in go.mod; remove from depallow_test.go): %s", mod)
		}
	}
}

func parseGoModRequires(src string) (map[string]depSpec, error) {
	reqs := make(map[string]depSpec)
	inBlock := false
	sc := bufio.NewScanner(strings.NewReader(src))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}

		code, comment, hasComment := strings.Cut(line, "//")
		code = strings.TrimSpace(code)
		indirect := hasComment && strings.TrimSpace(comment) == "indirect"

		if inBlock {
			if code == ")" {
				inBlock = false
				continue
			}
			fields := strings.Fields(code)
			if len(fields) >= 2 {
				mod := strings.Trim(fields[0], `"`)
				reqs[mod] = depSpec{indirect: indirect}
			}
			continue
		}

		if code == "require (" || strings.HasPrefix(code, "require(") {
			inBlock = true
			continue
		}
		if rest, ok := strings.CutPrefix(code, "require "); ok {
			fields := strings.Fields(rest)
			if len(fields) == 1 && fields[0] == "(" {
				inBlock = true
				continue
			}
			if len(fields) >= 2 {
				mod := strings.Trim(fields[0], `"`)
				reqs[mod] = depSpec{indirect: indirect}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return reqs, nil
}

func TestParseGoModRequires(t *testing.T) {
	sample := `
module example.com/test

go 1.26.0

require example.com/single v1.0.0

require (
	// leading comment
	example.com/direct v1.2.3
	"example.com/quoted" v0.1.0 // indirect
	example.com/other v2.0.0 // some other comment
)
`
	got, err := parseGoModRequires(sample)
	if err != nil {
		t.Fatalf("parseGoModRequires: %v", err)
	}
	want := map[string]depSpec{
		"example.com/single": {indirect: false},
		"example.com/direct": {indirect: false},
		"example.com/quoted": {indirect: true},
		"example.com/other":  {indirect: false},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d modules, want %d: %#v", len(got), len(want), got)
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("module %s: got %+v (ok=%v), want %+v", k, g, ok, w)
		}
	}
}
