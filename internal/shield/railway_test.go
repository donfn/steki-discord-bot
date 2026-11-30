package shield

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRailwayEnableUnderAttack(t *testing.T) {
	var gotMethod, gotContentType, gotToken string
	var gotReq map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotContentType = r.Header.Get("Content-Type")
		gotToken = r.Header.Get("Project-Access-Token")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = io.WriteString(w, `{"data":{"setServiceUnderAttackMode":{"id":"ec_1","enabled":true,"underAttackModeUntil":1700003600}}}`)
	}))
	defer srv.Close()

	e := NewRailwayEdge("proj-tok", "svc-123", "env-456")
	e.api = srv.URL

	if err := e.EnableUnderAttack(context.Background()); err != nil {
		t.Fatalf("EnableUnderAttack: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method %q, want POST", gotMethod)
	}
	if gotContentType != "application/json" {
		t.Fatalf("content-type %q, want application/json", gotContentType)
	}
	if gotToken != "proj-tok" {
		t.Fatalf("Project-Access-Token %q, want proj-tok", gotToken)
	}
	query, _ := gotReq["query"].(string)
	if !strings.Contains(query, "setServiceUnderAttackMode") || !strings.Contains(query, "SetServiceUnderAttackModeInput!") {
		t.Fatalf("unexpected query: %q", query)
	}
	vars, _ := gotReq["variables"].(map[string]any)
	in, _ := vars["input"].(map[string]any)
	if in["serviceId"] != "svc-123" {
		t.Fatalf("serviceId = %v, want svc-123", in["serviceId"])
	}
	if in["environmentId"] != "env-456" {
		t.Fatalf("environmentId = %v, want env-456", in["environmentId"])
	}
	if enabled, ok := in["enabled"].(bool); !ok || !enabled {
		t.Fatalf("enabled = %v, want true", in["enabled"])
	}
	if dur, ok := in["durationSeconds"].(float64); !ok || dur != 3600 {
		t.Fatalf("durationSeconds = %v, want 3600", in["durationSeconds"])
	}
}

func TestRailwayEnableUnderAttackGraphQLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"errors":[{"message":"Not Authorized"}]}`)
	}))
	defer srv.Close()

	e := NewRailwayEdge("tok", "svc", "env")
	e.api = srv.URL

	err := e.EnableUnderAttack(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Not Authorized") {
		t.Fatalf("err = %v, want Not Authorized", err)
	}
}

func TestRailwayEnableUnderAttackHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer srv.Close()

	e := NewRailwayEdge("tok", "svc", "env")
	e.api = srv.URL

	err := e.EnableUnderAttack(context.Background())
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err = %v, want status 502", err)
	}
}

func TestRailwayEnableUnderAttackContextCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":{"setServiceUnderAttackMode":{"id":"ec_1"}}}`)
	}))
	defer srv.Close()

	e := NewRailwayEdge("tok", "svc", "env")
	e.api = srv.URL

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := e.EnableUnderAttack(ctx); err == nil {
		t.Fatal("expected error for canceled context")
	}
}
