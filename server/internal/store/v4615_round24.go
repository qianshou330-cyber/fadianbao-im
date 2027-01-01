package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"github.com/jackc/pgx/v5"
)

// ==================== MemoryStore Round 24 (v4.6.15) Implementations ====================

// ListPinnedUserStories returns pinned profile stories for targetUID (including expired pinned stories),
// enforcing viewer story privacy rules for non-owner, non-admin viewers.
func (s *MemoryStore) ListPinnedUserStories(_ context.Context, targetUID, viewerUID string) ([]models.UserStory, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	viewer := s.users[viewerUID]
	viewerIsAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	isOwnerOrAdmin := viewerUID != "" && (viewerUID == targetUID || viewerIsAdmin)
	out := make([]models.UserStory, 0)
	for _, st := range s.stories {
		if st == nil || st.UserUID != targetUID || !st.IsPinned {
			continue
		}
		if !isOwnerOrAdmin && !s.canViewerSeeStoryLocked(st, viewerUID, viewerIsAdmin) {
			continue
		}
		out = append(out, s.hydrateStoryLocked(st, viewerUID))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) UpdateGroupHistoryTTL(_ context.Context, groupID string, ttlSec int) error {
	if ttlSec < 0 {
		ttlSec = 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok || g == nil {
		return ErrNotFound
	}
	g.HistoryTTLSec = ttlSec
	return nil
}

func (m *MemoryStore) FindGroupVideoAvatarByStaticFileID(_ context.Context, staticFileID string) (string, error) {
	staticFileID = strings.TrimSpace(staticFileID)
	if staticFileID == "" {
		return "", nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, grp := range m.groups {
		if grp == nil || grp.VideoFileID == "" {
			continue
		}
		if grp.VideoFileID == staticFileID || extractMediaFileIDFromStoreURL(grp.AvatarURL) == staticFileID {
			return grp.VideoFileID, nil
		}
	}
	// Fallback: check historical chat_edit_photo system messages (newest first).
	for i := len(m.messageOrder) - 1; i >= 0; i-- {
		msg := m.messages[m.messageOrder[i]]
		if msg == nil || msg.ChannelType != models.ChannelTypeGroup || msg.MsgType != models.MsgTypeService {
			continue
		}
		if msg.PayloadJSON == "" || !strings.Contains(msg.PayloadJSON, staticFileID) {
			continue
		}
		if vFID := extractGroupVideoAvatarFromServicePayload(msg.PayloadJSON, staticFileID); vFID != "" {
			return vFID, nil
		}
	}
	return "", nil
}

func extractGroupVideoAvatarFromServicePayload(payloadJSON, staticFileID string) string {
	var pm map[string]any
	if json.Unmarshal([]byte(payloadJSON), &pm) != nil || pm == nil {
		return ""
	}
	pFID, _ := pm["file_id"].(string)
	avURL, _ := pm["avatar_url"].(string)
	if strings.TrimSpace(pFID) != staticFileID && extractMediaFileIDFromStoreURL(avURL) != staticFileID {
		return ""
	}
	vFID, _ := pm["video_file_id"].(string)
	return strings.TrimSpace(vFID)
}

func (m *MemoryStore) CountUnsyncedMediaStorageKeyRefs(_ context.Context, storageKey, excludeFileID string) (int, error) {
	if storageKey == "" {
		return 0, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	cnt := 0
	for fid, mf := range m.mediaFiles {
		if mf == nil || fid == excludeFileID || mf.OSSSynced {
			continue
		}
		if mf.StorageKey == storageKey || mf.TranscodedKey == storageKey || mf.ThumbKey == storageKey || mf.PreviewKey == storageKey || mf.PosterKey == storageKey {
			cnt++
		}
	}
	return cnt, nil
}

func (m *MemoryStore) FindFirstMessageAfterDateForViewer(_ context.Context, viewerUID, channelID string, channelType uint8, after time.Time) (*models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket := m.msgsByChannel[memChannelKey(channelID, channelType)]
	if len(bucket) == 0 {
		return nil, ErrNotFound
	}
	now := time.Now().UTC()
	var viewerIsAdmin bool
	if viewerUID != "" {
		if u := m.users[viewerUID]; u != nil && models.IsAdminRole(u.Role) {
			viewerIsAdmin = true
		}
	}
	var hidden map[string]time.Time
	var clearedBefore time.Time
	var hasClear bool
	var joinedAt time.Time
	var checkPreHistory bool
	if viewerUID != "" {
		hidden = m.userHiddenMessages[userChannelKey(viewerUID, channelID)]
		if cb, ok := m.userChannelClearWatermarks[userChannelKey(viewerUID, channelID)]; ok {
			clearedBefore = cb
			hasClear = true
		}
		if channelType == models.ChannelTypeGroup && !viewerIsAdmin {
			if grp := m.groups[channelID]; grp != nil && grp.PreHistoryHidden && !grp.IsActiveOwner(viewerUID) {
				if roles := m.groupMemberRoles[channelID]; roles[viewerUID] != "admin" {
					if jm := m.groupMemberJoinedAt[channelID]; jm != nil {
						if jt, ok := jm[viewerUID]; ok && !jt.IsZero() {
							joinedAt = jt
							checkPreHistory = true
						}
					}
				}
			}
		}
	}

	isVisible := func(msg *models.AuditMessage) bool {
		if msg == nil {
			return false
		}
		if msg.IsRecalled {
			return false
		}
		if msg.ExpiresAt != nil && !msg.ExpiresAt.After(now) {
			return false
		}
		if hidden != nil {
			if _, ok := hidden[msg.MessageID]; ok {
				return false
			}
		}
		if hasClear && !msg.CreatedAt.After(clearedBefore) {
			if viewerIsAdmin || !models.IsScreenshotTakenServiceMessage(msg) {
				return false
			}
		}
		if checkPreHistory && msg.CreatedAt.Before(joinedAt) && msg.FromUID != viewerUID {
			return false
		}
		return true
	}

	for _, msg := range bucket {
		if msg.CreatedAt.Before(after) {
			continue
		}
		if isVisible(msg) {
			cp := *msg
			if cp.TGMsgID == 0 {
				cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
			}
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) RunSafeHousekeepingBatch(_ context.Context, now time.Time, batchLimit int) (models.HousekeepingResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if batchLimit <= 0 {
		batchLimit = 500
	}
	var res models.HousekeepingResult
	m.mu.Lock()
	defer m.mu.Unlock()

	// (a) Expired temporary MTProto auth keys only (is_temp = TRUE and expired >1d or updated >2d ago)
	tempExpCutoff := now.Add(-24 * time.Hour)
	tempUpdCutoff := now.Add(-48 * time.Hour)
	for kid, k := range m.mtprotoAuthKeys {
		if res.PrunedTempAuthKeys >= batchLimit {
			break
		}
		if k == nil || !k.IsTemp {
			continue
		}
		expired := (k.ExpiresAt != nil && k.ExpiresAt.Before(tempExpCutoff)) ||
			(k.ExpiresAt == nil && k.UpdatedAt.Before(tempUpdCutoff))
		if expired {
			delete(m.mtprotoAuthKeys, kid)
			res.PrunedTempAuthKeys++
		}
	}

	// (b) Revoked, >30-day inactive, >24h unconfirmed, or >1h idle auxiliary/historical-auxiliary user_sessions
	// (NEVER touches active confirmed primary sessions within 30 days!)
	sessCutoff := now.Add(-30 * 24 * time.Hour)
	unconfCutoff := now.Add(-24 * time.Hour)
	auxCutoff := now.Add(-1 * time.Hour)
	for sid, sess := range m.sessions {
		if res.PrunedUserSessions >= batchLimit {
			break
		}
		if sess == nil {
			continue
		}
		lastAct := sess.LastActiveAt
		if lastAct.IsZero() {
			lastAct = sess.CreatedAt
		}
		isExpiredUnconf := sess.Unconfirmed && !sess.CreatedAt.IsZero() && sess.CreatedAt.Before(unconfCutoff)
		isIdleAux := models.IsHistoricalAuxiliarySession(*sess) && !lastAct.IsZero() && lastAct.Before(auxCutoff)
		if sess.RevokedAt != nil || lastAct.Before(sessCutoff) || isExpiredUnconf || isIdleAux {
			delete(m.sessions, sid)
			res.PrunedUserSessions++
		}
	}

	// (c) watchdog_runs older than 14 days
	wdCutoff := now.Add(-14 * 24 * time.Hour)
	if len(m.watchdogRuns) > 0 {
		kept := make([]*models.WatchdogRun, 0, len(m.watchdogRuns))
		for _, r := range m.watchdogRuns {
			if r != nil && r.CreatedAt.Before(wdCutoff) && res.PrunedWatchdogRuns < batchLimit {
				res.PrunedWatchdogRuns++
				continue
			}
			kept = append(kept, r)
		}
		m.watchdogRuns = kept
	}
	return res, nil
}

func (m *MemoryStore) UpdateInspectorFindingStatusByFingerprint(_ context.Context, fingerprint, status string) (bool, error) {
	fingerprint = strings.TrimSpace(fingerprint)
	if fingerprint == "" {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.inspectorByFingerprint[fingerprint]
	if !ok {
		return false, nil
	}
	f, exists := m.inspectorFindings[id]
	if !exists || f == nil {
		return false, nil
	}
	f.Status = status
	if status == "resolved" || status == "verified_fixed" || status == "ignored" {
		now := time.Now().UTC()
		f.ResolvedAt = &now
	} else {
		f.ResolvedAt = nil
	}
	return true, nil
}

func (m *MemoryStore) UpdateTelemetryIssueStatusByFingerprint(_ context.Context, fingerprint, status string) (bool, error) {
	fingerprint = strings.TrimSpace(fingerprint)
	if fingerprint == "" {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.telemetryByFingerprint[fingerprint]
	if !ok {
		return false, nil
	}
	it, exists := m.telemetryIssues[id]
	if !exists || it == nil {
		return false, nil
	}
	it.Status = status
	return true, nil
}

// ==================== PostgresStore Round 24 (v4.6.15) Implementations ====================

func (s *PostgresStore) ListPinnedUserStories(ctx context.Context, targetUID, viewerUID string) ([]models.UserStory, error) {
	viewerIsAdmin := s.isUserAdminPG(ctx, viewerUID)
	isOwnerOrAdmin := viewerUID != "" && (viewerUID == targetUID || viewerIsAdmin)
	rows, err := s.pool.Query(ctx, `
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
		LEFT JOIN story_views sv ON sv.story_id = s.story_id AND sv.viewer_uid = $2
		WHERE s.user_uid = $1 AND s.is_pinned = TRUE
		ORDER BY s.created_at DESC
		LIMIT 200
	`, targetUID, viewerUID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	candidates := make([]models.UserStory, 0)
	for rows.Next() {
		st, err := scanStoryRow(rows, now)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, st)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if isOwnerOrAdmin {
		return candidates, nil
	}
	out := s.filterVisibleStoriesPG(ctx, candidates, viewerUID, viewerIsAdmin)
	if out == nil {
		out = make([]models.UserStory, 0)
	}
	return out, nil
}

func (s *PostgresStore) UpdateGroupHistoryTTL(ctx context.Context, groupID string, ttlSec int) error {
	if ttlSec < 0 {
		ttlSec = 0
	}
	tag, err := s.pool.Exec(ctx, `UPDATE groups SET history_ttl_sec = $2 WHERE group_id = $1`, groupID, ttlSec)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) FindGroupVideoAvatarByStaticFileID(ctx context.Context, staticFileID string) (string, error) {
	staticFileID = strings.TrimSpace(staticFileID)
	if staticFileID == "" {
		return "", nil
	}
	escFID := escapeLikePattern(staticFileID)
	mediaURLEnd := "%/api/v1/media/" + escFID
	mediaURLSlash := "%/api/v1/media/" + escFID + "/%"
	mediaURLQuery := "%/api/v1/media/" + escFID + "?%"

	// 1. Single indexed query on groups (uses idx_groups_video_file_id) with exact file_id boundary (R25-SRV-05)
	var vFID string
	err := s.pool.QueryRow(ctx, `
		SELECT video_file_id
		FROM groups
		WHERE video_file_id <> ''
		  AND (video_file_id = $1 OR avatar_url LIKE $2 ESCAPE '\' OR avatar_url LIKE $3 ESCAPE '\' OR avatar_url LIKE $4 ESCAPE '\')
		LIMIT 1
	`, staticFileID, mediaURLEnd, mediaURLSlash, mediaURLQuery).Scan(&vFID)
	if err == nil && strings.TrimSpace(vFID) != "" {
		return strings.TrimSpace(vFID), nil
	}

	// 2. Single bounded LIMIT 1 lookup on historical chat_edit_photo system messages (msg_type = 13)
	like := "%" + escFID + "%"
	var payloadJSON string
	err = s.pool.QueryRow(ctx, `
		SELECT payload_json
		FROM message_audit_logs
		WHERE channel_type = 2
		  AND msg_type = $1
		  AND payload_json LIKE $2 ESCAPE '\'
		  AND payload_json LIKE '%video_file_id%'
		ORDER BY created_at DESC
		LIMIT 1
	`, models.MsgTypeService, like).Scan(&payloadJSON)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return extractGroupVideoAvatarFromServicePayload(payloadJSON, staticFileID), nil
}

func (s *PostgresStore) CountUnsyncedMediaStorageKeyRefs(ctx context.Context, storageKey, excludeFileID string) (int, error) {
	if storageKey == "" {
		return 0, nil
	}
	var cnt int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM media_files
		WHERE file_id <> $2
		  AND COALESCE(oss_synced, FALSE) = FALSE
		  AND (storage_key = $1 OR transcoded_key = $1 OR thumb_key = $1 OR preview_key = $1 OR poster_key = $1)
	`, storageKey, excludeFileID).Scan(&cnt)
	return cnt, err
}

func (s *PostgresStore) FindFirstMessageAfterDateForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, after time.Time) (*models.AuditMessage, error) {
	var m models.AuditMessage
	var err error
	if viewerUID == "" {
		err = s.pool.QueryRow(ctx, `
			SELECT m.message_id, m.channel_id, m.channel_type, m.topic_id, m.from_uid, m.msg_type, m.payload_json,
			       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
			       m.views_count, m.comment_count, m.link_preview_json, COALESCE(mi.tg_msg_id, 0), m.created_at
			FROM message_audit_logs m
			LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
			WHERE m.channel_id = $1 AND m.channel_type = $2 AND m.created_at >= $3
			  AND m.is_recalled = FALSE
			  AND (m.expires_at IS NULL OR m.expires_at > NOW())
			ORDER BY m.created_at ASC, m.message_id ASC
			LIMIT 1
		`, channelID, channelType, after).Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.TGMsgID, &m.CreatedAt)
	} else {
		wmCond := sqlClearWatermarkOrScreenshot("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = $4 AND cw.channel_id = m.channel_id), to_timestamp(0))", "$4")
		preHistCond := sqlPreHistoryVisibleCond("$4")
		err = s.pool.QueryRow(ctx, `
			SELECT m.message_id, m.channel_id, m.channel_type, m.topic_id, m.from_uid, m.msg_type, m.payload_json,
			       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
			       m.views_count, m.comment_count, m.link_preview_json, COALESCE(mi.tg_msg_id, 0), m.created_at
			FROM message_audit_logs m
			LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
			WHERE m.channel_id = $1 AND m.channel_type = $2 AND m.created_at >= $3
			  AND m.is_recalled = FALSE
			  AND (m.expires_at IS NULL OR m.expires_at > NOW())
			  AND `+wmCond+`
			  AND `+preHistCond+`
			  AND NOT EXISTS (
				SELECT 1 FROM user_hidden_messages uh
				WHERE uh.user_uid = $4 AND uh.channel_id = m.channel_id AND uh.message_id = m.message_id
			  )
			ORDER BY m.created_at ASC, m.message_id ASC
			LIMIT 1
		`, channelID, channelType, after, viewerUID).Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.TGMsgID, &m.CreatedAt)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &m, err
}

func (s *PostgresStore) RunSafeHousekeepingBatch(ctx context.Context, now time.Time, batchLimit int) (models.HousekeepingResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if batchLimit <= 0 {
		batchLimit = 500
	}
	var res models.HousekeepingResult

	tempExpCutoff := now.Add(-24 * time.Hour)
	tempUpdCutoff := now.Add(-48 * time.Hour)
	sessCutoff := now.Add(-30 * 24 * time.Hour)
	unconfCutoff := now.Add(-24 * time.Hour)
	auxCutoff := now.Add(-1 * time.Hour)
	wdCutoff := now.Add(-14 * 24 * time.Hour)

	// (a) Expired temporary auth keys ONLY (never touches permanent auth keys!)
	if tag, err := s.pool.Exec(ctx, `
		DELETE FROM mtproto_auth_keys
		WHERE auth_key_id IN (
			SELECT auth_key_id FROM mtproto_auth_keys
			WHERE is_temp = TRUE
			  AND (
				(expires_at IS NOT NULL AND expires_at < $1)
				OR (expires_at IS NULL AND updated_at < $2)
			  )
			LIMIT $3
		)
	`, tempExpCutoff, tempUpdCutoff, batchLimit); err == nil {
		res.PrunedTempAuthKeys = int(tag.RowsAffected())
	} else {
		return res, err
	}

	// (b) Revoked, >30-day inactive, >24h unconfirmed, or >1h idle auxiliary/historical-auxiliary user_sessions
	// (NEVER touches active confirmed primary sessions within 30 days; all cutoffs are Go-computed typed time.Time!)
	if tag, err := s.pool.Exec(ctx, `
		DELETE FROM user_sessions
		WHERE session_id IN (
			SELECT session_id FROM user_sessions
			WHERE revoked_at IS NOT NULL
			   OR last_active_at < $1
			   OR (COALESCE(unconfirmed, FALSE) = TRUE AND created_at < $2)
			   OR (
					(
						COALESCE(is_auxiliary, FALSE) = TRUE
						OR platform = 'MTProto-Aux'
						OR session_id LIKE 'mt\_dc\_%' ESCAPE '\'
						OR (device_name = 'FaDianBao Client' AND platform = 'MTProto')
					)
					AND last_active_at < $3
			   )
			LIMIT $4
		)
	`, sessCutoff, unconfCutoff, auxCutoff, batchLimit); err == nil {
		res.PrunedUserSessions = int(tag.RowsAffected())
	} else {
		return res, err
	}

	// (c) watchdog_runs older than 14 days
	if tag, err := s.pool.Exec(ctx, `
		DELETE FROM watchdog_runs
		WHERE id IN (
			SELECT id FROM watchdog_runs
			WHERE created_at < $1
			LIMIT $2
		)
	`, wdCutoff, batchLimit); err == nil {
		res.PrunedWatchdogRuns = int(tag.RowsAffected())
	} else {
		return res, err
	}

	return res, nil
}

func (s *PostgresStore) UpdateInspectorFindingStatusByFingerprint(ctx context.Context, fingerprint, status string) (bool, error) {
	fingerprint = strings.TrimSpace(fingerprint)
	if fingerprint == "" {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE inspector_findings
		SET status = $2,
		    resolved_at = CASE WHEN $2 IN ('resolved','verified_fixed','ignored') THEN NOW() ELSE NULL END
		WHERE fingerprint = $1
	`, fingerprint, status)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *PostgresStore) UpdateTelemetryIssueStatusByFingerprint(ctx context.Context, fingerprint, status string) (bool, error) {
	fingerprint = strings.TrimSpace(fingerprint)
	if fingerprint == "" {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE telemetry_issues
		SET status = $2
		WHERE fingerprint = $1
	`, fingerprint, status)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
