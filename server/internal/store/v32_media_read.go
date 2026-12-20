package store

import (
	"context"
	"errors"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

// --- MemoryStore v3.2.0: Media Dedup & Channel Read Watermarks ---

func (m *MemoryStore) GetMediaFileBySHA256(_ context.Context, sha256 string) (*models.MediaFile, error) {
	if sha256 == "" {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if fid, ok := m.mediaBySHA256[sha256]; ok {
		if mf, ok2 := m.mediaFiles[fid]; ok2 {
			cp := *mf
			return &cp, nil
		}
	}
	for _, mf := range m.mediaFiles {
		if mf.SHA256 == sha256 {
			cp := *mf
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) FindSyncedMediaByUploaderSHA256(_ context.Context, uploaderUID, sha256 string, sizeBytes int64) (*models.MediaFile, error) {
	if uploaderUID == "" || sha256 == "" || sizeBytes <= 0 {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var best *models.MediaFile
	for _, mf := range m.mediaFiles {
		if mf == nil || !mf.OSSSynced {
			continue
		}
		if mf.UploaderUID != uploaderUID || mf.SHA256 != sha256 || mf.SizeBytes != sizeBytes {
			continue
		}
		if best == nil || mf.CreatedAt.After(best.CreatedAt) {
			best = mf
		}
	}
	if best == nil {
		return nil, ErrNotFound
	}
	cp := *best
	return &cp, nil
}

func (m *MemoryStore) UpsertChannelReadState(_ context.Context, channelKey string, channelType uint8, readerUID, msgID string, msgTS time.Time, msgSenderUID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.channelReadStates == nil {
		m.channelReadStates = make(map[string]map[string]models.ChannelReadState)
	}
	chMap := m.channelReadStates[channelKey]
	if chMap == nil {
		chMap = make(map[string]models.ChannelReadState)
		m.channelReadStates[channelKey] = chMap
	}

	// Track whether another non-sender participant already read >= msgTS
	// (guarantees sender ALWAYS sees ✓ -> ✓✓ on 1st reader while preventing 10k-member storms!)
	var prevNonSenderTS time.Time
	for uid, st := range chMap {
		if uid == readerUID || (msgSenderUID != "" && uid == msgSenderUID) {
			continue
		}
		if st.LastReadMsgTS.After(prevNonSenderTS) {
			prevNonSenderTS = st.LastReadMsgTS
		}
	}

	prevSelf, hasSelf := chMap[readerUID]
	if hasSelf && prevSelf.LastReadMsgTS.After(msgTS) {
		return false, nil
	}
	if hasSelf && prevSelf.LastReadMsgTS.Equal(msgTS) && prevSelf.LastReadMsgID == msgID {
		return false, nil
	}

	chMap[readerUID] = models.ChannelReadState{
		ChannelKey:    channelKey,
		ChannelType:   channelType,
		UserUID:       readerUID,
		LastReadMsgID: msgID,
		LastReadMsgTS: msgTS,
		UpdatedAt:     time.Now(),
	}

	// For 1v1 chats, notify peer whenever reader's watermark advances.
	if channelType == models.ChannelTypePerson {
		return true, nil
	}
	// For mega-groups: sender reading own message never flips ✓✓; only 1st non-sender broadcasts!
	if msgSenderUID != "" && readerUID == msgSenderUID {
		return false, nil
	}
	advanced := prevNonSenderTS.IsZero() || msgTS.After(prevNonSenderTS)
	return advanced, nil
}

func (m *MemoryStore) GetChannelLatestMessage(_ context.Context, channelKey string, channelType uint8) (*models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket := m.msgsByChannel[memChannelKey(channelKey, channelType)]
	if len(bucket) == 0 {
		return nil, ErrNotFound
	}
	cp := *bucket[len(bucket)-1]
	return &cp, nil
}

func (m *MemoryStore) GetMessageByID(_ context.Context, messageID string) (*models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	msg, ok := m.messages[messageID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *msg
	return &cp, nil
}

// enrichMemoryDialogReadStateLocked fills LastReadOutboxMsgID, LastReadInboxMsgID & UnreadCount (caller holds m.mu.RLock).
func (m *MemoryStore) enrichMemoryDialogReadStateLocked(d *models.DialogSummary, auditKey, userUID string, bucket []*models.AuditMessage) {
	chStates := m.channelReadStates[auditKey]
	var myTS time.Time
	if d.LastMessage != nil && d.LastMessage.TGMsgID == 0 {
		d.LastMessage.TGMsgID = m.mtprotoMsgGoToTG[d.LastMessage.MessageID]
	}
	if selfSt, ok := chStates[userUID]; ok {
		d.LastReadInboxMsgID = selfSt.LastReadMsgID
		d.LastReadInboxTGMsgID = m.mtprotoMsgGoToTG[selfSt.LastReadMsgID]
		ts := selfSt.LastReadMsgTS
		d.LastReadInboxMsgAt = &ts
		myTS = selfSt.LastReadMsgTS
	}
	// Highest read watermark among all OTHER participants (1v1 peer OR any group member)
	var peerBest models.ChannelReadState
	var hasPeer bool
	for uid, st := range chStates {
		if uid == userUID {
			continue
		}
		if !hasPeer || st.LastReadMsgTS.After(peerBest.LastReadMsgTS) {
			peerBest = st
			hasPeer = true
		}
	}
	if hasPeer {
		d.LastReadOutboxMsgID = peerBest.LastReadMsgID
		d.LastReadOutboxTGMsgID = m.mtprotoMsgGoToTG[peerBest.LastReadMsgID]
		ts := peerBest.LastReadMsgTS
		d.LastReadOutboxMsgAt = &ts
	}
	// Count unread incoming messages (bounded scan from newest backwards, max 100)
	unread := 0
	for i := len(bucket) - 1; i >= 0 && unread < 100; i-- {
		msg := bucket[i]
		if !myTS.IsZero() && !msg.CreatedAt.After(myTS) {
			break
		}
		if msg.FromUID != userUID {
			unread++
		}
	}
	d.UnreadCount = unread
}

// --- PostgresStore v3.2.0: Media Dedup & Channel Read Watermarks ---

func (s *PostgresStore) GetMediaFileBySHA256(ctx context.Context, sha256 string) (*models.MediaFile, error) {
	if sha256 == "" {
		return nil, ErrNotFound
	}
	var mf models.MediaFile
	err := s.pool.QueryRow(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, sha256, storage_key,
		       COALESCE(transcoded_key,''), COALESCE(thumb_key,''), COALESCE(preview_key,''), COALESCE(poster_key,''),
		       COALESCE(thumb_size_bytes,0), COALESCE(preview_size_bytes,0), COALESCE(poster_size_bytes,0),
		       COALESCE(oss_synced,FALSE),
		       COALESCE(thumb_data_uri,''), COALESCE(width,0), COALESCE(height,0), COALESCE(faststart_ready,FALSE),
		       duration_ms, created_at
		FROM media_files WHERE sha256 = $1
		ORDER BY created_at DESC LIMIT 1
	`, sha256).Scan(
		&mf.FileID, &mf.UploaderUID, &mf.Kind, &mf.FileName, &mf.MimeType, &mf.SizeBytes, &mf.SHA256, &mf.StorageKey,
		&mf.TranscodedKey, &mf.ThumbKey, &mf.PreviewKey, &mf.PosterKey,
		&mf.ThumbSizeBytes, &mf.PreviewSizeBytes, &mf.PosterSizeBytes,
		&mf.OSSSynced,
		&mf.ThumbDataURI, &mf.Width, &mf.Height, &mf.FastStartReady,
		&mf.DurationMS, &mf.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &mf, err
}

func (s *PostgresStore) FindSyncedMediaByUploaderSHA256(ctx context.Context, uploaderUID, sha256 string, sizeBytes int64) (*models.MediaFile, error) {
	if uploaderUID == "" || sha256 == "" || sizeBytes <= 0 {
		return nil, ErrNotFound
	}
	var mf models.MediaFile
	err := s.pool.QueryRow(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, sha256, storage_key,
		       COALESCE(transcoded_key,''), COALESCE(thumb_key,''), COALESCE(preview_key,''), COALESCE(poster_key,''),
		       COALESCE(thumb_size_bytes,0), COALESCE(preview_size_bytes,0), COALESCE(poster_size_bytes,0),
		       COALESCE(oss_synced,FALSE), COALESCE(local_evicted,FALSE),
		       COALESCE(thumb_data_uri,''), COALESCE(width,0), COALESCE(height,0), COALESCE(faststart_ready,FALSE),
		       duration_ms, created_at
		FROM media_files
		WHERE sha256 = $1 AND uploader_uid = $2 AND size_bytes = $3 AND COALESCE(oss_synced,FALSE) = TRUE
		ORDER BY created_at DESC LIMIT 1
	`, sha256, uploaderUID, sizeBytes).Scan(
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

func (s *PostgresStore) UpsertChannelReadState(ctx context.Context, channelKey string, channelType uint8, readerUID, msgID string, msgTS time.Time, msgSenderUID string) (bool, error) {
	// Check previous highest non-sender peer watermark before upserting (single index seek on idx_channel_read_states_ch_ts!)
	var prevPeerTS *time.Time
	var prevPeerID *string
	if channelType == models.ChannelTypeGroup && (msgSenderUID == "" || readerUID != msgSenderUID) {
		_ = s.pool.QueryRow(ctx, `
			SELECT last_read_msg_id, last_read_msg_ts
			FROM channel_read_states
			WHERE channel_key = $1 AND user_uid <> $2 AND ($3 = '' OR user_uid <> $3)
			ORDER BY last_read_msg_ts DESC LIMIT 1
		`, channelKey, readerUID, msgSenderUID).Scan(&prevPeerID, &prevPeerTS)
	}

	var prevSelfTS *time.Time
	var prevSelfID *string
	_ = s.pool.QueryRow(ctx, `
		SELECT last_read_msg_id, last_read_msg_ts
		FROM channel_read_states
		WHERE channel_key = $1 AND user_uid = $2
	`, channelKey, readerUID).Scan(&prevSelfID, &prevSelfTS)

	if prevSelfTS != nil && (prevSelfTS.After(msgTS) || (prevSelfTS.Equal(msgTS) && prevSelfID != nil && *prevSelfID == msgID)) {
		return false, nil
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO channel_read_states (channel_key, channel_type, user_uid, last_read_msg_id, last_read_msg_ts, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (channel_key, user_uid) DO UPDATE SET
			last_read_msg_id = CASE WHEN EXCLUDED.last_read_msg_ts >= channel_read_states.last_read_msg_ts THEN EXCLUDED.last_read_msg_id ELSE channel_read_states.last_read_msg_id END,
			last_read_msg_ts = GREATEST(channel_read_states.last_read_msg_ts, EXCLUDED.last_read_msg_ts),
			updated_at = NOW()
	`, channelKey, int(channelType), readerUID, msgID, msgTS)
	if err != nil {
		return false, err
	}

	if channelType == models.ChannelTypePerson {
		return true, nil
	}
	if msgSenderUID != "" && readerUID == msgSenderUID {
		return false, nil
	}
	if prevPeerTS == nil || msgTS.After(*prevPeerTS) {
		return true, nil
	}
	return false, nil
}

func (s *PostgresStore) GetChannelLatestMessage(ctx context.Context, channelKey string, channelType uint8) (*models.AuditMessage, error) {
	var msg models.AuditMessage
	err := s.pool.QueryRow(ctx, `
		SELECT message_id, channel_id, channel_type, COALESCE(topic_id,''), from_uid, msg_type, payload_json,
		       is_edited, is_recalled, created_at
		FROM message_audit_logs
		WHERE channel_id = $1 AND channel_type = $2
		ORDER BY created_at DESC, message_id DESC
		LIMIT 1
	`, channelKey, int(channelType)).Scan(
		&msg.MessageID, &msg.ChannelID, &msg.ChannelType, &msg.TopicID, &msg.FromUID, &msg.MsgType, &msg.PayloadJSON,
		&msg.IsEdited, &msg.IsRecalled, &msg.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &msg, err
}

func (s *PostgresStore) GetMessageByID(ctx context.Context, messageID string) (*models.AuditMessage, error) {
	var msg models.AuditMessage
	err := s.pool.QueryRow(ctx, `
		SELECT a.message_id, a.channel_id, a.channel_type, COALESCE(a.topic_id,''), a.from_uid, a.msg_type, a.payload_json,
		       a.is_edited, COALESCE(a.edit_history_json,''), a.is_recalled,
		       COALESCE(a.views_count,0), COALESCE(a.comment_count,0), COALESCE(m.tg_msg_id, 0), a.created_at
		FROM message_audit_logs a
		LEFT JOIN mtproto_msg_ids m ON m.message_id = a.message_id
		WHERE a.message_id = $1
	`, messageID).Scan(
		&msg.MessageID, &msg.ChannelID, &msg.ChannelType, &msg.TopicID, &msg.FromUID, &msg.MsgType, &msg.PayloadJSON,
		&msg.IsEdited, &msg.EditHistoryJSON, &msg.IsRecalled,
		&msg.ViewsCount, &msg.CommentCount, &msg.TGMsgID, &msg.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &msg, err
}

func (m *MemoryStore) GetChannelReadStates(_ context.Context, channelKey string, _ uint8) (map[string]models.ChannelReadState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	src := m.channelReadStates[channelKey]
	out := make(map[string]models.ChannelReadState, len(src))
	for uid, st := range src {
		out[uid] = st
	}
	return out, nil
}

func (s *PostgresStore) GetChannelReadStates(ctx context.Context, channelKey string, _ uint8) (map[string]models.ChannelReadState, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT channel_key, channel_type, user_uid, last_read_msg_id, last_read_msg_ts, updated_at
		FROM channel_read_states
		WHERE channel_key = $1
	`, channelKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]models.ChannelReadState)
	for rows.Next() {
		var st models.ChannelReadState
		var ct int
		if err := rows.Scan(&st.ChannelKey, &ct, &st.UserUID, &st.LastReadMsgID, &st.LastReadMsgTS, &st.UpdatedAt); err != nil {
			return nil, err
		}
		st.ChannelType = uint8(ct)
		out[st.UserUID] = st
	}
	return out, rows.Err()
}

