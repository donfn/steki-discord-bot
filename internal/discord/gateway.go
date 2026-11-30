package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opPresenceUpdate = 3
	opResume         = 6
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatACK   = 11

	defaultGatewayURL = "wss://gateway.discord.gg"
)

// Logger is an optional package-level diagnostic callback matching discordgo's signature.
var Logger func(msgL, caller int, format string, a ...any)

func logf(level int, format string, a ...any) {
	if fn := Logger; fn != nil {
		fn(level, 1, format, a...)
	}
}

type handlerEntry struct {
	id uint64
	fn any
}

// Session manages a Discord REST client, Gateway v10 connection, event handlers, and State cache.
type Session struct {
	sync.RWMutex

	Token          string
	Client         *http.Client
	MaxRestRetries int
	State          *State
	StateEnabled   bool
	DataReady      bool
	Identify       Identify
	APIBase        string
	GatewayURL     string
	UserAgent      string

	rl *rateLimiter

	handlersMu sync.RWMutex
	handlers   map[string][]handlerEntry
	nextHID    atomic.Uint64

	// Gateway runtime state
	ws        *wsConn
	sessionID string
	resumeURL string
	sequence  atomic.Int64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New creates a new Discord Session without opening a gateway connection.
func New(token string) (*Session, error) {
	s := &Session{
		Token:          token,
		Client:         &http.Client{Timeout: 20 * time.Second},
		MaxRestRetries: 3,
		State:          NewState(),
		StateEnabled:   true,
		UserAgent:      "DiscordBot (steki-bot, 1.0)",
		Identify: Identify{
			Token: token,
			Properties: IdentifyProperties{
				OS:      runtime.GOOS,
				Browser: "steki-bot",
				Device:  "steki-bot",
			},
		},
		rl:       newRateLimiter(),
		handlers: make(map[string][]handlerEntry),
	}
	return s, nil
}

// AddHandler registers a typed event handler and returns a function that removes it.
func (s *Session) AddHandler(handler any) func() {
	key := handlerKey(handler)
	if key == "" {
		logf(0, "Invalid handler type: %T", handler)
		return func() {}
	}
	id := s.nextHID.Add(1)
	s.handlersMu.Lock()
	s.handlers[key] = append(s.handlers[key], handlerEntry{id: id, fn: handler})
	s.handlersMu.Unlock()

	return func() {
		s.handlersMu.Lock()
		defer s.handlersMu.Unlock()
		list := s.handlers[key]
		for i, e := range list {
			if e.id == id {
				s.handlers[key] = append(list[:i], list[i+1:]...)
				return
			}
		}
	}
}

func handlerKey(h any) string {
	switch h.(type) {
	case func(*Session, *Event):
		return "__RAW__"
	case func(*Session, any):
		return "__ANY__"
	case func(*Session, *Ready):
		return "READY"
	case func(*Session, *Resumed):
		return "RESUMED"
	case func(*Session, *Disconnect):
		return "__DISCONNECT__"
	case func(*Session, *GuildCreate):
		return "GUILD_CREATE"
	case func(*Session, *GuildUpdate):
		return "GUILD_UPDATE"
	case func(*Session, *GuildDelete):
		return "GUILD_DELETE"
	case func(*Session, *GuildMemberAdd):
		return "GUILD_MEMBER_ADD"
	case func(*Session, *GuildMemberRemove):
		return "GUILD_MEMBER_REMOVE"
	case func(*Session, *GuildMemberUpdate):
		return "GUILD_MEMBER_UPDATE"
	case func(*Session, *GuildRoleCreate):
		return "GUILD_ROLE_CREATE"
	case func(*Session, *GuildRoleUpdate):
		return "GUILD_ROLE_UPDATE"
	case func(*Session, *GuildRoleDelete):
		return "GUILD_ROLE_DELETE"
	case func(*Session, *ChannelCreate):
		return "CHANNEL_CREATE"
	case func(*Session, *ChannelUpdate):
		return "CHANNEL_UPDATE"
	case func(*Session, *ChannelDelete):
		return "CHANNEL_DELETE"
	case func(*Session, *MessageCreate):
		return "MESSAGE_CREATE"
	case func(*Session, *MessageUpdate):
		return "MESSAGE_UPDATE"
	case func(*Session, *MessageDelete):
		return "MESSAGE_DELETE"
	case func(*Session, *MessageDeleteBulk):
		return "MESSAGE_DELETE_BULK"
	case func(*Session, *MessageReactionAdd):
		return "MESSAGE_REACTION_ADD"
	case func(*Session, *MessageReactionRemove):
		return "MESSAGE_REACTION_REMOVE"
	case func(*Session, *InteractionCreate):
		return "INTERACTION_CREATE"
	default:
		return ""
	}
}

func (s *Session) dispatch(key string, ev any) {
	s.handlersMu.RLock()
	entries := append([]handlerEntry(nil), s.handlers[key]...)
	anyEntries := append([]handlerEntry(nil), s.handlers["__ANY__"]...)
	s.handlersMu.RUnlock()

	for _, e := range entries {
		go invokeHandler(e.fn, s, ev)
	}
	if key != "__RAW__" {
		for _, e := range anyEntries {
			if fn, ok := e.fn.(func(*Session, any)); ok {
				go fn(s, ev)
			}
		}
	}
}

func invokeHandler(fn any, s *Session, ev any) {
	switch f := fn.(type) {
	case func(*Session, *Event):
		f(s, ev.(*Event))
	case func(*Session, *Ready):
		f(s, ev.(*Ready))
	case func(*Session, *Resumed):
		f(s, ev.(*Resumed))
	case func(*Session, *Disconnect):
		f(s, ev.(*Disconnect))
	case func(*Session, *GuildCreate):
		f(s, ev.(*GuildCreate))
	case func(*Session, *GuildUpdate):
		f(s, ev.(*GuildUpdate))
	case func(*Session, *GuildDelete):
		f(s, ev.(*GuildDelete))
	case func(*Session, *GuildMemberAdd):
		f(s, ev.(*GuildMemberAdd))
	case func(*Session, *GuildMemberRemove):
		f(s, ev.(*GuildMemberRemove))
	case func(*Session, *GuildMemberUpdate):
		f(s, ev.(*GuildMemberUpdate))
	case func(*Session, *GuildRoleCreate):
		f(s, ev.(*GuildRoleCreate))
	case func(*Session, *GuildRoleUpdate):
		f(s, ev.(*GuildRoleUpdate))
	case func(*Session, *GuildRoleDelete):
		f(s, ev.(*GuildRoleDelete))
	case func(*Session, *ChannelCreate):
		f(s, ev.(*ChannelCreate))
	case func(*Session, *ChannelUpdate):
		f(s, ev.(*ChannelUpdate))
	case func(*Session, *ChannelDelete):
		f(s, ev.(*ChannelDelete))
	case func(*Session, *MessageCreate):
		f(s, ev.(*MessageCreate))
	case func(*Session, *MessageUpdate):
		f(s, ev.(*MessageUpdate))
	case func(*Session, *MessageDelete):
		f(s, ev.(*MessageDelete))
	case func(*Session, *MessageDeleteBulk):
		f(s, ev.(*MessageDeleteBulk))
	case func(*Session, *MessageReactionAdd):
		f(s, ev.(*MessageReactionAdd))
	case func(*Session, *MessageReactionRemove):
		f(s, ev.(*MessageReactionRemove))
	case func(*Session, *InteractionCreate):
		f(s, ev.(*InteractionCreate))
	}
}

func decodeDispatchEvent(eventType string, raw json.RawMessage) (any, error) {
	switch eventType {
	case "READY":
		var v Ready
		return &v, json.Unmarshal(raw, &v)
	case "RESUMED":
		return &Resumed{}, nil
	case "GUILD_CREATE":
		var g Guild
		if err := json.Unmarshal(raw, &g); err != nil {
			return nil, err
		}
		return &GuildCreate{Guild: &g}, nil
	case "GUILD_UPDATE":
		var g Guild
		if err := json.Unmarshal(raw, &g); err != nil {
			return nil, err
		}
		return &GuildUpdate{Guild: &g}, nil
	case "GUILD_DELETE":
		var g Guild
		if err := json.Unmarshal(raw, &g); err != nil {
			return nil, err
		}
		return &GuildDelete{Guild: &g}, nil
	case "GUILD_MEMBER_ADD":
		var m Member
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return &GuildMemberAdd{Member: &m}, nil
	case "GUILD_MEMBER_REMOVE":
		var m Member
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return &GuildMemberRemove{Member: &m}, nil
	case "GUILD_MEMBER_UPDATE":
		var m Member
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return &GuildMemberUpdate{Member: &m}, nil
	case "GUILD_ROLE_CREATE":
		var v GuildRoleCreate
		return &v, json.Unmarshal(raw, &v)
	case "GUILD_ROLE_UPDATE":
		var v GuildRoleUpdate
		return &v, json.Unmarshal(raw, &v)
	case "GUILD_ROLE_DELETE":
		var v GuildRoleDelete
		return &v, json.Unmarshal(raw, &v)
	case "CHANNEL_CREATE":
		var ch Channel
		if err := json.Unmarshal(raw, &ch); err != nil {
			return nil, err
		}
		return &ChannelCreate{Channel: &ch}, nil
	case "CHANNEL_UPDATE":
		var ch Channel
		if err := json.Unmarshal(raw, &ch); err != nil {
			return nil, err
		}
		return &ChannelUpdate{Channel: &ch}, nil
	case "CHANNEL_DELETE":
		var ch Channel
		if err := json.Unmarshal(raw, &ch); err != nil {
			return nil, err
		}
		return &ChannelDelete{Channel: &ch}, nil
	case "MESSAGE_CREATE":
		var m Message
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return &MessageCreate{Message: &m}, nil
	case "MESSAGE_UPDATE":
		var m Message
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return &MessageUpdate{Message: &m}, nil
	case "MESSAGE_DELETE":
		var m Message
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return &MessageDelete{Message: &m}, nil
	case "MESSAGE_DELETE_BULK":
		var v MessageDeleteBulk
		return &v, json.Unmarshal(raw, &v)
	case "MESSAGE_REACTION_ADD":
		var r MessageReaction
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		var extra struct {
			Member *Member `json:"member"`
		}
		_ = json.Unmarshal(raw, &extra)
		return &MessageReactionAdd{MessageReaction: &r, Member: extra.Member}, nil
	case "MESSAGE_REACTION_REMOVE":
		var r MessageReaction
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		return &MessageReactionRemove{MessageReaction: &r}, nil
	case "INTERACTION_CREATE":
		var inter Interaction
		if err := json.Unmarshal(raw, &inter); err != nil {
			return nil, err
		}
		return &InteractionCreate{Interaction: &inter}, nil
	default:
		return nil, nil
	}
}

// --- Gateway connection lifecycle ---

func (s *Session) resolveGatewayURL(ctx context.Context) string {
	s.RLock()
	resume := s.resumeURL
	custom := s.GatewayURL
	s.RUnlock()

	base := resume
	if base == "" {
		base = custom
	}
	if base == "" {
		var resp struct {
			URL string `json:"url"`
		}
		if err := s.doJSON(http.MethodGet, "/gateway/bot", "GET /gateway/bot", nil, &resp, WithContext(ctx)); err == nil && resp.URL != "" {
			base = resp.URL
		} else {
			base = defaultGatewayURL
		}
	}

	u, err := url.Parse(base)
	if err != nil {
		return defaultGatewayURL + "/?v=10&encoding=json"
	}
	q := u.Query()
	if q.Get("v") == "" {
		q.Set("v", "10")
	}
	if q.Get("encoding") == "" {
		q.Set("encoding", "json")
	}
	u.RawQuery = q.Encode()
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

type gatewayPayload struct {
	Op int `json:"op"`
	D  any `json:"d"`
}

func (s *Session) sendGateway(conn *wsConn, op int, d any) error {
	raw, err := json.Marshal(gatewayPayload{Op: op, D: d})
	if err != nil {
		return err
	}
	return conn.writeText(raw)
}

func (s *Session) connectAndHandshake(ctx context.Context) (*wsConn, time.Duration, error) {
	gwURL := s.resolveGatewayURL(ctx)
	hdr := http.Header{}
	if s.UserAgent != "" {
		hdr.Set("User-Agent", s.UserAgent)
	}
	conn, err := dialWS(ctx, gwURL, hdr)
	if err != nil {
		return nil, 0, err
	}

	// Read Hello (op 10).
	_ = conn.setReadDeadline(time.Now().Add(15 * time.Second))
	_, raw, err := conn.readMessage()
	if err != nil {
		_ = conn.close()
		return nil, 0, fmt.Errorf("gateway read hello: %w", err)
	}
	_ = conn.setReadDeadline(time.Time{})

	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil || ev.Operation != opHello {
		_ = conn.close()
		return nil, 0, fmt.Errorf("gateway expected hello (op 10), got op %d (err=%v)", ev.Operation, err)
	}
	var hello struct {
		HeartbeatInterval int `json:"heartbeat_interval"`
	}
	if err := json.Unmarshal(ev.RawData, &hello); err != nil || hello.HeartbeatInterval <= 0 {
		_ = conn.close()
		return nil, 0, fmt.Errorf("gateway invalid hello payload: %w", err)
	}
	interval := time.Duration(hello.HeartbeatInterval) * time.Millisecond

	s.RLock()
	sid := s.sessionID
	ident := s.Identify
	token := s.Token
	s.RUnlock()
	if ident.Token == "" {
		ident.Token = token
	}

	seq := s.sequence.Load()
	if sid != "" && seq > 0 {
		resumePayload := struct {
			Token     string `json:"token"`
			SessionID string `json:"session_id"`
			Seq       int64  `json:"seq"`
		}{
			Token:     ident.Token,
			SessionID: sid,
			Seq:       seq,
		}
		if err := s.sendGateway(conn, opResume, resumePayload); err != nil {
			_ = conn.close()
			return nil, 0, fmt.Errorf("gateway send resume: %w", err)
		}
	} else {
		if err := s.sendGateway(conn, opIdentify, ident); err != nil {
			_ = conn.close()
			return nil, 0, fmt.Errorf("gateway send identify: %w", err)
		}
	}

	return conn, interval, nil
}

// Open connects to the Discord Gateway v10 and starts background event & heartbeat loops.
func (s *Session) Open() error {
	s.Lock()
	if s.cancel != nil {
		s.Unlock()
		return errors.New("session already open")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	s.cancel = cancel
	s.Unlock()

	conn, interval, err := s.connectAndHandshake(ctx)
	if err != nil {
		cancel()
		s.Lock()
		s.ctx = nil
		s.cancel = nil
		s.Unlock()
		return err
	}

	s.Lock()
	s.ws = conn
	s.Unlock()

	s.wg.Add(1)
	go s.runGateway(ctx, conn, interval)
	return nil
}

func (s *Session) runGateway(ctx context.Context, conn *wsConn, interval time.Duration) {
	defer s.wg.Done()

	backoff := time.Second
	for {
		shouldReconnect := s.serveConn(ctx, conn, interval)

		s.Lock()
		if s.ws == conn {
			s.ws = nil
		}
		s.DataReady = false
		s.Unlock()
		_ = conn.close()

		s.dispatch("__DISCONNECT__", &Disconnect{})

		if !shouldReconnect || ctx.Err() != nil {
			return
		}

		// Reconnect with exponential backoff + jitter.
		for {
			wait := backoff + time.Duration(rand.Int64N(int64(backoff/2+1)))
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			nextConn, nextInterval, err := s.connectAndHandshake(ctx)
			if err != nil {
				logf(1, "gateway reconnect failed: %v", err)
				backoff = min(backoff*2, 30*time.Second)
				continue
			}
			conn = nextConn
			interval = nextInterval
			backoff = time.Second
			s.Lock()
			s.ws = conn
			s.Unlock()
			break
		}
	}
}

func (s *Session) serveConn(ctx context.Context, conn *wsConn, interval time.Duration) bool {
	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()

	var acked atomic.Bool
	acked.Store(true)

	// Watch context cancellation to unblock readMessage.
	go func() {
		<-hbCtx.Done()
		_ = conn.close()
	}()

	// Heartbeat loop with initial jitter and ACK watchdog.
	go func() {
		jitter := time.Duration(float64(interval) * rand.Float64())
		if jitter < time.Millisecond {
			jitter = time.Millisecond
		}
		timer := time.NewTimer(jitter)
		defer timer.Stop()

		for {
			select {
			case <-hbCtx.Done():
				return
			case <-timer.C:
			}

			if !acked.Swap(false) {
				// Previous heartbeat was never ACKed; force reconnect.
				logf(1, "gateway heartbeat ACK timeout; reconnecting")
				_ = conn.close()
				return
			}

			if err := s.sendHeartbeat(conn); err != nil {
				_ = conn.close()
				return
			}
			timer.Reset(interval)
		}
	}()

	for {
		_, raw, err := conn.readMessage()
		if err != nil {
			var closeErr *wsCloseError
			if errors.As(err, &closeErr) {
				switch closeErr.Code {
				case 4004, 4010, 4011, 4012, 4013, 4014:
					// Non-recoverable Discord gateway errors.
					logf(0, "gateway fatal close (%d): %s", closeErr.Code, closeErr.Reason)
					return false
				case 4007, 4009:
					// Invalid seq / session timed out: clear resume state and re-identify.
					s.clearResumeState()
				}
			}
			return true
		}

		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			continue
		}
		if ev.Sequence > 0 {
			s.sequence.Store(ev.Sequence)
		}

		switch ev.Operation {
		case opDispatch:
			// Emit raw event handlers first.
			evCopy := ev
			s.dispatch("__RAW__", &evCopy)

			decoded, err := decodeDispatchEvent(ev.Type, ev.RawData)
			if err != nil {
				logf(1, "gateway decode %s failed: %v", ev.Type, err)
				continue
			}
			if decoded == nil {
				continue
			}
			switch d := decoded.(type) {
			case *Ready:
				s.Lock()
				s.sessionID = d.SessionID
				if d.ResumeGatewayURL != "" {
					s.resumeURL = d.ResumeGatewayURL
				}
				s.DataReady = true
				s.Unlock()
			case *Resumed:
				s.Lock()
				s.DataReady = true
				s.Unlock()
			}
			if s.StateEnabled && s.State != nil {
				s.State.onEvent(decoded)
			}
			s.dispatch(ev.Type, decoded)

		case opHeartbeat:
			_ = s.sendHeartbeat(conn)

		case opHeartbeatACK:
			acked.Store(true)

		case opReconnect:
			return true

		case opInvalidSession:
			var resumable bool
			_ = json.Unmarshal(ev.RawData, &resumable)
			if !resumable {
				s.clearResumeState()
			}
			return true
		}
	}
}

func (s *Session) clearResumeState() {
	s.Lock()
	s.sessionID = ""
	s.resumeURL = ""
	s.Unlock()
	s.sequence.Store(0)
}

func (s *Session) sendHeartbeat(conn *wsConn) error {
	var seq any
	if n := s.sequence.Load(); n > 0 {
		seq = n
	}
	return s.sendGateway(conn, opHeartbeat, seq)
}

// UpdateGameStatus updates the bot's gateway presence to "Playing <name>".
func (s *Session) UpdateGameStatus(idle int, name string) error {
	s.RLock()
	conn := s.ws
	s.RUnlock()
	if conn == nil {
		return errors.New("no websocket connection exists")
	}

	var since *int
	if idle > 0 {
		since = &idle
	}
	type activity struct {
		Name string `json:"name"`
		Type int    `json:"type"`
	}
	var activities []activity
	if name != "" {
		activities = []activity{{Name: name, Type: 0}}
	} else {
		activities = []activity{}
	}
	payload := struct {
		Since      *int       `json:"since"`
		Activities []activity `json:"activities"`
		Status     string     `json:"status"`
		AFK        bool       `json:"afk"`
	}{
		Since:      since,
		Activities: activities,
		Status:     "online",
		AFK:        false,
	}
	return s.sendGateway(conn, opPresenceUpdate, payload)
}

// Close gracefully closes the Gateway WebSocket connection and waits for background goroutines.
func (s *Session) Close() error {
	s.Lock()
	cancel := s.cancel
	conn := s.ws
	s.cancel = nil
	s.ctx = nil
	s.ws = nil
	s.DataReady = false
	s.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.writeClose(1000, "")
		_ = conn.close()
	}
	s.wg.Wait()
	return nil
}

// HandleEvent decodes and dispatches a raw gateway event (useful for tests).
func (s *Session) HandleEvent(eventType string, raw json.RawMessage) error {
	ev := &Event{Operation: opDispatch, Type: eventType, RawData: raw}
	s.dispatch("__RAW__", ev)
	decoded, err := decodeDispatchEvent(eventType, raw)
	if err != nil || decoded == nil {
		return err
	}
	if s.StateEnabled && s.State != nil {
		s.State.onEvent(decoded)
	}
	s.dispatch(eventType, decoded)
	return nil
}
