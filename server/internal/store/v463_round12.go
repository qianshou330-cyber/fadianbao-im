package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

// ==================== MemoryStore Round 12 (v4.6.3) Implementations ====================

func (m *MemoryStore) MarkMediaOSSSynced(_ context.Context, fileID string, synced bool) error {
	if fileID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if mf, ok := m.mediaFiles[fileID]; ok && mf != nil {
		mf.OSSSynced = synced
	}
	return nil
}

func (m *MemoryStore) ListOSSSyncedMediaFilesOlderThan(_ context.Context, cutoff time.Time, limit int) ([]models.MediaFile, error) {
	if limit <= 0 {
		limit = 200
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.MediaFile, 0)
	for _, mf := range m.mediaFiles {
		if mf == nil || !mf.OSSSynced || mf.LocalEvicted {
			continue
		}
		if !cutoff.IsZero() && !mf.CreatedAt.Before(cutoff) {
			continue
		}
		out = append(out, *mf)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// escapeLikePattern escapes SQL LIKE wildcard characters (\, %, _) for use with ESCAPE '\'.
func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func isValidMediaVariantSegmentStore(seg string) bool {
	switch strings.ToLower(strings.TrimSpace(seg)) {
	case "", "orig", "m", "x", "s", "l", "thumb", "poster", "preview", "raw", "faststart":
		return true
	default:
		return false
	}
}

func hasUnsafeURLCharsOrTraversalStore(raw string, parsed *url.URL) bool {
	if raw == "" || parsed == nil {
		return true
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return true
		}
	}
	if parsed.Opaque != "" {
		return true
	}
	if parsed.Scheme != "" {
		if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
			return true
		}
		if parsed.Host == "" {
			return true
		}
	} else if parsed.Host != "" {
		// Reject protocol-relative //host/... URLs.
		return true
	}
	escPath := strings.ToLower(parsed.EscapedPath())
	if strings.Contains(escPath, "%2e") || strings.Contains(escPath, "%2f") || strings.Contains(escPath, "%5c") {
		return true
	}
	for _, seg := range strings.Split(parsed.Path, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// extractMediaFileIDFromStoreURL strictly extracts the <file_id> segment from a path-anchored
// /api/v1/media/<id>[/<validVariant>] URL using url.Parse, matching api.parseStrictMediaURLAPI
// and mtproto.extractMediaFileIDFromURL 1:1 (eliminating /prefix/api/v1/media/, bogus variant,
// traversal, backslash, and control-char parser differentials).
func extractMediaFileIDFromStoreURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	parsed, err := url.Parse(s)
	if err != nil || hasUnsafeURLCharsOrTraversalStore(s, parsed) {
		return ""
	}
	p := parsed.Path
	if !strings.HasPrefix(p, "/api/v1/media/") ||
		!strings.HasPrefix(parsed.EscapedPath(), "/api/v1/media/") ||
		(parsed.RawPath != "" && !strings.HasPrefix(parsed.RawPath, "/api/v1/media/")) {
		return ""
	}
	rest := strings.TrimPrefix(p, "/api/v1/media/")
	if rest == "" || strings.HasPrefix(rest, "/") {
		return ""
	}
	segs := strings.Split(rest, "/")
	if len(segs) > 2 {
		return ""
	}
	fid := strings.TrimSpace(segs[0])
	if fid == "" || fid == "." || fid == ".." || strings.ContainsAny(fid, " \t\r\n?#\\") {
		return ""
	}
	if len(segs) == 2 && !isValidMediaVariantSegmentStore(segs[1]) {
		return ""
	}
	return fid
}

// stickerPackItemsReferenceFileID verifies that a sticker pack's JSON items strictly reference fileID
// via item.id or a genuine /api/v1/media/<fileID> item.media_url (never via emoji or external URL substring).
func stickerPackItemsReferenceFileID(itemsJSON, fileID string) bool {
	if fileID == "" || !strings.Contains(itemsJSON, fileID) {
		return false
	}
	var items []models.StickerItem
	if err := json.Unmarshal([]byte(itemsJSON), &items); err != nil {
		return false
	}
	for _, it := range items {
		if strings.TrimSpace(it.ID) == fileID || extractMediaFileIDFromStoreURL(it.MediaURL) == fileID {
			return true
		}
	}
	return false
}

func mediaMapReferencesFileID(obj map[string]any, fileID string) bool {
	if obj == nil || fileID == "" {
		return false
	}
	for _, k := range []string{"file_id", "media_file_id", "video_file_id", "thumb_file_id", "sticker_id", "gif_id"} {
		if v, ok := obj[k].(string); ok && strings.TrimSpace(v) == fileID {
			return true
		}
	}
	for _, k := range []string{"url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url", "avatar_url", "avatar_video_url"} {
		if v, ok := obj[k].(string); ok && extractMediaFileIDFromStoreURL(v) == fileID {
			return true
		}
	}
	return false
}

const maxStoreMediaNestDepth = 6

func nestedMediaValueReferencesFileID(v any, fileID string, depth int) bool {
	if v == nil || fileID == "" || depth > maxStoreMediaNestDepth {
		return false
	}
	switch typed := v.(type) {
	case map[string]any:
		if mediaMapReferencesFileID(typed, fileID) {
			return true
		}
		for _, subKey := range []string{"items", "media", "attachments"} {
			if subVal, ok := typed[subKey]; ok && nestedMediaValueReferencesFileID(subVal, fileID, depth+1) {
				return true
			}
		}
		if rawMJ, ok := typed["media_json"].(string); ok && strings.TrimSpace(rawMJ) != "" {
			if pollOptionMediaValueReferencesFileIDDepth(rawMJ, fileID, depth+1) {
				return true
			}
		}
	case []any:
		for _, elem := range typed {
			if nestedMediaValueReferencesFileID(elem, fileID, depth+1) {
				return true
			}
		}
	}
	return false
}

// welcomePayloadReferencesFileID strictly inspects structured media keys inside a welcome message payload_json
// (never matching plain text/caption substrings).
func welcomePayloadReferencesFileID(payloadJSON, fileID string) bool {
	if fileID == "" || !strings.Contains(payloadJSON, fileID) {
		return false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil || payload == nil {
		return false
	}
	return nestedMediaValueReferencesFileID(payload, fileID, 0)
}

// pollOptionMediaValueReferencesFileID strictly inspects structured media keys inside a single poll option media_json.
func pollOptionMediaValueReferencesFileID(rawMediaJSON, fileID string) bool {
	return pollOptionMediaValueReferencesFileIDDepth(rawMediaJSON, fileID, 0)
}

func pollOptionMediaValueReferencesFileIDDepth(rawMediaJSON, fileID string, depth int) bool {
	if fileID == "" || depth > maxStoreMediaNestDepth || !strings.Contains(rawMediaJSON, fileID) {
		return false
	}
	var parsed any
	if err := json.Unmarshal([]byte(rawMediaJSON), &parsed); err != nil || parsed == nil {
		return false
	}
	return nestedMediaValueReferencesFileID(parsed, fileID, depth)
}

// pollOptionMetaReferencesFileID strictly inspects structured media keys inside polls.option_meta_json.
func pollOptionMetaReferencesFileID(optionMetaJSON, fileID string) bool {
	if fileID == "" || !strings.Contains(optionMetaJSON, fileID) {
		return false
	}
	var meta map[string]map[string]any
	if err := json.Unmarshal([]byte(optionMetaJSON), &meta); err != nil || len(meta) == 0 {
		return false
	}
	for _, entry := range meta {
		if entry == nil {
			continue
		}
		if nestedMediaValueReferencesFileID(entry, fileID, 0) {
			return true
		}
	}
	return false
}

func pollReferencesMediaFile(p *models.Poll, fileID string) bool {
	if p == nil || fileID == "" {
		return false
	}
	if pollOptionMetaReferencesFileID(p.OptionMetaJSON, fileID) {
		return true
	}
	for _, opt := range p.Options {
		if pollOptionMediaValueReferencesFileID(opt.MediaJSON, fileID) {
			return true
		}
	}
	return false
}

// auditMessageReferencesMediaFile verifies that a non-text AuditMessage references fileID
// in an explicit structured media field (never in plain text/caption or MsgTypeText).
func auditMessageReferencesMediaFile(msg *models.AuditMessage, fileID string) bool {
	if msg == nil || fileID == "" || (msg.MsgType == models.MsgTypeText && !strings.Contains(msg.PayloadJSON, `"edited_msg_type"`)) {
		return false
	}
	if !strings.Contains(msg.PayloadJSON, fileID) {
		return false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(msg.PayloadJSON), &payload); err != nil || payload == nil {
		return false
	}
	if msg.MsgType == models.MsgTypeText {
		if emt, ok := payload["edited_msg_type"].(float64); !ok || int(emt) <= 0 || int(emt) == models.MsgTypeText {
			return false
		}
	}
	if mediaMapReferencesFileID(payload, fileID) {
		return true
	}
	for _, arrKey := range []string{"items", "media", "attachments"} {
		switch typed := payload[arrKey].(type) {
		case []any:
			for _, elem := range typed {
				if m, ok := elem.(map[string]any); ok && mediaMapReferencesFileID(m, fileID) {
					return true
				}
			}
		case map[string]any:
			if mediaMapReferencesFileID(typed, fileID) {
				return true
			}
		}
	}
	return false
}

func (m *MemoryStore) CanUserAccessMediaFile(_ context.Context, uid, fileID string) (bool, error) {
	if uid == "" || fileID == "" {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	viewer := m.users[uid]
	viewerIsAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	if viewerIsAdmin {
		return true, nil
	}

	if mf, ok := m.mediaFiles[fileID]; ok && mf != nil && mf.UploaderUID == uid {
		return true, nil
	}
	// Check non-text messages in channels user participates in (structured media fields only).
	// SRV-08 + R25-SRV-05: Enforce anti-recall policy (allow recalled media when keep_with_notice + all_users),
	// expires_at, user_hidden_messages, clear watermarks, pre_history_hidden (for both members and public non-members),
	// and public channel preview (non-banned).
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
				return true, nil
			}
			if grp != nil && strings.TrimSpace(grp.PublicUsername) != "" && !grp.PreHistoryHidden {
				if banned := m.groupBannedUIDs[msg.ChannelID]; banned != nil {
					if _, isBanned := banned[uid]; isBanned {
						continue
					}
				}
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(msg.ChannelID, "p:") {
			parts := strings.Split(msg.ChannelID, ":")
			if len(parts) == 3 && (parts[1] == uid || parts[2] == uid) {
				return true, nil
			}
		} else if msg.FromUID == uid || msg.ChannelID == uid {
			return true, nil
		}
	}
	// Check active OR pinned stories with strict D4 privacy enforcement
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
				return true, nil
			}
		}
	}
	// Check user avatars & profile photos (enforce block + PrivacyKeyProfilePhoto rules)
	for _, u := range m.users {
		if u == nil {
			continue
		}
		if extractMediaFileIDFromStoreURL(u.AvatarURL) == fileID || u.VideoFileID == fileID {
			if m.canViewerAccessProfilePhotoLocked(u.UID, uid, viewerIsAdmin) {
				return true, nil
			}
		}
	}
	for ownerUID, photos := range m.userProfilePhotos {
		for _, ph := range photos {
			if extractMediaFileIDFromStoreURL(ph.URL) == fileID || ph.VideoFileID == fileID {
				if m.canViewerAccessProfilePhotoLocked(ownerUID, uid, viewerIsAdmin) {
					return true, nil
				}
			}
		}
	}
	// Check group avatars (allowed for members or public groups)
	for gid, grp := range m.groups {
		if grp == nil {
			continue
		}
		if extractMediaFileIDFromStoreURL(grp.AvatarURL) == fileID || grp.VideoFileID == fileID {
			if grp.PublicUsername != "" {
				return true, nil
			}
			if mems := m.groupMemberSet[gid]; mems != nil {
				if _, ok := mems[uid]; ok {
					return true, nil
				}
			}
		}
	}
	// Check public or owned sticker packs, saved GIFs, wallpapers
	for _, sp := range m.stickerPacks {
		if sp == nil || (!sp.IsPublic && sp.OwnerUID != uid) {
			continue
		}
		for _, it := range sp.Items {
			if it.ID == fileID || extractMediaFileIDFromStoreURL(it.MediaURL) == fileID {
				return true, nil
			}
		}
	}
	if gifs := m.userSavedGIFs[uid]; gifs != nil {
		for _, g := range gifs {
			if g.GifID == fileID || extractMediaFileIDFromStoreURL(g.URL) == fileID || extractMediaFileIDFromStoreURL(g.ThumbURL) == fileID {
				return true, nil
			}
		}
	}
	for _, wp := range m.userWallpapers[uid] {
		if extractMediaFileIDFromStoreURL(wp.URL) == fileID {
			return true, nil
		}
	}
	// Check contact custom photos for this user
	if cp := m.contactPhotos[uid]; cp != nil {
		for _, u := range cp {
			if extractMediaFileIDFromStoreURL(u) == fileID {
				return true, nil
			}
		}
	}
	// SRV-R31-08: Check group welcome message structured media references (member or public group, never banned).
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
		for _, wm := range seqMap {
			if welcomePayloadReferencesFileID(wm.PayloadJSON, fileID) {
				return true, nil
			}
		}
	}
	// SRV-R31-08: Check poll option structured media references (OptionMetaJSON + Options[i].MediaJSON).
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
				return true, nil
			}
			if grp != nil && strings.TrimSpace(grp.PublicUsername) != "" && !grp.PreHistoryHidden {
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(p.ChannelID, "p:") {
			parts := strings.Split(p.ChannelID, ":")
			if len(parts) == 3 && (parts[1] == uid || parts[2] == uid) {
				return true, nil
			}
		} else if p.CreatorUID == uid || p.ChannelID == uid {
			return true, nil
		}
	}
	return false, nil
}

func (m *MemoryStore) canViewerAccessProfilePhotoLocked(ownerUID, viewerUID string, viewerIsAdmin bool) bool {
	if ownerUID == "" || viewerUID == "" {
		return false
	}
	if ownerUID == viewerUID || viewerIsAdmin {
		return true
	}
	if m.isBlockedLocked(ownerUID, viewerUID) {
		return false
	}
	isContact := false
	if fMap, ok := m.friends[ownerUID]; ok {
		_, isContact = fMap[viewerUID]
	}
	var rulePtr *models.PrivacyRule
	if rules, ok := m.userPrivacy[ownerUID]; ok {
		if r, has := rules[models.PrivacyKeyProfilePhoto]; has {
			cp := r
			rulePtr = &cp
		}
	}
	return models.CanViewUserProfilePhoto(&models.User{UID: viewerUID}, &models.User{UID: ownerUID}, isContact, rulePtr)
}

func (m *MemoryStore) HasMTProtoFileID(_ context.Context, fileID string) (bool, error) {
	if fileID == "" {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.mtprotoFileGoToTG[fileID]
	return ok, nil
}

func (m *MemoryStore) ListWebPushSubscriptionsByUsers(_ context.Context, uids []string) (map[string][]models.WebPushSubscription, error) {
	out := make(map[string][]models.WebPushSubscription)
	if len(uids) == 0 {
		return out, nil
	}
	want := make(map[string]struct{}, len(uids))
	for _, u := range uids {
		if u != "" {
			want[u] = struct{}{}
		}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, sub := range m.webPushSubs {
		if sub == nil {
			continue
		}
		if _, ok := want[sub.UserUID]; ok {
			out[sub.UserUID] = append(out[sub.UserUID], *sub)
		}
	}
	return out, nil
}

func (m *MemoryStore) ClaimDueScheduledMessages(_ context.Context, limit int) ([]models.ScheduledMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	var due []*models.ScheduledMessage
	for _, sm := range m.scheduled {
		if sm != nil && sm.Status == "pending" && !sm.SendAt.After(now) {
			due = append(due, sm)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].SendAt.Before(due[j].SendAt) })
	if len(due) > limit {
		due = due[:limit]
	}
	out := make([]models.ScheduledMessage, 0, len(due))
	for _, sm := range due {
		sm.Status = "sending"
		out = append(out, *sm)
	}
	return out, nil
}

func (m *MemoryStore) ClaimScheduledMessageByID(_ context.Context, ownerUID, schedID string) (*models.ScheduledMessage, error) {
	ownerUID = strings.TrimSpace(ownerUID)
	schedID = strings.TrimSpace(schedID)
	if ownerUID == "" || schedID == "" {
		return nil, ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	sm, ok := m.scheduled[schedID]
	if !ok || sm == nil || sm.OwnerUID != ownerUID || sm.Status != "pending" {
		return nil, ErrNotFound
	}
	sm.Status = "sending"
	cp := *sm
	if sm.SentAt != nil {
		ts := *sm.SentAt
		cp.SentAt = &ts
	}
	return &cp, nil
}

func (m *MemoryStore) PersistMTProtoPollID(_ context.Context, pollID string, tgPollID int64) error {
	if pollID == "" || tgPollID == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mtprotoPollGoToTG == nil {
		m.mtprotoPollGoToTG = make(map[string]int64)
	}
	m.mtprotoPollGoToTG[pollID] = tgPollID
	return nil
}

func (m *MemoryStore) ListMTProtoPollIDMappings(_ context.Context) (map[string]int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]int64, len(m.mtprotoPollGoToTG))
	for k, v := range m.mtprotoPollGoToTG {
		out[k] = v
	}
	return out, nil
}

// ==================== PostgresStore Round 12 (v4.6.3) Implementations ====================

func (s *PostgresStore) MarkMediaOSSSynced(ctx context.Context, fileID string, synced bool) error {
	if fileID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE media_files SET oss_synced = $2 WHERE file_id = $1`, fileID, synced)
	return err
}

func (s *PostgresStore) ListOSSSyncedMediaFilesOlderThan(ctx context.Context, cutoff time.Time, limit int) ([]models.MediaFile, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, COALESCE(sha256,''), storage_key,
		       COALESCE(transcoded_key,''), COALESCE(thumb_key,''), COALESCE(preview_key,''), COALESCE(poster_key,''),
		       COALESCE(thumb_size_bytes,0), COALESCE(preview_size_bytes,0), COALESCE(poster_size_bytes,0),
		       COALESCE(oss_synced,FALSE), COALESCE(local_evicted,FALSE), COALESCE(thumb_data_uri,''), COALESCE(width,0), COALESCE(height,0),
		       COALESCE(faststart_ready,FALSE), duration_ms, created_at
		FROM media_files
		WHERE oss_synced = TRUE AND COALESCE(local_evicted, FALSE) = FALSE AND ($1::timestamptz = to_timestamp(0) OR created_at < $1)
		ORDER BY created_at ASC
		LIMIT $2
	`, cutoffOrEpoch(cutoff), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.MediaFile, 0, limit)
	for rows.Next() {
		var mf models.MediaFile
		if err := rows.Scan(
			&mf.FileID, &mf.UploaderUID, &mf.Kind, &mf.FileName, &mf.MimeType, &mf.SizeBytes, &mf.SHA256, &mf.StorageKey,
			&mf.TranscodedKey, &mf.ThumbKey, &mf.PreviewKey, &mf.PosterKey,
			&mf.ThumbSizeBytes, &mf.PreviewSizeBytes, &mf.PosterSizeBytes,
			&mf.OSSSynced, &mf.LocalEvicted, &mf.ThumbDataURI, &mf.Width, &mf.Height,
			&mf.FastStartReady, &mf.DurationMS, &mf.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, mf)
	}
	return out, rows.Err()
}

func cutoffOrEpoch(t time.Time) time.Time {
	if t.IsZero() {
		return time.Unix(0, 0).UTC()
	}
	return t.UTC()
}

func (s *PostgresStore) CanUserAccessMediaFile(ctx context.Context, uid, fileID string) (bool, error) {
	if uid == "" || fileID == "" {
		return false, nil
	}
	if s.isUserAdminPG(ctx, uid) {
		return true, nil
	}
	escFID := escapeLikePattern(fileID)
	like := "%" + escFID + "%"
	mediaURLEnd := "%/api/v1/media/" + escFID
	mediaURLSlash := "%/api/v1/media/" + escFID + "/%"
	mediaURLQuery := "%/api/v1/media/" + escFID + "?%"
	dmPrefix := "p:" + escapeLikePattern(uid) + ":%"
	dmSuffix := "%:" + escapeLikePattern(uid)
	var allowed bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM media_files WHERE file_id = $1 AND uploader_uid = $2
		) OR EXISTS(
			SELECT 1 FROM groups g
			WHERE (g.avatar_url LIKE $3 ESCAPE '\' OR g.avatar_url LIKE $4 ESCAPE '\' OR g.avatar_url LIKE $5 ESCAPE '\' OR g.video_file_id = $1)
			  AND (COALESCE(g.public_username, '') <> '' OR EXISTS (
					SELECT 1 FROM group_members gm WHERE gm.group_id = g.group_id AND gm.user_uid = $2
			  ))
			LIMIT 1
		) OR EXISTS(
			SELECT 1 FROM user_saved_gifs sg
			WHERE sg.user_uid = $2 AND (
				sg.gif_id = $1
				OR sg.url LIKE $3 ESCAPE '\' OR sg.url LIKE $4 ESCAPE '\' OR sg.url LIKE $5 ESCAPE '\'
				OR sg.thumb_url LIKE $3 ESCAPE '\' OR sg.thumb_url LIKE $4 ESCAPE '\' OR sg.thumb_url LIKE $5 ESCAPE '\'
			)
			LIMIT 1
		) OR EXISTS(
			SELECT 1 FROM user_wallpapers wp
			WHERE wp.user_uid = $2 AND (wp.url LIKE $3 ESCAPE '\' OR wp.url LIKE $4 ESCAPE '\' OR wp.url LIKE $5 ESCAPE '\')
			LIMIT 1
		) OR EXISTS(
			SELECT 1 FROM user_contact_photos cp
			WHERE cp.user_uid = $2 AND (cp.photo_url LIKE $3 ESCAPE '\' OR cp.photo_url LIKE $4 ESCAPE '\' OR cp.photo_url LIKE $5 ESCAPE '\')
			LIMIT 1
		)
	`, fileID, uid, mediaURLEnd, mediaURLSlash, mediaURLQuery).Scan(&allowed)
	if err != nil || allowed {
		return allowed, err
	}
	// Check user avatars & profile photos with strict block + PrivacyKeyProfilePhoto enforcement.
	avRows, avErr := s.pool.Query(ctx, `
		SELECT DISTINCT owner_uid, COALESCE(privacy_settings_json, '{}')
		FROM (
			SELECT u.uid AS owner_uid, u.privacy_settings_json
			FROM users u
			WHERE (u.avatar_url LIKE $2 ESCAPE '\' OR u.avatar_url LIKE $3 ESCAPE '\' OR u.avatar_url LIKE $4 ESCAPE '\')
			  AND (u.uid = $5 OR NOT EXISTS (SELECT 1 FROM user_blocks b WHERE b.user_uid = u.uid AND b.target_uid = $5))
			UNION
			SELECT pp.user_uid AS owner_uid, COALESCE(u.privacy_settings_json, '{}') AS privacy_settings_json
			FROM user_profile_photos pp
			LEFT JOIN users u ON u.uid = pp.user_uid
			WHERE (pp.url LIKE $2 ESCAPE '\' OR pp.url LIKE $3 ESCAPE '\' OR pp.url LIKE $4 ESCAPE '\' OR pp.video_file_id = $1)
			  AND (pp.user_uid = $5 OR NOT EXISTS (SELECT 1 FROM user_blocks b WHERE b.user_uid = pp.user_uid AND b.target_uid = $5))
		) t
		LIMIT 20
	`, fileID, mediaURLEnd, mediaURLSlash, mediaURLQuery, uid)
	if avErr != nil {
		return false, avErr
	}
	type avOwner struct {
		uid      string
		privJSON string
	}
	var avOwners []avOwner
	for avRows.Next() {
		var o avOwner
		if sErr := avRows.Scan(&o.uid, &o.privJSON); sErr != nil {
			avRows.Close()
			return false, sErr
		}
		avOwners = append(avOwners, o)
	}
	if rErr := avRows.Err(); rErr != nil {
		avRows.Close()
		return false, rErr
	}
	avRows.Close()
	for _, o := range avOwners {
		if o.uid == uid {
			return true, nil
		}
		var rulePtr *models.PrivacyRule
		if strings.TrimSpace(o.privJSON) != "" && o.privJSON != "{}" {
			var rules map[string]models.PrivacyRule
			if jErr := json.Unmarshal([]byte(o.privJSON), &rules); jErr == nil {
				if r, ok := rules[models.PrivacyKeyProfilePhoto]; ok {
					cp := r
					rulePtr = &cp
				}
			}
		}
		if rulePtr == nil {
			return true, nil
		}
		isContact := s.HasContact(ctx, o.uid, uid)
		if models.CanViewUserProfilePhoto(&models.User{UID: uid}, &models.User{UID: o.uid}, isContact, rulePtr) {
			return true, nil
		}
	}
	// Check public or owned sticker packs by strictly parsing items_json (never trusting raw LIKE substring match
	// on emoji or arbitrary external URLs).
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
		if sErr := spRows.Scan(&itemsJSON); sErr != nil {
			spRows.Close()
			return false, sErr
		}
		if stickerPackItemsReferenceFileID(itemsJSON, fileID) {
			spRows.Close()
			return true, nil
		}
	}
	if rErr := spRows.Err(); rErr != nil {
		spRows.Close()
		return false, rErr
	}
	spRows.Close()

	// Check non-text messages in channels user participates in (or public channels), strictly verifying structured media fields in JSON.
	// SRV-08 + R25-SRV-05: Enforce anti-recall policy (allow recalled media when keep_with_notice + all_users),
	// expires_at, user_hidden_messages, clear watermarks, pre_history_hidden (for both members and public non-members),
	// and exact JSONB banned_uids_json membership check.
	allowRecalledAll := false
	if sys, sErr := s.GetSettings(ctx); sErr == nil {
		allowRecalledAll = models.EffectiveAntiRecallMode(sys) == models.AntiRecallModeKeepWithNotice &&
			strings.EqualFold(strings.TrimSpace(sys.AntiRecallPolicy), models.PolicyAllUsers)
	}
	msgRows, mErr := s.pool.Query(ctx, `
		SELECT m.msg_type, m.payload_json
		FROM message_audit_logs m
		WHERE (m.msg_type <> $1 OR m.payload_json LIKE '%"edited_msg_type"%')
		  AND (m.is_recalled = FALSE OR $6 = TRUE)
		  AND (m.expires_at IS NULL OR m.expires_at > NOW())
		  AND m.payload_json LIKE $2 ESCAPE '\'
		  AND NOT EXISTS (
			SELECT 1 FROM user_hidden_messages uh
			WHERE uh.user_uid = $5 AND uh.channel_id = m.channel_id AND uh.message_id = m.message_id
		  )
		  AND m.created_at > COALESCE((
			SELECT cw.cleared_before FROM user_channel_clear_watermarks cw
			WHERE cw.user_uid = $5 AND cw.channel_id = m.channel_id
		  ), to_timestamp(0))
		  AND (
			(m.channel_type = 1 AND (m.channel_id LIKE $3 ESCAPE '\' OR m.channel_id LIKE $4 ESCAPE '\' OR m.from_uid = $5))
			OR (m.channel_type = 2 AND (
				(EXISTS (
					SELECT 1 FROM group_members gm
					JOIN groups g ON g.group_id = gm.group_id
					WHERE gm.group_id = m.channel_id AND gm.user_uid = $5
					  AND (
						NOT COALESCE(g.pre_history_hidden, FALSE)
						OR (g.owner_uid = $5 AND COALESCE(g.pending_creator_uid, '') = '')
						OR gm.role IN ('owner', 'admin')
						OR m.from_uid = $5
						OR m.created_at >= gm.joined_at
					  )
				))
				OR EXISTS (
					SELECT 1 FROM groups g
					WHERE g.group_id = m.channel_id
					  AND COALESCE(g.public_username, '') <> ''
					  AND NOT COALESCE(g.pre_history_hidden, FALSE)
					  AND NOT EXISTS (
						SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(g.banned_uids_json, ''), '[]')::jsonb) AS b(uid)
						WHERE b.uid = $5
					  )
				)
			))
		  )
		LIMIT 50
	`, models.MsgTypeText, like, dmPrefix, dmSuffix, uid, allowRecalledAll)
	if mErr != nil {
		return false, mErr
	}
	for msgRows.Next() {
		var msgType int
		var payloadJSON string
		if sErr := msgRows.Scan(&msgType, &payloadJSON); sErr != nil {
			msgRows.Close()
			return false, sErr
		}
		if auditMessageReferencesMediaFile(&models.AuditMessage{MsgType: msgType, PayloadJSON: payloadJSON}, fileID) {
			msgRows.Close()
			return true, nil
		}
	}
	if rErr := msgRows.Err(); rErr != nil {
		msgRows.Close()
		return false, rErr
	}
	msgRows.Close()

	// Check active OR pinned stories referencing this media file with strict D4 privacy rules.
	rows, qErr := s.pool.Query(ctx, `
		SELECT story_id, user_uid, privacy, COALESCE(allow_user_ids_json,'[]'), COALESCE(block_user_ids_json,'[]'),
		       is_pinned, expires_at,
		       COALESCE(media_file_id,''), COALESCE(thumb_file_id,''), COALESCE(media_url,''), COALESCE(thumb_url,'')
		FROM user_stories
		WHERE (
			media_file_id = $1
			OR thumb_file_id = $1
			OR media_url LIKE $2 ESCAPE '\' OR media_url LIKE $3 ESCAPE '\' OR media_url LIKE $4 ESCAPE '\'
			OR thumb_url LIKE $2 ESCAPE '\' OR thumb_url LIKE $3 ESCAPE '\' OR thumb_url LIKE $4 ESCAPE '\'
		)
		  AND (expires_at > NOW() OR is_pinned = TRUE OR user_uid = $5)
		LIMIT 20
	`, fileID, mediaURLEnd, mediaURLSlash, mediaURLQuery, uid)
	if qErr != nil {
		return false, qErr
	}
	candStories := make([]models.UserStory, 0)
	for rows.Next() {
		var st models.UserStory
		var allowJSON, blockJSON string
		if sErr := rows.Scan(&st.StoryID, &st.UserUID, &st.Privacy, &allowJSON, &blockJSON, &st.IsPinned, &st.ExpiresAt,
			&st.MediaFileID, &st.ThumbFileID, &st.MediaURL, &st.ThumbURL); sErr != nil {
			rows.Close()
			return false, sErr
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
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return false, rErr
	}
	rows.Close()
	if len(candStories) > 0 {
		visible := s.filterVisibleStoriesPG(ctx, candStories, uid, false)
		if len(visible) > 0 {
			return true, nil
		}
	}

	// SRV-R31-08: Check group_welcome_messages.payload_json for active members or non-banned public viewers.
	wmRows, wmErr := s.pool.Query(ctx, `
		SELECT wm.payload_json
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
		if sErr := wmRows.Scan(&payloadJSON); sErr != nil {
			wmRows.Close()
			return false, sErr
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

	// SRV-R31-08: Check polls.option_meta_json (PostgreSQL stores poll option media in polls.option_meta_json,
	// NOT poll_options which only has poll_id, option_index, option_text).
	pollRows, pErr := s.pool.Query(ctx, `
		SELECT p.option_meta_json
		FROM polls p
		WHERE p.option_meta_json LIKE $1 ESCAPE '\'
		  AND (
			(p.channel_type = 1 AND (p.channel_id LIKE $2 ESCAPE '\' OR p.channel_id LIKE $3 ESCAPE '\' OR p.creator_uid = $4 OR p.channel_id = $4))
			OR (p.channel_type = 2 AND (
				EXISTS (
					SELECT 1 FROM group_members gm
					JOIN groups g ON g.group_id = gm.group_id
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
				OR EXISTS (
					SELECT 1 FROM groups g
					WHERE g.group_id = p.channel_id
					  AND COALESCE(g.public_username, '') <> ''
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
	for pollRows.Next() {
		var optMetaJSON string
		if sErr := pollRows.Scan(&optMetaJSON); sErr != nil {
			pollRows.Close()
			return false, sErr
		}
		if pollOptionMetaReferencesFileID(optMetaJSON, fileID) {
			pollRows.Close()
			return true, nil
		}
	}
	if rErr := pollRows.Err(); rErr != nil {
		pollRows.Close()
		return false, rErr
	}
	pollRows.Close()
	return false, nil
}

func (s *PostgresStore) HasMTProtoFileID(ctx context.Context, fileID string) (bool, error) {
	if fileID == "" {
		return false, nil
	}
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mtproto_file_ids WHERE file_id = $1)`, fileID).Scan(&exists)
	return exists, err
}

func (s *PostgresStore) ListWebPushSubscriptionsByUsers(ctx context.Context, uids []string) (map[string][]models.WebPushSubscription, error) {
	out := make(map[string][]models.WebPushSubscription)
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT endpoint, user_uid, p256dh, auth_secret, COALESCE(user_agent,''), created_at
		FROM web_push_subscriptions
		WHERE user_uid = ANY($1)
	`, uids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sub models.WebPushSubscription
		if err := rows.Scan(&sub.Endpoint, &sub.UserUID, &sub.P256DH, &sub.AuthSecret, &sub.UserAgent, &sub.CreatedAt); err != nil {
			return nil, err
		}
		out[sub.UserUID] = append(out[sub.UserUID], sub)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ClaimDueScheduledMessages(ctx context.Context, limit int) ([]models.ScheduledMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		WITH due AS (
			SELECT id
			FROM scheduled_messages
			WHERE status = 'pending' AND send_at <= NOW()
			ORDER BY send_at ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE scheduled_messages s
		SET status = 'sending'
		FROM due
		WHERE s.id = due.id
		RETURNING s.id, s.owner_uid, s.channel_id, s.channel_type, s.payload_json, s.send_at, COALESCE(s.repeat_period_sec, 0), COALESCE(s.silent, FALSE), s.status, s.error_message, s.created_at, s.sent_at
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ScheduledMessage, 0)
	for rows.Next() {
		var sm models.ScheduledMessage
		if err := rows.Scan(&sm.ID, &sm.OwnerUID, &sm.ChannelID, &sm.ChannelType, &sm.PayloadJSON, &sm.SendAt, &sm.RepeatPeriodSec, &sm.Silent, &sm.Status, &sm.ErrorMessage, &sm.CreatedAt, &sm.SentAt); err != nil {
			return nil, err
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ClaimScheduledMessageByID(ctx context.Context, ownerUID, schedID string) (*models.ScheduledMessage, error) {
	ownerUID = strings.TrimSpace(ownerUID)
	schedID = strings.TrimSpace(schedID)
	if ownerUID == "" || schedID == "" {
		return nil, ErrNotFound
	}
	var sm models.ScheduledMessage
	err := s.pool.QueryRow(ctx, `
		UPDATE scheduled_messages
		SET status = 'sending'
		WHERE id = $1 AND owner_uid = $2 AND status = 'pending'
		RETURNING id, owner_uid, channel_id, channel_type, payload_json, send_at, COALESCE(repeat_period_sec, 0), COALESCE(silent, FALSE), status, error_message, created_at, sent_at
	`, schedID, ownerUID).Scan(
		&sm.ID, &sm.OwnerUID, &sm.ChannelID, &sm.ChannelType, &sm.PayloadJSON,
		&sm.SendAt, &sm.RepeatPeriodSec, &sm.Silent, &sm.Status, &sm.ErrorMessage, &sm.CreatedAt, &sm.SentAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sm, nil
}

func (s *PostgresStore) PersistMTProtoPollID(ctx context.Context, pollID string, tgPollID int64) error {
	if pollID == "" || tgPollID == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO mtproto_poll_ids (tg_poll_id, poll_id)
		VALUES ($1, $2)
		ON CONFLICT (poll_id) DO NOTHING
	`, tgPollID, pollID)
	return err
}

func (s *PostgresStore) ListMTProtoPollIDMappings(ctx context.Context) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT poll_id, tg_poll_id FROM mtproto_poll_ids`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var pid string
		var tgid int64
		if err := rows.Scan(&pid, &tgid); err != nil {
			return nil, err
		}
		out[pid] = tgid
	}
	return out, rows.Err()
}
