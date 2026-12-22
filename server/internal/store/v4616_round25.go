package store

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fadianbao/server/internal/models"
)

// ==================== MemoryStore Round 25 (v4.6.16) Implementations ====================

func (m *MemoryStore) SoftRecallChannelHistory(_ context.Context, channelID string, channelType uint8, actorUID string, maxCreatedAt *time.Time) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var ids []string
	for _, msg := range m.messages {
		if msg == nil || msg.ChannelID != channelID || msg.ChannelType != channelType || msg.IsRecalled {
			continue
		}
		if maxCreatedAt != nil && !maxCreatedAt.IsZero() && msg.CreatedAt.After(*maxCreatedAt) {
			continue
		}
		msg.IsRecalled = true
		msg.RecalledBy = actorUID
		t := now
		msg.RecalledAt = &t
		ids = append(ids, msg.MessageID)
	}
	sort.Strings(ids)
	return ids, nil
}

func (m *MemoryStore) ClearChannelHistoryBefore(ctx context.Context, channelID string, channelType uint8, maxCreatedAt *time.Time) ([]string, error) {
	if maxCreatedAt == nil || maxCreatedAt.IsZero() {
		m.mu.RLock()
		var ids []string
		for _, msg := range m.messages {
			if msg != nil && msg.ChannelID == channelID && msg.ChannelType == channelType {
				ids = append(ids, msg.MessageID)
			}
		}
		m.mu.RUnlock()
		if err := m.ClearChannelHistory(ctx, channelID, channelType); err != nil {
			return nil, err
		}
		sort.Strings(ids)
		return ids, nil
	}
	m.mu.Lock()
	ck := memChannelKey(channelID, channelType)
	bucket := m.msgsByChannel[ck]
	kept := make([]*models.AuditMessage, 0, len(bucket))
	removed := make([]models.AuditMessage, 0)
	var ids []string
	for _, msg := range bucket {
		if msg == nil {
			continue
		}
		if msg.CreatedAt.After(*maxCreatedAt) {
			kept = append(kept, msg)
			continue
		}
		ids = append(ids, msg.MessageID)
		removed = append(removed, *msg)
		delete(m.messages, msg.MessageID)
	}
	if len(kept) == 0 {
		delete(m.msgsByChannel, ck)
	} else {
		m.msgsByChannel[ck] = kept
	}
	if len(removed) > 0 {
		m.finalizeMemoryDeletionsLocked(removed)
	}
	m.mu.Unlock()
	sort.Strings(ids)
	return ids, nil
}

func (m *MemoryStore) ListUnsyncedMediaFilesAfter(_ context.Context, afterCreatedAt time.Time, afterFileID string, limit int) ([]models.MediaFile, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.MediaFile, 0, limit)
	for _, mf := range m.mediaFiles {
		if mf == nil || mf.OSSSynced {
			continue
		}
		if !afterCreatedAt.IsZero() {
			if mf.CreatedAt.Before(afterCreatedAt) {
				continue
			}
			if mf.CreatedAt.Equal(afterCreatedAt) && mf.FileID <= afterFileID {
				continue
			}
		}
		out = append(out, *mf)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].FileID < out[j].FileID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) GetStoryViewer(_ context.Context, storyID, viewerUID string) (*models.StoryViewer, bool, error) {
	if storyID == "" || viewerUID == "" {
		return nil, false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	views := m.storyViews[storyID]
	if views == nil {
		return nil, false, nil
	}
	v, ok := views[viewerUID]
	if !ok {
		return nil, false, nil
	}
	cp := v
	return &cp, true, nil
}

func (m *MemoryStore) PredictGroupSuccessor(_ context.Context, groupID, ownerUID string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.groups[groupID]
	if !ok || g == nil {
		return "", ErrNotFound
	}
	remaining := make([]string, 0, len(g.MemberUIDs))
	for _, u := range g.MemberUIDs {
		if u != ownerUID {
			remaining = append(remaining, u)
		}
	}
	if len(remaining) == 0 {
		return "", nil
	}
	roles := m.groupMemberRoles[groupID]
	for _, cand := range remaining {
		if roles != nil && roles[cand] == "admin" {
			return cand, nil
		}
	}
	return remaining[0], nil
}

// ==================== PostgresStore Round 25 (v4.6.16) Implementations ====================

func (s *PostgresStore) SoftRecallChannelHistory(ctx context.Context, channelID string, channelType uint8, actorUID string, maxCreatedAt *time.Time) ([]string, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if maxCreatedAt != nil && !maxCreatedAt.IsZero() {
		rows, err = s.pool.Query(ctx, `
			UPDATE message_audit_logs
			SET is_recalled = TRUE, recalled_by = $3, recalled_at = NOW()
			WHERE channel_id = $1 AND channel_type = $2
			  AND is_recalled = FALSE
			  AND created_at <= $4
			RETURNING message_id
		`, channelID, channelType, actorUID, *maxCreatedAt)
	} else {
		rows, err = s.pool.Query(ctx, `
			UPDATE message_audit_logs
			SET is_recalled = TRUE, recalled_by = $3, recalled_at = NOW()
			WHERE channel_id = $1 AND channel_type = $2
			  AND is_recalled = FALSE
			RETURNING message_id
		`, channelID, channelType, actorUID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if sErr := rows.Scan(&id); sErr != nil {
			return nil, sErr
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *PostgresStore) ClearChannelHistoryBefore(ctx context.Context, channelID string, channelType uint8, maxCreatedAt *time.Time) ([]string, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if maxCreatedAt != nil && !maxCreatedAt.IsZero() {
		rows, err = s.pool.Query(ctx, `
			DELETE FROM message_audit_logs
			WHERE channel_id = $1 AND channel_type = $2 AND created_at <= $3
			RETURNING message_id, channel_id, channel_type, from_uid, msg_type, payload_json, created_at
		`, channelID, channelType, *maxCreatedAt)
	} else {
		rows, err = s.pool.Query(ctx, `
			DELETE FROM message_audit_logs
			WHERE channel_id = $1 AND channel_type = $2
			RETURNING message_id, channel_id, channel_type, from_uid, msg_type, payload_json, created_at
		`, channelID, channelType)
	}
	if err != nil {
		return nil, err
	}
	var removed []models.AuditMessage
	var ids []string
	for rows.Next() {
		var m models.AuditMessage
		if sErr := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON, &m.CreatedAt); sErr != nil {
			rows.Close()
			return nil, sErr
		}
		removed = append(removed, m)
		ids = append(ids, m.MessageID)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return nil, rErr
	}
	rows.Close()
	if len(removed) > 0 {
		s.cleanupDeletedMessages(ctx, removed)
	}
	return ids, nil
}

func (s *PostgresStore) ListUnsyncedMediaFilesAfter(ctx context.Context, afterCreatedAt time.Time, afterFileID string, limit int) ([]models.MediaFile, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	var (
		rows pgx.Rows
		err  error
	)
	if afterCreatedAt.IsZero() {
		rows, err = s.pool.Query(ctx, `
			SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, COALESCE(sha256,''), storage_key,
			       COALESCE(transcoded_key,''), COALESCE(thumb_key,''), COALESCE(preview_key,''), COALESCE(poster_key,''),
			       COALESCE(thumb_size_bytes,0), COALESCE(preview_size_bytes,0), COALESCE(poster_size_bytes,0),
			       COALESCE(oss_synced,FALSE), COALESCE(thumb_data_uri,''), COALESCE(width,0), COALESCE(height,0),
			       COALESCE(faststart_ready,FALSE), duration_ms, created_at
			FROM media_files
			WHERE COALESCE(oss_synced, FALSE) = FALSE
			ORDER BY created_at ASC, file_id ASC
			LIMIT $1
		`, limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, COALESCE(sha256,''), storage_key,
			       COALESCE(transcoded_key,''), COALESCE(thumb_key,''), COALESCE(preview_key,''), COALESCE(poster_key,''),
			       COALESCE(thumb_size_bytes,0), COALESCE(preview_size_bytes,0), COALESCE(poster_size_bytes,0),
			       COALESCE(oss_synced,FALSE), COALESCE(thumb_data_uri,''), COALESCE(width,0), COALESCE(height,0),
			       COALESCE(faststart_ready,FALSE), duration_ms, created_at
			FROM media_files
			WHERE COALESCE(oss_synced, FALSE) = FALSE
			  AND (created_at > $1 OR (created_at = $1 AND file_id > $2))
			ORDER BY created_at ASC, file_id ASC
			LIMIT $3
		`, afterCreatedAt, afterFileID, limit)
	}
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
			&mf.OSSSynced, &mf.ThumbDataURI, &mf.Width, &mf.Height,
			&mf.FastStartReady, &mf.DurationMS, &mf.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, mf)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetStoryViewer(ctx context.Context, storyID, viewerUID string) (*models.StoryViewer, bool, error) {
	if storyID == "" || viewerUID == "" {
		return nil, false, nil
	}
	var v models.StoryViewer
	err := s.pool.QueryRow(ctx, `
		SELECT sv.viewer_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''), sv.reaction, sv.viewed_at
		FROM story_views sv
		LEFT JOIN users u ON u.uid = sv.viewer_uid
		WHERE sv.story_id = $1 AND sv.viewer_uid = $2
		LIMIT 1
	`, storyID, viewerUID).Scan(&v.UID, &v.Username, &v.Nickname, &v.AvatarURL, &v.Reaction, &v.ViewedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &v, true, nil
}

func (s *PostgresStore) PredictGroupSuccessor(ctx context.Context, groupID, ownerUID string) (string, error) {
	var exists int
	if err := s.pool.QueryRow(ctx, `SELECT 1 FROM groups WHERE group_id = $1`, groupID).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	var successor string
	err := s.pool.QueryRow(ctx, `
		SELECT user_uid
		FROM group_members
		WHERE group_id = $1 AND user_uid <> $2
		ORDER BY CASE WHEN role = 'admin' THEN 0 ELSE 1 END ASC, joined_at ASC, user_uid ASC
		LIMIT 1
	`, groupID, ownerUID).Scan(&successor)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(successor), nil
}
