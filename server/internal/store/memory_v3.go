package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"
)

type memorySnapshot struct {
	NextID          int64                               `json:"next_id"`
	Users           map[string]*models.User             `json:"users"`
	Invites         map[string]*models.InviteCode       `json:"invites"`
	Settings        models.SystemSettings               `json:"settings"`
	Friends         map[string]map[string]string        `json:"friends"`
	Groups          map[string]*models.Group            `json:"groups"`
	Messages        map[string]*models.AuditMessage     `json:"messages"`
	MessageOrder    []string                            `json:"message_order"`
	Folders         map[string]*models.Folder           `json:"folders"`
	QuickReplies    map[string]*models.QuickReply       `json:"quick_replies"`
	MediaFiles      map[string]*models.MediaFile        `json:"media_files"`
	Releases        []models.AppRelease                 `json:"releases"`
	Pinned          map[string]*models.PinnedMessage    `json:"pinned"`
	Reactions       map[string]map[string][]string      `json:"reactions"`
	Polls           map[string]*models.Poll             `json:"polls"`
	Scheduled       map[string]*models.ScheduledMessage `json:"scheduled"`
	ChannelPrefs    map[string]models.ChannelPref       `json:"channel_prefs"`
	StickerPacks    map[string]*models.StickerPack      `json:"sticker_packs"`
	Sessions        map[string]*models.UserSession      `json:"sessions"`
	ForumTopics     map[string]*models.ForumTopic       `json:"forum_topics"`
	MultiPins       map[string][]models.PinnedMessage   `json:"multi_pins"`
	ChannelComments map[string][]models.ChannelComment  `json:"channel_comments"`
	AuditLogs         []models.AdminAuditLog                        `json:"audit_logs"`
	ChannelReadStates map[string]map[string]models.ChannelReadState `json:"channel_read_states,omitempty"`
	MTProtoAuthKeys   map[int64]*models.MTProtoAuthKey              `json:"mtproto_auth_keys,omitempty"`
	MTProtoMsgGoToTG  map[string]int                                `json:"mtproto_msg_go_to_tg,omitempty"`
	MTProtoMsgTGToGo  map[int]string                                `json:"mtproto_msg_tg_to_go,omitempty"`
	MTProtoNextMsgID  int                                           `json:"mtproto_next_msg_id,omitempty"`
	MTProtoFileGoToTG map[string]int64                              `json:"mtproto_file_go_to_tg,omitempty"`
	MTProtoFileTGToGo map[int64]string                              `json:"mtproto_file_tg_to_go,omitempty"`
}

// EnableSnapshot configures optional atomic JSON snapshot persistence so single-container
// free cloud hosts (Render / HuggingFace Spaces) retain state cleanly without external DBs.
func (m *MemoryStore) EnableSnapshot(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapshotPath = path
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var snap memorySnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	if snap.NextID > 0 {
		m.nextID = snap.NextID
	}
	if snap.Users != nil {
		m.users = snap.Users
	}
	if snap.Invites != nil {
		m.invites = snap.Invites
	}
	if snap.Settings.RegistrationMode != "" {
		m.settings = snap.Settings
	}
	if snap.Friends != nil {
		m.friends = snap.Friends
	}
	if snap.Groups != nil {
		m.groups = snap.Groups
	}
	if snap.Messages != nil {
		m.messages = snap.Messages
	}
	if snap.MessageOrder != nil {
		m.messageOrder = snap.MessageOrder
	}
	if snap.Folders != nil {
		m.folders = snap.Folders
	}
	if snap.QuickReplies != nil {
		m.quickReplies = snap.QuickReplies
	}
	if snap.MediaFiles != nil {
		m.mediaFiles = snap.MediaFiles
	}
	if snap.Releases != nil {
		m.releases = snap.Releases
	}
	if snap.Pinned != nil {
		m.pinned = snap.Pinned
	}
	if snap.Reactions != nil {
		m.reactions = snap.Reactions
	}
	if snap.Polls != nil {
		m.polls = snap.Polls
	}
	if snap.Scheduled != nil {
		m.scheduled = snap.Scheduled
	}
	if snap.ChannelPrefs != nil {
		m.channelPrefs = snap.ChannelPrefs
	}
	if snap.StickerPacks != nil {
		m.stickerPacks = snap.StickerPacks
	}
	if snap.Sessions != nil {
		m.sessions = snap.Sessions
	}
	if snap.ForumTopics != nil {
		m.forumTopics = snap.ForumTopics
	}
	if snap.MultiPins != nil {
		m.multiPins = snap.MultiPins
	}
	if snap.ChannelComments != nil {
		m.channelComments = snap.ChannelComments
	}
	if snap.AuditLogs != nil {
		m.auditLogs = snap.AuditLogs
	}
	if snap.ChannelReadStates != nil {
		m.channelReadStates = snap.ChannelReadStates
	}
	if snap.MTProtoAuthKeys != nil {
		m.mtprotoAuthKeys = snap.MTProtoAuthKeys
	}
	if snap.MTProtoMsgGoToTG != nil {
		m.mtprotoMsgGoToTG = snap.MTProtoMsgGoToTG
	}
	if snap.MTProtoMsgTGToGo != nil {
		m.mtprotoMsgTGToGo = snap.MTProtoMsgTGToGo
	}
	if snap.MTProtoNextMsgID > 0 {
		m.mtprotoNextMsgID = snap.MTProtoNextMsgID
	}
	if snap.MTProtoFileGoToTG != nil {
		m.mtprotoFileGoToTG = snap.MTProtoFileGoToTG
	}
	if snap.MTProtoFileTGToGo != nil {
		m.mtprotoFileTGToGo = snap.MTProtoFileTGToGo
	}
	// If snapshot predates v3.1 (all flags false), restore defaults
	if snap.Settings.RegistrationMode != "" && !snap.Settings.Features.AllowSendImage && !snap.Settings.Features.AllowSendFile && !snap.Settings.Features.AllowUserRegister && !snap.Settings.AdminBypassFlags {
		m.settings.AdminBypassFlags = true
		m.settings.Features = models.DefaultFeatureFlags()
	}
	// Rebuild v3.1/v3.2 in-memory indexes from snapshot
	m.usersByUsername = make(map[string]string, len(m.users))
	m.usersByPhone = make(map[string]string)
	for uid, u := range m.users {
		if u.Username != "" {
			m.usersByUsername[strings.ToLower(strings.TrimSpace(u.Username))] = uid
		}
		if u.Phone != "" {
			m.usersByPhone[u.Phone] = uid
		}
	}
	m.mediaBySHA256 = make(map[string]string, len(m.mediaFiles))
	for fid, mf := range m.mediaFiles {
		if mf != nil && mf.SHA256 != "" {
			m.mediaBySHA256[mf.SHA256] = fid
		}
	}
	m.msgsByChannel = make(map[string][]*models.AuditMessage)
	for _, id := range m.messageOrder {
		if msg, ok := m.messages[id]; ok {
			ck := memChannelKey(msg.ChannelID, msg.ChannelType)
			m.msgsByChannel[ck] = append(m.msgsByChannel[ck], msg)
		}
	}
	m.userGroups = make(map[string]map[string]struct{})
	m.groupMemberSet = make(map[string]map[string]struct{})
	m.groupMemberJoinedAt = make(map[string]map[string]time.Time)
	for gid, g := range m.groups {
		g.MemberCount = len(g.MemberUIDs)
		set := make(map[string]struct{}, len(g.MemberUIDs))
		jm := make(map[string]time.Time, len(g.MemberUIDs))
		for _, uid := range g.MemberUIDs {
			set[uid] = struct{}{}
			jm[uid] = g.CreatedAt
			if m.userGroups[uid] == nil {
				m.userGroups[uid] = make(map[string]struct{})
			}
			m.userGroups[uid][gid] = struct{}{}
		}
		m.groupMemberSet[gid] = set
		m.groupMemberJoinedAt[gid] = jm
	}
	return nil
}

func (m *MemoryStore) StartSnapshotLoop(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			m.saveSnapshot()
			return
		case <-ticker.C:
			m.saveSnapshot()
		}
	}
}

func (m *MemoryStore) saveSnapshot() {
	m.mu.RLock()
	path := m.snapshotPath
	if path == "" {
		m.mu.RUnlock()
		return
	}
	snap := memorySnapshot{
		NextID:            m.nextID,
		Users:             m.users,
		Invites:           m.invites,
		Settings:          m.settings,
		Friends:           m.friends,
		Groups:            m.groups,
		Messages:          m.messages,
		MessageOrder:      m.messageOrder,
		Folders:           m.folders,
		QuickReplies:      m.quickReplies,
		MediaFiles:        m.mediaFiles,
		Releases:          m.releases,
		Pinned:            m.pinned,
		Reactions:         m.reactions,
		Polls:             m.polls,
		Scheduled:         m.scheduled,
		ChannelPrefs:      m.channelPrefs,
		StickerPacks:      m.stickerPacks,
		Sessions:          m.sessions,
		ForumTopics:       m.forumTopics,
		MultiPins:         m.multiPins,
		ChannelComments:   m.channelComments,
		AuditLogs:         m.auditLogs,
		ChannelReadStates: m.channelReadStates,
		MTProtoAuthKeys:   m.mtprotoAuthKeys,
		MTProtoMsgGoToTG:  m.mtprotoMsgGoToTG,
		MTProtoMsgTGToGo:  m.mtprotoMsgTGToGo,
		MTProtoNextMsgID:  m.mtprotoNextMsgID,
		MTProtoFileGoToTG: m.mtprotoFileGoToTG,
		MTProtoFileTGToGo: m.mtprotoFileTGToGo,
	}
	raw, err := json.Marshal(snap)
	m.mu.RUnlock()
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		_ = os.Rename(tmp, path)
	}
}

// --- v3.0.0 Users, Profile & Sessions ---

func (m *MemoryStore) UpdateUserProfile(_ context.Context, uid string, nickname, bio, avatarURL, onlinePrivacy *string) (*models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[uid]
	if !ok {
		return nil, ErrNotFound
	}
	if nickname != nil {
		if trimmed := strings.TrimSpace(*nickname); trimmed != "" {
			u.Nickname = trimmed
		}
	}
	if bio != nil {
		u.Bio = strings.TrimSpace(*bio)
	}
	if avatarURL != nil {
		u.AvatarURL = strings.TrimSpace(*avatarURL)
	}
	if onlinePrivacy != nil {
		if trimmed := strings.TrimSpace(*onlinePrivacy); trimmed != "" {
			u.OnlinePrivacy = trimmed
		}
	}
	cp := *u
	return &cp, nil
}

func (m *MemoryStore) AdminUpdateUser(_ context.Context, uid string, nickname, role, status, disabledReason, newPasswordHash *string) (*models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[uid]
	if !ok {
		return nil, ErrNotFound
	}
	if nickname != nil && strings.TrimSpace(*nickname) != "" {
		u.Nickname = strings.TrimSpace(*nickname)
	}
	if role != nil && *role != "" {
		u.Role = *role
	}
	if status != nil && *status != "" {
		u.Status = *status
	}
	if disabledReason != nil {
		u.DisabledReason = *disabledReason
	}
	if newPasswordHash != nil && *newPasswordHash != "" {
		u.PasswordHash = *newPasswordHash
	}
	cp := *u
	return &cp, nil
}

func (m *MemoryStore) UpdateUserLastSeen(_ context.Context, uid string, ts time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u, ok := m.users[uid]; ok {
		t := ts
		u.LastSeenAt = &t
	}
	return nil
}

func (m *MemoryStore) CreateSession(_ context.Context, sess *models.UserSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.LastActiveAt.IsZero() {
		sess.LastActiveAt = now
	}
	if !sess.Unconfirmed && sess.ConfirmedAt == nil {
		t := now
		sess.ConfirmedAt = &t
	}
	sess.IsAuxiliary = models.IsAuxiliarySession(*sess)
	cp := *sess
	if prev, ok := m.sessions[sess.SessionID]; ok && prev != nil {
		if cp.DeviceName == "" {
			cp.DeviceName = prev.DeviceName
		}
		if cp.Platform == "" {
			cp.Platform = prev.Platform
		}
		if cp.SystemVersion == "" {
			cp.SystemVersion = prev.SystemVersion
		}
		if cp.AppVersion == "" {
			cp.AppVersion = prev.AppVersion
		}
		if cp.IPAddr == "" {
			cp.IPAddr = prev.IPAddr
		}
		if cp.PermAuthKeyID == 0 {
			cp.PermAuthKeyID = prev.PermAuthKeyID
		}
		if prev.ConfirmedAt != nil {
			cp.ConfirmedAt = prev.ConfirmedAt
			cp.Unconfirmed = false
		} else if cp.ConfirmedAt == nil {
			cp.ConfirmedAt = prev.ConfirmedAt
		}
	}
	cp.RevokedAt = nil
	m.sessions[sess.SessionID] = &cp
	if sess.UID != "" {
		// Round 11 (P0-6) + Round 25 (R25-SRV-08): NEVER evict confirmed sessions!
		// Strictly restrict eviction to unconfirmed=true AND ConfirmedAt==nil, tightened to 10.
		var unconfirmedActive []*models.UserSession
		for _, s := range m.sessions {
			if s.UID == sess.UID && s.RevokedAt == nil && s.Unconfirmed && s.ConfirmedAt == nil {
				unconfirmedActive = append(unconfirmedActive, s)
			}
		}
		if len(unconfirmedActive) > 10 {
			sort.Slice(unconfirmedActive, func(i, j int) bool {
				if unconfirmedActive[i].SessionID == sess.SessionID {
					return true
				}
				if unconfirmedActive[j].SessionID == sess.SessionID {
					return false
				}
				if !unconfirmedActive[i].LastActiveAt.Equal(unconfirmedActive[j].LastActiveAt) {
					return unconfirmedActive[i].LastActiveAt.After(unconfirmedActive[j].LastActiveAt)
				}
				return unconfirmedActive[i].CreatedAt.After(unconfirmedActive[j].CreatedAt)
			})
			for _, old := range unconfirmedActive[10:] {
				if old.SessionID == sess.SessionID || !old.Unconfirmed || old.ConfirmedAt != nil {
					continue
				}
				t := now
				old.RevokedAt = &t
			}
		}
	}
	return nil
}

func (m *MemoryStore) ListSessions(_ context.Context, uid string) ([]models.UserSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cutoff := time.Now().Add(-365 * 24 * time.Hour)
	var out []models.UserSession
	for _, s := range m.sessions {
		if s.UID == uid && s.RevokedAt == nil && !s.LastActiveAt.Before(cutoff) {
			out = append(out, *s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastActiveAt.After(out[j].LastActiveAt) })
	return out, nil
}

func (m *MemoryStore) RevokeStaleSessions(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	count := 0
	for _, s := range m.sessions {
		if s.RevokedAt == nil && s.LastActiveAt.Before(cutoff) {
			t := now
			s.RevokedAt = &t
			count++
		}
	}
	return count, nil
}

func (m *MemoryStore) TouchSession(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[sessionID]; ok {
		s.LastActiveAt = time.Now()
	}
	return nil
}

func (m *MemoryStore) RevokeSession(_ context.Context, uid, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || (uid != "" && s.UID != uid) {
		return ErrNotFound
	}
	now := time.Now()
	s.RevokedAt = &now
	return nil
}

func (m *MemoryStore) RevokeOtherSessions(_ context.Context, uid, keepSessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for _, s := range m.sessions {
		if s.UID == uid && s.SessionID != keepSessionID && s.RevokedAt == nil {
			t := now
			s.RevokedAt = &t
		}
	}
	return nil
}

func (m *MemoryStore) RevokeAllUserSessions(_ context.Context, uid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for _, s := range m.sessions {
		if s.UID == uid && s.RevokedAt == nil {
			t := now
			s.RevokedAt = &t
		}
	}
	return nil
}

func (m *MemoryStore) IsSessionRevoked(_ context.Context, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return true, nil
	}
	return s.RevokedAt != nil, nil
}

// --- Groups, Channels & Forum Topics ---

func (m *MemoryStore) ListAllGroups(_ context.Context, query string, limit int) ([]models.Group, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 {
		limit = 200
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []models.Group
	for _, g := range m.groups {
		if q != "" && !strings.Contains(strings.ToLower(g.Name), q) && !strings.Contains(strings.ToLower(g.GroupID), q) {
			continue
		}
		cp := *g
		cp.MemberUIDs = append([]string(nil), g.MemberUIDs...)
		out = append(out, cp)
		if len(out) >= limit {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) GetGroupByInviteSlug(_ context.Context, slug string) (*models.Group, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, g := range m.groups {
		if g.InviteSlug != "" && strings.EqualFold(g.InviteSlug, slug) {
			cp := *g
			cp.MemberUIDs = append([]string(nil), g.MemberUIDs...)
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) UpdateGroupSettings(_ context.Context, groupID string, name, desc, announcement, inviteSlug *string, slowModeSec *int, isMutedAll *bool) (*models.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		g.Name = strings.TrimSpace(*name)
	}
	if desc != nil {
		g.Description = *desc
	}
	if announcement != nil {
		g.Announcement = *announcement
	}
	if inviteSlug != nil {
		g.InviteSlug = strings.TrimSpace(*inviteSlug)
	}
	if slowModeSec != nil && *slowModeSec >= 0 {
		g.SlowModeSec = *slowModeSec
	}
	if isMutedAll != nil {
		g.IsMutedAll = *isMutedAll
	}
	cp := *g
	cp.MemberUIDs = append([]string(nil), g.MemberUIDs...)
	return &cp, nil
}

func (m *MemoryStore) RemoveGroupMember(_ context.Context, groupID, uid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	filtered := make([]string, 0, len(g.MemberUIDs))
	for _, u := range g.MemberUIDs {
		if u != uid {
			filtered = append(filtered, u)
		}
	}
	g.MemberUIDs = filtered
	g.MemberCount = len(filtered)
	if set := m.groupMemberSet[groupID]; set != nil {
		delete(set, uid)
	}
	if jm := m.groupMemberJoinedAt[groupID]; jm != nil {
		delete(jm, uid)
	}
	if ug := m.userGroups[uid]; ug != nil {
		delete(ug, groupID)
	}
	return nil
}

func (m *MemoryStore) DeleteGroup(_ context.Context, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	for _, uid := range g.MemberUIDs {
		if ug := m.userGroups[uid]; ug != nil {
			delete(ug, groupID)
		}
	}
	delete(m.groupMemberSet, groupID)
	delete(m.groupMemberJoinedAt, groupID)
	delete(m.groupMutedMembers, groupID)
	delete(m.groupMemberBannedRights, groupID)
	delete(m.groupMemberBannedUntil, groupID)
	delete(m.groupMemberPromotedBy, groupID)
	delete(m.groups, groupID)
	for tid, t := range m.forumTopics {
		if t.GroupID == groupID {
			delete(m.forumTopics, tid)
		}
	}
	return nil
}

func (m *MemoryStore) CreateForumTopic(_ context.Context, topic *models.ForumTopic) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if topic.CreatedAt.IsZero() {
		topic.CreatedAt = now
	}
	if topic.LastMessageAt.IsZero() {
		topic.LastMessageAt = now
	}
	cp := *topic
	m.forumTopics[topic.TopicID] = &cp
	return nil
}

func (m *MemoryStore) ListForumTopics(_ context.Context, groupID string) ([]models.ForumTopic, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []models.ForumTopic
	for _, t := range m.forumTopics {
		if t.GroupID == groupID {
			out = append(out, *t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsPinned != out[j].IsPinned {
			return out[i].IsPinned
		}
		return out[i].LastMessageAt.After(out[j].LastMessageAt)
	})
	return out, nil
}

func (m *MemoryStore) UpdateForumTopic(_ context.Context, groupID, topicID string, title *string, isPinned, isClosed *bool) (*models.ForumTopic, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.forumTopics[topicID]
	if !ok || t.GroupID != groupID {
		return nil, ErrNotFound
	}
	if title != nil && strings.TrimSpace(*title) != "" {
		t.Title = strings.TrimSpace(*title)
	}
	if isPinned != nil {
		t.IsPinned = *isPinned
	}
	if isClosed != nil {
		t.IsClosed = *isClosed
	}
	cp := *t
	return &cp, nil
}

// --- Multi-Pinned Messages ---

func (m *MemoryStore) AddChannelPin(_ context.Context, pin *models.PinnedMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pin.PinnedAt.IsZero() {
		pin.PinnedAt = time.Now()
	}
	key := fmt.Sprintf("%d:%s", pin.ChannelType, pin.ChannelID)
	list := m.multiPins[key]
	replaced := false
	for i := range list {
		if list[i].MessageID == pin.MessageID {
			list[i] = *pin
			replaced = true
			break
		}
	}
	if !replaced {
		list = append(list, *pin)
	}
	m.multiPins[key] = list
	cp := *pin
	m.pinned[key] = &cp
	return nil
}

func (m *MemoryStore) RemoveChannelPin(_ context.Context, channelID string, channelType uint8, messageID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := fmt.Sprintf("%d:%s", channelType, channelID)
	list := m.multiPins[key]
	out := make([]models.PinnedMessage, 0, len(list))
	for _, p := range list {
		if p.MessageID != messageID {
			out = append(out, p)
		}
	}
	m.multiPins[key] = out
	if len(out) > 0 {
		last := out[len(out)-1]
		m.pinned[key] = &last
	} else {
		delete(m.pinned, key)
	}
	return nil
}

func (m *MemoryStore) ListChannelPins(_ context.Context, channelID string, channelType uint8) ([]models.PinnedMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	key := fmt.Sprintf("%d:%s", channelType, channelID)
	list := m.multiPins[key]
	out := make([]models.PinnedMessage, len(list))
	copy(out, list)
	sort.Slice(out, func(i, j int) bool { return out[i].PinnedAt.After(out[j].PinnedAt) })
	return out, nil
}

// --- Auto-Delete Expiry, Channel Views & Comments ---

func (m *MemoryStore) finalizeMemoryDeletionsLocked(expired []models.AuditMessage) {
	if len(expired) == 0 {
		return
	}
	deletedSet := make(map[string]struct{}, len(expired))
	affectedChannels := make(map[string]struct{})
	for i := range expired {
		id := expired[i].MessageID
		deletedSet[id] = struct{}{}
		affectedChannels[memChannelKey(expired[i].ChannelID, expired[i].ChannelType)] = struct{}{}
		// Capture existing TGMsgID BEFORE deleting mtproto_msg_ids mapping!
		if tid, ok := m.mtprotoMsgGoToTG[id]; ok {
			expired[i].TGMsgID = tid
			delete(m.mtprotoMsgGoToTG, id)
			delete(m.mtprotoMsgTGToGo, tid)
		}
		delete(m.reactions, id)
		delete(m.channelComments, id)
		delete(m.readReceipts, id)
	}
	// Prune m.messageOrder
	newOrder := make([]string, 0, len(m.messageOrder))
	for _, id := range m.messageOrder {
		if _, ok := m.messages[id]; ok {
			newOrder = append(newOrder, id)
		}
	}
	m.messageOrder = newOrder
	// Prune m.msgsByChannel buckets so ListChannelMessagesKeyset & ListDialogs never see stale deleted messages!
	for ck := range affectedChannels {
		bucket := m.msgsByChannel[ck]
		if len(bucket) == 0 {
			continue
		}
		kept := bucket[:0]
		for _, msg := range bucket {
			if _, dead := deletedSet[msg.MessageID]; !dead {
				kept = append(kept, msg)
			}
		}
		if len(kept) == 0 {
			delete(m.msgsByChannel, ck)
		} else {
			m.msgsByChannel[ck] = kept
		}
	}
	// Cascade-clean pins & polls referencing deleted messages.
	for ck, p := range m.pinned {
		if p != nil {
			if _, dead := deletedSet[p.MessageID]; dead {
				delete(m.pinned, ck)
			}
		}
	}
	for ck, list := range m.multiPins {
		if len(list) == 0 {
			continue
		}
		kept := make([]models.PinnedMessage, 0, len(list))
		for _, p := range list {
			if _, dead := deletedSet[p.MessageID]; !dead {
				kept = append(kept, p)
			}
		}
		if len(kept) == 0 {
			delete(m.multiPins, ck)
		} else {
			m.multiPins[ck] = kept
		}
	}
	for pid, poll := range m.polls {
		if poll != nil {
			if _, dead := deletedSet[poll.MessageID]; dead {
				delete(m.polls, pid)
				delete(m.pollVotes, pid)
			}
		}
	}
}

func (m *MemoryStore) DeleteExpiredMessages(_ context.Context, now time.Time) ([]models.AuditMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var expired []models.AuditMessage
	for id, msg := range m.messages {
		if msg.ExpiresAt != nil && !msg.ExpiresAt.After(now) {
			expired = append(expired, *msg)
			delete(m.messages, id)
		}
	}
	m.finalizeMemoryDeletionsLocked(expired)
	return expired, nil
}

func isSavedMessagesChannelID(channelID string) bool {
	if !strings.HasPrefix(channelID, "p:") {
		return false
	}
	parts := strings.Split(channelID, ":")
	return len(parts) == 3 && parts[1] != "" && parts[1] == parts[2]
}

func (m *MemoryStore) DeleteMessagesByRetention(_ context.Context, now time.Time, groupDays, privateDays int) ([]models.AuditMessage, error) {
	if groupDays <= 0 && privateDays <= 0 {
		return nil, nil
	}
	groupCutoff := now.Add(-time.Duration(groupDays) * 24 * time.Hour)
	privateCutoff := now.Add(-time.Duration(privateDays) * 24 * time.Hour)

	m.mu.Lock()
	defer m.mu.Unlock()
	var expired []models.AuditMessage
	for id, msg := range m.messages {
		shouldDelete := false
		if groupDays > 0 && msg.ChannelType == models.ChannelTypeGroup && !msg.CreatedAt.After(groupCutoff) {
			// Exclude broadcast channels (kind == 'channel') from 3-day group retention!
			if g := m.groups[msg.ChannelID]; g != nil && g.Kind == models.GroupKindChannel {
				continue
			}
			shouldDelete = true
		} else if privateDays > 0 && msg.ChannelType == models.ChannelTypePerson && !isSavedMessagesChannelID(msg.ChannelID) && !msg.CreatedAt.After(privateCutoff) {
			shouldDelete = true
		}
		if shouldDelete {
			expired = append(expired, *msg)
			delete(m.messages, id)
		}
	}
	m.finalizeMemoryDeletionsLocked(expired)
	return expired, nil
}

func (m *MemoryStore) DeleteUnreferencedMediaFiles(_ context.Context, fileIDs []string) ([]models.MediaFile, error) {
	if len(fileIDs) == 0 {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[string]struct{}, len(fileIDs))
	var deleted []models.MediaFile
	for _, fid := range fileIDs {
		fid = strings.TrimSpace(fid)
		if fid == "" {
			continue
		}
		if _, dup := seen[fid]; dup {
			continue
		}
		seen[fid] = struct{}{}
		mf, exists := m.mediaFiles[fid]
		if !exists || mf == nil {
			continue
		}
		stillUsed := false
		for _, msg := range m.messages {
			if strings.Contains(msg.PayloadJSON, fid) {
				stillUsed = true
				break
			}
		}
		if !stillUsed {
			for _, u := range m.users {
				if strings.Contains(u.AvatarURL, fid) {
					stillUsed = true
					break
				}
			}
		}
		if !stillUsed {
			for _, g := range m.groups {
				if strings.Contains(g.AvatarURL, fid) || g.VideoFileID == fid {
					stillUsed = true
					break
				}
			}
		}
		if !stillUsed {
			for _, photos := range m.userProfilePhotos {
				for _, ph := range photos {
					if strings.Contains(ph.URL, fid) || ph.VideoFileID == fid {
						stillUsed = true
						break
					}
				}
				if stillUsed {
					break
				}
			}
		}
		if !stillUsed {
			for _, gifs := range m.userSavedGIFs {
				for _, g := range gifs {
					if g.GifID == fid || strings.Contains(g.URL, fid) || strings.Contains(g.ThumbURL, fid) {
						stillUsed = true
						break
					}
				}
				if stillUsed {
					break
				}
			}
		}
		if !stillUsed {
			for _, st := range m.stories {
				if st != nil && (st.MediaFileID == fid || st.ThumbFileID == fid || strings.Contains(st.MediaURL, fid) || strings.Contains(st.ThumbURL, fid)) {
					stillUsed = true
					break
				}
			}
		}
		if !stillUsed {
			for _, sm := range m.scheduled {
				if sm != nil && sm.Status == "pending" && strings.Contains(sm.PayloadJSON, fid) {
					stillUsed = true
					break
				}
			}
		}
		if !stillUsed {
			for _, sp := range m.stickerPacks {
				for _, it := range sp.Items {
					if it.ID == fid || strings.Contains(it.MediaURL, fid) {
						stillUsed = true
						break
					}
				}
				if stillUsed {
					break
				}
			}
		}
		if !stillUsed {
			for _, usts := range m.userStickers {
				for _, ust := range usts {
					if ust.StickerID == fid {
						stillUsed = true
						break
					}
				}
				if stillUsed {
					break
				}
			}
		}
		if !stillUsed {
			for _, wps := range m.userWallpapers {
				for _, wp := range wps {
					if strings.Contains(wp.URL, fid) {
						stillUsed = true
						break
					}
				}
				if stillUsed {
					break
				}
			}
		}
		if !stillUsed {
			for _, cphotos := range m.contactPhotos {
				for _, pURL := range cphotos {
					if strings.Contains(pURL, fid) {
						stillUsed = true
						break
					}
				}
				if stillUsed {
					break
				}
			}
		}
		if !stillUsed {
			for _, ma := range m.miniApps {
				if ma != nil && (strings.Contains(ma.URL, fid) || strings.Contains(ma.FallbackURL, fid) || strings.Contains(ma.IconSVG, fid)) {
					stillUsed = true
					break
				}
			}
		}
		if !stillUsed && strings.Contains(m.settings.LoginLogoTgsURL, fid) {
			stillUsed = true
		}
		if !stillUsed {
			for _, seqMap := range m.groupWelcomeMessages {
				for _, wm := range seqMap {
					if strings.Contains(wm.PayloadJSON, fid) {
						stillUsed = true
						break
					}
				}
				if stillUsed {
					break
				}
			}
		}
		if !stillUsed {
			for _, p := range m.polls {
				if p == nil {
					continue
				}
				if strings.Contains(p.OptionMetaJSON, fid) {
					stillUsed = true
					break
				}
				for _, opt := range p.Options {
					if strings.Contains(opt.MediaJSON, fid) {
						stillUsed = true
						break
					}
				}
				if stillUsed {
					break
				}
			}
		}
		if stillUsed {
			continue
		}
		deleted = append(deleted, *mf)
		delete(m.mediaFiles, fid)
		if mf.SHA256 != "" && m.mediaBySHA256[mf.SHA256] == fid {
			delete(m.mediaBySHA256, mf.SHA256)
		}
		if tgFID, ok := m.mtprotoFileGoToTG[fid]; ok {
			delete(m.mtprotoFileGoToTG, fid)
			delete(m.mtprotoFileTGToGo, tgFID)
		}
	}
	return deleted, nil
}

func (m *MemoryStore) IncrementMessageViews(_ context.Context, messageID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[messageID]
	if !ok {
		return 0, ErrNotFound
	}
	msg.ViewsCount++
	return msg.ViewsCount, nil
}

func (m *MemoryStore) AddChannelComment(_ context.Context, c *models.ChannelComment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now()
	}
	m.channelComments[c.PostMsgID] = append(m.channelComments[c.PostMsgID], *c)
	if msg, ok := m.messages[c.PostMsgID]; ok {
		msg.CommentCount = len(m.channelComments[c.PostMsgID])
	}
	return nil
}

func (m *MemoryStore) ListChannelComments(_ context.Context, postMsgID string, limit int) ([]models.ChannelComment, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := m.channelComments[postMsgID]
	if limit <= 0 || limit > len(list) {
		limit = len(list)
	}
	out := make([]models.ChannelComment, limit)
	copy(out, list[len(list)-limit:])
	return out, nil
}

// --- Admin Console Search, Releases, Invites, Audit Logs & Dashboard ---

func (m *MemoryStore) SearchAllMessages(_ context.Context, query, fromUID, channelID string, limit int) ([]models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []models.AuditMessage
	for i := len(m.messageOrder) - 1; i >= 0 && len(out) < limit; i-- {
		msg, ok := m.messages[m.messageOrder[i]]
		if !ok {
			continue
		}
		if fromUID != "" && msg.FromUID != fromUID {
			continue
		}
		if channelID != "" && msg.ChannelID != channelID {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(msg.PayloadJSON), q) {
			continue
		}
		out = append(out, *msg)
	}
	return out, nil
}

func (m *MemoryStore) ListReleases(_ context.Context, limit int) ([]models.AppRelease, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 {
		limit = 50
	}
	out := make([]models.AppRelease, len(m.releases))
	copy(out, m.releases)
	sort.Slice(out, func(i, j int) bool { return out[i].PublishedAt.After(out[j].PublishedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) SetInviteEnabled(_ context.Context, code string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv, ok := m.invites[code]
	if !ok {
		return ErrNotFound
	}
	inv.Enabled = enabled
	return nil
}

func (m *MemoryStore) AppendAdminAuditLog(_ context.Context, entry *models.AdminAuditLog) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry.ID = m.nextID
	m.nextID++
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now()
	}
	m.auditLogs = append(m.auditLogs, *entry)
	if len(m.auditLogs) > 2000 {
		m.auditLogs = m.auditLogs[len(m.auditLogs)-2000:]
	}
	return nil
}

func (m *MemoryStore) ListAdminAuditLogs(_ context.Context, limit int) ([]models.AdminAuditLog, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	n := len(m.auditLogs)
	if n == 0 {
		return []models.AdminAuditLog{}, nil
	}
	out := make([]models.AdminAuditLog, 0, min(limit, n))
	for i := n - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, m.auditLogs[i])
	}
	return out, nil
}

func (m *MemoryStore) GetDashboardStats(_ context.Context) (models.DashboardStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now()
	todayStr := now.Format("2006-01-02")

	stats := models.DashboardStats{
		StickerPacks: len(m.stickerPacks),
	}
	for _, u := range m.users {
		if models.IsSystemUser(u.UID, u.Role) {
			continue
		}
		stats.TotalUsers++
		if u.Status == "active" {
			stats.ActiveUsers++
		}
	}
	for _, g := range m.groups {
		if g.Kind == models.GroupKindChannel {
			stats.TotalChannels++
		} else {
			stats.TotalGroups++
		}
	}
	for _, mf := range m.mediaFiles {
		stats.TotalMediaBytes += mf.SizeBytes
	}

	dayMsgs := make(map[string]int)
	dayUsers := make(map[string]int)
	for _, u := range m.users {
		if models.IsSystemUser(u.UID, u.Role) {
			continue
		}
		dayUsers[u.CreatedAt.Format("2006-01-02")]++
	}
	for _, msg := range m.messages {
		stats.TotalMessages++
		d := msg.CreatedAt.Format("2006-01-02")
		dayMsgs[d]++
		if d == todayStr {
			stats.TodayMessages++
		}
		if msg.IsRecalled {
			stats.RecalledRetained++
		}
	}
	trend := make([]models.DailyMetric, 0, 7)
	for i := 6; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		trend = append(trend, models.DailyMetric{
			Date:     d,
			Messages: dayMsgs[d],
			Users:    dayUsers[d],
		})
	}
	stats.DailyTrend = trend
	return stats, nil
}
