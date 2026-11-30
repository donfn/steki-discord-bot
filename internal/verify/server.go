package verify

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"steki-bot/internal/analytics"
	"steki-bot/internal/brand"
	"steki-bot/internal/tokens"
)

// ErrLinkUsed is returned by a Lifter or Consenter when the link was already
// used or has been replaced by a newer one.
var ErrLinkUsed = tokens.ErrLinkUsed

// ErrEmailTaken is returned by a Consenter when the address was bound to
// another account after the email was sent.
var ErrEmailTaken = tokens.ErrEmailTaken

// The token types and reasons live in package tokens; these names are how the
// pages have always spoken of them.
type (
	Claims  = tokens.Claims
	Profile = tokens.Profile
	Tokens  = tokens.Tokens
)

const (
	ReasonMedia     = tokens.ReasonMedia
	ReasonDuplicate = tokens.ReasonDuplicate
	ReasonSpam      = tokens.ReasonSpam
	ReasonManual    = tokens.ReasonManual
	ReasonLink      = tokens.ReasonLink
	ReasonMaterials = tokens.ReasonMaterials
	ReasonMCPGuide  = tokens.ReasonMCPGuide
	ReasonSocket    = tokens.ReasonSocket
)

// Lifter is the bot side of the media guard: it knows which links are still
// outstanding and how to lift a timeout on Discord.
type Lifter interface {
	TokenActive(ctx context.Context, c *Claims) (bool, error)
	Lift(ctx context.Context, c *Claims) error
}

const (
	requestTimeout = 15 * time.Second
	maxBodyBytes   = 8 << 10
)

var (
	//go:embed page.html link.html materials.html mcp_guide.html
	pagesFS embed.FS

	guardTmpl = template.Must(template.ParseFS(pagesFS, "page.html"))
	linkTmpl  = template.Must(template.ParseFS(pagesFS, "link.html"))
	matTmpl   = template.Must(template.ParseFS(pagesFS, "materials.html"))
	mcpTmpl   = template.Must(template.ParseFS(pagesFS, "mcp_guide.html"))
)

// Page states rendered by both pages.
const (
	stateReady   = "ready"
	stateInvalid = "invalid"
	stateError   = "error"
)

// Server serves the verification pages and their API.
type Server struct {
	tokens    *Tokens
	lifter    Lifter
	consent   Consenter
	materials MaterialSource
	// sessions holds the open material page sessions.
	sessions *sessions
	// mcpURL is the MCP endpoint the setup page tells members to add; empty
	// leaves the page unmounted.
	mcpURL string
	// watcher, if set, is told when a personal link is followed.
	watcher  LinkWatcher
	profiles ProfileSource
	// sockets counts the open page sockets.
	sockets atomic.Int64
	// presence is who has the page open.
	presence *presence
	log      *slog.Logger
}

// LinkWatcher is told when a personal link was followed, so the bot can take
// down the reply that carried it.
type LinkWatcher interface {
	LinkUsed(tokenID string)
}

// ProfileSource finds how the material page shows a member. It is looked up
// when the page opens because names and avatars are too long to carry in a
// link: Discord refuses link buttons over 512 characters.
type ProfileSource interface {
	MemberProfile(ctx context.Context, guildID, userID string) (Profile, error)
}

// SetProfiles sets where the material page finds members. Without one it shows
// no name or avatar.
func (v *Server) SetProfiles(p ProfileSource) { v.profiles = p }

// SetLinkWatcher sets who is told about followed personal links.
func (v *Server) SetLinkWatcher(w LinkWatcher) { v.watcher = w }

// spendLink marks a personal link as followed and reports whether it was the
// first time. The link is remembered until it would have expired anyway.
func (v *Server) spendLink(c *Claims) bool {
	until := time.Now().Add(time.Minute)
	if c.ExpiresAt != nil {
		until = c.ExpiresAt.Add(time.Minute)
	}
	if !v.tokens.SpendUntil("link:"+c.ID, until) {
		return false
	}
	if v.watcher != nil {
		v.watcher.LinkUsed(c.ID)
	}
	return true
}

// NewServer returns a Server. materials may be nil, which leaves the
// material page unmounted.
func NewServer(tokens *Tokens, lifter Lifter, consent Consenter, materials MaterialSource, logger *slog.Logger) *Server {
	return &Server{tokens: tokens, lifter: lifter, consent: consent, materials: materials, sessions: newSessions(), presence: newPresence(), log: logger}
}

// Register mounts the routes on mux.
func (v *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /verify", v.page)
	mux.HandleFunc("GET /verify/challenge", v.challenge)
	mux.HandleFunc("POST /verify/solve", v.solve)
	mux.HandleFunc("GET /link", v.linkPage)
	mux.HandleFunc("GET /link/challenge", v.linkChallenge)
	mux.HandleFunc("POST /link/accept", v.linkAccept)
	if v.materials != nil {
		mux.HandleFunc("GET "+entryPath, v.materialsPage)
		mux.HandleFunc("GET "+pagePath, v.pageOrSocket)
		mux.HandleFunc("GET "+filesPath+"{id}", v.materialFile)
		mux.HandleFunc("POST "+reportPath, v.reportFile)
	}
	if v.mcpURL != "" {
		mux.HandleFunc("GET "+MCPGuidePath, v.mcpGuidePage)
	}

	mux.Handle("GET "+assetsPath, assetsHandler())

	mux.HandleFunc("GET /verify/logo.png", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(brand.Logo())
	})
	mux.HandleFunc("GET /verify/uni/{file}", func(w http.ResponseWriter, r *http.Request) {
		b := brand.UniLogo(r.PathValue("file"))
		if b == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(b)
	})
}

// secure sets the headers every response carrying a token needs. The link
// is a bearer credential, so it must not leak through the Referer header to
// the CDN, sit in a cache, or be framed.
func secure(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
}

// pageCSP allows exactly what the pages load: the self-hosted ALTCHA script and
// the page's own inline script (by nonce), self-hosted fonts and stylesheets,
// this origin's images and Discord avatars, and fetches to this origin. ALTCHA
// runs its proof of work in blob: workers.
const pageCSP = "default-src 'none'; script-src 'nonce-%s'; " +
	"style-src 'self' 'unsafe-inline'; font-src 'self'; " +
	"img-src 'self' data: https://cdn.discordapp.com; connect-src 'self'; worker-src blob:; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func newNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// render writes an HTML page under a fresh CSP nonce.
func (v *Server) render(w http.ResponseWriter, tmpl *template.Template, data map[string]any) {
	nonce := newNonce()
	data["Nonce"] = nonce
	w.Header().Set("Content-Security-Policy", fmt.Sprintf(pageCSP, nonce))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.Execute(w, data); err != nil {
		v.log.Warn("verify: render page", "error", err)
	}
}

// guardClaims parses a media guard token. Only the reasons a restriction can
// have are accepted, so a token minted for any other purpose, now or later,
// can never lift a timeout.
func (v *Server) guardClaims(raw string) (*Claims, bool) {
	c, err := v.tokens.Parse(raw)
	if err != nil {
		return nil, false
	}
	switch c.Reason {
	case "", ReasonMedia, ReasonDuplicate, ReasonSpam, ReasonManual:
		return c, true
	}
	return nil, false
}

// active parses a guard token and checks it is still the member's
// outstanding link. It returns the page state to show when it is not.
func (v *Server) active(ctx context.Context, raw string) (*Claims, string) {
	c, ok := v.guardClaims(raw)
	if !ok {
		return nil, stateInvalid
	}
	ok, err := v.lifter.TokenActive(ctx, c)
	if err != nil {
		v.log.Error("verify: token lookup failed", "user_id", c.Subject, "error", err)
		return nil, stateError
	}
	if !ok {
		return nil, stateInvalid
	}
	return c, stateReady
}

func (v *Server) page(w http.ResponseWriter, r *http.Request) {
	secure(w)
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	raw := r.URL.Query().Get("t")
	c, state := v.active(ctx, raw)
	analytics.Tag(ctx, "page", "media_guard", "state", state)
	reason := ""
	if state != stateReady {
		raw = ""
	} else {
		reason = c.Reason
	}
	v.render(w, guardTmpl, map[string]any{"State": state, "Token": raw, "Reason": reason})
}

func (v *Server) challenge(w http.ResponseWriter, r *http.Request) {
	secure(w)
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	c, state := v.active(ctx, r.URL.Query().Get("t"))
	if state != stateReady {
		writeJSON(w, statusFor(state), map[string]string{"error": state})
		return
	}
	v.writeChallenge(w, c.ID)
}

// writeChallenge answers the widget with a challenge bound to linkID.
func (v *Server) writeChallenge(w http.ResponseWriter, linkID string) {
	ch, err := v.tokens.NewChallenge(linkID)
	if err != nil {
		v.log.Error("verify: create challenge", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": stateError})
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

type solveRequest struct {
	Token   string `json:"token"`
	Payload string `json:"payload"`
}

// readSolve decodes a solve request and checks its captcha against the
// token's link. It writes the error response itself when either fails.
func (v *Server) readSolve(w http.ResponseWriter, r *http.Request, parse func(string) (*Claims, bool)) (*Claims, bool) {
	var req solveRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request"})
		return nil, false
	}
	c, ok := parse(req.Token)
	if !ok {
		writeJSON(w, http.StatusGone, map[string]string{"error": stateInvalid})
		return nil, false
	}
	if !v.tokens.CheckSolution(req.Payload, c.ID) {
		analytics.Tag(r.Context(), "captcha", "failed")
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "captcha"})
		return nil, false
	}
	analytics.Tag(r.Context(), "captcha", "solved")
	return c, true
}

func (v *Server) solve(w http.ResponseWriter, r *http.Request) {
	secure(w)
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	c, ok := v.readSolve(w, r, v.guardClaims)
	if !ok {
		return
	}
	switch err := v.lifter.Lift(ctx, c); {
	case errors.Is(err, ErrLinkUsed):
		writeJSON(w, http.StatusGone, map[string]string{"error": stateInvalid})
	case err != nil:
		v.log.Error("verify: lift failed", "user_id", c.Subject, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": stateError})
	default:
		analytics.Tag(ctx, "outcome", "media_restriction_lifted")
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func statusFor(state string) int {
	if state == stateInvalid {
		return http.StatusGone
	}
	return http.StatusServiceUnavailable
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
