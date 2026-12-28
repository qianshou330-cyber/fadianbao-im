package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func normalizeStoryPrivacy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "contacts":
		return "contacts"
	case "close_friends":
		return "close_friends"
	case "selected":
		return "selected"
	default:
		return "everybody"
	}
}

func marshalStringSliceJSON(list []string) string {
	if len(list) == 0 {
		return "[]"
	}
	seen := make(map[string]struct{}, len(list))
	clean := make([]string, 0, len(list))
	for _, item := range list {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		clean = append(clean, s)
	}
	if len(clean) == 0 {
		return "[]"
	}
	b, err := json.Marshal(clean)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func unmarshalStringSliceJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func containsString(list []string, target string) bool {
	if target == "" || len(list) == 0 {
		return false
	}
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

// CanViewerSeeStory enforces Round 16 Decision D4 story visibility rules:
// - Owner and site admins always have full visibility.
// - Blocked users and explicitly excluded users (block_user_ids) are denied.
// - "everybody": visible to all non-blocked users.
// - "contacts": visible only to owner's contacts (or explicit allow_user_ids exceptions).
// - "close_friends" / "selected": visible only to users in allow_user_ids.
func CanViewerSeeStory(st *models.UserStory, viewerUID string, viewerIsAdmin, ownerHasViewerInContacts, isBlockedByOwner bool) bool {
	return CanViewerSeeStoryWithPrefs(st, viewerUID, viewerIsAdmin, ownerHasViewerInContacts, isBlockedByOwner, nil)
}

// CanViewerSeeStoryWithPrefs extends CanViewerSeeStory with owner-level UserStoryPreferences
// (persistent close_friend_uids and blocklist_uids).
func CanViewerSeeStoryWithPrefs(st *models.UserStory, viewerUID string, viewerIsAdmin, ownerHasViewerInContacts, isBlockedByOwner bool, ownerPrefs *models.UserStoryPreferences) bool {
	if st == nil || viewerUID == "" {
		return false
	}
	if st.UserUID == viewerUID || viewerIsAdmin {
		return true
	}
	if isBlockedByOwner {
		return false
	}
	if containsString(st.BlockUserIDs, viewerUID) {
		return false
	}
	if ownerPrefs != nil && containsString(ownerPrefs.BlocklistUIDs, viewerUID) {
		return false
	}
	switch normalizeStoryPrivacy(st.Privacy) {
	case "everybody":
		return true
	case "contacts":
		return ownerHasViewerInContacts || containsString(st.AllowUserIDs, viewerUID)
	case "close_friends":
		return containsString(st.AllowUserIDs, viewerUID) || (ownerPrefs != nil && containsString(ownerPrefs.CloseFriendUIDs, viewerUID))
	case "selected":
		return containsString(st.AllowUserIDs, viewerUID)
	default:
		return false
	}
}

func (m *MemoryStore) isBlockedLocked(userUID, targetUID string) bool {
	if m.blocks == nil || m.blocks[userUID] == nil {
		return false
	}
	_, ok := m.blocks[userUID][targetUID]
	return ok
}

func (m *MemoryStore) hasContactLocked(ownerUID, peerUID string) bool {
	if m.friends == nil || m.friends[ownerUID] == nil {
		return false
	}
	_, ok := m.friends[ownerUID][peerUID]
	return ok
}

func (m *MemoryStore) canViewerSeeStoryLocked(st *models.UserStory, viewerUID string, viewerIsAdmin bool) bool {
	if st == nil || viewerUID == "" {
		return false
	}
	if st.UserUID == viewerUID || viewerIsAdmin {
		return true
	}
	isBlocked := m.isBlockedLocked(st.UserUID, viewerUID)
	ownerHasViewer := m.hasContactLocked(st.UserUID, viewerUID)
	var prefsPtr *models.UserStoryPreferences
	if m.storyPrefs != nil {
		if p, ok := m.storyPrefs[st.UserUID]; ok {
			prefsPtr = &p
		}
	}
	return CanViewerSeeStoryWithPrefs(st, viewerUID, viewerIsAdmin, ownerHasViewer, isBlocked, prefsPtr)
}

// ==================== MemoryStore Round 16 (v4.6.7) Implementations ====================

func (m *MemoryStore) GetMediaFileByStorageKey(_ context.Context, storageKey string) (*models.MediaFile, error) {
	key := strings.TrimPrefix(strings.TrimSpace(storageKey), "/")
	if key == "" {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, mf := range m.mediaFiles {
		if mf == nil {
			continue
		}
		if strings.TrimPrefix(mf.StorageKey, "/") == key ||
			strings.TrimPrefix(mf.TranscodedKey, "/") == key ||
			strings.TrimPrefix(mf.ThumbKey, "/") == key ||
			strings.TrimPrefix(mf.PreviewKey, "/") == key ||
			strings.TrimPrefix(mf.PosterKey, "/") == key {
			cp := *mf
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) CountUserStoriesSince(_ context.Context, userUID string, since time.Time) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cnt := 0
	for _, st := range m.stories {
		if st != nil && st.UserUID == userUID && !st.CreatedAt.Before(since) {
			cnt++
		}
	}
	return cnt, nil
}

func (m *MemoryStore) UpdateStory(_ context.Context, st *models.UserStory) (*models.UserStory, error) {
	if st == nil || st.StoryID == "" {
		return nil, ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.stories[st.StoryID]
	if !ok || cur == nil {
		return nil, ErrNotFound
	}
	now := time.Now().UTC()
	cur.Caption = st.Caption
	cur.EntitiesJSON = st.EntitiesJSON
	cur.Privacy = normalizeStoryPrivacy(st.Privacy)
	cur.AllowUserIDs = append([]string(nil), st.AllowUserIDs...)
	cur.BlockUserIDs = append([]string(nil), st.BlockUserIDs...)
	cur.IsPinned = st.IsPinned
	cur.NoForwards = st.NoForwards
	if st.MediaURL != "" {
		cur.MediaURL = st.MediaURL
	}
	if st.MediaFileID != "" {
		cur.MediaFileID = st.MediaFileID
	}
	if st.MediaType != "" {
		cur.MediaType = st.MediaType
		if st.MediaType == "photo" && st.DurationMS == 0 {
			cur.DurationMS = 0
		}
	}
	if st.ThumbURL != "" {
		cur.ThumbURL = st.ThumbURL
	}
	if st.ThumbFileID != "" {
		cur.ThumbFileID = st.ThumbFileID
	}
	if st.DurationMS > 0 {
		cur.DurationMS = st.DurationMS
	}
	if st.Width > 0 {
		cur.Width = st.Width
	}
	if st.Height > 0 {
		cur.Height = st.Height
	}
	cur.IsEdited = true
	cur.EditedAt = &now
	hydrated := m.hydrateStoryLocked(cur, cur.UserUID)
	return &hydrated, nil
}

func (m *MemoryStore) ListAllStoriesAdmin(_ context.Context, query, status string, limit, offset int) ([]models.UserStory, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	q := strings.ToLower(strings.TrimSpace(query))
	stFilter := strings.ToLower(strings.TrimSpace(status))
	now := time.Now().UTC()

	m.mu.RLock()
	defer m.mu.RUnlock()
	matched := make([]models.UserStory, 0, len(m.stories))
	for _, st := range m.stories {
		if st == nil {
			continue
		}
		isExp := !st.ExpiresAt.After(now)
		switch stFilter {
		case "active":
			if isExp {
				continue
			}
		case "pinned":
			if !st.IsPinned {
				continue
			}
		case "expired":
			if !isExp {
				continue
			}
		}
		h := m.hydrateStoryLocked(st, "")
		if q != "" {
			hay := strings.ToLower(h.StoryID + " " + h.UserUID + " " + h.Username + " " + h.Nickname + " " + h.Caption)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		matched = append(matched, h)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].CreatedAt.After(matched[j].CreatedAt) })
	total := len(matched)
	if offset >= total {
		return []models.UserStory{}, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return matched[offset:end], total, nil
}

func (m *MemoryStore) DeleteExpiredNonPinnedStories(_ context.Context, cutoff time.Time, limit int) ([]models.UserStory, error) {
	if limit <= 0 {
		limit = 500
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var toDel []*models.UserStory
	for _, st := range m.stories {
		if st == nil || st.IsPinned {
			continue
		}
		if st.ExpiresAt.Before(cutoff) {
			toDel = append(toDel, st)
		}
	}
	sort.Slice(toDel, func(i, j int) bool { return toDel[i].ExpiresAt.Before(toDel[j].ExpiresAt) })
	if len(toDel) > limit {
		toDel = toDel[:limit]
	}
	out := make([]models.UserStory, 0, len(toDel))
	for _, st := range toDel {
		out = append(out, *st)
		delete(m.stories, st.StoryID)
		delete(m.storyViews, st.StoryID)
	}
	return out, nil
}

func (m *MemoryStore) ListUsersWithActiveStories(_ context.Context, viewerUID string, targetUIDs []string) (map[string]models.UserStory, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]models.UserStory)
	if viewerUID == "" {
		return out, nil
	}
	var want map[string]struct{}
	if len(targetUIDs) > 0 {
		want = make(map[string]struct{}, len(targetUIDs))
		for _, u := range targetUIDs {
			if u != "" {
				want[u] = struct{}{}
			}
		}
	}
	viewer := m.users[viewerUID]
	viewerIsAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	now := time.Now().UTC()
	for _, st := range m.stories {
		if st == nil || !st.ExpiresAt.After(now) {
			continue
		}
		if want != nil {
			if _, ok := want[st.UserUID]; !ok {
				continue
			}
		}
		if !m.canViewerSeeStoryLocked(st, viewerUID, viewerIsAdmin) {
			continue
		}
		h := m.hydrateStoryLocked(st, viewerUID)
		if prev, ok := out[st.UserUID]; !ok || h.CreatedAt.After(prev.CreatedAt) {
			out[st.UserUID] = h
		}
	}
	return out, nil
}

func (m *MemoryStore) ListReadPeerStories(_ context.Context, viewerUID string) (map[string]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]string)
	if viewerUID == "" {
		return out, nil
	}
	latestTime := make(map[string]time.Time)
	now := time.Now().UTC()
	for _, st := range m.stories {
		if st == nil || !st.ExpiresAt.After(now) {
			continue
		}
		vm := m.storyViews[st.StoryID]
		if vm == nil {
			continue
		}
		if _, seen := vm[viewerUID]; !seen {
			continue
		}
		if prev, ok := latestTime[st.UserUID]; !ok || st.CreatedAt.After(prev) {
			latestTime[st.UserUID] = st.CreatedAt
			out[st.UserUID] = st.StoryID
		}
	}
	return out, nil
}

func (m *MemoryStore) ListAllGroupsPaginated(_ context.Context, limit, offset int) ([]models.Group, error) {
	if limit <= 0 {
		limit = 2000
	}
	if offset < 0 {
		offset = 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	all := make([]models.Group, 0, len(m.groups))
	for _, g := range m.groups {
		if g == nil {
			continue
		}
		cp := *g
		cp.MemberCount = len(m.groupMemberSet[g.GroupID])
		all = append(all, cp)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].GroupID < all[j].GroupID
		}
		return all[i].CreatedAt.Before(all[j].CreatedAt)
	})
	if offset >= len(all) {
		return []models.Group{}, nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end], nil
}

func (m *MemoryStore) ListRecalledMessagesPaginated(_ context.Context, query, channelID string, limit, offset int) ([]models.AuditMessage, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	if offset < 0 {
		offset = 0
	}
	q := strings.ToLower(strings.TrimSpace(query))
	chFilter := strings.TrimSpace(channelID)

	m.mu.RLock()
	defer m.mu.RUnlock()
	matched := make([]models.AuditMessage, 0)
	for _, msg := range m.messages {
		if msg == nil || !msg.IsRecalled {
			continue
		}
		if chFilter != "" && msg.ChannelID != chFilter {
			continue
		}
		cp := *msg
		if u := m.users[cp.FromUID]; u != nil {
			cp.FromNickname = u.Nickname
			cp.FromUsername = u.Username
		}
		if u := m.users[cp.RecalledBy]; u != nil {
			cp.RecalledByNickname = u.Nickname
			cp.RecalledByUsername = u.Username
		}
		if cp.ChannelType == models.ChannelTypeGroup {
			if g := m.groups[cp.ChannelID]; g != nil {
				cp.ChannelName = g.Name
			}
		} else if strings.HasPrefix(cp.ChannelID, "p:") {
			parts := strings.Split(cp.ChannelID, ":")
			if len(parts) == 3 {
				n1, n2 := parts[1], parts[2]
				if u := m.users[parts[1]]; u != nil && u.Nickname != "" {
					n1 = u.Nickname
				}
				if u := m.users[parts[2]]; u != nil && u.Nickname != "" {
					n2 = u.Nickname
				}
				cp.ChannelName = n1 + " ↔ " + n2
			}
		}
		if q != "" {
			hay := strings.ToLower(cp.MessageID + " " + cp.ChannelID + " " + cp.ChannelName + " " + cp.FromUID + " " + cp.FromNickname + " " + cp.FromUsername + " " + cp.RecalledBy + " " + cp.RecalledByNickname + " " + cp.PayloadJSON)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		matched = append(matched, cp)
	}
	sort.Slice(matched, func(i, j int) bool {
		ti, tj := matched[i].CreatedAt, matched[j].CreatedAt
		if matched[i].RecalledAt != nil {
			ti = *matched[i].RecalledAt
		}
		if matched[j].RecalledAt != nil {
			tj = *matched[j].RecalledAt
		}
		return ti.After(tj)
	})
	total := len(matched)
	if offset >= total {
		return []models.AuditMessage{}, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return matched[offset:end], total, nil
}

func (m *MemoryStore) ListAdminAuditLogsPaginated(_ context.Context, query, action string, limit, offset int) ([]models.AdminAuditLog, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	if offset < 0 {
		offset = 0
	}
	q := strings.ToLower(strings.TrimSpace(query))
	actFilter := strings.ToLower(strings.TrimSpace(action))

	m.mu.RLock()
	defer m.mu.RUnlock()
	matched := make([]models.AdminAuditLog, 0, len(m.auditLogs))
	for i := len(m.auditLogs) - 1; i >= 0; i-- {
		cp := m.auditLogs[i]
		if actFilter != "" && strings.ToLower(cp.Action) != actFilter {
			continue
		}
		if u := m.users[cp.AdminUID]; u != nil {
			cp.ActorNickname = u.Nickname
			cp.ActorUsername = u.Username
		} else {
			cp.ActorUsername = cp.AdminUsername
		}
		if cp.TargetID != "" {
			if u := m.users[cp.TargetID]; u != nil {
				cp.TargetNickname = u.Nickname
				cp.TargetUsername = u.Username
				cp.TargetName = u.Nickname
			} else if g := m.groups[cp.TargetID]; g != nil {
				cp.TargetName = g.Name
			}
		}
		if q != "" {
			hay := strings.ToLower(cp.AdminUID + " " + cp.AdminUsername + " " + cp.ActorNickname + " " + cp.Action + " " + cp.TargetType + " " + cp.TargetID + " " + cp.TargetNickname + " " + cp.TargetName + " " + cp.Detail + " " + cp.IPAddr)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		matched = append(matched, cp)
	}
	total := len(matched)
	if offset >= total {
		return []models.AdminAuditLog{}, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return matched[offset:end], total, nil
}

// ==================== PostgresStore Round 16 (v4.6.7) Implementations ====================

func (s *PostgresStore) isUserAdminPG(ctx context.Context, uid string) bool {
	if uid == "" {
		return false
	}
	var role string
	if err := s.pool.QueryRow(ctx, `SELECT role FROM users WHERE uid = $1 LIMIT 1`, uid).Scan(&role); err != nil {
		return false
	}
	return models.IsAdminRole(role)
}

func (s *PostgresStore) canViewerSeeStoryPG(ctx context.Context, st *models.UserStory, viewerUID string, viewerIsAdmin bool) bool {
	if st == nil || viewerUID == "" {
		return false
	}
	if st.UserUID == viewerUID || viewerIsAdmin {
		return true
	}
	if s.IsBlocked(ctx, st.UserUID, viewerUID) {
		return false
	}
	ownerHasViewer := s.HasContact(ctx, st.UserUID, viewerUID)
	var ownerPrefsPtr *models.UserStoryPreferences
	if prefs, err := s.GetUserStoryPreferences(ctx, st.UserUID); err == nil {
		ownerPrefsPtr = &prefs
	}
	return CanViewerSeeStoryWithPrefs(st, viewerUID, viewerIsAdmin, ownerHasViewer, false, ownerPrefsPtr)
}

// filterVisibleStoriesPG evaluates story visibility for a batch of candidate stories without nested pgxpool queries or N+1 lookups.
func (s *PostgresStore) filterVisibleStoriesPG(ctx context.Context, candidates []models.UserStory, viewerUID string, viewerIsAdmin bool) []models.UserStory {
	if len(candidates) == 0 || viewerUID == "" {
		return nil
	}
	if viewerIsAdmin {
		out := make([]models.UserStory, len(candidates))
		copy(out, candidates)
		return out
	}
	ownerSet := make(map[string]struct{})
	for i := range candidates {
		if candidates[i].UserUID != "" && candidates[i].UserUID != viewerUID {
			ownerSet[candidates[i].UserUID] = struct{}{}
		}
	}
	blockedOwners := make(map[string]bool)
	contactOwners := make(map[string]bool)
	ownerPrefs := make(map[string]models.UserStoryPreferences)
	if len(ownerSet) > 0 {
		owners := make([]string, 0, len(ownerSet))
		for o := range ownerSet {
			owners = append(owners, o)
		}
		if bRows, bErr := s.pool.Query(ctx, `SELECT user_uid FROM user_blocks WHERE target_uid = $1 AND user_uid = ANY($2)`, viewerUID, owners); bErr == nil {
			for bRows.Next() {
				var o string
				if bRows.Scan(&o) == nil {
					blockedOwners[o] = true
				}
			}
			bRows.Close()
		}
		if cRows, cErr := s.pool.Query(ctx, `SELECT user_uid FROM friendships WHERE peer_uid = $1 AND user_uid = ANY($2)`, viewerUID, owners); cErr == nil {
			for cRows.Next() {
				var o string
				if cRows.Scan(&o) == nil {
					contactOwners[o] = true
				}
			}
			cRows.Close()
		}
		if pRows, pErr := s.pool.Query(ctx, `
			SELECT uid, COALESCE(close_friend_uids_json, '[]'), COALESCE(blocklist_uids_json, '[]'), COALESCE(hidden_owner_uids_json, '[]'), updated_at
			FROM user_story_preferences
			WHERE uid = ANY($1)
		`, owners); pErr == nil {
			for pRows.Next() {
				var uidStr, closeJSON, blockJSON, hiddenJSON string
				var upd time.Time
				if pRows.Scan(&uidStr, &closeJSON, &blockJSON, &hiddenJSON, &upd) == nil {
					ownerPrefs[uidStr] = cloneStoryPreferences(models.UserStoryPreferences{
						UID:             uidStr,
						CloseFriendUIDs: unmarshalStringSliceJSON(closeJSON),
						BlocklistUIDs:   unmarshalStringSliceJSON(blockJSON),
						HiddenOwnerUIDs: unmarshalStringSliceJSON(hiddenJSON),
						UpdatedAt:       upd,
					})
				}
			}
			pRows.Close()
		}
	}

	out := make([]models.UserStory, 0, len(candidates))
	for i := range candidates {
		st := &candidates[i]
		if st.UserUID == viewerUID {
			out = append(out, *st)
			continue
		}
		if blockedOwners[st.UserUID] {
			continue
		}
		var prefsPtr *models.UserStoryPreferences
		if p, ok := ownerPrefs[st.UserUID]; ok {
			cp := p
			prefsPtr = &cp
		}
		if CanViewerSeeStoryWithPrefs(st, viewerUID, false, contactOwners[st.UserUID], false, prefsPtr) {
			out = append(out, *st)
		}
	}
	return out
}

func (s *PostgresStore) GetMediaFileByStorageKey(ctx context.Context, storageKey string) (*models.MediaFile, error) {
	key := strings.TrimPrefix(strings.TrimSpace(storageKey), "/")
	if key == "" {
		return nil, ErrNotFound
	}
	slashKey := "/" + key
	var mf models.MediaFile
	err := s.pool.QueryRow(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, COALESCE(sha256,''), storage_key,
		       COALESCE(transcoded_key,''), COALESCE(thumb_key,''), COALESCE(preview_key,''), COALESCE(poster_key,''),
		       COALESCE(thumb_size_bytes,0), COALESCE(preview_size_bytes,0), COALESCE(poster_size_bytes,0),
		       COALESCE(oss_synced,FALSE), COALESCE(local_evicted,FALSE),
		       COALESCE(thumb_data_uri,''), COALESCE(width,0), COALESCE(height,0), COALESCE(faststart_ready,FALSE),
		       duration_ms, created_at
		FROM media_files
		WHERE storage_key IN ($1, $2)
		   OR transcoded_key IN ($1, $2)
		   OR thumb_key IN ($1, $2)
		   OR preview_key IN ($1, $2)
		   OR poster_key IN ($1, $2)
		ORDER BY created_at DESC
		LIMIT 1
	`, key, slashKey).Scan(
		&mf.FileID, &mf.UploaderUID, &mf.Kind, &mf.FileName, &mf.MimeType, &mf.SizeBytes, &mf.SHA256, &mf.StorageKey,
		&mf.TranscodedKey, &mf.ThumbKey, &mf.PreviewKey, &mf.PosterKey,
		&mf.ThumbSizeBytes, &mf.PreviewSizeBytes, &mf.PosterSizeBytes,
		&mf.OSSSynced, &mf.LocalEvicted,
		&mf.ThumbDataURI, &mf.Width, &mf.Height, &mf.FastStartReady,
		&mf.DurationMS, &mf.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &mf, err
}

func (s *PostgresStore) CountUserStoriesSince(ctx context.Context, userUID string, since time.Time) (int, error) {
	var cnt int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM user_stories WHERE user_uid = $1 AND created_at >= $2
	`, userUID, since.UTC()).Scan(&cnt)
	return cnt, err
}

func (s *PostgresStore) UpdateStory(ctx context.Context, st *models.UserStory) (*models.UserStory, error) {
	if st == nil || st.StoryID == "" {
		return nil, ErrNotFound
	}
	privacy := normalizeStoryPrivacy(st.Privacy)
	allowJSON := marshalStringSliceJSON(st.AllowUserIDs)
	blockJSON := marshalStringSliceJSON(st.BlockUserIDs)
	tag, err := s.pool.Exec(ctx, `
		UPDATE user_stories
		SET caption = $2,
		    entities_json = $3,
		    privacy = $4,
		    allow_user_ids_json = $5,
		    block_user_ids_json = $6,
		    is_pinned = $7,
		    noforwards = $8,
		    media_url = CASE WHEN $9 <> '' THEN $9 ELSE media_url END,
		    media_file_id = CASE WHEN $10 <> '' THEN $10 ELSE media_file_id END,
		    media_type = CASE WHEN $11 <> '' THEN $11 ELSE media_type END,
		    thumb_url = CASE WHEN $12 <> '' THEN $12 ELSE thumb_url END,
		    thumb_file_id = CASE WHEN $13 <> '' THEN $13 ELSE thumb_file_id END,
		    duration_ms = CASE WHEN $14 > 0 THEN $14 WHEN $11 = 'photo' THEN 0 ELSE duration_ms END,
		    width = CASE WHEN $15 > 0 THEN $15 ELSE width END,
		    height = CASE WHEN $16 > 0 THEN $16 ELSE height END,
		    is_edited = TRUE,
		    edited_at = NOW()
		WHERE story_id = $1
	`, st.StoryID, st.Caption, st.EntitiesJSON, privacy, allowJSON, blockJSON, st.IsPinned, st.NoForwards,
		st.MediaURL, st.MediaFileID, st.MediaType, st.ThumbURL, st.ThumbFileID, st.DurationMS, st.Width, st.Height)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	s.invalidateActiveStoryOwnersCache()
	return s.GetStory(ctx, st.StoryID)
}

func scanStoryRow(rows pgx.Rows, now time.Time) (models.UserStory, error) {
	var st models.UserStory
	var allowJSON, blockJSON string
	if err := rows.Scan(
		&st.StoryID, &st.UserUID, &st.Username, &st.Nickname, &st.AvatarURL,
		&st.MediaURL, &st.MediaFileID, &st.MediaType, &st.ThumbURL, &st.ThumbFileID,
		&st.DurationMS, &st.Width, &st.Height, &st.NoForwards,
		&st.Caption, &st.EntitiesJSON, &st.Privacy, &allowJSON, &blockJSON,
		&st.IsPinned, &st.IsPinnedToTop, &st.IsEdited, &st.EditedAt,
		&st.ViewsCount, &st.ReactionsCount, &st.ViewedByMe, &st.MyReaction,
		&st.CreatedAt, &st.ExpiresAt,
	); err != nil {
		return st, err
	}
	st.AllowUserIDs = unmarshalStringSliceJSON(allowJSON)
	st.BlockUserIDs = unmarshalStringSliceJSON(blockJSON)
	st.IsExpired = !st.ExpiresAt.After(now)
	if st.PosterURL == "" && st.ThumbURL != "" {
		st.PosterURL = st.ThumbURL
	}
	return st, nil
}

func (s *PostgresStore) ListAllStoriesAdmin(ctx context.Context, query, status string, limit, offset int) ([]models.UserStory, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	q := strings.TrimSpace(query)
	pattern := ""
	if q != "" {
		pattern = "%" + models.EscapeLikePattern(q) + "%"
	}
	statusCond := ""
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "active":
		statusCond = "AND s.expires_at > NOW()"
	case "pinned":
		statusCond = "AND s.is_pinned = TRUE"
	case "expired":
		statusCond = "AND s.expires_at <= NOW()"
	}
	var total int
	if err := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT COUNT(*)
		FROM user_stories s
		LEFT JOIN users u ON u.uid = s.user_uid
		WHERE ($1 = '' OR s.story_id ILIKE $1 ESCAPE '\' OR s.user_uid ILIKE $1 ESCAPE '\' OR COALESCE(u.username,'') ILIKE $1 ESCAPE '\' OR COALESCE(u.nickname,'') ILIKE $1 ESCAPE '\' OR s.caption ILIKE $1 ESCAPE '\')
		  %s
	`, statusCond), pattern).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT s.story_id, s.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''),
		       s.media_url, COALESCE(s.media_file_id,''), s.media_type, s.thumb_url, COALESCE(s.thumb_file_id,''),
		       COALESCE(s.duration_ms,0), COALESCE(s.width,0), COALESCE(s.height,0), COALESCE(s.noforwards,TRUE),
		       s.caption, COALESCE(s.entities_json,''), s.privacy, COALESCE(s.allow_user_ids_json,'[]'), COALESCE(s.block_user_ids_json,'[]'),
		       s.is_pinned, COALESCE(s.is_pinned_to_top,FALSE), COALESCE(s.is_edited,FALSE), s.edited_at,
		       s.views_count,
		       (SELECT COUNT(*) FROM story_views sv2 WHERE sv2.story_id = s.story_id AND sv2.reaction <> '') AS reactions_count,
		       FALSE AS viewed_by_me, '' AS my_reaction,
		       s.created_at, s.expires_at
		FROM user_stories s
		LEFT JOIN users u ON u.uid = s.user_uid
		WHERE ($1 = '' OR s.story_id ILIKE $1 ESCAPE '\' OR s.user_uid ILIKE $1 ESCAPE '\' OR COALESCE(u.username,'') ILIKE $1 ESCAPE '\' OR COALESCE(u.nickname,'') ILIKE $1 ESCAPE '\' OR s.caption ILIKE $1 ESCAPE '\')
		  %s
		ORDER BY s.created_at DESC
		LIMIT $2 OFFSET $3
	`, statusCond), pattern, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	now := time.Now().UTC()
	out := make([]models.UserStory, 0, limit)
	for rows.Next() {
		st, err := scanStoryRow(rows, now)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, st)
	}
	return out, total, rows.Err()
}

func (s *PostgresStore) DeleteExpiredNonPinnedStories(ctx context.Context, cutoff time.Time, limit int) ([]models.UserStory, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx, `
		WITH target AS (
			SELECT story_id
			FROM user_stories
			WHERE is_pinned = FALSE AND expires_at < $1
			ORDER BY expires_at ASC
			LIMIT $2
		)
		DELETE FROM user_stories s
		USING target t
		WHERE s.story_id = t.story_id
		RETURNING s.story_id, s.user_uid, s.media_url, COALESCE(s.media_file_id,''), s.media_type,
		          s.thumb_url, COALESCE(s.thumb_file_id,''), s.is_pinned, s.created_at, s.expires_at
	`, cutoff.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.UserStory, 0)
	for rows.Next() {
		var st models.UserStory
		if err := rows.Scan(&st.StoryID, &st.UserUID, &st.MediaURL, &st.MediaFileID, &st.MediaType,
			&st.ThumbURL, &st.ThumbFileID, &st.IsPinned, &st.CreatedAt, &st.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	if len(out) > 0 {
		s.invalidateActiveStoryOwnersCache()
	}
	return out, rows.Err()
}

func (s *PostgresStore) getActiveStoryOwnersPG(ctx context.Context) (map[string]struct{}, bool) {
	if s == nil || s.pool == nil {
		return nil, false
	}
	s.storyOwnersMu.RLock()
	if s.storyOwnersSet != nil && time.Since(s.storyOwnersAt) < defaultStoryOwnersCacheTTL {
		set := s.storyOwnersSet
		s.storyOwnersMu.RUnlock()
		return set, true
	}
	s.storyOwnersMu.RUnlock()

	rows, err := s.pool.Query(ctx, `SELECT DISTINCT user_uid FROM user_stories WHERE expires_at > NOW()`)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	set := make(map[string]struct{})
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err == nil && uid != "" {
			set[uid] = struct{}{}
		}
	}
	if rows.Err() != nil {
		return nil, false
	}
	s.storyOwnersMu.Lock()
	s.storyOwnersSet = set
	s.storyOwnersAt = time.Now()
	s.storyOwnersMu.Unlock()
	return set, true
}

func (s *PostgresStore) ListUsersWithActiveStories(ctx context.Context, viewerUID string, targetUIDs []string) (map[string]models.UserStory, error) {
	out := make(map[string]models.UserStory)
	if viewerUID == "" {
		return out, nil
	}
	if len(targetUIDs) > 0 {
		if activeOwners, ok := s.getActiveStoryOwnersPG(ctx); ok {
			filtered := make([]string, 0, len(targetUIDs))
			for _, uid := range targetUIDs {
				if _, has := activeOwners[uid]; has {
					filtered = append(filtered, uid)
				}
			}
			if len(filtered) == 0 {
				return out, nil
			}
			targetUIDs = filtered
		}
	}
	var rows pgx.Rows
	var err error
	if len(targetUIDs) > 0 {
		rows, err = s.pool.Query(ctx, `
			SELECT s.story_id, s.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''),
			       s.media_url, COALESCE(s.media_file_id,''), s.media_type, s.thumb_url, COALESCE(s.thumb_file_id,''),
			       COALESCE(s.duration_ms,0), COALESCE(s.width,0), COALESCE(s.height,0), COALESCE(s.noforwards,TRUE),
			       s.caption, COALESCE(s.entities_json,''), s.privacy, COALESCE(s.allow_user_ids_json,'[]'), COALESCE(s.block_user_ids_json,'[]'),
			       s.is_pinned, COALESCE(s.is_pinned_to_top,FALSE), COALESCE(s.is_edited,FALSE), s.edited_at,
			       s.views_count,
			       (SELECT COUNT(*) FROM story_views sv2 WHERE sv2.story_id = s.story_id AND sv2.reaction <> '') AS reactions_count,
			       (sv.viewer_uid IS NOT NULL) AS viewed_by_me, COALESCE(sv.reaction, ''),
			       s.created_at, s.expires_at
			FROM user_stories s
			LEFT JOIN users u ON u.uid = s.user_uid
			LEFT JOIN story_views sv ON sv.story_id = s.story_id AND sv.viewer_uid = $1
			WHERE s.expires_at > NOW() AND s.user_uid = ANY($2)
			ORDER BY s.created_at DESC
		`, viewerUID, targetUIDs)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT s.story_id, s.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''),
			       s.media_url, COALESCE(s.media_file_id,''), s.media_type, s.thumb_url, COALESCE(s.thumb_file_id,''),
			       COALESCE(s.duration_ms,0), COALESCE(s.width,0), COALESCE(s.height,0), COALESCE(s.noforwards,TRUE),
			       s.caption, COALESCE(s.entities_json,''), s.privacy, COALESCE(s.allow_user_ids_json,'[]'), COALESCE(s.block_user_ids_json,'[]'),
			       s.is_pinned, COALESCE(s.is_pinned_to_top,FALSE), COALESCE(s.is_edited,FALSE), s.edited_at,
			       s.views_count,
			       (SELECT COUNT(*) FROM story_views sv2 WHERE sv2.story_id = s.story_id AND sv2.reaction <> '') AS reactions_count,
			       (sv.viewer_uid IS NOT NULL) AS viewed_by_me, COALESCE(sv.reaction, ''),
			       s.created_at, s.expires_at
			FROM user_stories s
			LEFT JOIN users u ON u.uid = s.user_uid
			LEFT JOIN story_views sv ON sv.story_id = s.story_id AND sv.viewer_uid = $1
			WHERE s.expires_at > NOW()
			ORDER BY s.created_at DESC
			LIMIT 500
		`, viewerUID)
	}
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	candidates := make([]models.UserStory, 0)
	for rows.Next() {
		st, scanErr := scanStoryRow(rows, now)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		candidates = append(candidates, st)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return nil, rErr
	}
	rows.Close()
	if len(candidates) == 0 {
		return out, nil
	}
	viewerIsAdmin := s.isUserAdminPG(ctx, viewerUID)
	for _, st := range s.filterVisibleStoriesPG(ctx, candidates, viewerUID, viewerIsAdmin) {
		if _, already := out[st.UserUID]; !already {
			out[st.UserUID] = st
		}
	}
	return out, nil
}

func (s *PostgresStore) ListReadPeerStories(ctx context.Context, viewerUID string) (map[string]string, error) {
	out := make(map[string]string)
	if viewerUID == "" {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (s.user_uid) s.user_uid, s.story_id
		FROM story_views sv
		JOIN user_stories s ON s.story_id = sv.story_id
		WHERE sv.viewer_uid = $1 AND s.expires_at > NOW()
		ORDER BY s.user_uid, s.created_at DESC
	`, viewerUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ownerUID, storyID string
		if err := rows.Scan(&ownerUID, &storyID); err != nil {
			return nil, err
		}
		out[ownerUID] = storyID
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListAllGroupsPaginated(ctx context.Context, limit, offset int) ([]models.Group, error) {
	if limit <= 0 {
		limit = 2000
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.pool.Query(ctx, `
		SELECT group_id, name, kind, description, avatar_url, owner_uid, announcement, invite_slug,
		       COALESCE(public_username,''), slow_mode_sec, is_muted_all, protect_content,
		       COALESCE(default_banned_rights_json,''), COALESCE(allow_member_edit_rank, TRUE), COALESCE(pending_creator_uid, ''), pending_creator_at,
		       member_count, created_at
		FROM groups
		ORDER BY created_at ASC, group_id ASC
		LIMIT $1 OFFSET $2
	`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.Group, 0)
	for rows.Next() {
		var g models.Group
		if err := rows.Scan(&g.GroupID, &g.Name, &g.Kind, &g.Description, &g.AvatarURL, &g.OwnerUID,
			&g.Announcement, &g.InviteSlug, &g.PublicUsername, &g.SlowModeSec, &g.IsMutedAll,
			&g.ProtectContent, &g.DefaultBannedRightsJSON, &g.AllowMemberEditRank, &g.PendingCreatorUID, &g.PendingCreatorAt,
			&g.MemberCount, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListRecalledMessagesPaginated(ctx context.Context, query, channelID string, limit, offset int) ([]models.AuditMessage, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	if offset < 0 {
		offset = 0
	}
	q := strings.TrimSpace(query)
	pattern := ""
	if q != "" {
		pattern = "%" + models.EscapeLikePattern(q) + "%"
	}
	chFilter := strings.TrimSpace(channelID)

	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM message_audit_logs m
		LEFT JOIN users uf ON uf.uid = m.from_uid
		LEFT JOIN users ur ON ur.uid = m.recalled_by
		LEFT JOIN groups g ON m.channel_type = 2 AND g.group_id = m.channel_id
		WHERE m.is_recalled = TRUE
		  AND ($1 = '' OR m.channel_id = $1)
		  AND ($2 = '' OR m.message_id ILIKE $2 ESCAPE '\' OR m.channel_id ILIKE $2 ESCAPE '\'
		       OR COALESCE(g.name,'') ILIKE $2 ESCAPE '\'
		       OR m.from_uid ILIKE $2 ESCAPE '\' OR COALESCE(uf.nickname,'') ILIKE $2 ESCAPE '\' OR COALESCE(uf.username,'') ILIKE $2 ESCAPE '\'
		       OR COALESCE(m.recalled_by,'') ILIKE $2 ESCAPE '\' OR COALESCE(ur.nickname,'') ILIKE $2 ESCAPE '\'
		       OR m.payload_json ILIKE $2 ESCAPE '\')
	`, chFilter, pattern).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT m.message_id, m.channel_id, m.channel_type, COALESCE(g.name, ''),
		       m.from_uid, COALESCE(uf.nickname,''), COALESCE(uf.username,''),
		       m.msg_type, m.payload_json, m.is_edited, m.edit_history_json,
		       m.is_recalled, COALESCE(m.recalled_by,''), COALESCE(ur.nickname,''), COALESCE(ur.username,''),
		       m.recalled_at, m.created_at
		FROM message_audit_logs m
		LEFT JOIN users uf ON uf.uid = m.from_uid
		LEFT JOIN users ur ON ur.uid = m.recalled_by
		LEFT JOIN groups g ON m.channel_type = 2 AND g.group_id = m.channel_id
		WHERE m.is_recalled = TRUE
		  AND ($1 = '' OR m.channel_id = $1)
		  AND ($2 = '' OR m.message_id ILIKE $2 ESCAPE '\' OR m.channel_id ILIKE $2 ESCAPE '\'
		       OR COALESCE(g.name,'') ILIKE $2 ESCAPE '\'
		       OR m.from_uid ILIKE $2 ESCAPE '\' OR COALESCE(uf.nickname,'') ILIKE $2 ESCAPE '\' OR COALESCE(uf.username,'') ILIKE $2 ESCAPE '\'
		       OR COALESCE(m.recalled_by,'') ILIKE $2 ESCAPE '\' OR COALESCE(ur.nickname,'') ILIKE $2 ESCAPE '\'
		       OR m.payload_json ILIKE $2 ESCAPE '\')
		ORDER BY COALESCE(m.recalled_at, m.created_at) DESC
		LIMIT $3 OFFSET $4
	`, chFilter, pattern, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	out := make([]models.AuditMessage, 0, limit)
	dmUIDSet := make(map[string]struct{})
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(
			&m.MessageID, &m.ChannelID, &m.ChannelType, &m.ChannelName,
			&m.FromUID, &m.FromNickname, &m.FromUsername,
			&m.MsgType, &m.PayloadJSON, &m.IsEdited, &m.EditHistoryJSON,
			&m.IsRecalled, &m.RecalledBy, &m.RecalledByNickname, &m.RecalledByUsername,
			&m.RecalledAt, &m.CreatedAt,
		); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if m.ChannelType == models.ChannelTypePerson && m.ChannelName == "" && strings.HasPrefix(m.ChannelID, "p:") {
			parts := strings.Split(m.ChannelID, ":")
			if len(parts) == 3 {
				if parts[1] != "" {
					dmUIDSet[parts[1]] = struct{}{}
				}
				if parts[2] != "" {
					dmUIDSet[parts[2]] = struct{}{}
				}
			}
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()
	if len(dmUIDSet) > 0 {
		dmUIDs := make([]string, 0, len(dmUIDSet))
		for u := range dmUIDSet {
			dmUIDs = append(dmUIDs, u)
		}
		nickByUID := make(map[string]string, len(dmUIDs))
		if uRows, uErr := s.pool.Query(ctx, `SELECT uid, COALESCE(nickname,'') FROM users WHERE uid = ANY($1)`, dmUIDs); uErr == nil {
			for uRows.Next() {
				var uidStr, nick string
				if uRows.Scan(&uidStr, &nick) == nil && nick != "" {
					nickByUID[uidStr] = nick
				}
			}
			uRows.Close()
		}
		for i := range out {
			m := &out[i]
			if m.ChannelType == models.ChannelTypePerson && m.ChannelName == "" && strings.HasPrefix(m.ChannelID, "p:") {
				parts := strings.Split(m.ChannelID, ":")
				if len(parts) == 3 {
					n1, n2 := parts[1], parts[2]
					if nick := nickByUID[parts[1]]; nick != "" {
						n1 = nick
					}
					if nick := nickByUID[parts[2]]; nick != "" {
						n2 = nick
					}
					m.ChannelName = n1 + " ↔ " + n2
				}
			}
		}
	}
	return out, total, nil
}

func (s *PostgresStore) ListAdminAuditLogsPaginated(ctx context.Context, query, action string, limit, offset int) ([]models.AdminAuditLog, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	if offset < 0 {
		offset = 0
	}
	q := strings.TrimSpace(query)
	pattern := ""
	if q != "" {
		pattern = "%" + models.EscapeLikePattern(q) + "%"
	}
	actFilter := strings.TrimSpace(action)

	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM admin_audit_logs l
		LEFT JOIN users ua ON ua.uid = l.admin_uid
		LEFT JOIN users ut ON ut.uid = l.target_id
		LEFT JOIN groups gt ON gt.group_id = l.target_id
		WHERE ($1 = '' OR LOWER(l.action) = LOWER($1))
		  AND ($2 = '' OR l.admin_uid ILIKE $2 ESCAPE '\' OR l.admin_username ILIKE $2 ESCAPE '\'
		       OR COALESCE(ua.nickname,'') ILIKE $2 ESCAPE '\'
		       OR l.action ILIKE $2 ESCAPE '\' OR l.target_type ILIKE $2 ESCAPE '\' OR l.target_id ILIKE $2 ESCAPE '\'
		       OR COALESCE(ut.nickname,'') ILIKE $2 ESCAPE '\' OR COALESCE(ut.username,'') ILIKE $2 ESCAPE '\'
		       OR COALESCE(gt.name,'') ILIKE $2 ESCAPE '\'
		       OR l.detail ILIKE $2 ESCAPE '\' OR l.ip_addr ILIKE $2 ESCAPE '\')
	`, actFilter, pattern).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT l.id, l.admin_uid, l.admin_username,
		       COALESCE(ua.nickname, ''), COALESCE(ua.username, l.admin_username),
		       l.action, l.target_type, l.target_id,
		       COALESCE(ut.nickname, ''), COALESCE(ut.username, ''),
		       COALESCE(NULLIF(ut.nickname, ''), NULLIF(gt.name, ''), ''),
		       l.detail, l.ip_addr, l.created_at
		FROM admin_audit_logs l
		LEFT JOIN users ua ON ua.uid = l.admin_uid
		LEFT JOIN users ut ON ut.uid = l.target_id
		LEFT JOIN groups gt ON gt.group_id = l.target_id
		WHERE ($1 = '' OR LOWER(l.action) = LOWER($1))
		  AND ($2 = '' OR l.admin_uid ILIKE $2 ESCAPE '\' OR l.admin_username ILIKE $2 ESCAPE '\'
		       OR COALESCE(ua.nickname,'') ILIKE $2 ESCAPE '\'
		       OR l.action ILIKE $2 ESCAPE '\' OR l.target_type ILIKE $2 ESCAPE '\' OR l.target_id ILIKE $2 ESCAPE '\'
		       OR COALESCE(ut.nickname,'') ILIKE $2 ESCAPE '\' OR COALESCE(ut.username,'') ILIKE $2 ESCAPE '\'
		       OR COALESCE(gt.name,'') ILIKE $2 ESCAPE '\'
		       OR l.detail ILIKE $2 ESCAPE '\' OR l.ip_addr ILIKE $2 ESCAPE '\')
		ORDER BY l.created_at DESC, l.id DESC
		LIMIT $3 OFFSET $4
	`, actFilter, pattern, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]models.AdminAuditLog, 0, limit)
	for rows.Next() {
		var e models.AdminAuditLog
		if err := rows.Scan(
			&e.ID, &e.AdminUID, &e.AdminUsername,
			&e.ActorNickname, &e.ActorUsername,
			&e.Action, &e.TargetType, &e.TargetID,
			&e.TargetNickname, &e.TargetUsername, &e.TargetName,
			&e.Detail, &e.IPAddr, &e.CreatedAt,
		); err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}
