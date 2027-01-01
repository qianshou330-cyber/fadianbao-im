package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func userChannelKey(userUID, channelID string) string {
	return userUID + "|" + channelID
}

// ==================== MemoryStore Round 11 Implementations ====================

func (m *MemoryStore) HideMessageForUser(_ context.Context, userUID, channelID, messageID string) error {
	if userUID == "" || channelID == "" || messageID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.userHiddenMessages == nil {
		m.userHiddenMessages = make(map[string]map[string]time.Time)
	}
	k := userChannelKey(userUID, channelID)
	if m.userHiddenMessages[k] == nil {
		m.userHiddenMessages[k] = make(map[string]time.Time)
	}
	m.userHiddenMessages[k][messageID] = time.Now().UTC()
	return nil
}

func (m *MemoryStore) ListHiddenMessageIDs(_ context.Context, userUID, channelID string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	if userUID == "" || channelID == "" {
		return out, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for msgID := range m.userHiddenMessages[userChannelKey(userUID, channelID)] {
		out[msgID] = struct{}{}
	}
	return out, nil
}

func (m *MemoryStore) SetUserChannelClearWatermark(_ context.Context, userUID, channelID string, clearedBefore time.Time) error {
	if userUID == "" || channelID == "" {
		return nil
	}
	if clearedBefore.IsZero() {
		clearedBefore = time.Now().UTC()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.userChannelClearWatermarks == nil {
		m.userChannelClearWatermarks = make(map[string]time.Time)
	}
	k := userChannelKey(userUID, channelID)
	if prev, ok := m.userChannelClearWatermarks[k]; !ok || clearedBefore.After(prev) {
		m.userChannelClearWatermarks[k] = clearedBefore.UTC()
	}
	return nil
}

func (m *MemoryStore) GetUserChannelClearWatermark(_ context.Context, userUID, channelID string) (*time.Time, error) {
	if userUID == "" || channelID == "" {
		return nil, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if ts, ok := m.userChannelClearWatermarks[userChannelKey(userUID, channelID)]; ok && !ts.IsZero() {
		cp := ts
		return &cp, nil
	}
	return nil, nil
}

const sqlScreenshotEvidenceExpr = `(m.msg_type = 13 AND m.payload_json LIKE '%"screenshot_taken"%' AND m.payload_json ~ '"service_action"[[:space:]]*:[[:space:]]*"screenshot_taken"')`

func sqlClearWatermarkOrScreenshot(watermarkExpr, viewerParam string) string {
	return fmt.Sprintf("(%s OR (%s AND NOT EXISTS (SELECT 1 FROM users vu WHERE vu.uid = %s AND vu.role IN ('super_admin', 'admin'))))",
		watermarkExpr, sqlScreenshotEvidenceExpr, viewerParam)
}

func sqlPreHistoryVisibleCond(viewerParam string) string {
	return fmt.Sprintf(`(m.channel_type <> 2
		OR m.from_uid = %s
		OR EXISTS (SELECT 1 FROM users vu WHERE vu.uid = %s AND vu.role IN ('super_admin', 'admin'))
		OR EXISTS (
			SELECT 1 FROM groups g
			WHERE g.group_id = m.channel_id
			  AND (
				NOT COALESCE(g.pre_history_hidden, FALSE)
				OR (g.owner_uid = %s AND COALESCE(g.pending_creator_uid, '') = '')
				OR EXISTS (
					SELECT 1 FROM group_members gm
					WHERE gm.group_id = g.group_id
					  AND gm.user_uid = %s
					  AND (gm.role IN ('owner', 'admin') OR m.created_at >= gm.joined_at)
				)
			  )
		)
	)`, viewerParam, viewerParam, viewerParam, viewerParam)
}

func (m *MemoryStore) isHiddenForViewerLocked(viewerUID, channelID string, msg *models.AuditMessage) bool {
	if msg == nil {
		return false
	}
	if msg.ExpiresAt != nil && !msg.ExpiresAt.IsZero() && !msg.ExpiresAt.After(time.Now().UTC()) {
		return true
	}
	if viewerUID == "" {
		return false
	}
	viewer := m.users[viewerUID]
	viewerIsAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	k := userChannelKey(viewerUID, channelID)
	if ts, ok := m.userChannelClearWatermarks[k]; ok && !ts.IsZero() && !msg.CreatedAt.After(ts) {
		if viewerIsAdmin || !models.IsScreenshotTakenServiceMessage(msg) {
			return true
		}
	}
	if hs := m.userHiddenMessages[k]; len(hs) > 0 {
		if _, hidden := hs[msg.MessageID]; hidden {
			return true
		}
	}
	if msg.ChannelType == models.ChannelTypeGroup && !viewerIsAdmin && msg.FromUID != viewerUID {
		if g := m.groups[msg.ChannelID]; g != nil && g.PreHistoryHidden && !g.IsActiveOwner(viewerUID) {
			isMember := false
			if mems := m.groupMemberSet[msg.ChannelID]; mems != nil {
				_, isMember = mems[viewerUID]
			}
			if !isMember {
				return true
			}
			roles := m.groupMemberRoles[msg.ChannelID]
			if roles == nil || (roles[viewerUID] != "owner" && roles[viewerUID] != "admin") {
				if jm := m.groupMemberJoinedAt[msg.ChannelID]; jm != nil {
					if joinedAt, ok := jm[viewerUID]; ok && !joinedAt.IsZero() && msg.CreatedAt.Before(joinedAt) {
						return true
					}
				}
			}
		}
	}
	return false
}

func (m *MemoryStore) ListChannelMessagesKeysetForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error) {
	if viewerUID == "" {
		return m.ListChannelMessagesKeyset(ctx, channelID, channelType, beforeTS, afterTS, limit)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket := m.msgsByChannel[memChannelKey(channelID, channelType)]
	if len(bucket) == 0 {
		return []models.AuditMessage{}, nil
	}
	filtered := make([]*models.AuditMessage, 0, len(bucket))
	for _, msg := range bucket {
		if beforeTS != nil && !msg.CreatedAt.Before(*beforeTS) {
			continue
		}
		if afterTS != nil && !msg.CreatedAt.After(*afterTS) {
			continue
		}
		if m.isHiddenForViewerLocked(viewerUID, channelID, msg) {
			continue
		}
		filtered = append(filtered, msg)
	}
	if len(filtered) == 0 {
		return []models.AuditMessage{}, nil
	}
	if afterTS != nil {
		if len(filtered) > limit {
			filtered = filtered[:limit]
		}
	} else {
		if len(filtered) > limit {
			filtered = filtered[len(filtered)-limit:]
		}
	}
	out := make([]models.AuditMessage, len(filtered))
	for i, msg := range filtered {
		out[i] = *msg
	}
	return out, nil
}

func (m *MemoryStore) ListChannelMessagesForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	if viewerUID == "" {
		return m.ListChannelMessages(ctx, channelID, channelType, limit)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket := m.msgsByChannel[memChannelKey(channelID, channelType)]
	out := make([]models.AuditMessage, 0, min(len(bucket), limit))
	for _, msg := range bucket {
		if m.isHiddenForViewerLocked(viewerUID, channelID, msg) {
			continue
		}
		out = append(out, *msg)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (m *MemoryStore) ListChannelMessagesAfterTGIDForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, afterTGID int, limit int) ([]models.AuditMessage, error) {
	if viewerUID == "" {
		return m.ListChannelMessagesAfterTGID(ctx, channelID, channelType, afterTGID, limit)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket := m.msgsByChannel[memChannelKey(channelID, channelType)]
	out := make([]models.AuditMessage, 0, min(len(bucket), limit))
	for _, msg := range bucket {
		if m.isHiddenForViewerLocked(viewerUID, channelID, msg) {
			continue
		}
		tgID := msg.TGMsgID
		if tgID == 0 {
			tgID = m.mtprotoMsgGoToTG[msg.MessageID]
		}
		if tgID > afterTGID {
			cp := *msg
			cp.TGMsgID = tgID
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TGMsgID < out[j].TGMsgID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) DeleteMTProtoMsgID(_ context.Context, messageID string) error {
	if messageID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if tgID, ok := m.mtprotoMsgGoToTG[messageID]; ok {
		delete(m.mtprotoMsgGoToTG, messageID)
		delete(m.mtprotoMsgTGToGo, tgID)
	}
	return nil
}

func (m *MemoryStore) CountMediaStorageKeyRefs(_ context.Context, storageKey, excludeFileID string) (int, error) {
	if storageKey == "" {
		return 0, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	cnt := 0
	for fid, mf := range m.mediaFiles {
		if mf == nil || fid == excludeFileID {
			continue
		}
		if mf.StorageKey == storageKey || mf.TranscodedKey == storageKey || mf.ThumbKey == storageKey || mf.PreviewKey == storageKey || mf.PosterKey == storageKey {
			cnt++
		}
	}
	return cnt, nil
}

func (m *MemoryStore) GetMTProtoPtsLogFloor(_ context.Context, scopeKey string) (int64, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entries := m.ptsLog[scopeKey]
	if len(entries) == 0 {
		return 0, 0, nil
	}
	minPts := entries[0].Pts
	for _, e := range entries[1:] {
		if e.Pts < minPts {
			minPts = e.Pts
		}
	}
	return minPts, len(entries), nil
}

func matchesSearchFilterKind(m models.AuditMessage, kind string, pinnedSet map[string]struct{}) bool {
	switch kind {
	case "", "empty":
		return true
	case "photos":
		return m.MsgType == models.MsgTypeImage
	case "video":
		return m.MsgType == models.MsgTypeVideoNote && !strings.Contains(m.PayloadJSON, `"round_message":true`)
	case "photo_video":
		return m.MsgType == models.MsgTypeImage || m.MsgType == models.MsgTypeVideoNote
	case "document":
		return m.MsgType == models.MsgTypeFile && !strings.Contains(m.PayloadJSON, `"is_animated":true`)
	case "url":
		low := strings.ToLower(m.PayloadJSON)
		return strings.Contains(low, "http://") || strings.Contains(low, "https://")
	case "gif":
		return strings.Contains(m.PayloadJSON, `"is_animated":true`) || strings.Contains(strings.ToLower(m.PayloadJSON), `"image/gif"`)
	case "voice":
		return m.MsgType == models.MsgTypeVoice
	case "round_voice":
		return m.MsgType == models.MsgTypeVoice || (m.MsgType == models.MsgTypeVideoNote && strings.Contains(m.PayloadJSON, `"round_message":true`))
	case "round_video":
		return m.MsgType == models.MsgTypeVideoNote && strings.Contains(m.PayloadJSON, `"round_message":true`)
	case "music":
		return m.MsgType == models.MsgTypeFile && strings.Contains(strings.ToLower(m.PayloadJSON), `"audio/`)
	case "pinned":
		_, ok := pinnedSet[m.MessageID]
		return ok
	case "chat_photos":
		return m.MsgType == models.MsgTypeService && strings.Contains(strings.ToLower(m.PayloadJSON), `"service_action":"chat_edit_photo"`)
	default:
		return true
	}
}

func (m *MemoryStore) SearchChannelMessagesByFilter(_ context.Context, q models.TGChannelSearchQuery) ([]models.AuditMessage, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var pinnedSet map[string]struct{}
	if q.FilterKind == "pinned" {
		pinnedSet = make(map[string]struct{})
		ck := memChannelKey(q.ChannelID, q.ChannelType)
		if p := m.pinned[ck]; p != nil && p.MessageID != "" {
			pinnedSet[p.MessageID] = struct{}{}
		}
		for _, p := range m.multiPins[ck] {
			if p.MessageID != "" {
				pinnedSet[p.MessageID] = struct{}{}
			}
		}
	}

	bucket := m.msgsByChannel[memChannelKey(q.ChannelID, q.ChannelType)]
	allMatched := make([]models.AuditMessage, 0, len(bucket))
	for _, msg := range bucket {
		if q.ExcludeRecalled && msg.IsRecalled {
			continue
		}
		if q.ViewerUID != "" && m.isHiddenForViewerLocked(q.ViewerUID, q.ChannelID, msg) {
			continue
		}
		if !matchesSearchFilterKind(*msg, q.FilterKind, pinnedSet) {
			continue
		}
		cp := *msg
		if cp.TGMsgID == 0 {
			cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
		}
		allMatched = append(allMatched, cp)
	}
	// Sort descending by TGMsgID (newest first)
	sort.Slice(allMatched, func(i, j int) bool {
		if allMatched[i].TGMsgID != allMatched[j].TGMsgID {
			return allMatched[i].TGMsgID > allMatched[j].TGMsgID
		}
		return allMatched[i].CreatedAt.After(allMatched[j].CreatedAt)
	})
	totalCount := len(allMatched)

	out := make([]models.AuditMessage, 0, len(allMatched))
	for _, item := range allMatched {
		if q.OffsetDate > 0 && int(item.CreatedAt.Unix()) > q.OffsetDate {
			continue
		}
		if q.OffsetID > 0 && item.TGMsgID >= q.OffsetID {
			continue
		}
		out = append(out, item)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out, totalCount, nil
}

// ==================== PostgresStore Round 11 Implementations ====================

func (s *PostgresStore) HideMessageForUser(ctx context.Context, userUID, channelID, messageID string) error {
	if userUID == "" || channelID == "" || messageID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_hidden_messages (user_uid, channel_id, message_id, hidden_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (user_uid, channel_id, message_id) DO NOTHING
	`, userUID, channelID, messageID)
	return err
}

func (s *PostgresStore) ListHiddenMessageIDs(ctx context.Context, userUID, channelID string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	if userUID == "" || channelID == "" {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT message_id FROM user_hidden_messages
		WHERE user_uid = $1 AND channel_id = $2
	`, userUID, channelID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err == nil && mid != "" {
			out[mid] = struct{}{}
		}
	}
	return out, rows.Err()
}

func (s *PostgresStore) SetUserChannelClearWatermark(ctx context.Context, userUID, channelID string, clearedBefore time.Time) error {
	if userUID == "" || channelID == "" {
		return nil
	}
	if clearedBefore.IsZero() {
		clearedBefore = time.Now().UTC()
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_channel_clear_watermarks (user_uid, channel_id, cleared_before)
		VALUES ($1, $2, $3)
		ON CONFLICT (user_uid, channel_id) DO UPDATE SET
			cleared_before = GREATEST(user_channel_clear_watermarks.cleared_before, EXCLUDED.cleared_before)
	`, userUID, channelID, clearedBefore.UTC())
	return err
}

func (s *PostgresStore) GetUserChannelClearWatermark(ctx context.Context, userUID, channelID string) (*time.Time, error) {
	if userUID == "" || channelID == "" {
		return nil, nil
	}
	var ts time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT cleared_before FROM user_channel_clear_watermarks
		WHERE user_uid = $1 AND channel_id = $2
	`, userUID, channelID).Scan(&ts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ts, nil
}

func (s *PostgresStore) ListChannelMessagesKeysetForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error) {
	if viewerUID == "" {
		return s.ListChannelMessagesKeyset(ctx, channelID, channelType, beforeTS, afterTS, limit)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	args := []any{channelID, int(channelType), viewerUID}
	conds := []string{
		"m.channel_id = $1",
		"m.channel_type = $2",
		"(m.expires_at IS NULL OR m.expires_at > NOW())",
		"NOT EXISTS (SELECT 1 FROM user_hidden_messages uh WHERE uh.user_uid = $3 AND uh.channel_id = $1 AND uh.message_id = m.message_id)",
		sqlClearWatermarkOrScreenshot("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = $3 AND cw.channel_id = $1), to_timestamp(0))", "$3"),
		sqlPreHistoryVisibleCond("$3"),
	}
	idx := 4
	order := "DESC"
	reverse := true
	if beforeTS != nil {
		conds = append(conds, fmt.Sprintf("m.created_at < $%d", idx))
		args = append(args, *beforeTS)
		idx++
	}
	if afterTS != nil {
		conds = append(conds, fmt.Sprintf("m.created_at > $%d", idx))
		args = append(args, *afterTS)
		idx++
		order = "ASC"
		reverse = false
	}
	args = append(args, limit)
	query := fmt.Sprintf(`
		SELECT m.message_id, m.channel_id, m.channel_type, COALESCE(m.topic_id,''), m.from_uid, m.msg_type, m.payload_json,
		       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
		       m.views_count, m.comment_count, m.link_preview_json, m.created_at, COALESCE(mi.tg_msg_id, 0)
		FROM message_audit_logs m
		LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		WHERE %s
		ORDER BY m.created_at %s
		LIMIT $%d
	`, strings.Join(conds, " AND "), order, idx)
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0, limit)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.CreatedAt, &m.TGMsgID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if reverse {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

func (s *PostgresStore) ListChannelMessagesForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	if viewerUID == "" {
		return s.ListChannelMessages(ctx, channelID, channelType, limit)
	}
	return s.ListChannelMessagesKeysetForViewer(ctx, viewerUID, channelID, channelType, nil, nil, limit)
}

func (s *PostgresStore) ListChannelMessagesAfterTGIDForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, afterTGID int, limit int) ([]models.AuditMessage, error) {
	if viewerUID == "" {
		return s.ListChannelMessagesAfterTGID(ctx, channelID, channelType, afterTGID, limit)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	wmCond := sqlClearWatermarkOrScreenshot("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = $4 AND cw.channel_id = $1), to_timestamp(0))", "$4")
	rows, err := s.pool.Query(ctx, `
		SELECT m.message_id, m.channel_id, m.channel_type, COALESCE(m.topic_id,''), m.from_uid, m.msg_type, m.payload_json,
		       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
		       m.views_count, m.comment_count, m.link_preview_json, m.created_at, mi.tg_msg_id
		FROM message_audit_logs m
		JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		WHERE m.channel_id = $1 AND m.channel_type = $2 AND mi.tg_msg_id > $3
		  AND (m.expires_at IS NULL OR m.expires_at > NOW())
		  AND NOT EXISTS (SELECT 1 FROM user_hidden_messages uh WHERE uh.user_uid = $4 AND uh.channel_id = $1 AND uh.message_id = m.message_id)
		  AND `+wmCond+`
		  AND `+sqlPreHistoryVisibleCond("$4")+`
		ORDER BY mi.tg_msg_id ASC
		LIMIT $5
	`, channelID, int(channelType), afterTGID, viewerUID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0, limit)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.CreatedAt, &m.TGMsgID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) DeleteMTProtoMsgID(ctx context.Context, messageID string) error {
	if messageID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM mtproto_msg_ids WHERE message_id = $1`, messageID)
	return err
}

func (s *PostgresStore) CountMediaStorageKeyRefs(ctx context.Context, storageKey, excludeFileID string) (int, error) {
	if storageKey == "" {
		return 0, nil
	}
	var cnt int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM media_files
		WHERE file_id <> $2
		  AND (storage_key = $1 OR transcoded_key = $1 OR thumb_key = $1 OR preview_key = $1 OR poster_key = $1)
	`, storageKey, excludeFileID).Scan(&cnt)
	return cnt, err
}

func (s *PostgresStore) GetMTProtoPtsLogFloor(ctx context.Context, scopeKey string) (int64, int, error) {
	var minPts int64
	var cnt int
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(MIN(pts), 0), COUNT(*) FROM mtproto_pts_log WHERE scope_key = $1
	`, scopeKey).Scan(&minPts, &cnt)
	return minPts, cnt, err
}

func (s *PostgresStore) SearchChannelMessagesByFilter(ctx context.Context, q models.TGChannelSearchQuery) ([]models.AuditMessage, int, error) {
	args := []any{q.ChannelID, int(q.ChannelType)}
	conds := []string{
		"m.channel_id = $1",
		"m.channel_type = $2",
		"(m.expires_at IS NULL OR m.expires_at > NOW())",
	}
	idx := 3

	if q.ExcludeRecalled {
		conds = append(conds, "m.is_recalled = FALSE")
	}
	if q.ViewerUID != "" {
		vParam := fmt.Sprintf("$%d", idx)
		conds = append(conds,
			fmt.Sprintf("NOT EXISTS (SELECT 1 FROM user_hidden_messages uh WHERE uh.user_uid = %s AND uh.channel_id = $1 AND uh.message_id = m.message_id)", vParam),
			sqlClearWatermarkOrScreenshot(fmt.Sprintf("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = %s AND cw.channel_id = $1), to_timestamp(0))", vParam), vParam),
			sqlPreHistoryVisibleCond(vParam),
		)
		args = append(args, q.ViewerUID)
		idx++
	}

	switch q.FilterKind {
	case "photos":
		conds = append(conds, fmt.Sprintf("m.msg_type = %d", models.MsgTypeImage))
	case "video":
		conds = append(conds, fmt.Sprintf("m.msg_type = %d AND m.payload_json NOT LIKE '%%\"round_message\":true%%'", models.MsgTypeVideoNote))
	case "photo_video":
		conds = append(conds, fmt.Sprintf("m.msg_type IN (%d, %d)", models.MsgTypeImage, models.MsgTypeVideoNote))
	case "document":
		conds = append(conds, fmt.Sprintf("m.msg_type = %d AND m.payload_json NOT LIKE '%%\"is_animated\":true%%'", models.MsgTypeFile))
	case "url":
		conds = append(conds, "(LOWER(m.payload_json) LIKE '%http://%' OR LOWER(m.payload_json) LIKE '%https://%')")
	case "gif":
		conds = append(conds, `(m.payload_json LIKE '%"is_animated":true%' OR LOWER(m.payload_json) LIKE '%"image/gif"%')`)
	case "voice":
		conds = append(conds, fmt.Sprintf("m.msg_type = %d", models.MsgTypeVoice))
	case "round_voice":
		conds = append(conds, fmt.Sprintf("(m.msg_type = %d OR (m.msg_type = %d AND m.payload_json LIKE '%%\"round_message\":true%%'))", models.MsgTypeVoice, models.MsgTypeVideoNote))
	case "round_video":
		conds = append(conds, fmt.Sprintf("m.msg_type = %d AND m.payload_json LIKE '%%\"round_message\":true%%'", models.MsgTypeVideoNote))
	case "music":
		conds = append(conds, fmt.Sprintf("m.msg_type = %d AND LOWER(m.payload_json) LIKE '%%\"audio/%%'", models.MsgTypeFile))
	case "pinned":
		conds = append(conds, `(
			EXISTS (SELECT 1 FROM channel_pins cp WHERE cp.channel_id = $1 AND cp.channel_type = $2 AND cp.message_id = m.message_id)
			OR EXISTS (SELECT 1 FROM pinned_messages pm WHERE pm.channel_id = $1 AND pm.channel_type = $2 AND pm.message_id = m.message_id)
		)`)
	case "chat_photos":
		conds = append(conds, fmt.Sprintf(`(m.msg_type = %d AND LOWER(m.payload_json) LIKE '%%"service_action":"chat_edit_photo"%%')`, models.MsgTypeService))
	}

	baseWhere := strings.Join(conds, " AND ")
	var totalCount int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM message_audit_logs m
		JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		WHERE `+baseWhere, args...).Scan(&totalCount); err != nil {
		return nil, 0, err
	}
	if totalCount == 0 {
		return []models.AuditMessage{}, 0, nil
	}

	pageConds := append([]string(nil), conds...)
	pageArgs := append([]any(nil), args...)
	pIdx := idx
	if q.OffsetDate > 0 {
		pageConds = append(pageConds, fmt.Sprintf("m.created_at <= $%d", pIdx))
		pageArgs = append(pageArgs, time.Unix(int64(q.OffsetDate), 0).UTC())
		pIdx++
	}
	if q.OffsetID > 0 {
		pageConds = append(pageConds, fmt.Sprintf("mi.tg_msg_id < $%d", pIdx))
		pageArgs = append(pageArgs, q.OffsetID)
		pIdx++
	}
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	pageArgs = append(pageArgs, limit)

	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT m.message_id, m.channel_id, m.channel_type, COALESCE(m.topic_id,''), m.from_uid, m.msg_type, m.payload_json,
		       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
		       m.views_count, m.comment_count, m.link_preview_json, m.created_at, mi.tg_msg_id
		FROM message_audit_logs m
		JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		WHERE %s
		ORDER BY mi.tg_msg_id DESC
		LIMIT $%d
	`, strings.Join(pageConds, " AND "), pIdx), pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]models.AuditMessage, 0, min(limit, totalCount))
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.CreatedAt, &m.TGMsgID); err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, totalCount, rows.Err()
}
