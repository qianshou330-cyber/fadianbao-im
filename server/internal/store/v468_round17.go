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
	for _, msg := range m.messages {
		if !auditMessageReferencesMediaFile(msg, fileID) {
			continue
		}
		if msg.ChannelType == models.ChannelTypeGroup {
			mems := m.groupMemberSet[msg.ChannelID]
			if mems == nil {
				continue
			}
			if _, ok := mems[uid]; !ok {
				continue
			}
			if grp := m.groups[msg.ChannelID]; grp != nil && grp.ProtectContent {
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
	now := time.Now().UTC()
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

	// Inspect non-text messages referencing fileID in channels accessible to uid (verify structured media fields).
	rows, err := s.pool.Query(ctx, `
		SELECT m.channel_id, m.channel_type, m.from_uid, m.msg_type, m.payload_json, COALESCE(g.protect_content, FALSE)
		FROM message_audit_logs m
		LEFT JOIN groups g ON m.channel_type = 2 AND g.group_id = m.channel_id
		WHERE (m.msg_type <> $5 OR m.payload_json LIKE '%"edited_msg_type"%')
		  AND m.payload_json LIKE $1 ESCAPE '\'
		  AND (
			(m.channel_type = 1 AND (m.channel_id LIKE $2 ESCAPE '\' OR m.channel_id LIKE $3 ESCAPE '\' OR m.from_uid = $4))
			OR (m.channel_type = 2 AND EXISTS (
				SELECT 1 FROM group_members gm WHERE gm.group_id = m.channel_id AND gm.user_uid = $4
			))
		  )
		LIMIT 50
	`, like, dmPrefix, dmSuffix, uid, models.MsgTypeText)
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
		if pErr == nil {
			for pRows.Next() {
				var uUID, cID string
				var prot bool
				if pRows.Scan(&uUID, &cID, &prot) == nil && prot {
					other := cID
					if other == uid {
						other = uUID
					}
					dmProtected[other] = true
				}
			}
			pRows.Close()
		}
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
	if sErr == nil {
		candStories := make([]models.UserStory, 0)
		for sRows.Next() {
			var st models.UserStory
			var allowJSON, blockJSON string
			if scanErr := sRows.Scan(&st.StoryID, &st.UserUID, &st.Privacy, &allowJSON, &blockJSON, &st.IsPinned, &st.ExpiresAt, &st.NoForwards,
				&st.MediaFileID, &st.ThumbFileID, &st.MediaURL, &st.ThumbURL); scanErr == nil {
				if st.MediaFileID != fileID && st.ThumbFileID != fileID &&
					extractMediaFileIDFromStoreURL(st.MediaURL) != fileID &&
					extractMediaFileIDFromStoreURL(st.ThumbURL) != fileID {
					continue
				}
				st.AllowUserIDs = unmarshalStringSliceJSON(allowJSON)
				st.BlockUserIDs = unmarshalStringSliceJSON(blockJSON)
				candStories = append(candStories, st)
			}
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
	if spErr == nil {
		for spRows.Next() {
			var itemsJSON string
			if scanErr := spRows.Scan(&itemsJSON); scanErr == nil && stickerPackItemsReferenceFileID(itemsJSON, fileID) {
				spRows.Close()
				return false, nil
			}
		}
		spRows.Close()
	}
	return true, nil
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
