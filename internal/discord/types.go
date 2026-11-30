package discord

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Discord epoch in milliseconds (2015-01-01T00:00:00.000Z).
const discordEpoch int64 = 1420070400000

// SnowflakeTimestamp extracts the creation timestamp from a Discord snowflake ID.
func SnowflakeTimestamp(id string) (time.Time, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	ms := (n >> 22) + discordEpoch
	return time.Unix(0, ms*int64(time.Millisecond)).UTC(), nil
}

// --- Error types ---

// Discord JSON error codes used by callers.
const (
	ErrCodeUnknownMessage     = 10008
	ErrCodeMissingAccess      = 50001
	ErrCodeMissingPermissions = 50013
)

// APIErrorMessage is the structured error payload returned by Discord REST endpoints.
type APIErrorMessage struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// RESTError is returned when Discord replies with a non-2xx HTTP status.
type RESTError struct {
	Request      *http.Request
	Response     *http.Response
	ResponseBody []byte
	Message      *APIErrorMessage
}

func (e *RESTError) Error() string {
	status := ""
	if e.Response != nil {
		status = e.Response.Status
	}
	if e.Message != nil && (e.Message.Code != 0 || e.Message.Message != "") {
		return fmt.Sprintf("HTTP %s, %d: %s", status, e.Message.Code, e.Message.Message)
	}
	if len(e.ResponseBody) > 0 {
		return fmt.Sprintf("HTTP %s, %s", status, string(e.ResponseBody))
	}
	return fmt.Sprintf("HTTP %s", status)
}

// RateLimitError is returned when a request is rejected with HTTP 429 and retries are exhausted.
type RateLimitError struct {
	RetryAfter time.Duration
	Global     bool
	Bucket     string
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limited (retry after %s, global=%v)", e.RetryAfter, e.Global)
}

// --- Intents ---

// Intent is a Discord Gateway intents bitmask.
type Intent int

const (
	IntentsGuilds                Intent = 1 << 0
	IntentsGuildMembers          Intent = 1 << 1
	IntentsGuildMessages         Intent = 1 << 9
	IntentsGuildMessageReactions Intent = 1 << 10
	IntentsMessageContent        Intent = 1 << 15
)

// --- Permissions ---

const (
	PermissionAdministrator        int64 = 1 << 3
	PermissionManageChannels       int64 = 1 << 4
	PermissionManageGuild          int64 = 1 << 5
	PermissionAddReactions         int64 = 1 << 6
	PermissionViewChannel          int64 = 1 << 10
	PermissionSendMessages         int64 = 1 << 11
	PermissionManageMessages       int64 = 1 << 13
	PermissionAttachFiles          int64 = 1 << 15
	PermissionReadMessageHistory   int64 = 1 << 16
	PermissionCreatePublicThreads  int64 = 1 << 35
	PermissionCreatePrivateThreads int64 = 1 << 36
	PermissionSendMessagesInThreads int64 = 1 << 38
	PermissionAll                  int64 = 0x7FFFFFFFFFFFFFFF
)

// --- Channel types & Permission Overwrites ---

type ChannelType int

const (
	ChannelTypeGuildText          ChannelType = 0
	ChannelTypeDM                 ChannelType = 1
	ChannelTypeGuildVoice         ChannelType = 2
	ChannelTypeGuildCategory      ChannelType = 4
	ChannelTypeGuildNews          ChannelType = 5
	ChannelTypeGuildNewsThread    ChannelType = 10
	ChannelTypeGuildPublicThread  ChannelType = 11
	ChannelTypeGuildPrivateThread ChannelType = 12
	ChannelTypeGuildForum         ChannelType = 15
)

type PermissionOverwriteType int

const (
	PermissionOverwriteTypeRole   PermissionOverwriteType = 0
	PermissionOverwriteTypeMember PermissionOverwriteType = 1
)

type PermissionOverwrite struct {
	ID    string                  `json:"id"`
	Type  PermissionOverwriteType `json:"type"`
	Deny  int64                   `json:"deny,string"`
	Allow int64                   `json:"allow,string"`
}

type ThreadMetadata struct {
	Archived            bool       `json:"archived"`
	AutoArchiveDuration int        `json:"auto_archive_duration,omitempty"`
	ArchiveTimestamp    time.Time  `json:"archive_timestamp"`
	Locked              bool       `json:"locked"`
	CreateTimestamp     *time.Time `json:"create_timestamp,omitempty"`
}

type Channel struct {
	ID                   string                 `json:"id"`
	GuildID              string                 `json:"guild_id,omitempty"`
	Name                 string                 `json:"name,omitempty"`
	Topic                string                 `json:"topic,omitempty"`
	Type                 ChannelType            `json:"type"`
	Position             int                    `json:"position,omitempty"`
	ParentID             string                 `json:"parent_id,omitempty"`
	OwnerID              string                 `json:"owner_id,omitempty"`
	LastMessageID        string                 `json:"last_message_id,omitempty"`
	PermissionOverwrites []*PermissionOverwrite `json:"permission_overwrites,omitempty"`
	ThreadMetadata       *ThreadMetadata        `json:"thread_metadata,omitempty"`
}

// IsThread reports whether the channel is a thread channel.
func (c *Channel) IsThread() bool {
	if c == nil {
		return false
	}
	return c.Type == ChannelTypeGuildNewsThread ||
		c.Type == ChannelTypeGuildPublicThread ||
		c.Type == ChannelTypeGuildPrivateThread
}

type GuildChannelCreateData struct {
	Name                 string                 `json:"name"`
	Type                 ChannelType            `json:"type"`
	Topic                string                 `json:"topic,omitempty"`
	Position             int                    `json:"position,omitempty"`
	PermissionOverwrites []*PermissionOverwrite `json:"permission_overwrites,omitempty"`
	ParentID             string                 `json:"parent_id,omitempty"`
}

type ThreadsList struct {
	Threads []*Channel `json:"threads"`
	HasMore bool       `json:"has_more"`
}

// --- Users, Members, Roles, Guilds ---

type User struct {
	ID            string `json:"id"`
	Username      string `json:"username"`
	Discriminator string `json:"discriminator,omitempty"`
	GlobalName    string `json:"global_name,omitempty"`
	Avatar        string `json:"avatar,omitempty"`
	Bot           bool   `json:"bot,omitempty"`
}

// AvatarURL returns the Discord CDN URL for the user's avatar.
func (u *User) AvatarURL(size string) string {
	if u == nil {
		return ""
	}
	if u.Avatar == "" {
		idx := 0
		if u.Discriminator != "" && u.Discriminator != "0" {
			if n, err := strconv.Atoi(u.Discriminator); err == nil {
				idx = n % 5
			}
		} else if id, err := strconv.ParseInt(u.ID, 10, 64); err == nil {
			idx = int((id >> 22) % 6)
		}
		return fmt.Sprintf("https://cdn.discordapp.com/embed/avatars/%d.png", idx)
	}
	ext := "png"
	if strings.HasPrefix(u.Avatar, "a_") {
		ext = "gif"
	}
	base := fmt.Sprintf("https://cdn.discordapp.com/avatars/%s/%s.%s", u.ID, u.Avatar, ext)
	if size != "" {
		return base + "?size=" + size
	}
	return base
}

type Member struct {
	GuildID                    string     `json:"guild_id,omitempty"`
	JoinedAt                   time.Time  `json:"joined_at"`
	Nick                       string     `json:"nick,omitempty"`
	User                       *User      `json:"user,omitempty"`
	Roles                      []string   `json:"roles"`
	Avatar                     string     `json:"avatar,omitempty"`
	CommunicationDisabledUntil *time.Time `json:"communication_disabled_until,omitempty"`
	Permissions                int64      `json:"permissions,string,omitempty"`
}

// AvatarURL returns the guild-specific avatar URL, falling back to the user's global avatar.
func (m *Member) AvatarURL(size string) string {
	if m == nil {
		return ""
	}
	if m.Avatar == "" || m.GuildID == "" || m.User == nil {
		return m.User.AvatarURL(size)
	}
	ext := "png"
	if strings.HasPrefix(m.Avatar, "a_") {
		ext = "gif"
	}
	base := fmt.Sprintf("https://cdn.discordapp.com/guilds/%s/users/%s/avatars/%s.%s", m.GuildID, m.User.ID, m.Avatar, ext)
	if size != "" {
		return base + "?size=" + size
	}
	return base
}

type Role struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Color       int    `json:"color"`
	Position    int    `json:"position"`
	Permissions int64  `json:"permissions,string"`
}

type PremiumTier int

const (
	PremiumTierNone PremiumTier = 0
	PremiumTier1    PremiumTier = 1
	PremiumTier2    PremiumTier = 2
	PremiumTier3    PremiumTier = 3
)

type Guild struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	OwnerID     string      `json:"owner_id"`
	Roles       []*Role     `json:"roles"`
	Channels    []*Channel  `json:"channels"`
	Threads     []*Channel  `json:"threads"`
	Members     []*Member   `json:"members"`
	MemberCount int         `json:"member_count"`
	PremiumTier PremiumTier `json:"premium_tier"`
}

type Invite struct {
	Code    string   `json:"code"`
	Guild   *Guild   `json:"guild,omitempty"`
	Channel *Channel `json:"channel,omitempty"`
}

// --- Audit Log ---

type AuditLogAction int

const (
	AuditLogActionMessageDelete AuditLogAction = 72
)

type AuditLogOptions struct {
	ChannelID string `json:"channel_id,omitempty"`
	Count     string `json:"count,omitempty"`
}

type AuditLogEntry struct {
	ID         string           `json:"id"`
	TargetID   string           `json:"target_id,omitempty"`
	UserID     string           `json:"user_id,omitempty"`
	ActionType *AuditLogAction  `json:"action_type,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	Options    *AuditLogOptions `json:"options,omitempty"`
}

type GuildAuditLog struct {
	AuditLogEntries []*AuditLogEntry `json:"audit_log_entries"`
}

// --- Messages, Embeds, Attachments, Reactions ---

type MessageType int

const (
	MessageTypeDefault         MessageType = 0
	MessageTypeGuildMemberJoin MessageType = 7
	MessageTypeReply           MessageType = 19
)

type MessageFlags uint64

const (
	MessageFlagsSuppressEmbeds        MessageFlags = 1 << 2
	MessageFlagsEphemeral             MessageFlags = 1 << 6
	MessageFlagsSuppressNotifications MessageFlags = 1 << 12
	MessageFlagsIsComponentsV2        MessageFlags = 1 << 15
)

type AllowedMentionType string

const (
	AllowedMentionTypeRoles    AllowedMentionType = "roles"
	AllowedMentionTypeUsers    AllowedMentionType = "users"
	AllowedMentionTypeEveryone AllowedMentionType = "everyone"
)

type MessageAllowedMentions struct {
	Parse       []AllowedMentionType `json:"parse"`
	Roles       []string             `json:"roles,omitempty"`
	Users       []string             `json:"users,omitempty"`
	RepliedUser bool                 `json:"replied_user,omitempty"`
}

type MessageAttachment struct {
	ID          string `json:"id"`
	URL         string `json:"url"`
	ProxyURL    string `json:"proxy_url,omitempty"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	Size        int    `json:"size"`
}

type MessageEmbedField struct {
	Name   string `json:"name,omitempty"`
	Value  string `json:"value,omitempty"`
	Inline bool   `json:"inline,omitempty"`
}

type MessageEmbedFooter struct {
	Text    string `json:"text,omitempty"`
	IconURL string `json:"icon_url,omitempty"`
}

type MessageEmbedImage struct {
	URL      string `json:"url"`
	ProxyURL string `json:"proxy_url,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

type MessageEmbedThumbnail struct {
	URL      string `json:"url"`
	ProxyURL string `json:"proxy_url,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

type MessageEmbedAuthor struct {
	URL     string `json:"url,omitempty"`
	Name    string `json:"name,omitempty"`
	IconURL string `json:"icon_url,omitempty"`
}

type MessageEmbed struct {
	URL         string                 `json:"url,omitempty"`
	Type        string                 `json:"type,omitempty"`
	Title       string                 `json:"title,omitempty"`
	Description string                 `json:"description,omitempty"`
	Timestamp   string                 `json:"timestamp,omitempty"`
	Color       int                    `json:"color,omitempty"`
	Footer      *MessageEmbedFooter    `json:"footer,omitempty"`
	Image       *MessageEmbedImage     `json:"image,omitempty"`
	Thumbnail   *MessageEmbedThumbnail `json:"thumbnail,omitempty"`
	Author      *MessageEmbedAuthor    `json:"author,omitempty"`
	Fields      []*MessageEmbedField   `json:"fields,omitempty"`
}

type MessageReference struct {
	MessageID string `json:"message_id,omitempty"`
	ChannelID string `json:"channel_id,omitempty"`
	GuildID   string `json:"guild_id,omitempty"`
}

type MessageSnapshot struct {
	Message *Message `json:"message,omitempty"`
}

type Emoji struct {
	ID       string `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	Animated bool   `json:"animated,omitempty"`
}

// APIName returns the identifier Discord expects in reaction endpoints.
func (e *Emoji) APIName() string {
	if e.ID != "" {
		return e.Name + ":" + e.ID
	}
	return e.Name
}

type MessageReaction struct {
	UserID    string `json:"user_id"`
	MessageID string `json:"message_id"`
	Emoji     Emoji  `json:"emoji"`
	ChannelID string `json:"channel_id"`
	GuildID   string `json:"guild_id,omitempty"`
}

type Message struct {
	ID               string               `json:"id"`
	ChannelID        string               `json:"channel_id"`
	GuildID          string               `json:"guild_id,omitempty"`
	Content          string               `json:"content"`
	Timestamp        time.Time            `json:"timestamp"`
	EditedTimestamp  *time.Time           `json:"edited_timestamp,omitempty"`
	Author            *User                `json:"author,omitempty"`
	Member            *Member              `json:"member,omitempty"`
	Mentions          []*User              `json:"mentions,omitempty"`
	Attachments       []*MessageAttachment `json:"attachments,omitempty"`
	Embeds           []*MessageEmbed      `json:"embeds,omitempty"`
	Components       []MessageComponent   `json:"components,omitempty"`
	Type             MessageType          `json:"type"`
	Flags            MessageFlags         `json:"flags,omitempty"`
	Pinned            bool                 `json:"pinned,omitempty"`
	WebhookID         string               `json:"webhook_id,omitempty"`
	MessageReference  *MessageReference    `json:"message_reference,omitempty"`
	ReferencedMessage *Message            `json:"referenced_message,omitempty"`
	MessageSnapshots []MessageSnapshot    `json:"message_snapshots,omitempty"`
}

func (m *Message) UnmarshalJSON(data []byte) error {
	type alias Message
	var raw struct {
		alias
		Components []json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*m = Message(raw.alias)
	if len(raw.Components) > 0 {
		comps, err := unmarshalComponents(raw.Components)
		if err != nil {
			return err
		}
		m.Components = comps
	}
	return nil
}

type File struct {
	Name        string
	ContentType string
	Reader      io.Reader
}

type MessageSend struct {
	Content         string                  `json:"content,omitempty"`
	Embeds          []*MessageEmbed         `json:"embeds,omitempty"`
	Embed           *MessageEmbed           `json:"-"`
	Components      []MessageComponent      `json:"components,omitempty"`
	Files           []*File                 `json:"-"`
	AllowedMentions *MessageAllowedMentions `json:"allowed_mentions,omitempty"`
	Reference       *MessageReference       `json:"message_reference,omitempty"`
	Flags           MessageFlags            `json:"flags,omitempty"`
}

type MessageEdit struct {
	Content         *string                 `json:"content,omitempty"`
	Components      *[]MessageComponent     `json:"components,omitempty"`
	Embeds          *[]*MessageEmbed        `json:"embeds,omitempty"`
	AllowedMentions *MessageAllowedMentions `json:"allowed_mentions,omitempty"`
	Flags           MessageFlags            `json:"flags,omitempty"`
	Files           []*File                 `json:"-"`
	ID              string                  `json:"-"`
	Channel         string                  `json:"-"`
}

type WebhookEdit struct {
	Content         *string                 `json:"content,omitempty"`
	Components      *[]MessageComponent     `json:"components,omitempty"`
	Embeds          *[]*MessageEmbed        `json:"embeds,omitempty"`
	AllowedMentions *MessageAllowedMentions `json:"allowed_mentions,omitempty"`
	Files           []*File                 `json:"-"`
}

// --- Message Components (v1 & v2) ---

type ComponentType uint

const (
	ActionsRowComponent  ComponentType = 1
	ButtonComponent      ComponentType = 2
	TextInputComponent   ComponentType = 4
	TextDisplayComponent ComponentType = 10
	SeparatorComponent   ComponentType = 14
	ContainerComponent   ComponentType = 17
)

type MessageComponent interface {
	json.Marshaler
	Type() ComponentType
}

type ComponentEmoji struct {
	Name     string `json:"name,omitempty"`
	ID       string `json:"id,omitempty"`
	Animated bool   `json:"animated,omitempty"`
}

type ButtonStyle uint

const (
	PrimaryButton   ButtonStyle = 1
	SecondaryButton ButtonStyle = 2
	SuccessButton   ButtonStyle = 3
	DangerButton    ButtonStyle = 4
	LinkButton      ButtonStyle = 5
)

type Button struct {
	Label    string          `json:"label,omitempty"`
	Style    ButtonStyle     `json:"style"`
	Disabled bool            `json:"disabled,omitempty"`
	Emoji    *ComponentEmoji `json:"emoji,omitempty"`
	URL      string          `json:"url,omitempty"`
	CustomID string          `json:"custom_id,omitempty"`
}

func (Button) Type() ComponentType { return ButtonComponent }

func (b Button) MarshalJSON() ([]byte, error) {
	type buttonAlias Button
	return json.Marshal(struct {
		Type ComponentType `json:"type"`
		buttonAlias
	}{
		Type:        ButtonComponent,
		buttonAlias: buttonAlias(b),
	})
}

type TextInputStyle uint

const (
	TextInputShort     TextInputStyle = 1
	TextInputParagraph TextInputStyle = 2
)

type TextInput struct {
	CustomID    string         `json:"custom_id"`
	Label       string         `json:"label,omitempty"`
	Style       TextInputStyle `json:"style,omitempty"`
	Placeholder string         `json:"placeholder,omitempty"`
	Value       string         `json:"value,omitempty"`
	Required    bool           `json:"required,omitempty"`
	MinLength   int            `json:"min_length,omitempty"`
	MaxLength   int            `json:"max_length,omitempty"`
}

func (TextInput) Type() ComponentType { return TextInputComponent }

func (t TextInput) MarshalJSON() ([]byte, error) {
	type textInputAlias TextInput
	return json.Marshal(struct {
		Type ComponentType `json:"type"`
		textInputAlias
	}{
		Type:           TextInputComponent,
		textInputAlias: textInputAlias(t),
	})
}

type ActionsRow struct {
	Components []MessageComponent `json:"components"`
}

func (ActionsRow) Type() ComponentType { return ActionsRowComponent }

func (r ActionsRow) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type       ComponentType      `json:"type"`
		Components []MessageComponent `json:"components"`
	}{
		Type:       ActionsRowComponent,
		Components: r.Components,
	})
}

func (r *ActionsRow) UnmarshalJSON(data []byte) error {
	var raw struct {
		Components []json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	comps, err := unmarshalComponents(raw.Components)
	if err != nil {
		return err
	}
	r.Components = comps
	return nil
}

type TextDisplay struct {
	Content string `json:"content"`
}

func (TextDisplay) Type() ComponentType { return TextDisplayComponent }

func (t TextDisplay) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type    ComponentType `json:"type"`
		Content string        `json:"content"`
	}{
		Type:    TextDisplayComponent,
		Content: t.Content,
	})
}

type SeparatorSpacingSize uint

const (
	SeparatorSpacingSizeSmall SeparatorSpacingSize = 1
	SeparatorSpacingSizeLarge SeparatorSpacingSize = 2
)

type Separator struct {
	Divider *bool                 `json:"divider,omitempty"`
	Spacing *SeparatorSpacingSize `json:"spacing,omitempty"`
}

func (Separator) Type() ComponentType { return SeparatorComponent }

func (s Separator) MarshalJSON() ([]byte, error) {
	type sepAlias Separator
	return json.Marshal(struct {
		Type ComponentType `json:"type"`
		sepAlias
	}{
		Type:     SeparatorComponent,
		sepAlias: sepAlias(s),
	})
}

type Container struct {
	AccentColor *int               `json:"accent_color,omitempty"`
	Spoiler     bool               `json:"spoiler,omitempty"`
	Components  []MessageComponent `json:"components"`
}

func (Container) Type() ComponentType { return ContainerComponent }

func (c Container) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type        ComponentType      `json:"type"`
		AccentColor *int               `json:"accent_color,omitempty"`
		Spoiler     bool               `json:"spoiler,omitempty"`
		Components  []MessageComponent `json:"components"`
	}{
		Type:        ContainerComponent,
		AccentColor: c.AccentColor,
		Spoiler:     c.Spoiler,
		Components:  c.Components,
	})
}

func (c *Container) UnmarshalJSON(data []byte) error {
	var raw struct {
		AccentColor *int              `json:"accent_color,omitempty"`
		Spoiler     bool              `json:"spoiler,omitempty"`
		Components  []json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	comps, err := unmarshalComponents(raw.Components)
	if err != nil {
		return err
	}
	c.AccentColor = raw.AccentColor
	c.Spoiler = raw.Spoiler
	c.Components = comps
	return nil
}

type unknownComponent struct {
	Typ ComponentType `json:"type"`
	Raw json.RawMessage
}

func (u unknownComponent) Type() ComponentType         { return u.Typ }
func (u unknownComponent) MarshalJSON() ([]byte, error) { return u.Raw, nil }

func unmarshalComponents(raws []json.RawMessage) ([]MessageComponent, error) {
	out := make([]MessageComponent, 0, len(raws))
	for _, raw := range raws {
		var head struct {
			Type ComponentType `json:"type"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return nil, err
		}
		switch head.Type {
		case ActionsRowComponent:
			var v ActionsRow
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			out = append(out, &v)
		case ButtonComponent:
			var v Button
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			out = append(out, &v)
		case TextInputComponent:
			var v TextInput
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			out = append(out, &v)
		case TextDisplayComponent:
			var v TextDisplay
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			out = append(out, &v)
		case SeparatorComponent:
			var v Separator
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			out = append(out, &v)
		case ContainerComponent:
			var v Container
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			out = append(out, &v)
		default:
			out = append(out, &unknownComponent{Typ: head.Type, Raw: append([]byte(nil), raw...)})
		}
	}
	return out, nil
}

// --- Application Commands & Interactions ---

type ApplicationCommandOptionType uint8

const (
	ApplicationCommandOptionSubCommand      ApplicationCommandOptionType = 1
	ApplicationCommandOptionSubCommandGroup ApplicationCommandOptionType = 2
	ApplicationCommandOptionString          ApplicationCommandOptionType = 3
	ApplicationCommandOptionInteger         ApplicationCommandOptionType = 4
	ApplicationCommandOptionBoolean         ApplicationCommandOptionType = 5
	ApplicationCommandOptionUser            ApplicationCommandOptionType = 6
	ApplicationCommandOptionChannel         ApplicationCommandOptionType = 7
	ApplicationCommandOptionRole            ApplicationCommandOptionType = 8
)

type ApplicationCommandOption struct {
	Type         ApplicationCommandOptionType `json:"type"`
	Name         string                       `json:"name"`
	Description  string                       `json:"description,omitempty"`
	Required     bool                         `json:"required,omitempty"`
	Options      []*ApplicationCommandOption  `json:"options,omitempty"`
	ChannelTypes []ChannelType                `json:"channel_types,omitempty"`
	MinLength    *int                         `json:"min_length,omitempty"`
	MaxLength    int                          `json:"max_length,omitempty"`
}

type ApplicationCommand struct {
	ID                       string                      `json:"id,omitempty"`
	ApplicationID            string                      `json:"application_id,omitempty"`
	GuildID                  string                      `json:"guild_id,omitempty"`
	Name                     string                      `json:"name"`
	Description              string                      `json:"description,omitempty"`
	DefaultMemberPermissions *int64                      `json:"default_member_permissions,string,omitempty"`
	DMPermission             *bool                       `json:"dm_permission,omitempty"`
	Options                  []*ApplicationCommandOption `json:"options,omitempty"`
}

type InteractionType uint8

const (
	InteractionPing               InteractionType = 1
	InteractionApplicationCommand InteractionType = 2
	InteractionMessageComponent   InteractionType = 3
	InteractionModalSubmit        InteractionType = 5
)

func (t InteractionType) String() string {
	switch t {
	case InteractionPing:
		return "Ping"
	case InteractionApplicationCommand:
		return "ApplicationCommand"
	case InteractionMessageComponent:
		return "MessageComponent"
	case InteractionModalSubmit:
		return "ModalSubmit"
	default:
		return fmt.Sprintf("InteractionType(%d)", t)
	}
}

type InteractionResponseType uint8

const (
	InteractionResponsePong                             InteractionResponseType = 1
	InteractionResponseChannelMessageWithSource         InteractionResponseType = 4
	InteractionResponseDeferredChannelMessageWithSource InteractionResponseType = 5
	InteractionResponseDeferredMessageUpdate            InteractionResponseType = 6
	InteractionResponseUpdateMessage                    InteractionResponseType = 7
	InteractionResponseModal                            InteractionResponseType = 9
)

type InteractionResponse struct {
	Type InteractionResponseType  `json:"type"`
	Data *InteractionResponseData `json:"data,omitempty"`
}

type InteractionResponseData struct {
	Content         string                  `json:"content,omitempty"`
	Components      []MessageComponent      `json:"components,omitempty"`
	Embeds          []*MessageEmbed         `json:"embeds,omitempty"`
	AllowedMentions *MessageAllowedMentions `json:"allowed_mentions,omitempty"`
	Flags           MessageFlags            `json:"flags,omitempty"`
	CustomID        string                  `json:"custom_id,omitempty"`
	Title           string                  `json:"title,omitempty"`
	Files           []*File                 `json:"-"`
}

type InteractionData interface {
	Type() InteractionType
}

type ApplicationCommandInteractionDataResolved struct {
	Users    map[string]*User    `json:"users,omitempty"`
	Members  map[string]*Member  `json:"members,omitempty"`
	Roles    map[string]*Role    `json:"roles,omitempty"`
	Channels map[string]*Channel `json:"channels,omitempty"`
}

type ApplicationCommandInteractionDataOption struct {
	Name    string                                     `json:"name"`
	Type    ApplicationCommandOptionType               `json:"type"`
	Value   any                                        `json:"value,omitempty"`
	Options []*ApplicationCommandInteractionDataOption `json:"options,omitempty"`
}

func (o *ApplicationCommandInteractionDataOption) StringValue() string {
	if s, ok := o.Value.(string); ok {
		return s
	}
	return ""
}

func (o *ApplicationCommandInteractionDataOption) BoolValue() bool {
	if b, ok := o.Value.(bool); ok {
		return b
	}
	return false
}

func (o *ApplicationCommandInteractionDataOption) IntValue() int64 {
	switch v := o.Value.(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

func (o *ApplicationCommandInteractionDataOption) FloatValue() float64 {
	if f, ok := o.Value.(float64); ok {
		return f
	}
	return 0
}

func (o *ApplicationCommandInteractionDataOption) UserValue(s *Session) *User {
	id, _ := o.Value.(string)
	if id == "" {
		return nil
	}
	if s != nil {
		if u, err := s.User(id); err == nil {
			return u
		}
	}
	return &User{ID: id}
}

func (o *ApplicationCommandInteractionDataOption) ChannelValue(s *Session) *Channel {
	id, _ := o.Value.(string)
	if id == "" {
		return nil
	}
	if s != nil {
		if ch, err := s.State.Channel(id); err == nil {
			return ch
		}
		if ch, err := s.Channel(id); err == nil {
			return ch
		}
	}
	return &Channel{ID: id}
}

type ApplicationCommandInteractionData struct {
	ID       string                                     `json:"id"`
	Name     string                                     `json:"name"`
	Resolved *ApplicationCommandInteractionDataResolved `json:"resolved,omitempty"`
	Options  []*ApplicationCommandInteractionDataOption `json:"options,omitempty"`
}

func (ApplicationCommandInteractionData) Type() InteractionType {
	return InteractionApplicationCommand
}

type MessageComponentInteractionData struct {
	CustomID      string        `json:"custom_id"`
	ComponentType ComponentType `json:"component_type"`
	Values        []string      `json:"values,omitempty"`
}

func (MessageComponentInteractionData) Type() InteractionType {
	return InteractionMessageComponent
}

type ModalSubmitInteractionData struct {
	CustomID   string             `json:"custom_id"`
	Components []MessageComponent `json:"components"`
}

func (ModalSubmitInteractionData) Type() InteractionType {
	return InteractionModalSubmit
}

func (d *ModalSubmitInteractionData) UnmarshalJSON(data []byte) error {
	var raw struct {
		CustomID   string            `json:"custom_id"`
		Components []json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	d.CustomID = raw.CustomID
	comps, err := unmarshalComponents(raw.Components)
	if err != nil {
		return err
	}
	d.Components = comps
	return nil
}

type Interaction struct {
	ID        string          `json:"id"`
	AppID     string          `json:"application_id"`
	Type      InteractionType `json:"type"`
	Data      InteractionData `json:"data,omitempty"`
	GuildID   string          `json:"guild_id,omitempty"`
	ChannelID string          `json:"channel_id,omitempty"`
	Message   *Message        `json:"message,omitempty"`
	Member    *Member         `json:"member,omitempty"`
	User      *User           `json:"user,omitempty"`
	Token     string          `json:"token"`
	Version   int             `json:"version"`
}

func (i *Interaction) ApplicationCommandData() ApplicationCommandInteractionData {
	if d, ok := i.Data.(ApplicationCommandInteractionData); ok {
		return d
	}
	if d, ok := i.Data.(*ApplicationCommandInteractionData); ok && d != nil {
		return *d
	}
	return ApplicationCommandInteractionData{}
}

func (i *Interaction) MessageComponentData() MessageComponentInteractionData {
	if d, ok := i.Data.(MessageComponentInteractionData); ok {
		return d
	}
	if d, ok := i.Data.(*MessageComponentInteractionData); ok && d != nil {
		return *d
	}
	return MessageComponentInteractionData{}
}

func (i *Interaction) ModalSubmitData() ModalSubmitInteractionData {
	if d, ok := i.Data.(ModalSubmitInteractionData); ok {
		return d
	}
	if d, ok := i.Data.(*ModalSubmitInteractionData); ok && d != nil {
		return *d
	}
	return ModalSubmitInteractionData{}
}

func (i *Interaction) UnmarshalJSON(data []byte) error {
	type alias Interaction
	var raw struct {
		alias
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*i = Interaction(raw.alias)
	if len(raw.Data) == 0 || string(raw.Data) == "null" {
		return nil
	}
	switch i.Type {
	case InteractionApplicationCommand:
		var d ApplicationCommandInteractionData
		if err := json.Unmarshal(raw.Data, &d); err != nil {
			return err
		}
		i.Data = d
	case InteractionMessageComponent:
		var d MessageComponentInteractionData
		if err := json.Unmarshal(raw.Data, &d); err != nil {
			return err
		}
		i.Data = d
	case InteractionModalSubmit:
		var d ModalSubmitInteractionData
		if err := json.Unmarshal(raw.Data, &d); err != nil {
			return err
		}
		i.Data = d
	}
	return nil
}

// --- Gateway Events ---

// Event is a raw gateway payload.
type Event struct {
	Operation int             `json:"op"`
	Sequence  int64           `json:"s"`
	Type      string          `json:"t"`
	RawData   json.RawMessage `json:"d"`
	Struct    any             `json:"-"`
}

type Ready struct {
	Version          int      `json:"v"`
	SessionID        string   `json:"session_id"`
	ResumeGatewayURL string   `json:"resume_gateway_url"`
	User             *User    `json:"user"`
	Guilds           []*Guild `json:"guilds"`
}

type Resumed struct{}

type Disconnect struct{}

type GuildCreate struct {
	*Guild
}

type GuildUpdate struct {
	*Guild
}

type GuildDelete struct {
	*Guild
}

type GuildMemberAdd struct {
	*Member
}

type GuildMemberRemove struct {
	*Member
}

type GuildMemberUpdate struct {
	*Member
}

type GuildRoleCreate struct {
	GuildID string `json:"guild_id"`
	Role    *Role  `json:"role"`
}

type GuildRoleUpdate struct {
	GuildID string `json:"guild_id"`
	Role    *Role  `json:"role"`
}

type GuildRoleDelete struct {
	GuildID string `json:"guild_id"`
	RoleID  string `json:"role_id"`
}

type ChannelCreate struct {
	*Channel
}

type ChannelUpdate struct {
	*Channel
}

type ChannelDelete struct {
	*Channel
}

type MessageCreate struct {
	*Message
}

type MessageUpdate struct {
	*Message
	BeforeUpdate *Message `json:"-"`
}

type MessageDelete struct {
	*Message
	BeforeDelete *Message `json:"-"`
}

type MessageDeleteBulk struct {
	Messages  []string `json:"ids"`
	ChannelID string   `json:"channel_id"`
	GuildID   string   `json:"guild_id,omitempty"`
}

type MessageReactionAdd struct {
	*MessageReaction
	Member *Member `json:"member,omitempty"`
}

type MessageReactionRemove struct {
	*MessageReaction
}

type InteractionCreate struct {
	*Interaction
}

// Identify holds the Gateway Identify parameters configured on Session.
type Identify struct {
	Token      string             `json:"token"`
	Properties IdentifyProperties `json:"properties"`
	Intents    Intent             `json:"intents"`
}

type IdentifyProperties struct {
	OS      string `json:"os"`
	Browser string `json:"browser"`
	Device  string `json:"device"`
}
