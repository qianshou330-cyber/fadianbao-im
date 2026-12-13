package store

import (
	"context"
	"fmt"
	"sort"

	"fadianbao/server/internal/models"
)

// ==================== MemoryStore Round 13 (v4.6.4) Implementations ====================

func (m *MemoryStore) ListUnsyncedMediaFiles(_ context.Context, limit int) ([]models.MediaFile, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.MediaFile, 0)
	for _, mf := range m.mediaFiles {
		if mf == nil || mf.OSSSynced {
			continue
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

func (m *MemoryStore) GetMediaOSSStats(_ context.Context) (models.MediaOSSStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var stats models.MediaOSSStats
	for _, mf := range m.mediaFiles {
		if mf == nil {
			continue
		}
		stats.TotalMedia++
		if mf.OSSSynced {
			stats.SyncedMedia++
		} else {
			stats.UnsyncedMedia++
		}
	}
	return stats, nil
}

func (m *MemoryStore) ClearChannelMarkedUnread(_ context.Context, userUID, channelID string, channelType uint8) error {
	if userUID == "" || channelID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := fmt.Sprintf("%s:%d:%s", userUID, channelType, channelID)
	if pref, ok := m.channelPrefs[k]; ok && pref.MarkedUnread {
		pref.MarkedUnread = false
		m.channelPrefs[k] = pref
	}
	return nil
}

// ==================== PostgresStore Round 13 (v4.6.4) Implementations ====================

func (s *PostgresStore) ListUnsyncedMediaFiles(ctx context.Context, limit int) ([]models.MediaFile, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, COALESCE(sha256,''), storage_key,
		       COALESCE(transcoded_key,''), COALESCE(thumb_key,''), COALESCE(preview_key,''), COALESCE(poster_key,''),
		       COALESCE(thumb_size_bytes,0), COALESCE(preview_size_bytes,0), COALESCE(poster_size_bytes,0),
		       COALESCE(oss_synced,FALSE), COALESCE(thumb_data_uri,''), COALESCE(width,0), COALESCE(height,0),
		       COALESCE(faststart_ready,FALSE), duration_ms, created_at
		FROM media_files
		WHERE COALESCE(oss_synced, FALSE) = FALSE
		ORDER BY created_at ASC
		LIMIT $1
	`, limit)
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

func (s *PostgresStore) GetMediaOSSStats(ctx context.Context) (models.MediaOSSStats, error) {
	var stats models.MediaOSSStats
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE COALESCE(oss_synced, FALSE) = TRUE),
		       COUNT(*) FILTER (WHERE COALESCE(oss_synced, FALSE) = FALSE)
		FROM media_files
	`).Scan(&stats.TotalMedia, &stats.SyncedMedia, &stats.UnsyncedMedia)
	return stats, err
}

func (s *PostgresStore) ClearChannelMarkedUnread(ctx context.Context, userUID, channelID string, channelType uint8) error {
	if userUID == "" || channelID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE user_channel_prefs
		SET marked_unread = FALSE, updated_at = NOW()
		WHERE user_uid = $1 AND channel_id = $2 AND channel_type = $3 AND marked_unread = TRUE
	`, userUID, channelID, int(channelType))
	return err
}
