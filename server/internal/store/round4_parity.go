package store

import (
	"context"
	"strings"
	"time"

	"fadianbao/server/internal/models"
)

// ==================== MemoryStore v4.0.6 (Round 4) ====================

func (m *MemoryStore) UpdateFolderFilterJSON(_ context.Context, ownerUID, folderID, filterJSON string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.folders[folderID]
	if !ok || f.OwnerUID != ownerUID {
		return ErrNotFound
	}
	f.FilterJSON = filterJSON
	f.FiltersJSON = filterJSON
	return nil
}

func (m *MemoryStore) UpdateAuditMessagePayload(_ context.Context, messageID, payloadJSON string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[messageID]
	if !ok || msg == nil {
		return ErrNotFound
	}
	msg.PayloadJSON = payloadJSON
	return nil
}

func (m *MemoryStore) SetStoryPinned(_ context.Context, userUID, storyID string, pinned bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.stories[storyID]
	if !ok || st == nil {
		return ErrNotFound
	}
	if userUID != "" && st.UserUID != userUID {
		return ErrNotFound
	}
	st.IsPinned = pinned
	if !pinned {
		st.IsPinnedToTop = false
	}
	return nil
}

func (m *MemoryStore) AppendChannelAdminLog(_ context.Context, entry *models.ChannelAdminLog) error {
	if entry == nil || entry.GroupID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.channelAdminLogs == nil {
		m.channelAdminLogs = make(map[string][]models.ChannelAdminLog)
	}
	m.nextChannelAdminLogID++
	cp := *entry
	cp.ID = m.nextChannelAdminLogID
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	entry.ID = cp.ID
	entry.CreatedAt = cp.CreatedAt
	list := append(m.channelAdminLogs[cp.GroupID], cp)
	if len(list) > 500 {
		list = list[len(list)-500:]
	}
	m.channelAdminLogs[cp.GroupID] = list
	return nil
}

func (m *MemoryStore) ListChannelAdminLogs(_ context.Context, groupID, query string, maxID, minID int64, limit int) ([]models.ChannelAdminLog, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	q := strings.ToLower(strings.TrimSpace(query))
	m.mu.RLock()
	defer m.mu.RUnlock()
	src := m.channelAdminLogs[groupID]
	out := make([]models.ChannelAdminLog, 0, limit)
	for i := len(src) - 1; i >= 0; i-- {
		ev := src[i]
		if maxID > 0 && ev.ID >= maxID {
			continue
		}
		if minID > 0 && ev.ID <= minID {
			continue
		}
		if q != "" {
			hay := strings.ToLower(ev.Action + " " + ev.PrevValue + " " + ev.NewValue + " " + ev.PayloadJSON)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, ev)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ==================== PostgresStore v4.0.6 (Round 4) ====================

func (s *PostgresStore) UpdateFolderFilterJSON(ctx context.Context, ownerUID, folderID, filterJSON string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE folders SET filter_json = $3
		WHERE id = $1 AND owner_uid = $2
	`, folderID, ownerUID, filterJSON)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) UpdateAuditMessagePayload(ctx context.Context, messageID, payloadJSON string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE message_audit_logs SET payload_json = $2
		WHERE message_id = $1
	`, messageID, payloadJSON)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) SetStoryPinned(ctx context.Context, userUID, storyID string, pinned bool) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE user_stories
		SET is_pinned = $3,
		    is_pinned_to_top = CASE WHEN $3 THEN is_pinned_to_top ELSE FALSE END
		WHERE story_id = $1 AND ($2 = '' OR user_uid = $2)
	`, storyID, userUID, pinned)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	s.invalidateActiveStoryOwnersCache()
	return nil
}

func (s *PostgresStore) AppendChannelAdminLog(ctx context.Context, entry *models.ChannelAdminLog) error {
	if entry == nil || entry.GroupID == "" {
		return nil
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO channel_admin_logs (group_id, actor_uid, action, target_uid, message_id, prev_value, new_value, payload_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at
	`, entry.GroupID, entry.ActorUID, entry.Action, entry.TargetUID, entry.MessageID, entry.PrevValue, entry.NewValue, entry.PayloadJSON).
		Scan(&entry.ID, &entry.CreatedAt)
}

func (s *PostgresStore) ListChannelAdminLogs(ctx context.Context, groupID, query string, maxID, minID int64, limit int) ([]models.ChannelAdminLog, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	q := strings.TrimSpace(query)
	pattern := ""
	if q != "" {
		pattern = "%" + strings.ToLower(q) + "%"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, group_id, actor_uid, action, target_uid, message_id, prev_value, new_value, payload_json, created_at
		FROM channel_admin_logs
		WHERE group_id = $1
		  AND ($2::BIGINT <= 0 OR id < $2)
		  AND ($3::BIGINT <= 0 OR id > $3)
		  AND ($4 = '' OR LOWER(action || ' ' || prev_value || ' ' || new_value || ' ' || payload_json) LIKE $4)
		ORDER BY id DESC
		LIMIT $5
	`, groupID, maxID, minID, pattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ChannelAdminLog, 0)
	for rows.Next() {
		var ev models.ChannelAdminLog
		if err := rows.Scan(&ev.ID, &ev.GroupID, &ev.ActorUID, &ev.Action, &ev.TargetUID, &ev.MessageID, &ev.PrevValue, &ev.NewValue, &ev.PayloadJSON, &ev.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}
