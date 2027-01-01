package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func (s *PostgresStore) UpdateUserProfile(ctx context.Context, uid string, nickname, bio, avatarURL, onlinePrivacy *string) (*models.User, error) {
	sets := []string{}
	args := []any{uid}
	idx := 2
	if nickname != nil && strings.TrimSpace(*nickname) != "" {
		sets = append(sets, fmt.Sprintf("nickname = $%d", idx))
		args = append(args, strings.TrimSpace(*nickname))
		idx++
	}
	if bio != nil {
		sets = append(sets, fmt.Sprintf("bio = $%d", idx))
		args = append(args, strings.TrimSpace(*bio))
		idx++
	}
	if avatarURL != nil {
		sets = append(sets, fmt.Sprintf("avatar_url = $%d", idx))
		args = append(args, strings.TrimSpace(*avatarURL))
		idx++
	}
	if onlinePrivacy != nil && strings.TrimSpace(*onlinePrivacy) != "" {
		sets = append(sets, fmt.Sprintf("online_privacy = $%d", idx))
		args = append(args, strings.TrimSpace(*onlinePrivacy))
		idx++
	}
	if len(sets) > 0 {
		q := "UPDATE users SET " + strings.Join(sets, ", ") + " WHERE uid = $1"
		if _, err := s.pool.Exec(ctx, q, args...); err != nil {
			return nil, err
		}
	}
	return s.GetUserByUID(ctx, uid)
}

func (s *PostgresStore) AdminUpdateUser(ctx context.Context, uid string, nickname, role, status, disabledReason, newPasswordHash *string) (*models.User, error) {
	sets := []string{}
	args := []any{uid}
	idx := 2
	if nickname != nil && strings.TrimSpace(*nickname) != "" {
		sets = append(sets, fmt.Sprintf("nickname = $%d", idx))
		args = append(args, strings.TrimSpace(*nickname))
		idx++
	}
	if role != nil && *role != "" {
		sets = append(sets, fmt.Sprintf("role = $%d", idx))
		args = append(args, *role)
		idx++
	}
	if status != nil && *status != "" {
		sets = append(sets, fmt.Sprintf("status = $%d", idx))
		args = append(args, *status)
		idx++
	}
	if disabledReason != nil {
		sets = append(sets, fmt.Sprintf("disabled_reason = $%d", idx))
		args = append(args, *disabledReason)
		idx++
	}
	if newPasswordHash != nil && *newPasswordHash != "" {
		sets = append(sets, fmt.Sprintf("password_hash = $%d", idx))
		args = append(args, *newPasswordHash)
		idx++
	}
	if len(sets) > 0 {
		q := "UPDATE users SET " + strings.Join(sets, ", ") + " WHERE uid = $1"
		tag, err := s.pool.Exec(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, ErrNotFound
		}
	}
	return s.GetUserByUID(ctx, uid)
}

func (s *PostgresStore) UpdateUserLastSeen(ctx context.Context, uid string, ts time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET last_seen_at = $2 WHERE uid = $1`, uid, ts)
	return err
}

func (s *PostgresStore) CreateSession(ctx context.Context, sess *models.UserSession) error {
	if !sess.Unconfirmed && sess.ConfirmedAt == nil {
		now := time.Now().UTC()
		sess.ConfirmedAt = &now
	}
	isAux := models.IsAuxiliarySession(*sess)
	sess.IsAuxiliary = isAux
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_sessions (session_id, uid, device_name, platform, system_version, app_version, ip_addr, user_agent, perm_auth_key_id, is_auxiliary, unconfirmed, confirmed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (session_id) DO UPDATE SET
			device_name = CASE WHEN EXCLUDED.device_name <> '' THEN EXCLUDED.device_name ELSE user_sessions.device_name END,
			platform = CASE WHEN EXCLUDED.platform <> '' THEN EXCLUDED.platform ELSE user_sessions.platform END,
			system_version = CASE WHEN EXCLUDED.system_version <> '' THEN EXCLUDED.system_version ELSE user_sessions.system_version END,
			app_version = CASE WHEN EXCLUDED.app_version <> '' THEN EXCLUDED.app_version ELSE user_sessions.app_version END,
			ip_addr = CASE WHEN EXCLUDED.ip_addr <> '' THEN EXCLUDED.ip_addr ELSE user_sessions.ip_addr END,
			perm_auth_key_id = CASE WHEN EXCLUDED.perm_auth_key_id <> 0 THEN EXCLUDED.perm_auth_key_id ELSE user_sessions.perm_auth_key_id END,
			is_auxiliary = EXCLUDED.is_auxiliary,
			unconfirmed = CASE WHEN user_sessions.confirmed_at IS NOT NULL THEN FALSE ELSE EXCLUDED.unconfirmed END,
			confirmed_at = COALESCE(user_sessions.confirmed_at, EXCLUDED.confirmed_at),
			last_active_at = NOW(),
			revoked_at = NULL
	`, sess.SessionID, sess.UID, sess.DeviceName, sess.Platform, sess.SystemVersion, sess.AppVersion, sess.IPAddr, sess.UserAgent, sess.PermAuthKeyID, isAux, sess.Unconfirmed, sess.ConfirmedAt)
	if err != nil {
		return err
	}
	if sess.UID != "" {
		// Round 11 (P0-6) + Round 25 (R25-SRV-08): NEVER evict confirmed sessions!
		// Strictly restrict eviction to unconfirmed=TRUE AND confirmed_at IS NULL, tightened to OFFSET 10.
		_, _ = s.pool.Exec(ctx, `
			UPDATE user_sessions SET revoked_at = NOW()
			WHERE unconfirmed = TRUE AND confirmed_at IS NULL AND session_id <> $2 AND session_id IN (
				SELECT session_id FROM user_sessions
				WHERE uid = $1 AND revoked_at IS NULL AND unconfirmed = TRUE AND confirmed_at IS NULL
				ORDER BY (session_id = $2) DESC, last_active_at DESC, created_at DESC
				OFFSET 10
			)
		`, sess.UID, sess.SessionID)
	}
	return nil
}

func (s *PostgresStore) ListSessions(ctx context.Context, uid string) ([]models.UserSession, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT session_id, uid, device_name, platform, COALESCE(system_version, ''), COALESCE(app_version, ''), ip_addr, user_agent,
		       COALESCE(perm_auth_key_id, 0), COALESCE(is_auxiliary, FALSE), COALESCE(unconfirmed, FALSE), confirmed_at, created_at, last_active_at, revoked_at
		FROM user_sessions
		WHERE uid = $1 AND revoked_at IS NULL AND last_active_at >= NOW() - INTERVAL '365 days'
		ORDER BY last_active_at DESC
	`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.UserSession
	for rows.Next() {
		var item models.UserSession
		if err := rows.Scan(
			&item.SessionID, &item.UID, &item.DeviceName, &item.Platform, &item.SystemVersion, &item.AppVersion,
			&item.IPAddr, &item.UserAgent, &item.PermAuthKeyID, &item.IsAuxiliary, &item.Unconfirmed, &item.ConfirmedAt,
			&item.CreatedAt, &item.LastActiveAt, &item.RevokedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *PostgresStore) RevokeStaleSessions(ctx context.Context, cutoff time.Time) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE user_sessions SET revoked_at = NOW()
		WHERE revoked_at IS NULL AND last_active_at < $1
	`, cutoff)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (s *PostgresStore) TouchSession(ctx context.Context, sessionID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE user_sessions SET last_active_at = NOW() WHERE session_id = $1`, sessionID)
	return err
}

func (s *PostgresStore) RevokeSession(ctx context.Context, uid, sessionID string) error {
	var (
		tag pgconn.CommandTag
		err error
	)
	if uid != "" {
		tag, err = s.pool.Exec(ctx, `UPDATE user_sessions SET revoked_at = NOW() WHERE session_id = $1 AND uid = $2`, sessionID, uid)
	} else {
		tag, err = s.pool.Exec(ctx, `UPDATE user_sessions SET revoked_at = NOW() WHERE session_id = $1`, sessionID)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) RevokeOtherSessions(ctx context.Context, uid, keepSessionID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE user_sessions SET revoked_at = NOW() WHERE uid = $1 AND session_id <> $2 AND revoked_at IS NULL`, uid, keepSessionID)
	return err
}

func (s *PostgresStore) RevokeAllUserSessions(ctx context.Context, uid string) error {
	_, err := s.pool.Exec(ctx, `UPDATE user_sessions SET revoked_at = NOW() WHERE uid = $1 AND revoked_at IS NULL`, uid)
	return err
}

func (s *PostgresStore) IsSessionRevoked(ctx context.Context, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	var revokedAt *time.Time
	err := s.pool.QueryRow(ctx, `SELECT revoked_at FROM user_sessions WHERE session_id = $1`, sessionID).Scan(&revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return revokedAt != nil, nil
}

func (s *PostgresStore) ListAllGroups(ctx context.Context, query string, limit int) ([]models.Group, error) {
	if limit <= 0 {
		limit = 200
	}
	like := "%" + strings.TrimSpace(query) + "%"
	rows, err := s.pool.Query(ctx, `
		SELECT group_id, name, kind, description, avatar_url, owner_uid, announcement, invite_slug, slow_mode_sec, is_muted_all, protect_content,
		       COALESCE(allow_member_edit_rank, TRUE), COALESCE(pending_creator_uid, ''), pending_creator_at, member_count, created_at
		FROM groups
		WHERE ($1 = '%%' OR name ILIKE $1 OR group_id ILIKE $1)
		ORDER BY created_at DESC LIMIT $2
	`, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Group
	for rows.Next() {
		var g models.Group
		if err := rows.Scan(&g.GroupID, &g.Name, &g.Kind, &g.Description, &g.AvatarURL, &g.OwnerUID, &g.Announcement, &g.InviteSlug, &g.SlowModeSec, &g.IsMutedAll, &g.ProtectContent,
			&g.AllowMemberEditRank, &g.PendingCreatorUID, &g.PendingCreatorAt, &g.MemberCount, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetGroupByInviteSlug(ctx context.Context, slug string) (*models.Group, error) {
	var gid string
	err := s.pool.QueryRow(ctx, `SELECT group_id FROM groups WHERE invite_slug <> '' AND LOWER(invite_slug) = LOWER($1) LIMIT 1`, slug).Scan(&gid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetGroup(ctx, gid)
}

func (s *PostgresStore) UpdateGroupSettings(ctx context.Context, groupID string, name, desc, announcement, inviteSlug *string, slowModeSec *int, isMutedAll *bool) (*models.Group, error) {
	sets := []string{}
	args := []any{groupID}
	idx := 2
	if name != nil && strings.TrimSpace(*name) != "" {
		sets = append(sets, fmt.Sprintf("name = $%d", idx))
		args = append(args, strings.TrimSpace(*name))
		idx++
	}
	if desc != nil {
		sets = append(sets, fmt.Sprintf("description = $%d", idx))
		args = append(args, *desc)
		idx++
	}
	if announcement != nil {
		sets = append(sets, fmt.Sprintf("announcement = $%d", idx))
		args = append(args, *announcement)
		idx++
	}
	if inviteSlug != nil {
		sets = append(sets, fmt.Sprintf("invite_slug = $%d", idx))
		args = append(args, strings.TrimSpace(*inviteSlug))
		idx++
	}
	if slowModeSec != nil && *slowModeSec >= 0 {
		sets = append(sets, fmt.Sprintf("slow_mode_sec = $%d", idx))
		args = append(args, *slowModeSec)
		idx++
	}
	if isMutedAll != nil {
		sets = append(sets, fmt.Sprintf("is_muted_all = $%d", idx))
		args = append(args, *isMutedAll)
		idx++
	}
	if len(sets) > 0 {
		tag, err := s.pool.Exec(ctx, "UPDATE groups SET "+strings.Join(sets, ", ")+" WHERE group_id = $1", args...)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, ErrNotFound
		}
	}
	return s.GetGroup(ctx, groupID)
}

func (s *PostgresStore) RemoveGroupMember(ctx context.Context, groupID, uid string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM group_members WHERE group_id = $1 AND user_uid = $2`, groupID, uid)
	if err == nil && tag.RowsAffected() > 0 {
		_, _ = s.pool.Exec(ctx, `UPDATE groups SET member_count = GREATEST(0, member_count - 1) WHERE group_id = $1`, groupID)
	}
	return err
}

func (s *PostgresStore) DeleteGroup(ctx context.Context, groupID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM groups WHERE group_id = $1`, groupID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) CreateForumTopic(ctx context.Context, topic *models.ForumTopic) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO forum_topics (topic_id, group_id, title, icon_emoji, icon_color, creator_uid, is_pinned, is_closed)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING created_at, last_message_at
	`, topic.TopicID, topic.GroupID, topic.Title, topic.IconEmoji, topic.IconColor, topic.CreatorUID, topic.IsPinned, topic.IsClosed).
		Scan(&topic.CreatedAt, &topic.LastMessageAt)
}

func (s *PostgresStore) ListForumTopics(ctx context.Context, groupID string) ([]models.ForumTopic, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT topic_id, group_id, title, icon_emoji, icon_color, creator_uid, is_pinned, is_closed, message_count, last_message_at, created_at
		FROM forum_topics WHERE group_id = $1
		ORDER BY is_pinned DESC, last_message_at DESC
	`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.ForumTopic
	for rows.Next() {
		var t models.ForumTopic
		if err := rows.Scan(&t.TopicID, &t.GroupID, &t.Title, &t.IconEmoji, &t.IconColor, &t.CreatorUID, &t.IsPinned, &t.IsClosed, &t.MessageCount, &t.LastMessageAt, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpdateForumTopic(ctx context.Context, groupID, topicID string, title *string, isPinned, isClosed *bool) (*models.ForumTopic, error) {
	sets := []string{}
	args := []any{groupID, topicID}
	idx := 3
	if title != nil && strings.TrimSpace(*title) != "" {
		sets = append(sets, fmt.Sprintf("title = $%d", idx))
		args = append(args, strings.TrimSpace(*title))
		idx++
	}
	if isPinned != nil {
		sets = append(sets, fmt.Sprintf("is_pinned = $%d", idx))
		args = append(args, *isPinned)
		idx++
	}
	if isClosed != nil {
		sets = append(sets, fmt.Sprintf("is_closed = $%d", idx))
		args = append(args, *isClosed)
		idx++
	}
	if len(sets) > 0 {
		_, err := s.pool.Exec(ctx, "UPDATE forum_topics SET "+strings.Join(sets, ", ")+" WHERE group_id = $1 AND topic_id = $2", args...)
		if err != nil {
			return nil, err
		}
	}
	var t models.ForumTopic
	err := s.pool.QueryRow(ctx, `
		SELECT topic_id, group_id, title, icon_emoji, icon_color, creator_uid, is_pinned, is_closed, message_count, last_message_at, created_at
		FROM forum_topics WHERE group_id = $1 AND topic_id = $2
	`, groupID, topicID).Scan(&t.TopicID, &t.GroupID, &t.Title, &t.IconEmoji, &t.IconColor, &t.CreatorUID, &t.IsPinned, &t.IsClosed, &t.MessageCount, &t.LastMessageAt, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &t, err
}

func (s *PostgresStore) AddChannelPin(ctx context.Context, pin *models.PinnedMessage) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO channel_pins (channel_id, channel_type, message_id, preview_text, pinned_by)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (channel_id, channel_type, message_id)
		DO UPDATE SET preview_text = EXCLUDED.preview_text, pinned_by = EXCLUDED.pinned_by, pinned_at = NOW()
	`, pin.ChannelID, pin.ChannelType, pin.MessageID, pin.PreviewText, pin.PinnedBy)
	if err != nil {
		return err
	}
	return s.SetPinnedMessage(ctx, pin)
}

func (s *PostgresStore) RemoveChannelPin(ctx context.Context, channelID string, channelType uint8, messageID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM channel_pins WHERE channel_id = $1 AND channel_type = $2 AND message_id = $3`, channelID, channelType, messageID)
	return err
}

func (s *PostgresStore) ListChannelPins(ctx context.Context, channelID string, channelType uint8) ([]models.PinnedMessage, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT channel_id, channel_type, message_id, preview_text, pinned_by, pinned_at
		FROM channel_pins WHERE channel_id = $1 AND channel_type = $2
		ORDER BY pinned_at DESC
	`, channelID, channelType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.PinnedMessage
	for rows.Next() {
		var p models.PinnedMessage
		if err := rows.Scan(&p.ChannelID, &p.ChannelType, &p.MessageID, &p.PreviewText, &p.PinnedBy, &p.PinnedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *PostgresStore) populateDeletedTGMsgIDs(ctx context.Context, out []models.AuditMessage) {
	if len(out) == 0 {
		return
	}
	deletedIDs := make([]string, 0, len(out))
	for _, m := range out {
		if m.TGMsgID <= 0 && m.MessageID != "" {
			deletedIDs = append(deletedIDs, m.MessageID)
		}
	}
	if len(deletedIDs) == 0 {
		return
	}
	tgByMsg := make(map[string]int, len(deletedIDs))
	if rows, err := s.pool.Query(ctx, `SELECT message_id, tg_msg_id FROM mtproto_msg_ids WHERE message_id = ANY($1)`, deletedIDs); err == nil {
		for rows.Next() {
			var mid string
			var tid int
			if rows.Scan(&mid, &tid) == nil && tid > 0 {
				tgByMsg[mid] = tid
			}
		}
		rows.Close()
	}
	for i := range out {
		if out[i].TGMsgID <= 0 {
			if tid, ok := tgByMsg[out[i].MessageID]; ok {
				out[i].TGMsgID = tid
			}
		}
	}
}

func (s *PostgresStore) cleanupDeletedMessages(ctx context.Context, out []models.AuditMessage) {
	if len(out) == 0 {
		return
	}
	// Resolve any remaining unpopulated tg_msg_id BEFORE deleting mtproto_msg_ids!
	s.populateDeletedTGMsgIDs(ctx, out)
	deletedIDs := make([]string, 0, len(out))
	for _, m := range out {
		deletedIDs = append(deletedIDs, m.MessageID)
	}
	_, _ = s.pool.Exec(ctx, `DELETE FROM pinned_messages WHERE message_id = ANY($1)`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM channel_pins WHERE message_id = ANY($1)`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM message_reactions WHERE message_id = ANY($1)`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM channel_comments WHERE post_msg_id = ANY($1)`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM message_read_receipts WHERE message_id = ANY($1)`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM user_hidden_messages WHERE message_id = ANY($1)`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM poll_votes WHERE poll_id IN (SELECT poll_id FROM polls WHERE message_id = ANY($1))`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM poll_options WHERE poll_id IN (SELECT poll_id FROM polls WHERE message_id = ANY($1))`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM polls WHERE message_id = ANY($1)`, deletedIDs)
	_, _ = s.pool.Exec(ctx, `DELETE FROM mtproto_msg_ids WHERE message_id = ANY($1)`, deletedIDs)
}

func (s *PostgresStore) DeleteExpiredMessages(ctx context.Context, now time.Time) ([]models.AuditMessage, error) {
	rows, err := s.pool.Query(ctx, `
		DELETE FROM message_audit_logs
		WHERE message_id IN (
			SELECT message_id FROM message_audit_logs
			WHERE expires_at IS NOT NULL AND expires_at <= $1
			LIMIT 1000
		)
		RETURNING message_id, channel_id, channel_type, from_uid, msg_type, payload_json, created_at
	`, now)
	if err != nil {
		return nil, err
	}
	var out []models.AuditMessage
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON, &m.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	s.populateDeletedTGMsgIDs(ctx, out)
	s.cleanupDeletedMessages(ctx, out)
	return out, nil
}

func (s *PostgresStore) DeleteMessagesByRetention(ctx context.Context, now time.Time, groupDays, privateDays int) ([]models.AuditMessage, error) {
	if groupDays <= 0 && privateDays <= 0 {
		return nil, nil
	}
	groupCutoff := now.Add(-time.Duration(groupDays) * 24 * time.Hour)
	privateCutoff := now.Add(-time.Duration(privateDays) * 24 * time.Hour)
	rows, err := s.pool.Query(ctx, `
		DELETE FROM message_audit_logs
		WHERE message_id IN (
			SELECT a.message_id FROM message_audit_logs a
			WHERE ($1 > 0 AND a.channel_type = 2
			       AND NOT EXISTS (SELECT 1 FROM groups g WHERE g.group_id = a.channel_id AND g.kind = 'channel')
			       AND a.created_at <= $3)
			   OR ($2 > 0 AND a.channel_type = 1
			       AND NOT (a.channel_id LIKE 'p:%:%' AND split_part(a.channel_id, ':', 2) = split_part(a.channel_id, ':', 3))
			       AND a.created_at <= $4)
			LIMIT 1000
		)
		RETURNING message_id, channel_id, channel_type, from_uid, msg_type, payload_json, created_at
	`, groupDays, privateDays, groupCutoff, privateCutoff)
	if err != nil {
		return nil, err
	}
	var out []models.AuditMessage
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON, &m.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	s.populateDeletedTGMsgIDs(ctx, out)
	s.cleanupDeletedMessages(ctx, out)
	return out, nil
}

func (s *PostgresStore) DeleteUnreferencedMediaFiles(ctx context.Context, fileIDs []string) ([]models.MediaFile, error) {
	if len(fileIDs) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(fileIDs))
	uniqueIDs := make([]string, 0, len(fileIDs))
	for _, fid := range fileIDs {
		fid = strings.TrimSpace(fid)
		if fid == "" {
			continue
		}
		if _, dup := seen[fid]; dup {
			continue
		}
		seen[fid] = struct{}{}
		uniqueIDs = append(uniqueIDs, fid)
	}
	if len(uniqueIDs) == 0 {
		return nil, nil
	}

	// Batched check across all candidate file IDs in one round-trip (avoids 13*N sequential scans!).
	refRows, err := s.pool.Query(ctx, `
		WITH cand(fid) AS (SELECT unnest($1::text[]))
		SELECT c.fid
		FROM cand c
		WHERE EXISTS(SELECT 1 FROM message_audit_logs WHERE payload_json LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM users WHERE avatar_url LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM groups WHERE avatar_url LIKE '%' || c.fid || '%' OR video_file_id = c.fid LIMIT 1)
		   OR EXISTS(SELECT 1 FROM user_profile_photos WHERE url LIKE '%' || c.fid || '%' OR video_file_id = c.fid LIMIT 1)
		   OR EXISTS(SELECT 1 FROM user_saved_gifs WHERE gif_id = c.fid OR url LIKE '%' || c.fid || '%' OR thumb_url LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM user_stories WHERE media_file_id = c.fid OR thumb_file_id = c.fid OR media_url LIKE '%' || c.fid || '%' OR thumb_url LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM scheduled_messages WHERE status IN ('pending', 'sending') AND payload_json LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM sticker_packs WHERE items_json LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM user_stickers WHERE sticker_id = c.fid LIMIT 1)
		   OR EXISTS(SELECT 1 FROM user_wallpapers WHERE url LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM user_contact_photos WHERE photo_url LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM mini_apps WHERE url LIKE '%' || c.fid || '%' OR fallback_url LIKE '%' || c.fid || '%' OR icon_svg LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM system_settings WHERE value LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM group_welcome_messages WHERE payload_json LIKE '%' || c.fid || '%' LIMIT 1)
		   OR EXISTS(SELECT 1 FROM polls WHERE option_meta_json LIKE '%' || c.fid || '%' LIMIT 1)
	`, uniqueIDs)
	if err != nil {
		return nil, err
	}
	stillUsed := make(map[string]struct{}, len(uniqueIDs))
	for refRows.Next() {
		var fid string
		if scanErr := refRows.Scan(&fid); scanErr != nil {
			refRows.Close()
			return nil, scanErr
		}
		stillUsed[fid] = struct{}{}
	}
	if err := refRows.Err(); err != nil {
		refRows.Close()
		return nil, err
	}
	refRows.Close()

	toDelete := make([]string, 0, len(uniqueIDs))
	for _, fid := range uniqueIDs {
		if _, used := stillUsed[fid]; !used {
			toDelete = append(toDelete, fid)
		}
	}
	if len(toDelete) == 0 {
		return nil, nil
	}

	delRows, err := s.pool.Query(ctx, `
		DELETE FROM media_files WHERE file_id = ANY($1)
		RETURNING file_id, uploader_uid, kind, file_name, mime_type, size_bytes, COALESCE(sha256, ''), storage_key,
		          COALESCE(transcoded_key, ''), COALESCE(thumb_key, ''), COALESCE(preview_key, ''), COALESCE(poster_key, ''),
		          COALESCE(oss_synced, FALSE), duration_ms, created_at
	`, toDelete)
	if err != nil {
		return nil, err
	}
	var deleted []models.MediaFile
	deletedIDs := make([]string, 0, len(toDelete))
	for delRows.Next() {
		var mf models.MediaFile
		if scanErr := delRows.Scan(&mf.FileID, &mf.UploaderUID, &mf.Kind, &mf.FileName, &mf.MimeType, &mf.SizeBytes, &mf.SHA256, &mf.StorageKey,
			&mf.TranscodedKey, &mf.ThumbKey, &mf.PreviewKey, &mf.PosterKey, &mf.OSSSynced, &mf.DurationMS, &mf.CreatedAt); scanErr != nil {
			delRows.Close()
			return nil, scanErr
		}
		deleted = append(deleted, mf)
		deletedIDs = append(deletedIDs, mf.FileID)
	}
	if err := delRows.Err(); err != nil {
		delRows.Close()
		return nil, err
	}
	delRows.Close()
	if len(deletedIDs) > 0 {
		_, _ = s.pool.Exec(ctx, `DELETE FROM mtproto_file_ids WHERE file_id = ANY($1)`, deletedIDs)
	}
	return deleted, nil
}

func (s *PostgresStore) IncrementMessageViews(ctx context.Context, messageID string) (int, error) {
	var views int
	err := s.pool.QueryRow(ctx, `
		UPDATE message_audit_logs SET views_count = views_count + 1 WHERE message_id = $1 RETURNING views_count
	`, messageID).Scan(&views)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return views, err
}

func (s *PostgresStore) AddChannelComment(ctx context.Context, c *models.ChannelComment) error {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO channel_comments (comment_id, channel_id, post_msg_id, from_uid, from_name, text)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at
	`, c.CommentID, c.ChannelID, c.PostMsgID, c.FromUID, c.FromName, c.Text).Scan(&c.CreatedAt)
	if err != nil {
		return err
	}
	_, _ = s.pool.Exec(ctx, `UPDATE message_audit_logs SET comment_count = comment_count + 1 WHERE message_id = $1`, c.PostMsgID)
	return nil
}

func (s *PostgresStore) ListChannelComments(ctx context.Context, postMsgID string, limit int) ([]models.ChannelComment, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT comment_id, channel_id, post_msg_id, from_uid, from_name, text, created_at
		FROM channel_comments WHERE post_msg_id = $1
		ORDER BY created_at ASC LIMIT $2
	`, postMsgID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.ChannelComment
	for rows.Next() {
		var c models.ChannelComment
		if err := rows.Scan(&c.CommentID, &c.ChannelID, &c.PostMsgID, &c.FromUID, &c.FromName, &c.Text, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PostgresStore) SearchAllMessages(ctx context.Context, query, fromUID, channelID string, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	like := "%" + strings.TrimSpace(query) + "%"
	rows, err := s.pool.Query(ctx, `
		SELECT message_id, channel_id, channel_type, from_uid, msg_type, payload_json, is_edited, edit_history_json, is_recalled, recalled_by, recalled_at, created_at
		FROM message_audit_logs
		WHERE ($1 = '%%' OR payload_json ILIKE $1)
		  AND ($2 = '' OR from_uid = $2)
		  AND ($3 = '' OR channel_id = $3)
		ORDER BY created_at DESC LIMIT $4
	`, like, fromUID, channelID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.AuditMessage
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON, &m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListReleases(ctx context.Context, limit int) ([]models.AppRelease, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, platform, version_name, version_code, download_url, COALESCE(fallback_url, ''), sha256, changelog, force_update, published_at
		FROM app_releases ORDER BY published_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.AppRelease
	for rows.Next() {
		var r models.AppRelease
		if err := rows.Scan(&r.ID, &r.Platform, &r.VersionName, &r.VersionCode, &r.DownloadURL, &r.FallbackURL, &r.SHA256, &r.Changelog, &r.ForceUpdate, &r.PublishedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *PostgresStore) SetInviteEnabled(ctx context.Context, code string, enabled bool) error {
	tag, err := s.pool.Exec(ctx, `UPDATE invite_codes SET enabled = $2 WHERE code = $1`, code, enabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) AppendAdminAuditLog(ctx context.Context, entry *models.AdminAuditLog) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO admin_audit_logs (admin_uid, admin_username, action, target_type, target_id, detail, ip_addr)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id, created_at
	`, entry.AdminUID, entry.AdminUsername, entry.Action, entry.TargetType, entry.TargetID, entry.Detail, entry.IPAddr).
		Scan(&entry.ID, &entry.CreatedAt)
}

func (s *PostgresStore) ListAdminAuditLogs(ctx context.Context, limit int) ([]models.AdminAuditLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, admin_uid, admin_username, action, target_type, target_id, detail, ip_addr, created_at
		FROM admin_audit_logs ORDER BY created_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.AdminAuditLog
	for rows.Next() {
		var e models.AdminAuditLog
		if err := rows.Scan(&e.ID, &e.AdminUID, &e.AdminUsername, &e.Action, &e.TargetType, &e.TargetID, &e.Detail, &e.IPAddr, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetDashboardStats(ctx context.Context) (models.DashboardStats, error) {
	var stats models.DashboardStats
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE status = 'active') FROM users WHERE role <> 'system' AND uid <> 'sys_777000'`).Scan(&stats.TotalUsers, &stats.ActiveUsers)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE kind <> 'channel'), COUNT(*) FILTER (WHERE kind = 'channel') FROM groups`).Scan(&stats.TotalGroups, &stats.TotalChannels)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE created_at >= CURRENT_DATE), COUNT(*) FILTER (WHERE is_recalled) FROM message_audit_logs`).Scan(&stats.TotalMessages, &stats.TodayMessages, &stats.RecalledRetained)
	_ = s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(size_bytes), 0) FROM media_files`).Scan(&stats.TotalMediaBytes)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sticker_packs`).Scan(&stats.StickerPacks)

	now := time.Now()
	stats.DailyTrend = make([]models.DailyMetric, 0, 7)
	for i := 6; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		var mc, uc int
		_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM message_audit_logs WHERE TO_CHAR(created_at, 'YYYY-MM-DD') = $1`, d).Scan(&mc)
		_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE role <> 'system' AND uid <> 'sys_777000' AND TO_CHAR(created_at, 'YYYY-MM-DD') = $1`, d).Scan(&uc)
		stats.DailyTrend = append(stats.DailyTrend, models.DailyMetric{Date: d, Messages: mc, Users: uc})
	}
	return stats, nil
}
