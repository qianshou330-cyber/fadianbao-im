package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func normalizeStoryPrefUIDList(in []string, excludeUID string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		uid := strings.TrimSpace(raw)
		if uid == "" || uid == excludeUID {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
		if len(out) >= 1000 {
			break
		}
	}
	return out
}

func cloneStoryPreferences(p models.UserStoryPreferences) models.UserStoryPreferences {
	out := models.UserStoryPreferences{
		UID:             p.UID,
		CloseFriendUIDs: make([]string, 0, len(p.CloseFriendUIDs)),
		BlocklistUIDs:   make([]string, 0, len(p.BlocklistUIDs)),
		HiddenOwnerUIDs: make([]string, 0, len(p.HiddenOwnerUIDs)),
		UpdatedAt:       p.UpdatedAt,
	}
	out.CloseFriendUIDs = append(out.CloseFriendUIDs, p.CloseFriendUIDs...)
	out.BlocklistUIDs = append(out.BlocklistUIDs, p.BlocklistUIDs...)
	out.HiddenOwnerUIDs = append(out.HiddenOwnerUIDs, p.HiddenOwnerUIDs...)
	return out
}

// ==================== MemoryStore Round 17 (v4.6.8) Implementations ====================

func (m *MemoryStore) GetStickerPackByID(_ context.Context, packID string) (*models.StickerPack, error) {
	packID = strings.TrimSpace(packID)
	if packID == "" {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.stickerPacks[packID]
	if !ok || p == nil {
		return nil, ErrNotFound
	}
	cp := *p
	cp.Items = append([]models.StickerItem(nil), p.Items...)
	return &cp, nil
}

func (m *MemoryStore) GetChannelPref(_ context.Context, userUID, channelID string, channelType uint8) (models.ChannelPref, bool, error) {
	if userUID == "" || channelID == "" {
		return models.ChannelPref{}, false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	k := fmt.Sprintf("%s:%d:%s", userUID, channelType, channelID)
	p, ok := m.channelPrefs[k]
	return p, ok, nil
}

func (m *MemoryStore) IsMediaFileProtectedForUser(_ context.Context, uid, fileID string) (bool, error) {
	if uid == "" || fileID == "" {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	hasProtectedRef := false
	hasUnprotectedRef := false

	// Check messages referencing fileID in channels accessible to uid (structured media fields only; exclude text messages).
	// Mirror CanUserAccessMediaFile visibility filters 1:1 so recalled/expired/hidden/cleared/pre-join
	// unprotected copies never strip protect_content=true from a live protected reference.
	now := time.Now().UTC()
	allowRecalledAll := models.EffectiveAntiRecallMode(m.settings) == models.AntiRecallModeKeepWithNotice &&
		strings.EqualFold(strings.TrimSpace(m.settings.AntiRecallPolicy), models.PolicyAllUsers)
	for _, msg := range m.messages {
		if msg == nil || (msg.IsRecalled && !allowRecalledAll) {
			continue
		}
		if msg.ExpiresAt != nil && !msg.ExpiresAt.After(now) {
			continue
		}
		if !auditMessageReferencesMediaFile(msg, fileID) {
			continue
		}
		if hidden := m.userHiddenMessages[userChannelKey(uid, msg.ChannelID)]; hidden != nil {
			if _, isHidden := hidden[msg.MessageID]; isHidden {
				continue
			}
		}
		if cb, hasClear := m.userChannelClearWatermarks[userChannelKey(uid, msg.ChannelID)]; hasClear && !msg.CreatedAt.After(cb) {
			continue
		}
		if msg.ChannelType == models.ChannelTypeGroup {
			grp := m.groups[msg.ChannelID]
			isMember := false
			if mems := m.groupMemberSet[msg.ChannelID]; mems != nil {
				_, isMember = mems[uid]
			}
			if isMember {
				if grp != nil && grp.PreHistoryHidden && !grp.IsActiveOwner(uid) && msg.FromUID != uid {
					if roles := m.groupMemberRoles[msg.ChannelID]; roles == nil || (roles[uid] != "admin" && roles[uid] != "owner") {
						if jm := m.groupMemberJoinedAt[msg.ChannelID]; jm != nil {
							if joinedAt, ok := jm[uid]; ok && !joinedAt.IsZero() && msg.CreatedAt.Before(joinedAt) {
								continue
							}
						}
					}
				}
				if grp != nil && grp.ProtectContent {
					hasProtectedRef = true
				} else {
					hasUnprotectedRef = true
				}
				continue
			}
			canViewPublic := grp != nil && strings.TrimSpace(grp.PublicUsername) != "" && !grp.PreHistoryHidden
			if canViewPublic {
				if banned := m.groupBannedUIDs[msg.ChannelID]; banned != nil {
					if _, isBanned := banned[uid]; isBanned {
						canViewPublic = false
					}
				}
			}
			if !canViewPublic {
				continue
			}
			if grp.ProtectContent {
				hasProtectedRef = true
			} else {
				hasUnprotectedRef = true
			}
			continue
		}
		// 1v1 DM or Saved Messages
		if strings.HasPrefix(msg.ChannelID, "p:") {
			parts := strings.Split(msg.ChannelID, ":")
			if len(parts) != 3 || (parts[1] != uid && parts[2] != uid) {
				continue
			}
			other := parts[1]
			if other == uid {
				other = parts[2]
			}
			k1 := fmt.Sprintf("%s:%d:%s", uid, models.ChannelTypePerson, other)
			k2 := fmt.Sprintf("%s:%d:%s", other, models.ChannelTypePerson, uid)
			if m.channelPrefs[k1].ProtectContent || m.channelPrefs[k2].ProtectContent {
				hasProtectedRef = true
			} else {
				hasUnprotectedRef = true
			}
		} else if msg.FromUID == uid || msg.ChannelID == uid {
			hasUnprotectedRef = true
		}
	}

	// Check stories referencing fileID visible to uid.
	viewer := m.users[uid]
	viewerIsAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	for _, st := range m.stories {
		if st == nil {
			continue
		}
		if st.ExpiresAt.Before(now) && !st.IsPinned && st.UserUID != uid {
			continue
		}
		if st.MediaFileID == fileID || st.ThumbFileID == fileID ||
			extractMediaFileIDFromStoreURL(st.MediaURL) == fileID ||
			extractMediaFileIDFromStoreURL(st.ThumbURL) == fileID {
			if m.canViewerSeeStoryLocked(st, uid, viewerIsAdmin) {
				if st.NoForwards && st.UserUID != uid {
					hasProtectedRef = true
				} else {
					hasUnprotectedRef = true
				}
			}
		}
	}
	// SRV-R31-08 DLP parity: check group welcome messages & poll option media references.
	for gid, seqMap := range m.groupWelcomeMessages {
		if len(seqMap) == 0 {
			continue
		}
		if banned := m.groupBannedUIDs[gid]; banned != nil {
			if _, isBanned := banned[uid]; isBanned {
				continue
			}
		}
		grp := m.groups[gid]
		isMember := false
		if mems := m.groupMemberSet[gid]; mems != nil {
			_, isMember = mems[uid]
		}
		if !isMember && (grp == nil || strings.TrimSpace(grp.PublicUsername) == "") {
			continue
		}
		matched := false
		for _, wm := range seqMap {
			if welcomePayloadReferencesFileID(wm.PayloadJSON, fileID) {
				matched = true
				break
			}
		}
		if matched {
			if grp != nil && grp.ProtectContent {
				hasProtectedRef = true
			} else {
				hasUnprotectedRef = true
			}
		}
	}
	for _, p := range m.polls {
		if p == nil || !pollReferencesMediaFile(p, fileID) {
			continue
		}
		if p.ChannelType == models.ChannelTypeGroup {
			if banned := m.groupBannedUIDs[p.ChannelID]; banned != nil {
				if _, isBanned := banned[uid]; isBanned {
					continue
				}
			}
			grp := m.groups[p.ChannelID]
			isMember := false
			if mems := m.groupMemberSet[p.ChannelID]; mems != nil {
				_, isMember = mems[uid]
			}
			if isMember {
				if grp != nil && grp.PreHistoryHidden && !grp.IsActiveOwner(uid) && p.CreatorUID != uid {
					if roles := m.groupMemberRoles[p.ChannelID]; roles == nil || (roles[uid] != "admin" && roles[uid] != "owner") {
						if jm := m.groupMemberJoinedAt[p.ChannelID]; jm != nil {
							if joinedAt, ok := jm[uid]; ok && !joinedAt.IsZero() && p.CreatedAt.Before(joinedAt) {
								continue
							}
						}
					}
				}
				if grp != nil && grp.ProtectContent {
					hasProtectedRef = true
				} else {
					hasUnprotectedRef = true
				}
				continue
			}
			if grp != nil && strings.TrimSpace(grp.PublicUsername) != "" && !grp.PreHistoryHidden {
				if grp.ProtectContent {
					hasProtectedRef = true
				} else {
					hasUnprotectedRef = true
				}
			}
			continue
		}
		if strings.HasPrefix(p.ChannelID, "p:") {
			parts := strings.Split(p.ChannelID, ":")
			if len(parts) != 3 || (parts[1] != uid && parts[2] != uid) {
				continue
			}
			other := parts[1]
			if other == uid {
				other = parts[2]
			}
			k1 := fmt.Sprintf("%s:%d:%s", uid, models.ChannelTypePerson, other)
			k2 := fmt.Sprintf("%s:%d:%s", other, models.ChannelTypePerson, uid)
			if m.channelPrefs[k1].ProtectContent || m.channelPrefs[k2].ProtectContent {
				hasProtectedRef = true
			} else {
				hasUnprotectedRef = true
			}
		} else if p.CreatorUID == uid || p.ChannelID == uid {
			hasUnprotectedRef = true
		}
	}

	// Public/owned sticker packs count as unprotected reusable assets.
	if !hasUnprotectedRef {
		for _, sp := range m.stickerPacks {
			if sp == nil || (!sp.IsPublic && sp.OwnerUID != uid) {
				continue
			}
			for _, it := range sp.Items {
				if strings.TrimSpace(it.ID) == fileID || extractMediaFileIDFromStoreURL(it.MediaURL) == fileID {
					hasUnprotectedRef = true
					break
				}
			}
			if hasUnprotectedRef {
				break
			}
		}
	}

	return hasProtectedRef && !hasUnprotectedRef, nil
}

func (m *MemoryStore) IsMediaFileProtectedAny(_ context.Context, fileID string) (bool, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	// Public sticker packs are explicitly reusable non-protected assets.
	for _, sp := range m.stickerPacks {
		if sp == nil || !sp.IsPublic {
			continue
		}
		for _, it := range sp.Items {
			if strings.TrimSpace(it.ID) == fileID || extractMediaFileIDFromStoreURL(it.MediaURL) == fileID {
				return false, nil
			}
		}
	}

	// Protected group or protected 1v1 DM messages referencing fileID.
	for _, msg := range m.messages {
		if !auditMessageReferencesMediaFile(msg, fileID) {
			continue
		}
		if msg.ChannelType == models.ChannelTypeGroup {
			if grp := m.groups[msg.ChannelID]; grp != nil && grp.ProtectContent {
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(msg.ChannelID, "p:") {
			parts := strings.Split(msg.ChannelID, ":")
			if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
				k1 := fmt.Sprintf("%s:%d:%s", parts[1], models.ChannelTypePerson, parts[2])
				k2 := fmt.Sprintf("%s:%d:%s", parts[2], models.ChannelTypePerson, parts[1])
				if m.channelPrefs[k1].ProtectContent || m.channelPrefs[k2].ProtectContent {
					return true, nil
				}
			}
		}
	}

	// Active or pinned stories with noforwards=true referencing fileID.
	now := time.Now().UTC()
	for _, st := range m.stories {
		if st == nil || !st.NoForwards {
			continue
		}
		if st.ExpiresAt.Before(now) && !st.IsPinned {
			continue
		}
		if st.MediaFileID == fileID || st.ThumbFileID == fileID ||
			extractMediaFileIDFromStoreURL(st.MediaURL) == fileID ||
			extractMediaFileIDFromStoreURL(st.ThumbURL) == fileID {
			return true, nil
		}
	}

	// Protected group welcome messages referencing fileID.
	for gid, seqMap := range m.groupWelcomeMessages {
		if len(seqMap) == 0 {
			continue
		}
		grp := m.groups[gid]
		if grp == nil || !grp.ProtectContent {
			continue
		}
		for _, wm := range seqMap {
			if welcomePayloadReferencesFileID(wm.PayloadJSON, fileID) {
				return true, nil
			}
		}
	}

	// Protected group or protected 1v1 DM poll options referencing fileID.
	for _, p := range m.polls {
		if p == nil || !pollReferencesMediaFile(p, fileID) {
			continue
		}
		if p.ChannelType == models.ChannelTypeGroup {
			if grp := m.groups[p.ChannelID]; grp != nil && grp.ProtectContent {
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(p.ChannelID, "p:") {
			parts := strings.Split(p.ChannelID, ":")
			if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
				k1 := fmt.Sprintf("%s:%d:%s", parts[1], models.ChannelTypePerson, parts[2])
				k2 := fmt.Sprintf("%s:%d:%s", parts[2], models.ChannelTypePerson, parts[1])
				if m.channelPrefs[k1].ProtectContent || m.channelPrefs[k2].ProtectContent {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func (m *MemoryStore) GetUserStoryPreferences(_ context.Context, uid string) (models.UserStoryPreferences, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return cloneStoryPreferences(models.UserStoryPreferences{}), nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.storyPrefs != nil {
		if p, ok := m.storyPrefs[uid]; ok {
			return cloneStoryPreferences(p), nil
		}
	}
	return cloneStoryPreferences(models.UserStoryPreferences{UID: uid}), nil
}

func (m *MemoryStore) SetUserStoryCloseFriends(_ context.Context, uid string, friendUIDs []string) (models.UserStoryPreferences, error) {
	uid = strings.TrimSpace(uid)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.storyPrefs == nil {
		m.storyPrefs = make(map[string]models.UserStoryPreferences)
	}
	p := m.storyPrefs[uid]
	p.UID = uid
	p.CloseFriendUIDs = normalizeStoryPrefUIDList(friendUIDs, uid)
	p.UpdatedAt = time.Now().UTC()
	m.storyPrefs[uid] = p
	return cloneStoryPreferences(p), nil
}

func (m *MemoryStore) SetUserStoryBlocklist(_ context.Context, uid string, blockedUIDs []string) (models.UserStoryPreferences, error) {
	uid = strings.TrimSpace(uid)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.storyPrefs == nil {
		m.storyPrefs = make(map[string]models.UserStoryPreferences)
	}
	p := m.storyPrefs[uid]
	p.UID = uid
	p.BlocklistUIDs = normalizeStoryPrefUIDList(blockedUIDs, uid)
	p.UpdatedAt = time.Now().UTC()
	m.storyPrefs[uid] = p
	return cloneStoryPreferences(p), nil
}

func (m *MemoryStore) SetUserStoryPeerHidden(_ context.Context, uid, ownerUID string, hidden bool) (models.UserStoryPreferences, error) {
	uid = strings.TrimSpace(uid)
	ownerUID = strings.TrimSpace(ownerUID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.storyPrefs == nil {
		m.storyPrefs = make(map[string]models.UserStoryPreferences)
	}
	p := m.storyPrefs[uid]
	p.UID = uid
	next := make([]string, 0, len(p.HiddenOwnerUIDs)+1)
	found := false
	for _, existing := range p.HiddenOwnerUIDs {
		if existing == ownerUID {
			found = true
			if hidden {
				next = append(next, existing)
			}
			continue
		}
		if existing != "" && existing != uid {
			next = append(next, existing)
		}
	}
	if hidden && !found && ownerUID != "" && ownerUID != uid {
		next = append(next, ownerUID)
	}
	p.HiddenOwnerUIDs = next
	p.UpdatedAt = time.Now().UTC()
	m.storyPrefs[uid] = p
	return cloneStoryPreferences(p), nil
}

// ==================== PostgresStore Round 17 (v4.6.8) Implementations ====================

func (s *PostgresStore) GetStickerPackByID(ctx context.Context, packID string) (*models.StickerPack, error) {
	packID = strings.TrimSpace(packID)
	if packID == "" {
		return nil, ErrNotFound
	}
	var p models.StickerPack
	var itemsRaw string
	err := s.pool.QueryRow(ctx, `
		SELECT pack_id, owner_uid, title, COALESCE(short_name, ''), is_public, COALESCE(is_custom_emoji, FALSE), items_json, created_at
		FROM sticker_packs
		WHERE pack_id = $1
		LIMIT 1
	`, packID).Scan(&p.PackID, &p.OwnerUID, &p.Title, &p.ShortName, &p.IsPublic, &p.IsCustomEmoji, &itemsRaw, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(itemsRaw), &p.Items)
	if p.Items == nil {
		p.Items = []models.StickerItem{}
	}
	return &p, nil
}

func (s *PostgresStore) GetChannelPref(ctx context.Context, userUID, channelID string, channelType uint8) (models.ChannelPref, bool, error) {
	if userUID == "" || channelID == "" {
		return models.ChannelPref{}, false, nil
	}
	var p models.ChannelPref
	err := s.pool.QueryRow(ctx, `
		SELECT user_uid, channel_id, channel_type,
		       is_muted, mute_until, is_archived, is_pinned, marked_unread,
		       COALESCE(auto_delete_ttl_sec, 0), COALESCE(protect_content, FALSE),
		       COALESCE(theme_emoticon, ''), COALESCE(history_ttl_sec, 0)
		FROM user_channel_prefs
		WHERE user_uid = $1 AND channel_id = $2 AND channel_type = $3
		LIMIT 1
	`, userUID, channelID, channelType).Scan(
		&p.UserUID, &p.ChannelID, &p.ChannelType,
		&p.IsMuted, &p.MuteUntil, &p.IsArchived, &p.IsPinned, &p.MarkedUnread,
		&p.AutoDeleteTTLSec, &p.ProtectContent, &p.ThemeEmoticon, &p.HistoryTTLSec,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.ChannelPref{}, false, nil
	}
	if err != nil {
		return models.ChannelPref{}, false, err
	}
	return p, true, nil
}

func (s *PostgresStore) IsMediaFileProtectedForUser(ctx context.Context, uid, fileID string) (bool, error) {
	if uid == "" || fileID == "" {
		return false, nil
	}
	like := "%" + escapeLikePattern(fileID) + "%"
	dmPrefix := "p:" + escapeLikePattern(uid) + ":%"
	dmSuffix := "%:" + escapeLikePattern(uid)

	hasProtectedRef := false
	hasUnprotectedRef := false

	allowRecalledAll := false
	if sys, sErr := s.GetSettings(ctx); sErr == nil {
		allowRecalledAll = models.EffectiveAntiRecallMode(sys) == models.AntiRecallModeKeepWithNotice &&
			strings.EqualFold(strings.TrimSpace(sys.AntiRecallPolicy), models.PolicyAllUsers)
	}

	// Inspect non-text messages referencing fileID in channels accessible to uid (verify structured media fields).
	// Mirror CanUserAccessMediaFile visibility filters 1:1 (recalled, expired, hidden, clear watermark,
	// member pre_history_hidden joined_at cutoff, and public channel non-banned preview).
	rows, err := s.pool.Query(ctx, `
		SELECT m.channel_id, m.channel_type, m.from_uid, m.msg_type, m.payload_json, COALESCE(g.protect_content, FALSE)
		FROM message_audit_logs m
		LEFT JOIN groups g ON m.channel_type = 2 AND g.group_id = m.channel_id
		WHERE (m.msg_type <> $5 OR m.payload_json LIKE '%"edited_msg_type"%')
		  AND (m.is_recalled = FALSE OR $6 = TRUE)
		  AND (m.expires_at IS NULL OR m.expires_at > NOW())
		  AND m.payload_json LIKE $1 ESCAPE '\'
		  AND NOT EXISTS (
			SELECT 1 FROM user_hidden_messages uh
			WHERE uh.user_uid = $4 AND uh.channel_id = m.channel_id AND uh.message_id = m.message_id
		  )
		  AND m.created_at > COALESCE((
			SELECT cw.cleared_before FROM user_channel_clear_watermarks cw
			WHERE cw.user_uid = $4 AND cw.channel_id = m.channel_id
		  ), to_timestamp(0))
		  AND (
			(m.channel_type = 1 AND (m.channel_id LIKE $2 ESCAPE '\' OR m.channel_id LIKE $3 ESCAPE '\' OR m.from_uid = $4))
			OR (m.channel_type = 2 AND g.group_id IS NOT NULL AND (
				EXISTS (
					SELECT 1 FROM group_members gm
					WHERE gm.group_id = m.channel_id AND gm.user_uid = $4
					  AND (
						NOT COALESCE(g.pre_history_hidden, FALSE)
						OR (g.owner_uid = $4 AND COALESCE(g.pending_creator_uid, '') = '')
						OR gm.role IN ('owner', 'admin')
						OR m.from_uid = $4
						OR m.created_at >= gm.joined_at
					  )
				)
				OR (
					COALESCE(g.public_username, '') <> ''
					AND NOT COALESCE(g.pre_history_hidden, FALSE)
					AND NOT EXISTS (
						SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(g.banned_uids_json, ''), '[]')::jsonb) AS b(uid)
						WHERE b.uid = $4
					)
				)
			))
		  )
		LIMIT 50
	`, like, dmPrefix, dmSuffix, uid, models.MsgTypeText, allowRecalledAll)
	if err != nil {
		return false, err
	}
	type msgRefRow struct {
		chID       string
		chType     uint8
		fromUID    string
		grpProtect bool
	}
	refRows := make([]msgRefRow, 0)
	for rows.Next() {
		var chID, fromUID, payloadJSON string
		var chType uint8
		var msgType int
		var grpProtect bool
		if scanErr := rows.Scan(&chID, &chType, &fromUID, &msgType, &payloadJSON, &grpProtect); scanErr != nil {
			rows.Close()
			return false, scanErr
		}
		if !auditMessageReferencesMediaFile(&models.AuditMessage{MsgType: msgType, PayloadJSON: payloadJSON}, fileID) {
			continue
		}
		refRows = append(refRows, msgRefRow{chID: chID, chType: chType, fromUID: fromUID, grpProtect: grpProtect})
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return false, rErr
	}
	rows.Close()

	// Collect DM peers so we can batch-load user_channel_prefs in one query.
	dmPeerSet := make(map[string]struct{})
	for _, r := range refRows {
		if r.chType == models.ChannelTypeGroup {
			continue
		}
		if strings.HasPrefix(r.chID, "p:") {
			parts := strings.Split(r.chID, ":")
			if len(parts) == 3 && (parts[1] == uid || parts[2] == uid) {
				other := parts[1]
				if other == uid {
					other = parts[2]
				}
				if other != "" {
					dmPeerSet[other] = struct{}{}
				}
			}
		}
	}
	dmProtected := make(map[string]bool, len(dmPeerSet))
	if len(dmPeerSet) > 0 {
		dmPeers := make([]string, 0, len(dmPeerSet))
		for p := range dmPeerSet {
			dmPeers = append(dmPeers, p)
		}
		pRows, pErr := s.pool.Query(ctx, `
			SELECT user_uid, channel_id, COALESCE(protect_content, FALSE)
			FROM user_channel_prefs
			WHERE channel_type = $1
			  AND ((user_uid = $2 AND channel_id = ANY($3)) OR (channel_id = $2 AND user_uid = ANY($3)))
		`, models.ChannelTypePerson, uid, dmPeers)
		if pErr != nil {
			return false, pErr
		}
		for pRows.Next() {
			var uUID, cID string
			var prot bool
			if scanErr := pRows.Scan(&uUID, &cID, &prot); scanErr != nil {
				pRows.Close()
				return false, scanErr
			}
			if prot {
				other := cID
				if other == uid {
					other = uUID
				}
				dmProtected[other] = true
			}
		}
		if rErr := pRows.Err(); rErr != nil {
			pRows.Close()
			return false, rErr
		}
		pRows.Close()
	}

	for _, r := range refRows {
		if r.chType == models.ChannelTypeGroup {
			if r.grpProtect {
				hasProtectedRef = true
			} else {
				hasUnprotectedRef = true
			}
			continue
		}
		if strings.HasPrefix(r.chID, "p:") {
			parts := strings.Split(r.chID, ":")
			if len(parts) == 3 && (parts[1] == uid || parts[2] == uid) {
				other := parts[1]
				if other == uid {
					other = parts[2]
				}
				if dmProtected[other] {
					hasProtectedRef = true
				} else {
					hasUnprotectedRef = true
				}
				continue
			}
		}
		if r.fromUID == uid || r.chID == uid {
			hasUnprotectedRef = true
		}
	}
	if hasUnprotectedRef {
		return false, nil
	}

	// Inspect active/pinned stories referencing fileID visible to uid.
	mediaURLLike := "%/api/v1/media/" + escapeLikePattern(fileID) + "%"
	sRows, sErr := s.pool.Query(ctx, `
		SELECT story_id, user_uid, privacy, COALESCE(allow_user_ids_json,'[]'), COALESCE(block_user_ids_json,'[]'),
		       is_pinned, expires_at, COALESCE(noforwards, TRUE),
		       COALESCE(media_file_id,''), COALESCE(thumb_file_id,''), COALESCE(media_url,''), COALESCE(thumb_url,'')
		FROM user_stories
		WHERE (media_file_id = $1 OR thumb_file_id = $1 OR media_url LIKE $2 ESCAPE '\' OR thumb_url LIKE $2 ESCAPE '\')
		  AND (expires_at > NOW() OR is_pinned = TRUE OR user_uid = $3)
		LIMIT 20
	`, fileID, mediaURLLike, uid)
	if sErr != nil {
		return false, sErr
	}
	candStories := make([]models.UserStory, 0)
	for sRows.Next() {
		var st models.UserStory
		var allowJSON, blockJSON string
		if scanErr := sRows.Scan(&st.StoryID, &st.UserUID, &st.Privacy, &allowJSON, &blockJSON, &st.IsPinned, &st.ExpiresAt, &st.NoForwards,
			&st.MediaFileID, &st.ThumbFileID, &st.MediaURL, &st.ThumbURL); scanErr != nil {
			sRows.Close()
			return false, scanErr
		}
		if st.MediaFileID != fileID && st.ThumbFileID != fileID &&
			extractMediaFileIDFromStoreURL(st.MediaURL) != fileID &&
			extractMediaFileIDFromStoreURL(st.ThumbURL) != fileID {
			continue
		}
		st.AllowUserIDs = unmarshalStringSliceJSON(allowJSON)
		st.BlockUserIDs = unmarshalStringSliceJSON(blockJSON)
		candStories = append(candStories, st)
	}
	if rErr := sRows.Err(); rErr != nil {
		sRows.Close()
		return false, rErr
	}
	sRows.Close()
	if len(candStories) > 0 {
		for _, st := range s.filterVisibleStoriesPG(ctx, candStories, uid, false) {
			if st.NoForwards && st.UserUID != uid {
				hasProtectedRef = true
			} else {
				hasUnprotectedRef = true
			}
		}
	}
	if !hasUnprotectedRef {
		wmRows, wmErr := s.pool.Query(ctx, `
			SELECT wm.payload_json, COALESCE(g.protect_content, FALSE)
			FROM group_welcome_messages wm
			JOIN groups g ON g.group_id = wm.group_id
			WHERE wm.payload_json LIKE $1 ESCAPE '\'
			  AND NOT EXISTS (
				SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(g.banned_uids_json, ''), '[]')::jsonb) AS b(uid)
				WHERE b.uid = $2
			  )
			  AND (
				EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = wm.group_id AND gm.user_uid = $2)
				OR COALESCE(g.public_username, '') <> ''
			  )
			LIMIT 50
		`, like, uid)
		if wmErr != nil {
			return false, wmErr
		}
		for wmRows.Next() {
			var payloadJSON string
			var grpProt bool
			if scanErr := wmRows.Scan(&payloadJSON, &grpProt); scanErr != nil {
				wmRows.Close()
				return false, scanErr
			}
			if !welcomePayloadReferencesFileID(payloadJSON, fileID) {
				continue
			}
			if grpProt {
				hasProtectedRef = true
			} else {
				hasUnprotectedRef = true
			}
		}
		if rErr := wmRows.Err(); rErr != nil {
			wmRows.Close()
			return false, rErr
		}
		wmRows.Close()
	}
	if !hasUnprotectedRef {
		pollRows, pErr := s.pool.Query(ctx, `
			SELECT p.channel_id, p.channel_type, p.creator_uid, p.option_meta_json, COALESCE(g.protect_content, FALSE)
			FROM polls p
			LEFT JOIN groups g ON p.channel_type = 2 AND g.group_id = p.channel_id
			WHERE p.option_meta_json LIKE $1 ESCAPE '\'
			  AND (
				(p.channel_type = 1 AND (p.channel_id LIKE $2 ESCAPE '\' OR p.channel_id LIKE $3 ESCAPE '\' OR p.creator_uid = $4 OR p.channel_id = $4))
				OR (p.channel_type = 2 AND g.group_id IS NOT NULL AND (
					EXISTS (
						SELECT 1 FROM group_members gm
						WHERE gm.group_id = p.channel_id AND gm.user_uid = $4
						  AND NOT EXISTS (
							SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(g.banned_uids_json, ''), '[]')::jsonb) AS b(uid)
							WHERE b.uid = $4
						  )
						  AND (
							NOT COALESCE(g.pre_history_hidden, FALSE)
							OR (g.owner_uid = $4 AND COALESCE(g.pending_creator_uid, '') = '')
							OR gm.role IN ('owner', 'admin')
							OR p.creator_uid = $4
							OR p.created_at >= gm.joined_at
						  )
					)
					OR (
						COALESCE(g.public_username, '') <> ''
						AND NOT COALESCE(g.pre_history_hidden, FALSE)
						AND NOT EXISTS (
							SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(g.banned_uids_json, ''), '[]')::jsonb) AS b(uid)
							WHERE b.uid = $4
						)
					)
				))
			  )
			LIMIT 50
		`, like, dmPrefix, dmSuffix, uid)
		if pErr != nil {
			return false, pErr
		}
		type pollRefRow struct {
			chID       string
			chType     uint8
			creatorUID string
			grpProtect bool
		}
		pollRefs := make([]pollRefRow, 0)
		pollDMPeers := make(map[string]struct{})
		for pollRows.Next() {
			var chID, creatorUID, optMetaJSON string
			var chType uint8
			var grpProt bool
			if scanErr := pollRows.Scan(&chID, &chType, &creatorUID, &optMetaJSON, &grpProt); scanErr != nil {
				pollRows.Close()
				return false, scanErr
			}
			if !pollOptionMetaReferencesFileID(optMetaJSON, fileID) {
				continue
			}
			pollRefs = append(pollRefs, pollRefRow{chID: chID, chType: chType, creatorUID: creatorUID, grpProtect: grpProt})
			if chType == models.ChannelTypePerson && strings.HasPrefix(chID, "p:") {
				parts := strings.Split(chID, ":")
				if len(parts) == 3 && (parts[1] == uid || parts[2] == uid) {
					other := parts[1]
					if other == uid {
						other = parts[2]
					}
					if other != "" && !dmProtected[other] {
						pollDMPeers[other] = struct{}{}
					}
				}
			}
		}
		if rErr := pollRows.Err(); rErr != nil {
			pollRows.Close()
			return false, rErr
		}
		pollRows.Close()
		if len(pollDMPeers) > 0 {
			peers := make([]string, 0, len(pollDMPeers))
			for p := range pollDMPeers {
				peers = append(peers, p)
			}
			ppRows, ppErr := s.pool.Query(ctx, `
				SELECT user_uid, channel_id, COALESCE(protect_content, FALSE)
				FROM user_channel_prefs
				WHERE channel_type = $1
				  AND ((user_uid = $2 AND channel_id = ANY($3)) OR (channel_id = $2 AND user_uid = ANY($3)))
			`, models.ChannelTypePerson, uid, peers)
			if ppErr != nil {
				return false, ppErr
			}
			for ppRows.Next() {
				var uUID, cID string
				var prot bool
				if scanErr := ppRows.Scan(&uUID, &cID, &prot); scanErr != nil {
					ppRows.Close()
					return false, scanErr
				}
				if prot {
					other := cID
					if other == uid {
						other = uUID
					}
					dmProtected[other] = true
				}
			}
			if rErr := ppRows.Err(); rErr != nil {
				ppRows.Close()
				return false, rErr
			}
			ppRows.Close()
		}
		for _, pr := range pollRefs {
			if pr.chType == models.ChannelTypeGroup {
				if pr.grpProtect {
					hasProtectedRef = true
				} else {
					hasUnprotectedRef = true
				}
				continue
			}
			if strings.HasPrefix(pr.chID, "p:") {
				parts := strings.Split(pr.chID, ":")
				if len(parts) == 3 && (parts[1] == uid || parts[2] == uid) {
					other := parts[1]
					if other == uid {
						other = parts[2]
					}
					if dmProtected[other] {
						hasProtectedRef = true
					} else {
						hasUnprotectedRef = true
					}
					continue
				}
			}
			if pr.creatorUID == uid || pr.chID == uid {
				hasUnprotectedRef = true
			}
		}
	}
	if !hasProtectedRef || hasUnprotectedRef {
		return false, nil
	}

	// Public or owned sticker packs remain reusable only when items strictly reference fileID via id or /api/v1/media/<id>.
	spRows, spErr := s.pool.Query(ctx, `
		SELECT sp.items_json
		FROM sticker_packs sp
		WHERE (sp.is_public = TRUE OR sp.owner_uid = $1)
		  AND sp.items_json LIKE $2 ESCAPE '\'
		LIMIT 50
	`, uid, like)
	if spErr != nil {
		return false, spErr
	}
	for spRows.Next() {
		var itemsJSON string
		if scanErr := spRows.Scan(&itemsJSON); scanErr != nil {
			spRows.Close()
			return false, scanErr
		}
		if stickerPackItemsReferenceFileID(itemsJSON, fileID) {
			spRows.Close()
			return false, nil
		}
	}
	if rErr := spRows.Err(); rErr != nil {
		spRows.Close()
		return false, rErr
	}
	spRows.Close()
	return true, nil
}

func (s *PostgresStore) IsMediaFileProtectedAny(ctx context.Context, fileID string) (bool, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return false, nil
	}
	like := "%" + escapeLikePattern(fileID) + "%"

	// Public sticker packs are explicitly reusable non-protected assets.
	spRows, spErr := s.pool.Query(ctx, `
		SELECT sp.items_json
		FROM sticker_packs sp
		WHERE sp.is_public = TRUE
		  AND sp.items_json LIKE $1 ESCAPE '\'
		LIMIT 50
	`, like)
	if spErr != nil {
		return false, spErr
	}
	for spRows.Next() {
		var itemsJSON string
		if scanErr := spRows.Scan(&itemsJSON); scanErr != nil {
			spRows.Close()
			return false, scanErr
		}
		if stickerPackItemsReferenceFileID(itemsJSON, fileID) {
			spRows.Close()
			return false, nil
		}
	}
	if rErr := spRows.Err(); rErr != nil {
		spRows.Close()
		return false, rErr
	}
	spRows.Close()

	// Inspect non-text messages referencing fileID.
	rows, err := s.pool.Query(ctx, `
		SELECT m.channel_id, m.channel_type, m.msg_type, m.payload_json, COALESCE(g.protect_content, FALSE)
		FROM message_audit_logs m
		LEFT JOIN groups g ON m.channel_type = 2 AND g.group_id = m.channel_id
		WHERE (m.msg_type <> $2 OR m.payload_json LIKE '%"edited_msg_type"%')
		  AND m.payload_json LIKE $1 ESCAPE '\'
		LIMIT 50
	`, like, models.MsgTypeText)
	if err != nil {
		return false, err
	}
	type dmPair struct {
		u1 string
		u2 string
	}
	dmPairs := make([]dmPair, 0)
	for rows.Next() {
		var chID, payloadJSON string
		var chType uint8
		var msgType int
		var grpProtect bool
		if scanErr := rows.Scan(&chID, &chType, &msgType, &payloadJSON, &grpProtect); scanErr != nil {
			rows.Close()
			return false, scanErr
		}
		if !auditMessageReferencesMediaFile(&models.AuditMessage{MsgType: msgType, PayloadJSON: payloadJSON}, fileID) {
			continue
		}
		if chType == models.ChannelTypeGroup {
			if grpProtect {
				rows.Close()
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(chID, "p:") {
			parts := strings.Split(chID, ":")
			if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
				dmPairs = append(dmPairs, dmPair{u1: parts[1], u2: parts[2]})
			}
		}
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return false, rErr
	}
	rows.Close()

	for _, pair := range dmPairs {
		var prot bool
		pErr := s.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM user_channel_prefs
				WHERE channel_type = $1
				  AND COALESCE(protect_content, FALSE) = TRUE
				  AND ((user_uid = $2 AND channel_id = $3) OR (user_uid = $3 AND channel_id = $2))
			)
		`, models.ChannelTypePerson, pair.u1, pair.u2).Scan(&prot)
		if pErr != nil {
			return false, pErr
		}
		if prot {
			return true, nil
		}
	}

	// Inspect active or pinned stories with noforwards=true referencing fileID.
	mediaURLLike := "%/api/v1/media/" + escapeLikePattern(fileID) + "%"
	sRows, sErr := s.pool.Query(ctx, `
		SELECT COALESCE(media_file_id,''), COALESCE(thumb_file_id,''), COALESCE(media_url,''), COALESCE(thumb_url,'')
		FROM user_stories
		WHERE COALESCE(noforwards, TRUE) = TRUE
		  AND (expires_at > NOW() OR is_pinned = TRUE)
		  AND (media_file_id = $1 OR thumb_file_id = $1 OR media_url LIKE $2 ESCAPE '\' OR thumb_url LIKE $2 ESCAPE '\')
		LIMIT 20
	`, fileID, mediaURLLike)
	if sErr != nil {
		return false, sErr
	}
	for sRows.Next() {
		var mfID, tfID, mURL, tURL string
		if scanErr := sRows.Scan(&mfID, &tfID, &mURL, &tURL); scanErr != nil {
			sRows.Close()
			return false, scanErr
		}
		if mfID == fileID || tfID == fileID ||
			extractMediaFileIDFromStoreURL(mURL) == fileID ||
			extractMediaFileIDFromStoreURL(tURL) == fileID {
			sRows.Close()
			return true, nil
		}
	}
	if rErr := sRows.Err(); rErr != nil {
		sRows.Close()
		return false, rErr
	}
	sRows.Close()

	// Inspect protected group welcome messages referencing fileID.
	wmRows, wmErr := s.pool.Query(ctx, `
		SELECT wm.payload_json
		FROM group_welcome_messages wm
		JOIN groups g ON g.group_id = wm.group_id
		WHERE COALESCE(g.protect_content, FALSE) = TRUE
		  AND wm.payload_json LIKE $1 ESCAPE '\'
		LIMIT 50
	`, like)
	if wmErr != nil {
		return false, wmErr
	}
	for wmRows.Next() {
		var payloadJSON string
		if scanErr := wmRows.Scan(&payloadJSON); scanErr != nil {
			wmRows.Close()
			return false, scanErr
		}
		if welcomePayloadReferencesFileID(payloadJSON, fileID) {
			wmRows.Close()
			return true, nil
		}
	}
	if rErr := wmRows.Err(); rErr != nil {
		wmRows.Close()
		return false, rErr
	}
	wmRows.Close()

	// Inspect protected group or 1v1 DM poll options (polls.option_meta_json) referencing fileID.
	pollRows, pErr := s.pool.Query(ctx, `
		SELECT p.channel_id, p.channel_type, p.option_meta_json, COALESCE(g.protect_content, FALSE)
		FROM polls p
		LEFT JOIN groups g ON p.channel_type = 2 AND g.group_id = p.channel_id
		WHERE p.option_meta_json LIKE $1 ESCAPE '\'
		LIMIT 50
	`, like)
	if pErr != nil {
		return false, pErr
	}
	pollDMPairs := make([]dmPair, 0)
	for pollRows.Next() {
		var chID, optMetaJSON string
		var chType uint8
		var grpProtect bool
		if scanErr := pollRows.Scan(&chID, &chType, &optMetaJSON, &grpProtect); scanErr != nil {
			pollRows.Close()
			return false, scanErr
		}
		if !pollOptionMetaReferencesFileID(optMetaJSON, fileID) {
			continue
		}
		if chType == models.ChannelTypeGroup {
			if grpProtect {
				pollRows.Close()
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(chID, "p:") {
			parts := strings.Split(chID, ":")
			if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
				pollDMPairs = append(pollDMPairs, dmPair{u1: parts[1], u2: parts[2]})
			}
		}
	}
	if rErr := pollRows.Err(); rErr != nil {
		pollRows.Close()
		return false, rErr
	}
	pollRows.Close()

	for _, pair := range pollDMPairs {
		var prot bool
		dmErr := s.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM user_channel_prefs
				WHERE channel_type = $1
				  AND COALESCE(protect_content, FALSE) = TRUE
				  AND ((user_uid = $2 AND channel_id = $3) OR (user_uid = $3 AND channel_id = $2))
			)
		`, models.ChannelTypePerson, pair.u1, pair.u2).Scan(&prot)
		if dmErr != nil {
			return false, dmErr
		}
		if prot {
			return true, nil
		}
	}
	return false, nil
}

func (s *PostgresStore) GetUserStoryPreferences(ctx context.Context, uid string) (models.UserStoryPreferences, error) {
	uid = strings.TrimSpace(uid)
	empty := cloneStoryPreferences(models.UserStoryPreferences{UID: uid})
	if uid == "" {
		return empty, nil
	}
	var closeJSON, blockJSON, hiddenJSON string
	var updatedAt time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(close_friend_uids_json, '[]'),
		       COALESCE(blocklist_uids_json, '[]'),
		       COALESCE(hidden_owner_uids_json, '[]'),
		       updated_at
		FROM user_story_preferences
		WHERE uid = $1
		LIMIT 1
	`, uid).Scan(&closeJSON, &blockJSON, &hiddenJSON, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	return cloneStoryPreferences(models.UserStoryPreferences{
		UID:             uid,
		CloseFriendUIDs: unmarshalStringSliceJSON(closeJSON),
		BlocklistUIDs:   unmarshalStringSliceJSON(blockJSON),
		HiddenOwnerUIDs: unmarshalStringSliceJSON(hiddenJSON),
		UpdatedAt:       updatedAt,
	}), nil
}

func (s *PostgresStore) SetUserStoryCloseFriends(ctx context.Context, uid string, friendUIDs []string) (models.UserStoryPreferences, error) {
	uid = strings.TrimSpace(uid)
	norm := normalizeStoryPrefUIDList(friendUIDs, uid)
	raw := marshalStringSliceJSON(norm)
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_story_preferences (uid, close_friend_uids_json, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (uid) DO UPDATE
		SET close_friend_uids_json = EXCLUDED.close_friend_uids_json,
		    updated_at = NOW()
	`, uid, raw)
	if err != nil {
		return models.UserStoryPreferences{UID: uid}, err
	}
	return s.GetUserStoryPreferences(ctx, uid)
}

func (s *PostgresStore) SetUserStoryBlocklist(ctx context.Context, uid string, blockedUIDs []string) (models.UserStoryPreferences, error) {
	uid = strings.TrimSpace(uid)
	norm := normalizeStoryPrefUIDList(blockedUIDs, uid)
	raw := marshalStringSliceJSON(norm)
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_story_preferences (uid, blocklist_uids_json, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (uid) DO UPDATE
		SET blocklist_uids_json = EXCLUDED.blocklist_uids_json,
		    updated_at = NOW()
	`, uid, raw)
	if err != nil {
		return models.UserStoryPreferences{UID: uid}, err
	}
	return s.GetUserStoryPreferences(ctx, uid)
}

func (s *PostgresStore) SetUserStoryPeerHidden(ctx context.Context, uid, ownerUID string, hidden bool) (models.UserStoryPreferences, error) {
	uid = strings.TrimSpace(uid)
	ownerUID = strings.TrimSpace(ownerUID)
	cur, err := s.GetUserStoryPreferences(ctx, uid)
	if err != nil {
		return cur, err
	}
	next := make([]string, 0, len(cur.HiddenOwnerUIDs)+1)
	found := false
	for _, existing := range cur.HiddenOwnerUIDs {
		if existing == ownerUID {
			found = true
			if hidden {
				next = append(next, existing)
			}
			continue
		}
		if existing != "" && existing != uid {
			next = append(next, existing)
		}
	}
	if hidden && !found && ownerUID != "" && ownerUID != uid {
		next = append(next, ownerUID)
	}
	raw := marshalStringSliceJSON(next)
	_, err = s.pool.Exec(ctx, `
		INSERT INTO user_story_preferences (uid, hidden_owner_uids_json, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (uid) DO UPDATE
		SET hidden_owner_uids_json = EXCLUDED.hidden_owner_uids_json,
		    updated_at = NOW()
	`, uid, raw)
	if err != nil {
		return cur, err
	}
	return s.GetUserStoryPreferences(ctx, uid)
}
