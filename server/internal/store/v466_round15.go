package store

import (
	"context"
	"errors"
	"sort"
	"strings"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func canonicalPersonChannelKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return "p:" + a + ":" + b
}

// ==================== MemoryStore Round 15 (v4.6.6) Implementations ====================

func (m *MemoryStore) GetUserByID(_ context.Context, id int64) (*models.User, error) {
	if id <= 0 {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, u := range m.users {
		if u != nil && u.ID == id {
			cp := *u
			models.PopulateUserFdbID(&cp)
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) GetUserByUsername(_ context.Context, username string) (*models.User, error) {
	key := strings.ToLower(strings.TrimSpace(username))
	if key == "" {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if uid, ok := m.usersByUsername[key]; ok {
		if u, ok2 := m.users[uid]; ok2 && u != nil {
			cp := *u
			models.PopulateUserFdbID(&cp)
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) HasContact(_ context.Context, ownerUID, peerUID string) bool {
	if ownerUID == "" || peerUID == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if fMap, ok := m.friends[ownerUID]; ok {
		_, yes := fMap[peerUID]
		return yes
	}
	return false
}

func (m *MemoryStore) IsMutualContact(ctx context.Context, uidA, uidB string) bool {
	if uidA == "" || uidB == "" || uidA == uidB {
		return false
	}
	return m.HasContact(ctx, uidA, uidB) && m.HasContact(ctx, uidB, uidA)
}

func (m *MemoryStore) HasConversationHistory(_ context.Context, uidA, uidB string) bool {
	if uidA == "" || uidB == "" {
		return false
	}
	chKey := canonicalPersonChannelKey(uidA, uidB)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, msg := range m.messages {
		if msg != nil && msg.ChannelType == models.ChannelTypePerson && msg.ChannelID == chKey && !msg.IsRecalled {
			return true
		}
	}
	return false
}

func (m *MemoryStore) ListPushDeviceTokensByUsers(_ context.Context, uids []string) (map[string][]models.PushDeviceToken, error) {
	out := make(map[string][]models.PushDeviceToken)
	if len(uids) == 0 {
		return out, nil
	}
	want := make(map[string]struct{}, len(uids))
	for _, uid := range uids {
		if u := strings.TrimSpace(uid); u != "" {
			want[u] = struct{}{}
		}
	}
	if len(want) == 0 {
		return out, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, tok := range m.pushTokens {
		if tok == nil || tok.TokenType != 1 {
			continue
		}
		if _, ok := want[tok.UID]; !ok {
			continue
		}
		cp := *tok
		if len(tok.Secret) > 0 {
			cp.Secret = append([]byte(nil), tok.Secret...)
		}
		out[tok.UID] = append(out[tok.UID], cp)
	}
	for uid := range out {
		list := out[uid]
		sort.Slice(list, func(i, j int) bool { return list[i].UpdatedAt.After(list[j].UpdatedAt) })
		out[uid] = list
	}
	return out, nil
}

// ==================== PostgresStore Round 15 (v4.6.6) Implementations ====================

func (s *PostgresStore) GetUserByID(ctx context.Context, id int64) (*models.User, error) {
	if id <= 0 {
		return nil, ErrNotFound
	}
	var u models.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, uid, username, phone, nickname, avatar_url, bio, birthday, online_privacy,
		       account_ttl_days, COALESCE(session_ttl_days, 365), default_history_ttl_sec, default_reaction,
		       disabled_reason, last_seen_at, invited_by_uid, invited_by_code, password_hash, role, status, created_at, username_locked, username_changed_at, muted_until, muted_reason, admin_remark
		FROM users WHERE id = $1 LIMIT 1
	`, id).Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Bio, &u.Birthday, &u.OnlinePrivacy,
		&u.AccountTTLDays, &u.SessionTTLDays, &u.DefaultHistoryTTLSec, &u.DefaultReaction,
		&u.DisabledReason, &u.LastSeenAt, &u.InvitedByUID, &u.InvitedByCode, &u.PasswordHash, &u.Role, &u.Status, &u.CreatedAt, &u.UsernameLocked, &u.UsernameChangedAt, &u.MutedUntil, &u.MutedReason, &u.AdminRemark)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	models.PopulateUserFdbID(&u)
	return &u, nil
}

func (s *PostgresStore) GetUserByUsername(ctx context.Context, username string) (*models.User, error) {
	uname := strings.TrimSpace(username)
	if uname == "" {
		return nil, ErrNotFound
	}
	var u models.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, uid, username, phone, nickname, avatar_url, bio, birthday, online_privacy,
		       account_ttl_days, COALESCE(session_ttl_days, 365), default_history_ttl_sec, default_reaction,
		       disabled_reason, last_seen_at, invited_by_uid, invited_by_code, password_hash, role, status, created_at, username_locked, username_changed_at, muted_until, muted_reason, admin_remark
		FROM users
		WHERE LOWER(username) = LOWER($1)
		LIMIT 1
	`, uname).Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Bio, &u.Birthday, &u.OnlinePrivacy,
		&u.AccountTTLDays, &u.SessionTTLDays, &u.DefaultHistoryTTLSec, &u.DefaultReaction,
		&u.DisabledReason, &u.LastSeenAt, &u.InvitedByUID, &u.InvitedByCode, &u.PasswordHash, &u.Role, &u.Status, &u.CreatedAt, &u.UsernameLocked, &u.UsernameChangedAt, &u.MutedUntil, &u.MutedReason, &u.AdminRemark)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	models.PopulateUserFdbID(&u)
	return &u, nil
}

func (s *PostgresStore) HasContact(ctx context.Context, ownerUID, peerUID string) bool {
	if ownerUID == "" || peerUID == "" {
		return false
	}
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM friendships
			WHERE user_uid = $1 AND peer_uid = $2
		)
	`, ownerUID, peerUID).Scan(&exists)
	return err == nil && exists
}

func (s *PostgresStore) IsMutualContact(ctx context.Context, uidA, uidB string) bool {
	if uidA == "" || uidB == "" || uidA == uidB {
		return false
	}
	var cnt int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM friendships
		WHERE (user_uid = $1 AND peer_uid = $2) OR (user_uid = $2 AND peer_uid = $1)
	`, uidA, uidB).Scan(&cnt)
	return err == nil && cnt >= 2
}

func (s *PostgresStore) HasConversationHistory(ctx context.Context, uidA, uidB string) bool {
	if uidA == "" || uidB == "" {
		return false
	}
	chKey := canonicalPersonChannelKey(uidA, uidB)
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM message_audit_logs
			WHERE channel_type = 1 AND channel_id = $1 AND is_recalled = FALSE
			LIMIT 1
		)
	`, chKey).Scan(&exists)
	return err == nil && exists
}

func (s *PostgresStore) ListPushDeviceTokensByUsers(ctx context.Context, uids []string) (map[string][]models.PushDeviceToken, error) {
	out := make(map[string][]models.PushDeviceToken)
	if len(uids) == 0 {
		return out, nil
	}
	dedup := make([]string, 0, len(uids))
	seen := make(map[string]struct{}, len(uids))
	for _, uid := range uids {
		u := strings.TrimSpace(uid)
		if u == "" {
			continue
		}
		if _, ok := seen[u]; !ok {
			seen[u] = struct{}{}
			dedup = append(dedup, u)
		}
	}
	if len(dedup) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, uid, token_type, token, app_sandbox, secret, COALESCE(device_model, ''), COALESCE(system_version, ''), updated_at
		FROM push_device_tokens
		WHERE token_type = 1 AND uid = ANY($1)
		ORDER BY updated_at DESC
	`, dedup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t models.PushDeviceToken
		if err := rows.Scan(&t.ID, &t.UID, &t.TokenType, &t.Token, &t.AppSandbox, &t.Secret, &t.DeviceModel, &t.SystemVersion, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out[t.UID] = append(out[t.UID], t)
	}
	return out, rows.Err()
}
