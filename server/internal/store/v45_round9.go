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

// isLegacy777000WatchdogPayload detects historical automated health/watchdog/telemetry/quota/triage
// alerts that were mistakenly sent to sys_777000 prior to v4.5.
func isLegacy777000WatchdogPayload(payloadJSON string) bool {
	if payloadJSON == "" {
		return false
	}
	low := strings.ToLower(payloadJSON)
	markers := []string{
		"健康巡检",
		"自愈告警",
		"巡检失败",
		"巡检告警",
		"故障告警",
		"探针异常",
		"协议探针",
		"看门狗",
		"watchdog",
		"telemetry",
		"daily-health-triage",
		"daily health",
		"小程序流量配额告警",
		"月流量配额已达上限",
		"月度流量已达上限",
		"websocket 中继月流量",
		"异常告警",
		"p0 告警",
		"p1 告警",
		"auto-watchdog",
	}
	for _, mk := range markers {
		if strings.Contains(low, mk) {
			return true
		}
	}
	return false
}

// ============================================================================
// MemoryStore v4.5 (Round 9) Implementations
// ============================================================================

func (m *MemoryStore) ConfirmSession(_ context.Context, uid, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || (uid != "" && s.UID != uid) {
		return ErrNotFound
	}
	now := time.Now()
	s.Unconfirmed = false
	s.ConfirmedAt = &now
	return nil
}

func (m *MemoryStore) GetSessionByID(_ context.Context, sessionID string) (*models.UserSession, error) {
	if sessionID == "" {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[sessionID]
	if !ok || s == nil {
		return nil, ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (m *MemoryStore) HasBoundMTProtoAuthKey(_ context.Context, uid string) (bool, error) {
	if uid == "" {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, k := range m.mtprotoAuthKeys {
		if k != nil && k.UserUID == uid {
			return true, nil
		}
	}
	return false, nil
}

func (m *MemoryStore) DeleteMTProtoKeysByPermID(_ context.Context, permAuthKeyID int64, ownerUID string) error {
	ownerUID = strings.TrimSpace(ownerUID)
	if permAuthKeyID == 0 || ownerUID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	permOwns := false
	if pk := m.mtprotoAuthKeys[permAuthKeyID]; pk != nil && pk.UserUID == ownerUID {
		permOwns = true
	}
	for kid, k := range m.mtprotoAuthKeys {
		if k == nil {
			continue
		}
		if kid == permAuthKeyID && k.UserUID == ownerUID {
			delete(m.mtprotoAuthKeys, kid)
			continue
		}
		if k.PermAuthKeyID == permAuthKeyID && (k.UserUID == ownerUID || (k.UserUID == "" && permOwns)) {
			delete(m.mtprotoAuthKeys, kid)
		}
	}
	return nil
}

func (m *MemoryStore) DeleteMTProtoKeysByUser(_ context.Context, userUID string) error {
	if userUID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	permIDs := make(map[int64]struct{})
	for kid, k := range m.mtprotoAuthKeys {
		if k != nil && k.UserUID == userUID {
			permIDs[kid] = struct{}{}
			if k.PermAuthKeyID != 0 {
				permIDs[k.PermAuthKeyID] = struct{}{}
			}
		}
	}
	for kid, k := range m.mtprotoAuthKeys {
		if k == nil {
			continue
		}
		if k.UserUID == userUID {
			delete(m.mtprotoAuthKeys, kid)
			continue
		}
		if _, match := permIDs[kid]; match {
			delete(m.mtprotoAuthKeys, kid)
			continue
		}
		if k.PermAuthKeyID != 0 {
			if _, match := permIDs[k.PermAuthKeyID]; match {
				delete(m.mtprotoAuthKeys, kid)
			}
		}
	}
	return nil
}

func (m *MemoryStore) DeleteOtherMTProtoKeysByUser(_ context.Context, userUID string, keepPermAuthKeyID int64) error {
	if userUID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for kid, k := range m.mtprotoAuthKeys {
		if k == nil || k.UserUID != userUID {
			continue
		}
		if keepPermAuthKeyID != 0 && (kid == keepPermAuthKeyID || k.PermAuthKeyID == keepPermAuthKeyID) {
			continue
		}
		delete(m.mtprotoAuthKeys, kid)
	}
	return nil
}

func (m *MemoryStore) AddGroupBan(_ context.Context, groupID, uid string) error {
	if groupID == "" || uid == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	if m.groupBannedUIDs == nil {
		m.groupBannedUIDs = make(map[string]map[string]struct{})
	}
	if m.groupBannedUIDs[groupID] == nil {
		m.groupBannedUIDs[groupID] = make(map[string]struct{})
	}
	m.groupBannedUIDs[groupID][uid] = struct{}{}
	g.BannedUIDs = sortedKeys(m.groupBannedUIDs[groupID])
	return nil
}

func (m *MemoryStore) RemoveGroupBan(_ context.Context, groupID, uid string) error {
	if groupID == "" || uid == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	if set := m.groupBannedUIDs[groupID]; set != nil {
		delete(set, uid)
		g.BannedUIDs = sortedKeys(set)
	}
	return nil
}

func (m *MemoryStore) IsGroupBanned(_ context.Context, groupID, uid string) bool {
	if groupID == "" || uid == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if set := m.groupBannedUIDs[groupID]; set != nil {
		_, banned := set[uid]
		return banned
	}
	return false
}

func sortedKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (m *MemoryStore) CreateAdminNotificationTask(_ context.Context, task *models.AdminNotificationTask) error {
	if task == nil {
		return errors.New("nil task")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = time.Now().UTC()
	}
	if task.DeliveryMode == "" {
		task.DeliveryMode = "service_777000"
	}
	if task.RecipientPreviewJSON == "" {
		task.RecipientPreviewJSON = "[]"
	}
	m.adminNotificationTasks = append(m.adminNotificationTasks, *task)
	return nil
}

func (m *MemoryStore) ListAdminNotificationTasks(_ context.Context, limit int) ([]models.AdminNotificationTask, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.AdminNotificationTask, len(m.adminNotificationTasks))
	copy(out, m.adminNotificationTasks)
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) PurgeLegacy777000WatchdogMessages(_ context.Context) ([]models.AuditMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var purged []models.AuditMessage
	for id, msg := range m.messages {
		if msg == nil || msg.FromUID != models.SystemServiceUID {
			continue
		}
		if isLegacy777000WatchdogPayload(msg.PayloadJSON) {
			purged = append(purged, *msg)
			delete(m.messages, id)
		}
	}
	m.finalizeMemoryDeletionsLocked(purged)
	return purged, nil
}

func (m *MemoryStore) HardDeleteAuditMessage(_ context.Context, messageID string) (*models.AuditMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[messageID]
	if !ok || msg == nil {
		return nil, ErrNotFound
	}
	deleted := []models.AuditMessage{*msg}
	delete(m.messages, messageID)
	m.finalizeMemoryDeletionsLocked(deleted)
	return &deleted[0], nil
}

func (m *MemoryStore) ListMediaFilesForBackfill(_ context.Context, limit int) ([]models.MediaFile, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []models.MediaFile
	for _, mf := range m.mediaFiles {
		if mf == nil {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(mf.Kind))
		mime := strings.ToLower(strings.TrimSpace(mf.MimeType))
		needsImg := (k == "image" || k == "avatar" || strings.HasPrefix(mime, "image/")) &&
			(mf.ThumbKey == "" || mf.PreviewKey == "" || mf.ThumbDataURI == "" || mf.Width <= 0 || mf.Height <= 0)
		needsVid := (k == "video" || strings.HasPrefix(mime, "video/")) &&
			(mf.PosterKey == "" || mf.Width <= 0 || mf.Height <= 0 || !mf.FastStartReady)
		if needsImg || needsVid {
			out = append(out, *mf)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) UpdateMediaFileMetadata(_ context.Context, mf *models.MediaFile) error {
	if mf == nil || mf.FileID == "" {
		return ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.mediaFiles[mf.FileID]
	if !ok || existing == nil {
		return ErrNotFound
	}
	if mf.MimeType != "" {
		existing.MimeType = mf.MimeType
	}
	if mf.SizeBytes > 0 {
		existing.SizeBytes = mf.SizeBytes
	}
	if mf.SHA256 != "" {
		existing.SHA256 = mf.SHA256
	}
	keyChanged := false
	if mf.StorageKey != "" && mf.StorageKey != existing.StorageKey {
		existing.StorageKey = mf.StorageKey
		keyChanged = true
	}
	if mf.TranscodedKey != "" && mf.TranscodedKey != existing.TranscodedKey {
		existing.TranscodedKey = mf.TranscodedKey
		keyChanged = true
	}
	if mf.ThumbKey != "" && mf.ThumbKey != existing.ThumbKey {
		existing.ThumbKey = mf.ThumbKey
		keyChanged = true
	}
	if mf.PreviewKey != "" && mf.PreviewKey != existing.PreviewKey {
		existing.PreviewKey = mf.PreviewKey
		keyChanged = true
	}
	if mf.PosterKey != "" && mf.PosterKey != existing.PosterKey {
		existing.PosterKey = mf.PosterKey
		keyChanged = true
	}
	if mf.ThumbSizeBytes > 0 {
		existing.ThumbSizeBytes = mf.ThumbSizeBytes
	}
	if mf.PreviewSizeBytes > 0 {
		existing.PreviewSizeBytes = mf.PreviewSizeBytes
	}
	if mf.PosterSizeBytes > 0 {
		existing.PosterSizeBytes = mf.PosterSizeBytes
	}
	if keyChanged {
		existing.OSSSynced = false
		existing.LocalEvicted = false
	} else if mf.OSSSynced {
		existing.OSSSynced = true
	}
	if mf.ThumbDataURI != "" {
		existing.ThumbDataURI = mf.ThumbDataURI
	}
	if mf.Width > 0 {
		existing.Width = mf.Width
	}
	if mf.Height > 0 {
		existing.Height = mf.Height
	}
	if mf.DurationMS > 0 {
		existing.DurationMS = mf.DurationMS
	}
	if mf.FastStartReady {
		existing.FastStartReady = true
	}
	return nil
}

// ============================================================================
// PostgresStore v4.5 (Round 9) Implementations
// ============================================================================

func (s *PostgresStore) ConfirmSession(ctx context.Context, uid, sessionID string) error {
	var err error
	if uid != "" {
		_, err = s.pool.Exec(ctx, `
			UPDATE user_sessions SET unconfirmed = FALSE, confirmed_at = NOW()
			WHERE session_id = $1 AND uid = $2
		`, sessionID, uid)
	} else {
		_, err = s.pool.Exec(ctx, `
			UPDATE user_sessions SET unconfirmed = FALSE, confirmed_at = NOW()
			WHERE session_id = $1
		`, sessionID)
	}
	return err
}

func (s *PostgresStore) GetSessionByID(ctx context.Context, sessionID string) (*models.UserSession, error) {
	if sessionID == "" {
		return nil, ErrNotFound
	}
	var item models.UserSession
	err := s.pool.QueryRow(ctx, `
		SELECT session_id, uid, device_name, platform, COALESCE(system_version, ''), COALESCE(app_version, ''), ip_addr, user_agent,
		       COALESCE(perm_auth_key_id, 0), COALESCE(is_auxiliary, FALSE), COALESCE(unconfirmed, FALSE), confirmed_at, created_at, last_active_at, revoked_at
		FROM user_sessions WHERE session_id = $1
	`, sessionID).Scan(
		&item.SessionID, &item.UID, &item.DeviceName, &item.Platform, &item.SystemVersion, &item.AppVersion,
		&item.IPAddr, &item.UserAgent, &item.PermAuthKeyID, &item.IsAuxiliary, &item.Unconfirmed, &item.ConfirmedAt,
		&item.CreatedAt, &item.LastActiveAt, &item.RevokedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *PostgresStore) HasBoundMTProtoAuthKey(ctx context.Context, uid string) (bool, error) {
	if uid == "" {
		return false, nil
	}
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM mtproto_auth_keys WHERE user_uid = $1 LIMIT 1)
	`, uid).Scan(&exists)
	return exists, err
}

func (s *PostgresStore) DeleteMTProtoKeysByPermID(ctx context.Context, permAuthKeyID int64, ownerUID string) error {
	ownerUID = strings.TrimSpace(ownerUID)
	if permAuthKeyID == 0 || ownerUID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM mtproto_auth_keys
		WHERE (auth_key_id = $1 AND user_uid = $2)
		   OR (perm_auth_key_id = $1 AND (
		       user_uid = $2
		       OR (user_uid = '' AND EXISTS (SELECT 1 FROM mtproto_auth_keys p WHERE p.auth_key_id = $1 AND p.user_uid = $2))
		   ))
	`, permAuthKeyID, ownerUID)
	return err
}

func (s *PostgresStore) DeleteMTProtoKeysByUser(ctx context.Context, userUID string) error {
	if userUID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM mtproto_auth_keys
		WHERE user_uid = $1
		   OR perm_auth_key_id IN (SELECT auth_key_id FROM mtproto_auth_keys WHERE user_uid = $1)
	`, userUID)
	return err
}

func (s *PostgresStore) DeleteOtherMTProtoKeysByUser(ctx context.Context, userUID string, keepPermAuthKeyID int64) error {
	if userUID == "" {
		return nil
	}
	if keepPermAuthKeyID == 0 {
		return s.DeleteMTProtoKeysByUser(ctx, userUID)
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM mtproto_auth_keys
		WHERE user_uid = $1
		  AND auth_key_id <> $2
		  AND perm_auth_key_id <> $2
	`, userUID, keepPermAuthKeyID)
	return err
}

func decodeBannedUIDsJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var list []string
	if json.Unmarshal([]byte(raw), &list) != nil {
		return nil
	}
	return list
}

func (s *PostgresStore) AddGroupBan(ctx context.Context, groupID, uid string) error {
	if groupID == "" || uid == "" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var raw string
	err = tx.QueryRow(ctx, `SELECT COALESCE(banned_uids_json, '[]') FROM groups WHERE group_id = $1 FOR UPDATE`, groupID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	set := make(map[string]struct{})
	for _, u := range decodeBannedUIDsJSON(raw) {
		set[u] = struct{}{}
	}
	set[uid] = struct{}{}
	encoded, _ := json.Marshal(sortedKeys(set))
	if _, err = tx.Exec(ctx, `UPDATE groups SET banned_uids_json = $2 WHERE group_id = $1`, groupID, string(encoded)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) RemoveGroupBan(ctx context.Context, groupID, uid string) error {
	if groupID == "" || uid == "" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var raw string
	err = tx.QueryRow(ctx, `SELECT COALESCE(banned_uids_json, '[]') FROM groups WHERE group_id = $1 FOR UPDATE`, groupID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	set := make(map[string]struct{})
	for _, u := range decodeBannedUIDsJSON(raw) {
		if u != uid {
			set[u] = struct{}{}
		}
	}
	list := sortedKeys(set)
	if list == nil {
		list = []string{}
	}
	encoded, _ := json.Marshal(list)
	if _, err = tx.Exec(ctx, `UPDATE groups SET banned_uids_json = $2 WHERE group_id = $1`, groupID, string(encoded)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) IsGroupBanned(ctx context.Context, groupID, uid string) bool {
	if groupID == "" || uid == "" {
		return false
	}
	var raw string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(banned_uids_json, '[]') FROM groups WHERE group_id = $1`, groupID).Scan(&raw); err != nil {
		return false
	}
	for _, u := range decodeBannedUIDsJSON(raw) {
		if u == uid {
			return true
		}
	}
	return false
}

func (s *PostgresStore) CreateAdminNotificationTask(ctx context.Context, task *models.AdminNotificationTask) error {
	if task == nil {
		return errors.New("nil task")
	}
	if task.DeliveryMode == "" {
		task.DeliveryMode = "service_777000"
	}
	if task.RecipientPreviewJSON == "" {
		task.RecipientPreviewJSON = "[]"
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO admin_notification_tasks
		    (id, admin_uid, admin_username, target_mode, keyword, remark_only, delivery_mode, title, body, show_banner, matched_count, sent_count, failed_count, recipient_preview_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		RETURNING created_at
	`, task.ID, task.AdminUID, task.AdminUsername, task.TargetMode, task.Keyword, task.RemarkOnly,
		task.DeliveryMode, task.Title, task.Body, task.ShowBanner, task.MatchedCount, task.SentCount,
		task.FailedCount, task.RecipientPreviewJSON).Scan(&task.CreatedAt)
}

func (s *PostgresStore) ListAdminNotificationTasks(ctx context.Context, limit int) ([]models.AdminNotificationTask, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, admin_uid, admin_username, target_mode, keyword, remark_only, delivery_mode,
		       title, body, show_banner, matched_count, sent_count, failed_count, recipient_preview_json, created_at
		FROM admin_notification_tasks
		ORDER BY created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AdminNotificationTask, 0)
	for rows.Next() {
		var t models.AdminNotificationTask
		if err := rows.Scan(
			&t.ID, &t.AdminUID, &t.AdminUsername, &t.TargetMode, &t.Keyword, &t.RemarkOnly, &t.DeliveryMode,
			&t.Title, &t.Body, &t.ShowBanner, &t.MatchedCount, &t.SentCount, &t.FailedCount,
			&t.RecipientPreviewJSON, &t.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *PostgresStore) PurgeLegacy777000WatchdogMessages(ctx context.Context) ([]models.AuditMessage, error) {
	// Capture (message_id, channel_id, channel_type, tg_msg_id) BEFORE deleting mtproto_msg_ids!
	rows, err := s.pool.Query(ctx, `
		SELECT m.message_id, m.channel_id, m.channel_type, m.from_uid, m.msg_type, m.payload_json, m.created_at,
		       COALESCE(mm.tg_msg_id, 0)
		FROM message_audit_logs m
		LEFT JOIN mtproto_msg_ids mm ON mm.message_id = m.message_id
		WHERE m.from_uid = $1
		ORDER BY m.created_at ASC
	`, models.SystemServiceUID)
	if err != nil {
		return nil, err
	}
	var matched []models.AuditMessage
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON, &m.CreatedAt, &m.TGMsgID); err != nil {
			rows.Close()
			return nil, err
		}
		if isLegacy777000WatchdogPayload(m.PayloadJSON) {
			matched = append(matched, m)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(matched) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(matched))
	for _, m := range matched {
		ids = append(ids, m.MessageID)
	}
	_, _ = s.pool.Exec(ctx, `DELETE FROM message_audit_logs WHERE message_id = ANY($1)`, ids)
	s.cleanupDeletedMessages(ctx, matched)
	return matched, nil
}

func (s *PostgresStore) HardDeleteAuditMessage(ctx context.Context, messageID string) (*models.AuditMessage, error) {
	var m models.AuditMessage
	err := s.pool.QueryRow(ctx, `
		SELECT m.message_id, m.channel_id, m.channel_type, m.from_uid, m.msg_type, m.payload_json, m.created_at,
		       COALESCE(mm.tg_msg_id, 0)
		FROM message_audit_logs m
		LEFT JOIN mtproto_msg_ids mm ON mm.message_id = m.message_id
		WHERE m.message_id = $1
	`, messageID).Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON, &m.CreatedAt, &m.TGMsgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_, err = s.pool.Exec(ctx, `DELETE FROM message_audit_logs WHERE message_id = $1`, messageID)
	if err != nil {
		return nil, err
	}
	batch := []models.AuditMessage{m}
	s.cleanupDeletedMessages(ctx, batch)
	return &batch[0], nil
}

func (s *PostgresStore) ListMediaFilesForBackfill(ctx context.Context, limit int) ([]models.MediaFile, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, COALESCE(sha256, ''), storage_key,
		       COALESCE(transcoded_key, ''), COALESCE(thumb_key, ''), COALESCE(preview_key, ''), COALESCE(poster_key, ''),
		       COALESCE(thumb_size_bytes, 0), COALESCE(preview_size_bytes, 0), COALESCE(poster_size_bytes, 0),
		       COALESCE(oss_synced, FALSE), COALESCE(thumb_data_uri, ''),
		       width, height, duration_ms, COALESCE(faststart_ready, FALSE), created_at
		FROM media_files
		WHERE ((kind IN ('image', 'avatar') OR mime_type LIKE 'image/%')
		       AND (COALESCE(thumb_key, '') = '' OR COALESCE(preview_key, '') = '' OR COALESCE(thumb_data_uri, '') = '' OR width <= 0 OR height <= 0 OR COALESCE(thumb_size_bytes, 0) <= 0))
		   OR ((kind = 'video' OR mime_type LIKE 'video/%')
		       AND (COALESCE(poster_key, '') = '' OR width <= 0 OR height <= 0 OR COALESCE(faststart_ready, FALSE) = FALSE OR COALESCE(poster_size_bytes, 0) <= 0))
		ORDER BY created_at ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.MediaFile, 0)
	for rows.Next() {
		var mf models.MediaFile
		if err := rows.Scan(
			&mf.FileID, &mf.UploaderUID, &mf.Kind, &mf.FileName, &mf.MimeType, &mf.SizeBytes, &mf.SHA256, &mf.StorageKey,
			&mf.TranscodedKey, &mf.ThumbKey, &mf.PreviewKey, &mf.PosterKey,
			&mf.ThumbSizeBytes, &mf.PreviewSizeBytes, &mf.PosterSizeBytes,
			&mf.OSSSynced, &mf.ThumbDataURI,
			&mf.Width, &mf.Height, &mf.DurationMS, &mf.FastStartReady, &mf.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, mf)
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpdateMediaFileMetadata(ctx context.Context, mf *models.MediaFile) error {
	if mf == nil || mf.FileID == "" {
		return ErrNotFound
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE media_files
		SET mime_type = CASE WHEN $2 <> '' THEN $2 ELSE mime_type END,
		    size_bytes = CASE WHEN $3 > 0 THEN $3 ELSE size_bytes END,
		    sha256 = CASE WHEN $4 <> '' THEN $4 ELSE sha256 END,
		    storage_key = CASE WHEN $5 <> '' THEN $5 ELSE storage_key END,
		    transcoded_key = CASE WHEN $6 <> '' THEN $6 ELSE transcoded_key END,
		    thumb_key = CASE WHEN $7 <> '' THEN $7 ELSE thumb_key END,
		    preview_key = CASE WHEN $8 <> '' THEN $8 ELSE preview_key END,
		    poster_key = CASE WHEN $9 <> '' THEN $9 ELSE poster_key END,
		    thumb_data_uri = CASE WHEN $10 <> '' THEN $10 ELSE thumb_data_uri END,
		    width = CASE WHEN $11 > 0 THEN $11 ELSE width END,
		    height = CASE WHEN $12 > 0 THEN $12 ELSE height END,
		    duration_ms = CASE WHEN $13 > 0 THEN $13 ELSE duration_ms END,
		    faststart_ready = faststart_ready OR $14,
		    oss_synced = CASE
		        WHEN ($5 <> '' AND $5 <> COALESCE(storage_key, ''))
		          OR ($6 <> '' AND $6 <> COALESCE(transcoded_key, ''))
		          OR ($7 <> '' AND $7 <> COALESCE(thumb_key, ''))
		          OR ($8 <> '' AND $8 <> COALESCE(preview_key, ''))
		          OR ($9 <> '' AND $9 <> COALESCE(poster_key, ''))
		        THEN FALSE
		        ELSE (oss_synced OR $15)
		    END,
		    local_evicted = CASE
		        WHEN ($5 <> '' AND $5 <> COALESCE(storage_key, ''))
		          OR ($6 <> '' AND $6 <> COALESCE(transcoded_key, ''))
		          OR ($7 <> '' AND $7 <> COALESCE(thumb_key, ''))
		          OR ($8 <> '' AND $8 <> COALESCE(preview_key, ''))
		          OR ($9 <> '' AND $9 <> COALESCE(poster_key, ''))
		        THEN FALSE
		        ELSE local_evicted
		    END,
		    thumb_size_bytes = CASE WHEN $16 > 0 THEN $16 ELSE thumb_size_bytes END,
		    preview_size_bytes = CASE WHEN $17 > 0 THEN $17 ELSE preview_size_bytes END,
		    poster_size_bytes = CASE WHEN $18 > 0 THEN $18 ELSE poster_size_bytes END
		WHERE file_id = $1
	`, mf.FileID, mf.MimeType, mf.SizeBytes, mf.SHA256, mf.StorageKey, mf.TranscodedKey,
		mf.ThumbKey, mf.PreviewKey, mf.PosterKey, mf.ThumbDataURI,
		mf.Width, mf.Height, mf.DurationMS, mf.FastStartReady, mf.OSSSynced,
		mf.ThumbSizeBytes, mf.PreviewSizeBytes, mf.PosterSizeBytes)
	return err
}
