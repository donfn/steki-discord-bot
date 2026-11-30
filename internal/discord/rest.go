package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultAPIBase = "https://discord.com/api/v10"

// RequestConfig holds per-request options applied via RequestOption.
type RequestConfig struct {
	Context context.Context
	Header  http.Header
}

// RequestOption customizes a single Discord REST request.
type RequestOption func(*RequestConfig)

// WithContext attaches a context to a REST request.
func WithContext(ctx context.Context) RequestOption {
	return func(cfg *RequestConfig) {
		cfg.Context = ctx
	}
}

// WithAuditLogReason sets the X-Audit-Log-Reason header on a REST request.
func WithAuditLogReason(reason string) RequestOption {
	return func(cfg *RequestConfig) {
		if reason != "" {
			cfg.Header.Set("X-Audit-Log-Reason", url.PathEscape(reason))
		}
	}
}

// --- Per-route rate limiter ---

type rateBucket struct {
	remaining int
	resetAt   time.Time
}

type rateLimiter struct {
	mu            sync.Mutex
	buckets       map[string]*rateBucket // bucketID -> state
	routeToBucket map[string]string      // routeKey -> bucketID
	globalReset   time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{
		buckets:       make(map[string]*rateBucket),
		routeToBucket: make(map[string]string),
	}
}

func (rl *rateLimiter) wait(ctx context.Context, routeKey string) error {
	for {
		rl.mu.Lock()
		now := time.Now()
		var delay time.Duration
		if rl.globalReset.After(now) {
			delay = rl.globalReset.Sub(now)
		}
		if bid, ok := rl.routeToBucket[routeKey]; ok {
			if b, ok := rl.buckets[bid]; ok && b.remaining <= 0 && b.resetAt.After(now) {
				if d := b.resetAt.Sub(now); d > delay {
					delay = d
				}
			}
		}
		rl.mu.Unlock()

		if delay <= 0 {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (rl *rateLimiter) update(routeKey string, h http.Header) {
	if h == nil {
		return
	}
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if strings.EqualFold(h.Get("X-RateLimit-Global"), "true") {
		if after := parseSecondsHeader(h.Get("Retry-After")); after > 0 {
			if until := now.Add(after); until.After(rl.globalReset) {
				rl.globalReset = until
			}
		}
		return
	}

	bucketID := h.Get("X-RateLimit-Bucket")
	if bucketID == "" {
		bucketID = routeKey
	} else {
		rl.routeToBucket[routeKey] = bucketID
	}

	remStr := h.Get("X-RateLimit-Remaining")
	resetAfter := parseSecondsHeader(h.Get("X-RateLimit-Reset-After"))
	if remStr == "" && resetAfter <= 0 {
		return
	}

	b := rl.buckets[bucketID]
	if b == nil {
		b = &rateBucket{remaining: 1}
		rl.buckets[bucketID] = b
	}
	if remStr != "" {
		if rem, err := strconv.Atoi(remStr); err == nil {
			b.remaining = rem
		}
	}
	if resetAfter > 0 {
		b.resetAt = now.Add(resetAfter)
	}
}

func (rl *rateLimiter) record429(routeKey, bucketID string, retryAfter time.Duration, global bool) {
	until := time.Now().Add(retryAfter)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if global {
		if until.After(rl.globalReset) {
			rl.globalReset = until
		}
		return
	}
	if bucketID == "" {
		bucketID = routeKey
	} else {
		rl.routeToBucket[routeKey] = bucketID
	}
	b := rl.buckets[bucketID]
	if b == nil {
		b = &rateBucket{}
		rl.buckets[bucketID] = b
	}
	b.remaining = 0
	if until.After(b.resetAt) {
		b.resetAt = until
	}
}

func parseSecondsHeader(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

// --- Core REST transport ---

func (s *Session) apiBase() string {
	if s.APIBase != "" {
		return strings.TrimRight(s.APIBase, "/")
	}
	return defaultAPIBase
}

func (s *Session) httpClient() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return http.DefaultClient
}

func (s *Session) doJSON(method, path, routeKey string, payload any, out any, options ...RequestOption) error {
	var body []byte
	var contentType string
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		contentType = "application/json"
	}
	respBody, err := s.doRequest(method, path, routeKey, contentType, body, options...)
	if err != nil {
		return err
	}
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("unmarshal response: %w", err)
		}
	}
	return nil
}

func (s *Session) doMultipart(method, path, routeKey string, payload any, files []*File, out any, options ...RequestOption) error {
	body, contentType, err := encodeMultipart(payload, files)
	if err != nil {
		return err
	}
	respBody, err := s.doRequest(method, path, routeKey, contentType, body, options...)
	if err != nil {
		return err
	}
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("unmarshal response: %w", err)
		}
	}
	return nil
}

func encodeMultipart(payload any, files []*File) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, "", fmt.Errorf("marshal payload_json: %w", err)
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", `form-data; name="payload_json"`)
		h.Set("Content-Type", "application/json")
		pw, err := mw.CreatePart(h)
		if err != nil {
			return nil, "", err
		}
		if _, err := pw.Write(raw); err != nil {
			return nil, "", err
		}
	}

	escaper := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	for i, f := range files {
		if f == nil || f.Reader == nil {
			continue
		}
		ct := f.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files[%d]"; filename="%s"`, i, escaper.Replace(f.Name)))
		h.Set("Content-Type", ct)
		pw, err := mw.CreatePart(h)
		if err != nil {
			return nil, "", err
		}
		if _, err := io.Copy(pw, f.Reader); err != nil {
			return nil, "", err
		}
	}

	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

func (s *Session) doRequest(method, path, routeKey, contentType string, body []byte, options ...RequestOption) ([]byte, error) {
	cfg := &RequestConfig{
		Context: context.Background(),
		Header:  make(http.Header),
	}
	for _, opt := range options {
		if opt != nil {
			opt(cfg)
		}
	}
	if cfg.Context == nil {
		cfg.Context = context.Background()
	}

	fullURL := s.apiBase() + path
	maxRetries := s.MaxRestRetries
	if maxRetries < 0 {
		maxRetries = 0
	}

	for attempt := 0; ; attempt++ {
		if s.rl != nil {
			if err := s.rl.wait(cfg.Context, routeKey); err != nil {
				return nil, err
			}
		}

		var bodyReader io.Reader
		if len(body) > 0 {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(cfg.Context, method, fullURL, bodyReader)
		if err != nil {
			return nil, err
		}
		if s.Token != "" {
			req.Header.Set("Authorization", s.Token)
		}
		if s.UserAgent != "" {
			req.Header.Set("User-Agent", s.UserAgent)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		for k, vals := range cfg.Header {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}

		resp, err := s.httpClient().Do(req)
		if err != nil {
			return nil, err
		}
		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		if s.rl != nil {
			s.rl.update(routeKey, resp.Header)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			var rlBody struct {
				RetryAfter float64 `json:"retry_after"`
				Global     bool    `json:"global"`
			}
			_ = json.Unmarshal(respBody, &rlBody)

			retryAfter := time.Duration(rlBody.RetryAfter * float64(time.Second))
			if retryAfter <= 0 {
				retryAfter = parseSecondsHeader(resp.Header.Get("Retry-After"))
			}
			if retryAfter <= 0 {
				retryAfter = time.Second
			}
			global := rlBody.Global || strings.EqualFold(resp.Header.Get("X-RateLimit-Global"), "true")
			bucket := resp.Header.Get("X-RateLimit-Bucket")

			if s.rl != nil {
				s.rl.record429(routeKey, bucket, retryAfter, global)
			}

			if attempt < maxRetries {
				timer := time.NewTimer(retryAfter)
				select {
				case <-cfg.Context.Done():
					timer.Stop()
					return nil, cfg.Context.Err()
				case <-timer.C:
				}
				continue
			}

			return nil, &RateLimitError{
				RetryAfter: retryAfter,
				Global:     global,
				Bucket:     bucket,
			}
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return respBody, nil
		}

		restErr := &RESTError{
			Request:      req,
			Response:     resp,
			ResponseBody: respBody,
		}
		var apiMsg APIErrorMessage
		if json.Unmarshal(respBody, &apiMsg) == nil && (apiMsg.Code != 0 || apiMsg.Message != "") {
			restErr.Message = &apiMsg
		}
		return nil, restErr
	}
}

// --- Users ---

func (s *Session) User(userID string, options ...RequestOption) (*User, error) {
	var u User
	if err := s.doJSON(http.MethodGet, "/users/"+userID, "GET /users/:id", nil, &u, options...); err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Session) UserChannelCreate(recipientID string, options ...RequestOption) (*Channel, error) {
	body := struct {
		RecipientID string `json:"recipient_id"`
	}{RecipientID: recipientID}
	var ch Channel
	if err := s.doJSON(http.MethodPost, "/users/@me/channels", "POST /users/@me/channels", body, &ch, options...); err != nil {
		return nil, err
	}
	return &ch, nil
}

// --- Guilds & Members ---

func (s *Session) GuildMembers(guildID, after string, limit int, options ...RequestOption) ([]*Member, error) {
	v := url.Values{}
	if limit > 0 {
		v.Set("limit", strconv.Itoa(limit))
	}
	if after != "" {
		v.Set("after", after)
	}
	path := "/guilds/" + guildID + "/members"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	var out []*Member
	if err := s.doJSON(http.MethodGet, path, "GET /guilds/"+guildID+"/members", nil, &out, options...); err != nil {
		return nil, err
	}
	for _, m := range out {
		if m != nil && m.GuildID == "" {
			m.GuildID = guildID
		}
	}
	return out, nil
}

func (s *Session) GuildMember(guildID, userID string, options ...RequestOption) (*Member, error) {
	var m Member
	if err := s.doJSON(http.MethodGet, "/guilds/"+guildID+"/members/"+userID, "GET /guilds/"+guildID+"/members/:id", nil, &m, options...); err != nil {
		return nil, err
	}
	if m.GuildID == "" {
		m.GuildID = guildID
	}
	return &m, nil
}

func (s *Session) GuildMemberDeleteWithReason(guildID, userID, reason string, options ...RequestOption) error {
	if reason != "" {
		options = append([]RequestOption{WithAuditLogReason(reason)}, options...)
	}
	return s.doJSON(http.MethodDelete, "/guilds/"+guildID+"/members/"+userID, "DELETE /guilds/"+guildID+"/members/:id", nil, nil, options...)
}

func (s *Session) GuildMemberTimeout(guildID, userID string, until *time.Time, options ...RequestOption) error {
	body := struct {
		CommunicationDisabledUntil *time.Time `json:"communication_disabled_until"`
	}{CommunicationDisabledUntil: until}
	return s.doJSON(http.MethodPatch, "/guilds/"+guildID+"/members/"+userID, "PATCH /guilds/"+guildID+"/members/:id", body, nil, options...)
}

func (s *Session) GuildMemberRoleAdd(guildID, userID, roleID string, options ...RequestOption) error {
	return s.doJSON(http.MethodPut, "/guilds/"+guildID+"/members/"+userID+"/roles/"+roleID, "PUT /guilds/"+guildID+"/members/:id/roles/:id", nil, nil, options...)
}

func (s *Session) GuildMemberRoleRemove(guildID, userID, roleID string, options ...RequestOption) error {
	return s.doJSON(http.MethodDelete, "/guilds/"+guildID+"/members/"+userID+"/roles/"+roleID, "DELETE /guilds/"+guildID+"/members/:id/roles/:id", nil, nil, options...)
}

func (s *Session) GuildBanCreateWithReason(guildID, userID, reason string, days int, options ...RequestOption) error {
	if reason != "" {
		options = append([]RequestOption{WithAuditLogReason(reason)}, options...)
	}
	body := struct {
		DeleteMessageDays int `json:"delete_message_days,omitempty"`
	}{DeleteMessageDays: days}
	return s.doJSON(http.MethodPut, "/guilds/"+guildID+"/bans/"+userID, "PUT /guilds/"+guildID+"/bans/:id", body, nil, options...)
}

func (s *Session) GuildBanDelete(guildID, userID string, options ...RequestOption) error {
	return s.doJSON(http.MethodDelete, "/guilds/"+guildID+"/bans/"+userID, "DELETE /guilds/"+guildID+"/bans/:id", nil, nil, options...)
}

func (s *Session) GuildChannels(guildID string, options ...RequestOption) ([]*Channel, error) {
	var out []*Channel
	if err := s.doJSON(http.MethodGet, "/guilds/"+guildID+"/channels", "GET /guilds/"+guildID+"/channels", nil, &out, options...); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Session) GuildChannelCreateComplex(guildID string, data GuildChannelCreateData, options ...RequestOption) (*Channel, error) {
	var ch Channel
	if err := s.doJSON(http.MethodPost, "/guilds/"+guildID+"/channels", "POST /guilds/"+guildID+"/channels", data, &ch, options...); err != nil {
		return nil, err
	}
	return &ch, nil
}

func (s *Session) GuildAuditLog(guildID, userID, beforeID string, actionType, limit int, options ...RequestOption) (*GuildAuditLog, error) {
	v := url.Values{}
	if userID != "" {
		v.Set("user_id", userID)
	}
	if beforeID != "" {
		v.Set("before", beforeID)
	}
	if actionType > 0 {
		v.Set("action_type", strconv.Itoa(actionType))
	}
	if limit > 0 {
		v.Set("limit", strconv.Itoa(limit))
	}
	path := "/guilds/" + guildID + "/audit-logs"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	var out GuildAuditLog
	if err := s.doJSON(http.MethodGet, path, "GET /guilds/"+guildID+"/audit-logs", nil, &out, options...); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- Channels & Messages ---

func (s *Session) Channel(channelID string, options ...RequestOption) (*Channel, error) {
	var ch Channel
	if err := s.doJSON(http.MethodGet, "/channels/"+channelID, "GET /channels/"+channelID, nil, &ch, options...); err != nil {
		return nil, err
	}
	return &ch, nil
}

func (s *Session) ChannelDelete(channelID string, options ...RequestOption) (*Channel, error) {
	var ch Channel
	if err := s.doJSON(http.MethodDelete, "/channels/"+channelID, "DELETE /channels/"+channelID, nil, &ch, options...); err != nil {
		return nil, err
	}
	return &ch, nil
}

func (s *Session) ChannelMessages(channelID string, limit int, beforeID, afterID, aroundID string, options ...RequestOption) ([]*Message, error) {
	v := url.Values{}
	if limit > 0 {
		v.Set("limit", strconv.Itoa(limit))
	}
	if beforeID != "" {
		v.Set("before", beforeID)
	}
	if afterID != "" {
		v.Set("after", afterID)
	}
	if aroundID != "" {
		v.Set("around", aroundID)
	}
	path := "/channels/" + channelID + "/messages"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	var out []*Message
	if err := s.doJSON(http.MethodGet, path, "GET /channels/"+channelID+"/messages", nil, &out, options...); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Session) ChannelMessage(channelID, messageID string, options ...RequestOption) (*Message, error) {
	var msg Message
	if err := s.doJSON(http.MethodGet, "/channels/"+channelID+"/messages/"+messageID, "GET /channels/"+channelID+"/messages/:id", nil, &msg, options...); err != nil {
		return nil, err
	}
	return &msg, nil
}

func (s *Session) ChannelMessageSendComplex(channelID string, data *MessageSend, options ...RequestOption) (*Message, error) {
	if data == nil {
		data = &MessageSend{}
	}
	payload := *data
	if payload.Embed != nil && len(payload.Embeds) == 0 {
		payload.Embeds = []*MessageEmbed{payload.Embed}
	}
	path := "/channels/" + channelID + "/messages"
	routeKey := "POST /channels/" + channelID + "/messages"

	var msg Message
	var err error
	if len(data.Files) > 0 {
		err = s.doMultipart(http.MethodPost, path, routeKey, payload, data.Files, &msg, options...)
	} else {
		err = s.doJSON(http.MethodPost, path, routeKey, payload, &msg, options...)
	}
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

func (s *Session) ChannelMessageEditComplex(m *MessageEdit, options ...RequestOption) (*Message, error) {
	path := "/channels/" + m.Channel + "/messages/" + m.ID
	routeKey := "PATCH /channels/" + m.Channel + "/messages/:id"

	var msg Message
	var err error
	if len(m.Files) > 0 {
		err = s.doMultipart(http.MethodPatch, path, routeKey, m, m.Files, &msg, options...)
	} else {
		err = s.doJSON(http.MethodPatch, path, routeKey, m, &msg, options...)
	}
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

func (s *Session) ChannelMessageDelete(channelID, messageID string, options ...RequestOption) error {
	return s.doJSON(http.MethodDelete, "/channels/"+channelID+"/messages/"+messageID, "DELETE /channels/"+channelID+"/messages/:id", nil, nil, options...)
}

func (s *Session) ChannelMessagesBulkDelete(channelID string, messages []string, options ...RequestOption) error {
	if len(messages) == 0 {
		return nil
	}
	if len(messages) == 1 {
		return s.ChannelMessageDelete(channelID, messages[0], options...)
	}
	if len(messages) > 100 {
		messages = messages[:100]
	}
	body := struct {
		Messages []string `json:"messages"`
	}{Messages: messages}
	return s.doJSON(http.MethodPost, "/channels/"+channelID+"/messages/bulk-delete", "POST /channels/"+channelID+"/messages/bulk-delete", body, nil, options...)
}

func (s *Session) ChannelMessagePin(channelID, messageID string, options ...RequestOption) error {
	return s.doJSON(http.MethodPut, "/channels/"+channelID+"/pins/"+messageID, "PUT /channels/"+channelID+"/pins/:id", nil, nil, options...)
}

func (s *Session) ChannelPermissionSet(channelID, targetID string, targetType PermissionOverwriteType, allow, deny int64, options ...RequestOption) error {
	body := struct {
		Type  PermissionOverwriteType `json:"type"`
		Allow int64                   `json:"allow,string"`
		Deny  int64                   `json:"deny,string"`
	}{
		Type:  targetType,
		Allow: allow,
		Deny:  deny,
	}
	return s.doJSON(http.MethodPut, "/channels/"+channelID+"/permissions/"+targetID, "PUT /channels/"+channelID+"/permissions/:id", body, nil, options...)
}

func (s *Session) ChannelPermissionDelete(channelID, targetID string, options ...RequestOption) error {
	return s.doJSON(http.MethodDelete, "/channels/"+channelID+"/permissions/"+targetID, "DELETE /channels/"+channelID+"/permissions/:id", nil, nil, options...)
}

// --- Invites & Reactions ---

func (s *Session) Invite(inviteID string, options ...RequestOption) (*Invite, error) {
	var inv Invite
	if err := s.doJSON(http.MethodGet, "/invites/"+inviteID, "GET /invites/:id", nil, &inv, options...); err != nil {
		return nil, err
	}
	return &inv, nil
}

func (s *Session) MessageReactionRemove(channelID, messageID, emojiID, userID string, options ...RequestOption) error {
	emojiEsc := strings.ReplaceAll(emojiID, "#", "%23")
	path := "/channels/" + channelID + "/messages/" + messageID + "/reactions/" + emojiEsc + "/" + userID
	return s.doJSON(http.MethodDelete, path, "DELETE /channels/"+channelID+"/messages/:id/reactions/:emoji/:user", nil, nil, options...)
}

// --- Threads ---

func (s *Session) GuildThreadsActive(guildID string, options ...RequestOption) (*ThreadsList, error) {
	var out ThreadsList
	if err := s.doJSON(http.MethodGet, "/guilds/"+guildID+"/threads/active", "GET /guilds/"+guildID+"/threads/active", nil, &out, options...); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *Session) ThreadsArchived(channelID string, before *time.Time, limit int, options ...RequestOption) (*ThreadsList, error) {
	v := url.Values{}
	if before != nil {
		v.Set("before", before.Format(time.RFC3339))
	}
	if limit > 0 {
		v.Set("limit", strconv.Itoa(limit))
	}
	path := "/channels/" + channelID + "/threads/archived/public"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}
	var out ThreadsList
	if err := s.doJSON(http.MethodGet, path, "GET /channels/"+channelID+"/threads/archived/public", nil, &out, options...); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- Application Commands & Interactions ---

func (s *Session) ApplicationCommandBulkOverwrite(appID, guildID string, commands []*ApplicationCommand, options ...RequestOption) ([]*ApplicationCommand, error) {
	path := "/applications/" + appID + "/commands"
	routeKey := "PUT /applications/" + appID + "/commands"
	if guildID != "" {
		path = "/applications/" + appID + "/guilds/" + guildID + "/commands"
		routeKey = "PUT /applications/" + appID + "/guilds/" + guildID + "/commands"
	}
	var out []*ApplicationCommand
	if err := s.doJSON(http.MethodPut, path, routeKey, commands, &out, options...); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Session) InteractionRespond(interaction *Interaction, resp *InteractionResponse, options ...RequestOption) error {
	path := "/interactions/" + interaction.ID + "/" + interaction.Token + "/callback"
	routeKey := "POST /interactions/:id/:token/callback"
	if resp != nil && resp.Data != nil && len(resp.Data.Files) > 0 {
		return s.doMultipart(http.MethodPost, path, routeKey, resp, resp.Data.Files, nil, options...)
	}
	return s.doJSON(http.MethodPost, path, routeKey, resp, nil, options...)
}

func (s *Session) InteractionResponseEdit(interaction *Interaction, newresp *WebhookEdit, options ...RequestOption) (*Message, error) {
	path := "/webhooks/" + interaction.AppID + "/" + interaction.Token + "/messages/@original"
	routeKey := "PATCH /webhooks/" + interaction.AppID + "/:token/messages/@original"
	var msg Message
	var err error
	if newresp != nil && len(newresp.Files) > 0 {
		err = s.doMultipart(http.MethodPatch, path, routeKey, newresp, newresp.Files, &msg, options...)
	} else {
		err = s.doJSON(http.MethodPatch, path, routeKey, newresp, &msg, options...)
	}
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

func (s *Session) InteractionResponseDelete(interaction *Interaction, options ...RequestOption) error {
	path := "/webhooks/" + interaction.AppID + "/" + interaction.Token + "/messages/@original"
	routeKey := "DELETE /webhooks/" + interaction.AppID + "/:token/messages/@original"
	return s.doJSON(http.MethodDelete, path, routeKey, nil, nil, options...)
}
