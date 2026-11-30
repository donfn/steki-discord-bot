package discord

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- REST Tests ---

func TestRESTRateLimitAnd429Retry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bot secret-token" {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-RateLimit-Bucket", "bucket-a")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"You are being rate limited.","retry_after":0.03,"global":false}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Bucket", "bucket-a")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset-After", "0.04")
		_, _ = w.Write([]byte(`{"id":"u1","username":"alice"}`))
	}))
	defer srv.Close()

	s, err := New("Bot secret-token")
	if err != nil {
		t.Fatal(err)
	}
	s.APIBase = srv.URL
	s.MaxRestRetries = 2

	u, err := s.User("u1")
	if err != nil {
		t.Fatalf("User after 429 retry failed: %v", err)
	}
	if u.ID != "u1" || u.Username != "alice" {
		t.Fatalf("unexpected user: %+v", u)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", hits.Load())
	}

	// Second call on same route should wait for X-RateLimit-Reset-After (~40ms).
	start := time.Now()
	if _, err := s.User("u2"); err != nil {
		t.Fatalf("second User failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 25*time.Millisecond {
		t.Errorf("expected bucket wait >= 25ms, got %s", elapsed)
	}
}

func TestREST429NoRetryReturnsRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"retry_after":0.25,"global":true}`))
	}))
	defer srv.Close()

	s, _ := New("Bot test")
	s.APIBase = srv.URL
	s.MaxRestRetries = 0

	_, err := s.Channel("c1")
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) {
		t.Fatalf("expected *RateLimitError, got %T: %v", err, err)
	}
	if !rlErr.Global || rlErr.RetryAfter != 250*time.Millisecond {
		t.Fatalf("unexpected RateLimitError: %+v", rlErr)
	}
}

func TestRESTErrorParsingAndAuditReason(t *testing.T) {
	var gotReason string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReason = r.Header.Get("X-Audit-Log-Reason")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":50013,"message":"Missing Permissions"}`))
	}))
	defer srv.Close()

	s, _ := New("Bot test")
	s.APIBase = srv.URL
	err := s.GuildMemberRoleAdd("g1", "u1", "r1", WithAuditLogReason("spam cleanup"))
	if gotReason != "spam%20cleanup" {
		t.Errorf("got audit reason %q, want spam%%20cleanup", gotReason)
	}
	var restErr *RESTError
	if !errors.As(err, &restErr) {
		t.Fatalf("expected *RESTError, got %T: %v", err, err)
	}
	if restErr.Response.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", restErr.Response.StatusCode)
	}
	if restErr.Message == nil || restErr.Message.Code != ErrCodeMissingPermissions {
		t.Errorf("message = %+v, want code %d", restErr.Message, ErrCodeMissingPermissions)
	}
}

func TestRESTMultipartUpload(t *testing.T) {
	var gotPayload string
	var gotFileName, gotFileCT, gotFileData string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/form-data" {
			t.Errorf("expected multipart/form-data, got %q (err=%v)", r.Header.Get("Content-Type"), err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read part: %v", err)
			}
			b, _ := io.ReadAll(part)
			switch part.FormName() {
			case "payload_json":
				gotPayload = string(b)
			case "files[0]":
				gotFileName = part.FileName()
				gotFileCT = part.Header.Get("Content-Type")
				gotFileData = string(b)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"m1","channel_id":"c1","content":"notes"}`))
	}))
	defer srv.Close()

	s, _ := New("Bot test")
	s.APIBase = srv.URL

	msg, err := s.ChannelMessageSendComplex("c1", &MessageSend{
		Content: "notes",
		Files: []*File{{
			Name:        "exam.pdf",
			ContentType: "application/pdf",
			Reader:      strings.NewReader("%PDF-1.7-demo"),
		}},
	})
	if err != nil {
		t.Fatalf("ChannelMessageSendComplex failed: %v", err)
	}
	if msg.ID != "m1" {
		t.Fatalf("unexpected msg: %+v", msg)
	}
	if !strings.Contains(gotPayload, `"content":"notes"`) {
		t.Errorf("unexpected payload_json: %s", gotPayload)
	}
	if gotFileName != "exam.pdf" || gotFileCT != "application/pdf" || gotFileData != "%PDF-1.7-demo" {
		t.Errorf("unexpected file part: name=%q ct=%q data=%q", gotFileName, gotFileCT, gotFileData)
	}
}

// --- Gateway Tests (using local RFC 6455 httptest.Server) ---

type testWSServerConn struct {
	conn net.Conn
	br   *bufio.Reader
	mu   sync.Mutex
}

func upgradeTestWS(w http.ResponseWriter, r *http.Request) (*testWSServerConn, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("hijack not supported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &testWSServerConn{conn: conn, br: rw.Reader}, nil
}

func (c *testWSServerConn) sendText(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	hdr := []byte{0x80 | wsOpText}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, 127)
		hdr = append(hdr, ext[:]...)
	}
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	_, err = c.conn.Write(payload)
	return err
}

func (c *testWSServerConn) readJSON(out any) error {
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return err
	}
	op := hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	if op == wsOpClose {
		return io.EOF
	}
	return json.Unmarshal(payload, out)
}

func TestGatewayIdentifyHeartbeatDispatchAndResume(t *testing.T) {
	var connNum atomic.Int32
	gotIdentify := make(chan int, 1)
	gotHeartbeat := make(chan struct{}, 1)
	gotResume := make(chan struct {
		SessionID string
		Seq       int64
	}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgradeTestWS(w, r)
		if err != nil {
			return
		}
		defer func() { _ = ws.conn.Close() }()

		n := connNum.Add(1)
		// Send Hello (op 10) with fast heartbeat interval for testing.
		if err := ws.sendText(map[string]any{
			"op": opHello,
			"d":  map[string]any{"heartbeat_interval": 80},
		}); err != nil {
			return
		}

		if n == 1 {
			// Expect Identify (op 2).
			var p struct {
				Op int      `json:"op"`
				D  Identify `json:"d"`
			}
			if err := ws.readJSON(&p); err != nil || p.Op != opIdentify {
				return
			}
			gotIdentify <- int(p.D.Intents)

			// Send READY (seq 1).
			_ = ws.sendText(map[string]any{
				"op": opDispatch,
				"s":  1,
				"t":  "READY",
				"d": map[string]any{
					"v":          10,
					"session_id": "sess-123",
					"user":       map[string]any{"id": "bot1", "username": "steki"},
					"guilds":     []any{},
				},
			})
			// Send GUILD_CREATE (seq 2).
			_ = ws.sendText(map[string]any{
				"op": opDispatch,
				"s":  2,
				"t":  "GUILD_CREATE",
				"d": map[string]any{
					"id":       "g1",
					"name":     "Steki",
					"owner_id": "owner1",
					"channels": []any{map[string]any{"id": "c1", "name": "general", "type": 0}},
				},
			})

			// Wait for one heartbeat, ACK it, then request Reconnect (op 7).
			for {
				var msg struct {
					Op int `json:"op"`
				}
				if err := ws.readJSON(&msg); err != nil {
					return
				}
				if msg.Op == opHeartbeat {
					select {
					case gotHeartbeat <- struct{}{}:
					default:
					}
					_ = ws.sendText(map[string]any{"op": opHeartbeatACK})
					_ = ws.sendText(map[string]any{"op": opReconnect})
					return
				}
			}
		}

		// Second connection: expect RESUME (op 6).
		var res struct {
			Op int `json:"op"`
			D  struct {
				Token     string `json:"token"`
				SessionID string `json:"session_id"`
				Seq       int64  `json:"seq"`
			} `json:"d"`
		}
		if err := ws.readJSON(&res); err != nil || res.Op != opResume {
			return
		}
		gotResume <- struct {
			SessionID string
			Seq       int64
		}{SessionID: res.D.SessionID, Seq: res.D.Seq}

		_ = ws.sendText(map[string]any{
			"op": opDispatch,
			"s":  3,
			"t":  "RESUMED",
			"d":  map[string]any{},
		})

		// Keep reading until client closes.
		for {
			var msg struct {
				Op int `json:"op"`
			}
			if err := ws.readJSON(&msg); err != nil {
				return
			}
			if msg.Op == opHeartbeat {
				_ = ws.sendText(map[string]any{"op": opHeartbeatACK})
			}
		}
	}))
	defer srv.Close()

	s, err := New("Bot gw-token")
	if err != nil {
		t.Fatal(err)
	}
	s.GatewayURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	s.Identify.Intents = IntentsGuilds | IntentsGuildMessages

	readyCh := make(chan *Ready, 1)
	guildCh := make(chan *GuildCreate, 1)
	resumedCh := make(chan struct{}, 1)
	rawCh := make(chan string, 8)

	s.AddHandler(func(_ *Session, r *Ready) { readyCh <- r })
	s.AddHandler(func(_ *Session, g *GuildCreate) { guildCh <- g })
	s.AddHandler(func(_ *Session, _ *Resumed) { resumedCh <- struct{}{} })
	s.AddHandler(func(_ *Session, e *Event) { rawCh <- e.Type })

	if err := s.Open(); err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = s.Close() }()

	select {
	case intents := <-gotIdentify:
		if Intent(intents) != (IntentsGuilds | IntentsGuildMessages) {
			t.Fatalf("unexpected intents: %d", intents)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Identify")
	}

	select {
	case r := <-readyCh:
		if r.SessionID != "sess-123" || r.User.ID != "bot1" {
			t.Fatalf("unexpected Ready: %+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Ready")
	}

	select {
	case g := <-guildCh:
		if g.ID != "g1" {
			t.Fatalf("unexpected GuildCreate: %+v", g)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for GuildCreate")
	}

	// Verify State cache was updated by GuildCreate.
	if ch, err := s.State.Channel("c1"); err != nil || ch.GuildID != "g1" {
		t.Fatalf("expected c1 in state cache, got ch=%+v err=%v", ch, err)
	}

	select {
	case <-gotHeartbeat:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Heartbeat")
	}

	select {
	case res := <-gotResume:
		if res.SessionID != "sess-123" || res.Seq != 2 {
			t.Fatalf("unexpected Resume payload: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Resume after op 7")
	}

	select {
	case <-resumedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Resumed event")
	}

	if err := s.UpdateGameStatus(0, "Steki"); err != nil {
		t.Fatalf("UpdateGameStatus failed: %v", err)
	}

	// Verify raw event handler saw READY.
	select {
	case typ := <-rawCh:
		if typ == "" {
			t.Fatal("empty raw event type")
		}
	case <-time.After(time.Second):
		t.Fatal("expected raw event")
	}
}

// --- State & Permissions Tests ---

func TestStateUserChannelPermissions(t *testing.T) {
	st := NewState()
	g := &Guild{
		ID:      "g1",
		OwnerID: "owner",
		Roles: []*Role{
			{ID: "g1", Name: "@everyone", Permissions: PermissionViewChannel | PermissionSendMessages},
			{ID: "mod", Name: "Mod", Permissions: PermissionManageMessages},
			{ID: "admin", Name: "Admin", Permissions: PermissionAdministrator},
		},
		Channels: []*Channel{
			{
				ID:      "c1",
				GuildID: "g1",
				PermissionOverwrites: []*PermissionOverwrite{
					{ID: "g1", Type: PermissionOverwriteTypeRole, Deny: PermissionSendMessages},
					{ID: "mod", Type: PermissionOverwriteTypeRole, Allow: PermissionSendMessages},
					{ID: "muted", Type: PermissionOverwriteTypeMember, Deny: PermissionViewChannel},
				},
			},
		},
	}
	if err := st.GuildAdd(g); err != nil {
		t.Fatal(err)
	}
	_ = st.MemberAdd(&Member{GuildID: "g1", User: &User{ID: "owner"}})
	_ = st.MemberAdd(&Member{GuildID: "g1", User: &User{ID: "plain"}})
	_ = st.MemberAdd(&Member{GuildID: "g1", User: &User{ID: "moduser"}, Roles: []string{"mod"}})
	_ = st.MemberAdd(&Member{GuildID: "g1", User: &User{ID: "adminuser"}, Roles: []string{"admin"}})
	_ = st.MemberAdd(&Member{GuildID: "g1", User: &User{ID: "muted"}, Roles: []string{"mod"}})

	if p, err := st.UserChannelPermissions("owner", "c1"); err != nil || p != PermissionAll {
		t.Errorf("owner perms = %x, err=%v", p, err)
	}
	if p, err := st.UserChannelPermissions("adminuser", "c1"); err != nil || p != PermissionAll {
		t.Errorf("admin perms = %x, err=%v", p, err)
	}
	if p, err := st.UserChannelPermissions("plain", "c1"); err != nil || p&PermissionViewChannel == 0 || p&PermissionSendMessages != 0 {
		t.Errorf("plain perms = %x, want ViewChannel only, err=%v", p, err)
	}
	if p, err := st.UserChannelPermissions("moduser", "c1"); err != nil || p&PermissionSendMessages == 0 || p&PermissionManageMessages == 0 {
		t.Errorf("moduser perms = %x, want Send+Manage, err=%v", p, err)
	}
	if p, err := st.UserChannelPermissions("muted", "c1"); err != nil || p&PermissionViewChannel != 0 {
		t.Errorf("muted perms = %x, want ViewChannel denied, err=%v", p, err)
	}
}

func TestComponentsV2AndInteractionUnmarshal(t *testing.T) {
	color := 0xFFC900
	small := SeparatorSpacingSizeSmall
	send := MessageSend{
		Flags: MessageFlagsIsComponentsV2,
		Components: []MessageComponent{
			Container{
				AccentColor: &color,
				Components: []MessageComponent{
					TextDisplay{Content: "hello"},
					Separator{Spacing: &small},
					ActionsRow{Components: []MessageComponent{
						Button{Label: "Click", Style: PrimaryButton, CustomID: "btn:1"},
					}},
				},
			},
		},
	}
	raw, err := json.Marshal(send)
	if err != nil {
		t.Fatalf("marshal v2: %v", err)
	}
	var msg Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal v2: %v", err)
	}
	cont, ok := msg.Components[0].(*Container)
	if !ok || len(cont.Components) != 3 {
		t.Fatalf("unexpected container: %#v", msg.Components)
	}
	row, ok := cont.Components[2].(*ActionsRow)
	if !ok || len(row.Components) != 1 {
		t.Fatalf("unexpected row: %#v", cont.Components[2])
	}
	btn, ok := row.Components[0].(*Button)
	if !ok || btn.CustomID != "btn:1" {
		t.Fatalf("unexpected button: %#v", row.Components[0])
	}

	// Modal submit unmarshal
	modalJSON := `{"id":"i1","application_id":"a1","type":5,"token":"tok","data":{"custom_id":"reg:form","components":[{"type":1,"components":[{"type":4,"custom_id":"email","value":"th1@edu.hmu.gr"}]}]}}`
	var inter Interaction
	if err := json.Unmarshal([]byte(modalJSON), &inter); err != nil {
		t.Fatalf("unmarshal modal: %v", err)
	}
	md := inter.ModalSubmitData()
	if md.CustomID != "reg:form" || len(md.Components) != 1 {
		t.Fatalf("unexpected modal data: %+v", md)
	}
	ar := md.Components[0].(*ActionsRow)
	ti := ar.Components[0].(*TextInput)
	if ti.CustomID != "email" || ti.Value != "th1@edu.hmu.gr" {
		t.Fatalf("unexpected text input: %+v", ti)
	}
}

func TestInvalidHandlerLogsViaLogger(t *testing.T) {
	var buf bytes.Buffer
	prev := Logger
	Logger = func(_, _ int, format string, a ...any) {
		fmt.Fprintf(&buf, format, a...)
	}
	t.Cleanup(func() { Logger = prev })

	s, _ := New("Bot test")
	s.AddHandler(func() {})
	if !strings.Contains(buf.String(), "Invalid handler type") {
		t.Fatalf("expected Invalid handler type log, got %q", buf.String())
	}
}

func TestSnowflakeTimestampAndAvatarURL(t *testing.T) {
	ts, err := SnowflakeTimestamp("175928847299117063")
	if err != nil {
		t.Fatal(err)
	}
	if ts.Year() != 2016 {
		t.Errorf("unexpected year: %v", ts)
	}

	u := &User{ID: "123", Avatar: "a_abc"}
	if got := u.AvatarURL("128"); got != "https://cdn.discordapp.com/avatars/123/a_abc.gif?size=128" {
		t.Errorf("unexpected animated avatar url: %s", got)
	}
	m := &Member{GuildID: "g1", User: u}
	if got := m.AvatarURL("64"); got != "https://cdn.discordapp.com/avatars/123/a_abc.gif?size=64" {
		t.Errorf("unexpected member fallback avatar url: %s", got)
	}
}

func TestRESTContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"retry_after":10}`))
	}))
	defer srv.Close()

	s, _ := New("Bot test")
	s.APIBase = srv.URL
	s.MaxRestRetries = 2

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, err := s.User("u1", WithContext(ctx))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}
