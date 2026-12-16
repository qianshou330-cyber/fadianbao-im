package store

import (
	"context"
	"strings"

	"fadianbao/server/internal/models"
)

// ==================== MemoryStore Round 19 (v4.6.10) Implementations ====================

func (m *MemoryStore) SearchAllMessagesPaginated(_ context.Context, query, fromUID, channelID string, limit, offset int) ([]models.AuditMessage, int, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	q := strings.ToLower(strings.TrimSpace(query))
	fromUID = strings.TrimSpace(fromUID)
	channelID = strings.TrimSpace(channelID)

	m.mu.RLock()
	defer m.mu.RUnlock()

	matched := make([]models.AuditMessage, 0)
	for i := len(m.messageOrder) - 1; i >= 0; i-- {
		msg, ok := m.messages[m.messageOrder[i]]
		if !ok || msg == nil {
			continue
		}
		if fromUID != "" && msg.FromUID != fromUID {
			continue
		}
		if channelID != "" && msg.ChannelID != channelID {
			continue
		}
		cp := *msg
		if u := m.users[cp.FromUID]; u != nil {
			cp.FromNickname = u.Nickname
			cp.FromUsername = u.Username
		}
		if cp.ChannelType == models.ChannelTypeGroup {
			if g := m.groups[cp.ChannelID]; g != nil {
				cp.ChannelName = g.Name
			}
		} else if strings.HasPrefix(cp.ChannelID, "p:") {
			parts := strings.Split(cp.ChannelID, ":")
			if len(parts) == 3 {
				n1, n2 := parts[1], parts[2]
				if u1 := m.users[parts[1]]; u1 != nil && u1.Nickname != "" {
					n1 = u1.Nickname
				}
				if u2 := m.users[parts[2]]; u2 != nil && u2.Nickname != "" {
					n2 = u2.Nickname
				}
				cp.ChannelName = n1 + " ↔ " + n2
			}
		}
		if q != "" {
			hay := strings.ToLower(cp.PayloadJSON + " " + cp.MessageID + " " + cp.FromUID + " " + cp.FromNickname + " " + cp.FromUsername + " " + cp.ChannelID + " " + cp.ChannelName)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		matched = append(matched, cp)
	}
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

func (m *MemoryStore) CountPushDeviceTokensByType(_ context.Context) (map[int]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[int]int)
	for _, tok := range m.pushTokens {
		if tok != nil && strings.TrimSpace(tok.Token) != "" {
			out[tok.TokenType]++
		}
	}
	return out, nil
}

func (m *MemoryStore) CountUserTotalUnread(ctx context.Context, uid string) (int, error) {
	if strings.TrimSpace(uid) == "" {
		return 0, nil
	}
	dialogs, _, err := m.ListDialogs(ctx, uid, false, "", 100)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, d := range dialogs {
		if d.IsMuted {
			continue
		}
		if d.UnreadCount > 0 {
			total += d.UnreadCount
		} else if d.MarkedUnread {
			total++
		}
	}
	if total > 999 {
		total = 999
	}
	return total, nil
}

// ==================== PostgresStore Round 19 (v4.6.10) Implementations ====================

func (s *PostgresStore) SearchAllMessagesPaginated(ctx context.Context, query, fromUID, channelID string, limit, offset int) ([]models.AuditMessage, int, error) {
	if limit <= 0 || limit > 500 {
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
	fromUID = strings.TrimSpace(fromUID)
	channelID = strings.TrimSpace(channelID)

	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM message_audit_logs m
		LEFT JOIN users uf ON uf.uid = m.from_uid
		LEFT JOIN groups g ON m.channel_type = 2 AND g.group_id = m.channel_id
		WHERE ($1 = '' OR m.payload_json ILIKE $1 ESCAPE '\' OR m.message_id ILIKE $1 ESCAPE '\'
		       OR m.from_uid ILIKE $1 ESCAPE '\' OR COALESCE(uf.nickname,'') ILIKE $1 ESCAPE '\' OR COALESCE(uf.username,'') ILIKE $1 ESCAPE '\'
		       OR m.channel_id ILIKE $1 ESCAPE '\' OR COALESCE(g.name,'') ILIKE $1 ESCAPE '\')
		  AND ($2 = '' OR m.from_uid = $2)
		  AND ($3 = '' OR m.channel_id = $3)
	`, pattern, fromUID, channelID).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 || offset >= total {
		return []models.AuditMessage{}, total, nil
	}

	rows, err := s.pool.Query(ctx, `
		SELECT m.message_id, m.channel_id, m.channel_type, COALESCE(g.name, ''),
		       m.from_uid, COALESCE(uf.nickname,''), COALESCE(uf.username,''),
		       m.msg_type, m.payload_json, m.is_edited, m.edit_history_json,
		       m.is_recalled, COALESCE(m.recalled_by,''), m.recalled_at, m.created_at
		FROM message_audit_logs m
		LEFT JOIN users uf ON uf.uid = m.from_uid
		LEFT JOIN groups g ON m.channel_type = 2 AND g.group_id = m.channel_id
		WHERE ($1 = '' OR m.payload_json ILIKE $1 ESCAPE '\' OR m.message_id ILIKE $1 ESCAPE '\'
		       OR m.from_uid ILIKE $1 ESCAPE '\' OR COALESCE(uf.nickname,'') ILIKE $1 ESCAPE '\' OR COALESCE(uf.username,'') ILIKE $1 ESCAPE '\'
		       OR m.channel_id ILIKE $1 ESCAPE '\' OR COALESCE(g.name,'') ILIKE $1 ESCAPE '\')
		  AND ($2 = '' OR m.from_uid = $2)
		  AND ($3 = '' OR m.channel_id = $3)
		ORDER BY m.created_at DESC
		LIMIT $4 OFFSET $5
	`, pattern, fromUID, channelID, limit, offset)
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
			&m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.CreatedAt,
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

func (s *PostgresStore) CountPushDeviceTokensByType(ctx context.Context) (map[int]int, error) {
	out := make(map[int]int)
	rows, err := s.pool.Query(ctx, `SELECT token_type, COUNT(*)::int FROM push_device_tokens GROUP BY token_type`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var tt, cnt int
		if err := rows.Scan(&tt, &cnt); err != nil {
			return out, err
		}
		out[tt] = cnt
	}
	return out, rows.Err()
}

func (s *PostgresStore) CountUserTotalUnread(ctx context.Context, uid string) (int, error) {
	if strings.TrimSpace(uid) == "" {
		return 0, nil
	}
	dialogs, _, err := s.ListDialogs(ctx, uid, false, "", 100)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, d := range dialogs {
		if d.IsMuted {
			continue
		}
		if d.UnreadCount > 0 {
			total += d.UnreadCount
		} else if d.MarkedUnread {
			total++
		}
	}
	if total > 999 {
		total = 999
	}
	return total, nil
}
