package discord

import (
	"errors"
	"sync"
)

var (
	ErrNilState      = errors.New("state not instantiated")
	ErrStateNotFound = errors.New("state cache entry not found")
)

// State is a thread-safe in-memory cache of Discord gateway state.
type State struct {
	sync.RWMutex
	Ready

	MaxMessageCount    int
	TrackChannels      bool
	TrackThreads       bool
	TrackEmojis        bool
	TrackMembers       bool
	TrackThreadMembers bool
	TrackRoles         bool
	TrackVoice         bool
	TrackPresences     bool
	TrackStickers      bool

	guildMap   map[string]*Guild
	channelMap map[string]*Channel
	memberMap  map[string]map[string]*Member // guildID -> userID -> *Member
}

// NewState creates an initialized State with default tracking enabled.
func NewState() *State {
	return &State{
		TrackChannels:      true,
		TrackThreads:       true,
		TrackEmojis:        true,
		TrackMembers:       true,
		TrackThreadMembers: true,
		TrackRoles:         true,
		TrackVoice:         true,
		TrackPresences:     true,
		TrackStickers:      true,
		guildMap:           make(map[string]*Guild),
		channelMap:         make(map[string]*Channel),
		memberMap:          make(map[string]map[string]*Member),
	}
}

func (s *State) initMapsLocked() {
	if s.guildMap == nil {
		s.guildMap = make(map[string]*Guild)
	}
	if s.channelMap == nil {
		s.channelMap = make(map[string]*Channel)
	}
	if s.memberMap == nil {
		s.memberMap = make(map[string]map[string]*Member)
	}
}

// Guild returns the cached guild with the given ID.
func (s *State) Guild(guildID string) (*Guild, error) {
	if s == nil {
		return nil, ErrNilState
	}
	s.RLock()
	defer s.RUnlock()
	if g, ok := s.guildMap[guildID]; ok {
		return g, nil
	}
	for _, g := range s.Guilds {
		if g != nil && g.ID == guildID {
			return g, nil
		}
	}
	return nil, ErrStateNotFound
}

// GuildAdd inserts or replaces a guild in the cache, indexing its channels and members.
func (s *State) GuildAdd(g *Guild) error {
	if s == nil {
		return ErrNilState
	}
	if g == nil || g.ID == "" {
		return ErrStateNotFound
	}
	s.Lock()
	defer s.Unlock()
	s.initMapsLocked()

	if prev, ok := s.guildMap[g.ID]; ok {
		// Preserve existing fields if the update omits them.
		if len(g.Channels) == 0 && len(prev.Channels) > 0 {
			g.Channels = prev.Channels
		}
		if len(g.Members) == 0 && len(prev.Members) > 0 {
			g.Members = prev.Members
		}
		if len(g.Roles) == 0 && len(prev.Roles) > 0 {
			g.Roles = prev.Roles
		}
		for i, existing := range s.Guilds {
			if existing != nil && existing.ID == g.ID {
				s.Guilds[i] = g
				break
			}
		}
	} else {
		s.Guilds = append(s.Guilds, g)
	}
	s.guildMap[g.ID] = g

	if s.TrackChannels {
		for _, ch := range g.Channels {
			if ch == nil {
				continue
			}
			if ch.GuildID == "" {
				ch.GuildID = g.ID
			}
			s.channelMap[ch.ID] = ch
		}
	}
	if s.TrackThreads {
		for _, th := range g.Threads {
			if th == nil {
				continue
			}
			if th.GuildID == "" {
				th.GuildID = g.ID
			}
			s.channelMap[th.ID] = th
		}
	}
	if s.TrackMembers {
		mm := s.memberMap[g.ID]
		if mm == nil {
			mm = make(map[string]*Member, len(g.Members))
			s.memberMap[g.ID] = mm
		}
		for _, m := range g.Members {
			if m == nil || m.User == nil {
				continue
			}
			if m.GuildID == "" {
				m.GuildID = g.ID
			}
			mm[m.User.ID] = m
		}
	}
	return nil
}

// GuildRemove removes a guild and its indexed channels/members from the cache.
func (s *State) GuildRemove(g *Guild) error {
	if s == nil {
		return ErrNilState
	}
	if g == nil || g.ID == "" {
		return ErrStateNotFound
	}
	s.Lock()
	defer s.Unlock()

	if prev, ok := s.guildMap[g.ID]; ok {
		for _, ch := range prev.Channels {
			if ch != nil {
				delete(s.channelMap, ch.ID)
			}
		}
		for _, th := range prev.Threads {
			if th != nil {
				delete(s.channelMap, th.ID)
			}
		}
		delete(s.guildMap, g.ID)
	}
	delete(s.memberMap, g.ID)
	for i, existing := range s.Guilds {
		if existing != nil && existing.ID == g.ID {
			s.Guilds = append(s.Guilds[:i], s.Guilds[i+1:]...)
			return nil
		}
	}
	return ErrStateNotFound
}

// Channel returns the cached channel with the given ID.
func (s *State) Channel(channelID string) (*Channel, error) {
	if s == nil {
		return nil, ErrNilState
	}
	s.RLock()
	defer s.RUnlock()
	if ch, ok := s.channelMap[channelID]; ok {
		return ch, nil
	}
	for _, g := range s.Guilds {
		if g == nil {
			continue
		}
		for _, ch := range g.Channels {
			if ch != nil && ch.ID == channelID {
				return ch, nil
			}
		}
	}
	return nil, ErrStateNotFound
}

// ChannelAdd inserts or updates a channel in the cache.
func (s *State) ChannelAdd(c *Channel) error {
	if s == nil {
		return ErrNilState
	}
	if c == nil || c.ID == "" {
		return ErrStateNotFound
	}
	s.Lock()
	defer s.Unlock()
	s.initMapsLocked()

	s.channelMap[c.ID] = c
	if c.GuildID != "" {
		if g, ok := s.guildMap[c.GuildID]; ok {
			replaced := false
			for i, existing := range g.Channels {
				if existing != nil && existing.ID == c.ID {
					g.Channels[i] = c
					replaced = true
					break
				}
			}
			if !replaced {
				g.Channels = append(g.Channels, c)
			}
		}
	}
	return nil
}

// ChannelRemove removes a channel from the cache.
func (s *State) ChannelRemove(c *Channel) error {
	if s == nil {
		return ErrNilState
	}
	if c == nil || c.ID == "" {
		return ErrStateNotFound
	}
	s.Lock()
	defer s.Unlock()

	delete(s.channelMap, c.ID)
	if c.GuildID != "" {
		if g, ok := s.guildMap[c.GuildID]; ok {
			for i, existing := range g.Channels {
				if existing != nil && existing.ID == c.ID {
					g.Channels = append(g.Channels[:i], g.Channels[i+1:]...)
					break
				}
			}
		}
	}
	return nil
}

// Member returns the cached member for (guildID, userID).
func (s *State) Member(guildID, userID string) (*Member, error) {
	if s == nil {
		return nil, ErrNilState
	}
	s.RLock()
	defer s.RUnlock()
	if mm, ok := s.memberMap[guildID]; ok {
		if m, ok := mm[userID]; ok {
			return m, nil
		}
	}
	if g, ok := s.guildMap[guildID]; ok {
		for _, m := range g.Members {
			if m != nil && m.User != nil && m.User.ID == userID {
				return m, nil
			}
		}
	}
	return nil, ErrStateNotFound
}

// MemberAdd inserts or updates a member in the cache.
func (s *State) MemberAdd(m *Member) error {
	if s == nil {
		return ErrNilState
	}
	if m == nil || m.User == nil || m.GuildID == "" {
		return ErrStateNotFound
	}
	s.Lock()
	defer s.Unlock()
	s.initMapsLocked()

	mm := s.memberMap[m.GuildID]
	if mm == nil {
		mm = make(map[string]*Member)
		s.memberMap[m.GuildID] = mm
	}
	mm[m.User.ID] = m

	if g, ok := s.guildMap[m.GuildID]; ok {
		replaced := false
		for i, existing := range g.Members {
			if existing != nil && existing.User != nil && existing.User.ID == m.User.ID {
				g.Members[i] = m
				replaced = true
				break
			}
		}
		if !replaced {
			g.Members = append(g.Members, m)
		}
	}
	return nil
}

// MemberRemove removes a member from the cache.
func (s *State) MemberRemove(m *Member) error {
	if s == nil {
		return ErrNilState
	}
	if m == nil || m.User == nil || m.GuildID == "" {
		return ErrStateNotFound
	}
	s.Lock()
	defer s.Unlock()

	if mm, ok := s.memberMap[m.GuildID]; ok {
		delete(mm, m.User.ID)
	}
	if g, ok := s.guildMap[m.GuildID]; ok {
		for i, existing := range g.Members {
			if existing != nil && existing.User != nil && existing.User.ID == m.User.ID {
				g.Members = append(g.Members[:i], g.Members[i+1:]...)
				return nil
			}
		}
	}
	return nil
}

// RoleAdd inserts or updates a role on a cached guild.
func (s *State) RoleAdd(guildID string, r *Role) error {
	if s == nil {
		return ErrNilState
	}
	if r == nil || guildID == "" {
		return ErrStateNotFound
	}
	s.Lock()
	defer s.Unlock()
	g, ok := s.guildMap[guildID]
	if !ok {
		return ErrStateNotFound
	}
	for i, existing := range g.Roles {
		if existing != nil && existing.ID == r.ID {
			g.Roles[i] = r
			return nil
		}
	}
	g.Roles = append(g.Roles, r)
	return nil
}

// RoleRemove deletes a role from a cached guild.
func (s *State) RoleRemove(guildID, roleID string) error {
	if s == nil {
		return ErrNilState
	}
	s.Lock()
	defer s.Unlock()
	g, ok := s.guildMap[guildID]
	if !ok {
		return ErrStateNotFound
	}
	for i, existing := range g.Roles {
		if existing != nil && existing.ID == roleID {
			g.Roles = append(g.Roles[:i], g.Roles[i+1:]...)
			return nil
		}
	}
	return nil
}

// UserChannelPermissions computes the effective permission bitmask for userID in channelID
// using the cached guild, roles, member, and channel permission overwrites.
func (s *State) UserChannelPermissions(userID, channelID string) (int64, error) {
	if s == nil {
		return 0, ErrNilState
	}
	ch, err := s.Channel(channelID)
	if err != nil {
		return 0, err
	}
	g, err := s.Guild(ch.GuildID)
	if err != nil {
		return 0, err
	}
	m, err := s.Member(g.ID, userID)
	if err != nil {
		return 0, err
	}
	s.RLock()
	defer s.RUnlock()
	return computeMemberPermissions(g, ch, userID, m.Roles), nil
}

func computeMemberPermissions(g *Guild, ch *Channel, userID string, roles []string) int64 {
	if userID == g.OwnerID {
		return PermissionAll
	}

	var perms int64
	roleSet := make(map[string]struct{}, len(roles))
	for _, id := range roles {
		roleSet[id] = struct{}{}
	}
	for _, r := range g.Roles {
		if r == nil {
			continue
		}
		if r.ID == g.ID {
			perms |= r.Permissions
		} else if _, ok := roleSet[r.ID]; ok {
			perms |= r.Permissions
		}
	}

	if perms&PermissionAdministrator == PermissionAdministrator {
		return PermissionAll
	}

	// Apply @everyone overwrite first.
	for _, ov := range ch.PermissionOverwrites {
		if ov != nil && ov.Type == PermissionOverwriteTypeRole && ov.ID == g.ID {
			perms &^= ov.Deny
			perms |= ov.Allow
			break
		}
	}

	// Apply combined role overwrites.
	var roleAllow, roleDeny int64
	for _, ov := range ch.PermissionOverwrites {
		if ov != nil && ov.Type == PermissionOverwriteTypeRole {
			if _, ok := roleSet[ov.ID]; ok {
				roleDeny |= ov.Deny
				roleAllow |= ov.Allow
			}
		}
	}
	perms &^= roleDeny
	perms |= roleAllow

	// Apply member-specific overwrite last.
	for _, ov := range ch.PermissionOverwrites {
		if ov != nil && ov.Type == PermissionOverwriteTypeMember && ov.ID == userID {
			perms &^= ov.Deny
			perms |= ov.Allow
			break
		}
	}

	if perms&PermissionAdministrator == PermissionAdministrator {
		return PermissionAll
	}
	return perms
}

// onEvent updates the State cache from a decoded gateway event.
func (s *State) onEvent(ev any) {
	if s == nil {
		return
	}
	switch e := ev.(type) {
	case *Ready:
		s.Lock()
		s.Ready = *e
		s.initMapsLocked()
		for _, g := range e.Guilds {
			if g != nil && g.ID != "" {
				s.guildMap[g.ID] = g
			}
		}
		s.Unlock()
	case *GuildCreate:
		_ = s.GuildAdd(e.Guild)
	case *GuildUpdate:
		_ = s.GuildAdd(e.Guild)
	case *GuildDelete:
		_ = s.GuildRemove(e.Guild)
	case *GuildMemberAdd:
		if s.TrackMembers {
			_ = s.MemberAdd(e.Member)
		}
	case *GuildMemberUpdate:
		if s.TrackMembers {
			_ = s.MemberAdd(e.Member)
		}
	case *GuildMemberRemove:
		if s.TrackMembers {
			_ = s.MemberRemove(e.Member)
		}
	case *GuildRoleCreate:
		if s.TrackRoles {
			_ = s.RoleAdd(e.GuildID, e.Role)
		}
	case *GuildRoleUpdate:
		if s.TrackRoles {
			_ = s.RoleAdd(e.GuildID, e.Role)
		}
	case *GuildRoleDelete:
		if s.TrackRoles {
			_ = s.RoleRemove(e.GuildID, e.RoleID)
		}
	case *ChannelCreate:
		if s.TrackChannels {
			_ = s.ChannelAdd(e.Channel)
		}
	case *ChannelUpdate:
		if s.TrackChannels {
			_ = s.ChannelAdd(e.Channel)
		}
	case *ChannelDelete:
		if s.TrackChannels {
			_ = s.ChannelRemove(e.Channel)
		}
	}
}
