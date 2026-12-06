package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/migrations"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
}

func NewPostgresStore(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &PostgresStore{pool: pool}, nil
}

func (s *PostgresStore) Close() {
	s.pool.Close()
}

func (s *PostgresStore) InitSchema(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, migrations.InitSQL); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V2SQL); err != nil {
		return fmt.Errorf("init v2 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V22SQL); err != nil {
		return fmt.Errorf("init v2.2 schema: %w", err)
	}
	if _, err := s.pool.Exec(ctx, migrations.V30SQL); err != nil {
		return fmt.Errorf("init v3.0 schema: %w", err)
	}
	defaults := DefaultSettings()
	pairs := map[string]string{
		"registration_mode":  defaults.RegistrationMode,
		"anti_recall_policy": defaults.AntiRecallPolicy,
		"broadcast_policy":   defaults.BroadcastPolicy,
	}
	for k, v := range pairs {
		_, err := s.pool.Exec(ctx,
			`INSERT INTO system_settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO NOTHING`, k, v)
		if err != nil {
			return err
		}
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *PostgresStore) CreateUser(ctx context.Context, u *models.User) error {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO users (uid, username, phone, nickname, avatar_url, password_hash, role, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at
	`, u.UID, u.Username, u.Phone, u.Nickname, u.AvatarURL, u.PasswordHash, u.Role, u.Status).
		Scan(&u.ID, &u.CreatedAt)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func (s *PostgresStore) GetUserByUsernameOrPhone(ctx context.Context, login string) (*models.User, error) {
	var u models.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, uid, username, phone, nickname, avatar_url, password_hash, role, status, created_at
		FROM users
		WHERE username = $1 OR (phone <> '' AND phone = $1)
		LIMIT 1
	`, login).Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.PasswordHash, &u.Role, &u.Status, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

func (s *PostgresStore) GetUserByUID(ctx context.Context, uid string) (*models.User, error) {
	var u models.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, uid, username, phone, nickname, avatar_url, password_hash, role, status, created_at
		FROM users WHERE uid = $1 LIMIT 1
	`, uid).Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.PasswordHash, &u.Role, &u.Status, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

func (s *PostgresStore) ListUsers(ctx context.Context, query string, limit int) ([]models.User, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows pgx.Rows
	var err error
	if strings.TrimSpace(query) == "" {
		rows, err = s.pool.Query(ctx, `
			SELECT id, uid, username, phone, nickname, avatar_url, role, status, created_at
			FROM users ORDER BY id DESC LIMIT $1
		`, limit)
	} else {
		pattern := "%" + strings.TrimSpace(query) + "%"
		rows, err = s.pool.Query(ctx, `
			SELECT id, uid, username, phone, nickname, avatar_url, role, status, created_at
			FROM users
			WHERE username ILIKE $1 OR nickname ILIKE $1 OR phone ILIKE $1
			ORDER BY id DESC LIMIT $2
		`, pattern, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.User, 0)
	for rows.Next() {
		var u models.User
		if err := rows.Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Role, &u.Status, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreateInviteCode(ctx context.Context, inv *models.InviteCode) error {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO invite_codes (code, created_by, max_uses, used_count, enabled, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING created_at
	`, inv.Code, inv.CreatedBy, inv.MaxUses, inv.UsedCount, inv.Enabled, inv.ExpiresAt).Scan(&inv.CreatedAt)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func (s *PostgresStore) ListInviteCodes(ctx context.Context) ([]models.InviteCode, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT code, created_by, max_uses, used_count, enabled, expires_at, created_at
		FROM invite_codes ORDER BY created_at DESC LIMIT 100
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.InviteCode, 0)
	for rows.Next() {
		var inv models.InviteCode
		if err := rows.Scan(&inv.Code, &inv.CreatedBy, &inv.MaxUses, &inv.UsedCount, &inv.Enabled, &inv.ExpiresAt, &inv.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ConsumeInviteCode(ctx context.Context, code string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE invite_codes
		SET used_count = used_count + 1
		WHERE code = $1
		  AND enabled = TRUE
		  AND used_count < max_uses
		  AND (expires_at IS NULL OR expires_at > NOW())
	`, code)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) GetSettings(ctx context.Context) (models.SystemSettings, error) {
	out := DefaultSettings()
	rows, err := s.pool.Query(ctx, `SELECT key, value FROM system_settings`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return out, err
		}
		switch k {
		case "registration_mode":
			out.RegistrationMode = v
		case "anti_recall_policy":
			out.AntiRecallPolicy = v
		case "broadcast_policy":
			out.BroadcastPolicy = v
		}
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpdateSettings(ctx context.Context, set models.SystemSettings) error {
	pairs := map[string]string{
		"registration_mode":  set.RegistrationMode,
		"anti_recall_policy": set.AntiRecallPolicy,
		"broadcast_policy":   set.BroadcastPolicy,
	}
	for k, v := range pairs {
		if v == "" {
			continue
		}
		_, err := s.pool.Exec(ctx, `
			INSERT INTO system_settings (key, value, updated_at)
			VALUES ($1, $2, NOW())
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()
		`, k, v)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) AddFriend(ctx context.Context, userUID, peerUID, remark string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO friendships (user_uid, peer_uid, remark) VALUES ($1, $2, $3)
		ON CONFLICT (user_uid, peer_uid) DO UPDATE SET remark = EXCLUDED.remark
	`, userUID, peerUID, remark)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO friendships (user_uid, peer_uid, remark) VALUES ($1, $2, '')
		ON CONFLICT (user_uid, peer_uid) DO NOTHING
	`, peerUID, userUID)
	return err
}

func (s *PostgresStore) ListContacts(ctx context.Context, userUID string) ([]models.Contact, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT u.uid, u.username, u.nickname, u.avatar_url, u.role, f.remark
		FROM friendships f
		JOIN users u ON u.uid = f.peer_uid
		WHERE f.user_uid = $1
		ORDER BY f.created_at DESC
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.Contact, 0)
	for rows.Next() {
		var c models.Contact
		if err := rows.Scan(&c.UID, &c.Username, &c.Nickname, &c.AvatarURL, &c.Role, &c.Remark); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreateGroup(ctx context.Context, g *models.Group) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := tx.QueryRow(ctx, `
		INSERT INTO groups (group_id, name, avatar_url, owner_uid, announcement)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING created_at
	`, g.GroupID, g.Name, g.AvatarURL, g.OwnerUID, g.Announcement).Scan(&g.CreatedAt); err != nil {
		return err
	}
	for _, uid := range g.MemberUIDs {
		role := "member"
		if uid == g.OwnerUID {
			role = "owner"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO group_members (group_id, user_uid, role) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`, g.GroupID, uid, role); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) AddGroupMembers(ctx context.Context, groupID string, memberUIDs []string) error {
	for _, uid := range memberUIDs {
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO group_members (group_id, user_uid, role) VALUES ($1, $2, 'member')
			ON CONFLICT DO NOTHING
		`, groupID, uid); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) ListGroupsForUser(ctx context.Context, userUID string) ([]models.Group, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT g.group_id, g.name, g.avatar_url, g.owner_uid, g.announcement, g.created_at
		FROM groups g
		JOIN group_members gm ON gm.group_id = g.group_id
		WHERE gm.user_uid = $1
		ORDER BY g.created_at DESC
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make([]models.Group, 0)
	for rows.Next() {
		var g models.Group
		if err := rows.Scan(&g.GroupID, &g.Name, &g.AvatarURL, &g.OwnerUID, &g.Announcement, &g.CreatedAt); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range groups {
		mRows, err := s.pool.Query(ctx, `SELECT user_uid FROM group_members WHERE group_id = $1`, groups[i].GroupID)
		if err != nil {
			return nil, err
		}
		for mRows.Next() {
			var uid string
			if err := mRows.Scan(&uid); err == nil {
				groups[i].MemberUIDs = append(groups[i].MemberUIDs, uid)
			}
		}
		mRows.Close()
	}
	return groups, nil
}

func (s *PostgresStore) GetGroup(ctx context.Context, groupID string) (*models.Group, error) {
	var g models.Group
	err := s.pool.QueryRow(ctx, `
		SELECT group_id, name, avatar_url, owner_uid, announcement, created_at
		FROM groups WHERE group_id = $1
	`, groupID).Scan(&g.GroupID, &g.Name, &g.AvatarURL, &g.OwnerUID, &g.Announcement, &g.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT user_uid FROM group_members WHERE group_id = $1`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err == nil {
			g.MemberUIDs = append(g.MemberUIDs, uid)
		}
	}
	return &g, rows.Err()
}

func (s *PostgresStore) SaveAuditMessage(ctx context.Context, m *models.AuditMessage) error {
	if m.EditHistoryJSON == "" {
		m.EditHistoryJSON = "[]"
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO message_audit_logs (message_id, channel_id, channel_type, from_uid, msg_type, payload_json, edit_history_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (message_id) DO NOTHING
		RETURNING created_at
	`, m.MessageID, m.ChannelID, m.ChannelType, m.FromUID, m.MsgType, m.PayloadJSON, m.EditHistoryJSON).Scan(&m.CreatedAt)
}

func (s *PostgresStore) GetAuditMessage(ctx context.Context, messageID string) (*models.AuditMessage, error) {
	var m models.AuditMessage
	err := s.pool.QueryRow(ctx, `
		SELECT message_id, channel_id, channel_type, from_uid, msg_type, payload_json,
		       is_edited, edit_history_json, is_recalled, recalled_by, recalled_at, created_at
		FROM message_audit_logs WHERE message_id = $1
	`, messageID).Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON,
		&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &m, err
}

func (s *PostgresStore) MarkMessageEdited(ctx context.Context, messageID, newPayloadJSON, editHistoryJSON string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE message_audit_logs
		SET payload_json = $2, is_edited = TRUE, edit_history_json = $3
		WHERE message_id = $1
	`, messageID, newPayloadJSON, editHistoryJSON)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) MarkMessageRecalled(ctx context.Context, messageID, recalledBy string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE message_audit_logs
		SET is_recalled = TRUE, recalled_by = $2, recalled_at = NOW()
		WHERE message_id = $1
	`, messageID, recalledBy)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) ListChannelMessages(ctx context.Context, channelID string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT message_id, channel_id, channel_type, from_uid, msg_type, payload_json,
		       is_edited, edit_history_json, is_recalled, recalled_by, recalled_at, created_at
		FROM message_audit_logs
		WHERE channel_id = $1 AND channel_type = $2
		ORDER BY created_at DESC LIMIT $3
	`, channelID, channelType, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	// Reverse to chronological ascending
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListRecalledMessages(ctx context.Context, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT message_id, channel_id, channel_type, from_uid, msg_type, payload_json,
		       is_edited, edit_history_json, is_recalled, recalled_by, recalled_at, created_at
		FROM message_audit_logs
		WHERE is_recalled = TRUE
		ORDER BY recalled_at DESC LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CreateFolder(ctx context.Context, f *models.Folder) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO folders (id, owner_uid, name, color_hex, icon_name, sort_order)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING created_at
	`, f.ID, f.OwnerUID, f.Name, f.ColorHex, f.IconName, f.SortOrder).Scan(&f.CreatedAt)
}

func (s *PostgresStore) UpdateFolder(ctx context.Context, ownerUID, folderID, name, colorHex, iconName string, sortOrder int) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE folders SET name = $3, color_hex = $4, icon_name = $5, sort_order = $6
		WHERE id = $1 AND owner_uid = $2
	`, folderID, ownerUID, name, colorHex, iconName, sortOrder)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) DeleteFolder(ctx context.Context, ownerUID, folderID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM folders WHERE id = $1 AND owner_uid = $2`, folderID, ownerUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) SetFolderItems(ctx context.Context, ownerUID, folderID string, items []models.FolderItem) error {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM folders WHERE id = $1 AND owner_uid = $2)`, folderID, ownerUID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM folder_items WHERE folder_id = $1`, folderID); err != nil {
		return err
	}
	for _, it := range items {
		if _, err := tx.Exec(ctx, `
			INSERT INTO folder_items (folder_id, channel_id, channel_type) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`, folderID, it.ChannelID, it.ChannelType); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) ListFolders(ctx context.Context, ownerUID string) ([]models.Folder, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, name, color_hex, icon_name, sort_order, created_at
		FROM folders WHERE owner_uid = $1 ORDER BY sort_order ASC, created_at ASC
	`, ownerUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	folders := make([]models.Folder, 0)
	for rows.Next() {
		var f models.Folder
		if err := rows.Scan(&f.ID, &f.OwnerUID, &f.Name, &f.ColorHex, &f.IconName, &f.SortOrder, &f.CreatedAt); err != nil {
			return nil, err
		}
		f.Items = make([]models.FolderItem, 0)
		folders = append(folders, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range folders {
		iRows, err := s.pool.Query(ctx, `SELECT channel_id, channel_type FROM folder_items WHERE folder_id = $1`, folders[i].ID)
		if err != nil {
			return nil, err
		}
		for iRows.Next() {
			var it models.FolderItem
			if err := iRows.Scan(&it.ChannelID, &it.ChannelType); err == nil {
				folders[i].Items = append(folders[i].Items, it)
			}
		}
		iRows.Close()
	}
	return folders, nil
}

func (s *PostgresStore) CreateQuickReply(ctx context.Context, qr *models.QuickReply) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO quick_replies (id, owner_uid, category, title, content)
		VALUES ($1, $2, $3, $4, $5) RETURNING created_at
	`, qr.ID, qr.OwnerUID, qr.Category, qr.Title, qr.Content).Scan(&qr.CreatedAt)
}

func (s *PostgresStore) ListQuickReplies(ctx context.Context, ownerUID string) ([]models.QuickReply, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, category, title, content, created_at
		FROM quick_replies WHERE owner_uid = $1 ORDER BY created_at DESC
	`, ownerUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.QuickReply, 0)
	for rows.Next() {
		var qr models.QuickReply
		if err := rows.Scan(&qr.ID, &qr.OwnerUID, &qr.Category, &qr.Title, &qr.Content, &qr.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, qr)
	}
	return out, rows.Err()
}

func (s *PostgresStore) DeleteQuickReply(ctx context.Context, ownerUID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM quick_replies WHERE id = $1 AND owner_uid = $2`, id, ownerUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) CreateBroadcastTask(ctx context.Context, task *models.BroadcastTask, targets []models.BroadcastTarget) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := tx.QueryRow(ctx, `
		INSERT INTO broadcast_tasks (id, owner_uid, title, template_text, media_file_id, media_type, throttle_ms, status, total_count)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING created_at
	`, task.ID, task.OwnerUID, task.Title, task.TemplateText, task.MediaFileID, task.MediaType, task.ThrottleMS, task.Status, len(targets)).Scan(&task.CreatedAt); err != nil {
		return err
	}
	for i := range targets {
		targets[i].TaskID = task.ID
		if err := tx.QueryRow(ctx, `
			INSERT INTO broadcast_targets (task_id, channel_id, channel_type, target_name, rendered_text, status)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING id
		`, task.ID, targets[i].ChannelID, targets[i].ChannelType, targets[i].TargetName, targets[i].RenderedText, targets[i].Status).Scan(&targets[i].ID); err != nil {
			return err
		}
	}
	task.TotalCount = len(targets)
	task.Targets = targets
	return tx.Commit(ctx)
}

func (s *PostgresStore) ListBroadcastTasks(ctx context.Context, ownerUID string, limit int) ([]models.BroadcastTask, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, title, template_text, media_file_id, media_type, throttle_ms, status,
		       total_count, sent_count, failed_count, created_at, completed_at
		FROM broadcast_tasks WHERE owner_uid = $1 ORDER BY created_at DESC LIMIT $2
	`, ownerUID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.BroadcastTask, 0)
	for rows.Next() {
		var t models.BroadcastTask
		if err := rows.Scan(&t.ID, &t.OwnerUID, &t.Title, &t.TemplateText, &t.MediaFileID, &t.MediaType, &t.ThrottleMS, &t.Status,
			&t.TotalCount, &t.SentCount, &t.FailedCount, &t.CreatedAt, &t.CompletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetBroadcastTask(ctx context.Context, ownerUID, taskID string) (*models.BroadcastTask, error) {
	var t models.BroadcastTask
	err := s.pool.QueryRow(ctx, `
		SELECT id, owner_uid, title, template_text, media_file_id, media_type, throttle_ms, status,
		       total_count, sent_count, failed_count, created_at, completed_at
		FROM broadcast_tasks WHERE id = $1 AND owner_uid = $2
	`, taskID, ownerUID).Scan(&t.ID, &t.OwnerUID, &t.Title, &t.TemplateText, &t.MediaFileID, &t.MediaType, &t.ThrottleMS, &t.Status,
		&t.TotalCount, &t.SentCount, &t.FailedCount, &t.CreatedAt, &t.CompletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, task_id, channel_id, channel_type, target_name, rendered_text, status, error_message, sent_at
		FROM broadcast_targets WHERE task_id = $1 ORDER BY id ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tg models.BroadcastTarget
		if err := rows.Scan(&tg.ID, &tg.TaskID, &tg.ChannelID, &tg.ChannelType, &tg.TargetName, &tg.RenderedText, &tg.Status, &tg.ErrorMessage, &tg.SentAt); err != nil {
			return nil, err
		}
		t.Targets = append(t.Targets, tg)
	}
	return &t, rows.Err()
}

func (s *PostgresStore) UpdateBroadcastTarget(ctx context.Context, targetID int64, status, errMsg string) error {
	var sentAt *time.Time
	if status == "sent" {
		now := time.Now()
		sentAt = &now
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE broadcast_targets SET status = $2, error_message = $3, sent_at = $4 WHERE id = $1
	`, targetID, status, errMsg, sentAt)
	return err
}

func (s *PostgresStore) UpdateBroadcastTaskStats(ctx context.Context, taskID, status string, sentCount, failedCount int, done bool) error {
	if done {
		_, err := s.pool.Exec(ctx, `
			UPDATE broadcast_tasks SET status = $2, sent_count = $3, failed_count = $4, completed_at = NOW() WHERE id = $1
		`, taskID, status, sentCount, failedCount)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE broadcast_tasks SET status = $2, sent_count = $3, failed_count = $4 WHERE id = $1
	`, taskID, status, sentCount, failedCount)
	return err
}

func (s *PostgresStore) SaveMediaFile(ctx context.Context, mf *models.MediaFile) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO media_files (file_id, uploader_uid, kind, file_name, mime_type, size_bytes, sha256, storage_key, duration_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING created_at
	`, mf.FileID, mf.UploaderUID, mf.Kind, mf.FileName, mf.MimeType, mf.SizeBytes, mf.SHA256, mf.StorageKey, mf.DurationMS).Scan(&mf.CreatedAt)
}

func (s *PostgresStore) GetMediaFile(ctx context.Context, fileID string) (*models.MediaFile, error) {
	var mf models.MediaFile
	err := s.pool.QueryRow(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, sha256, storage_key, duration_ms, created_at
		FROM media_files WHERE file_id = $1
	`, fileID).Scan(&mf.FileID, &mf.UploaderUID, &mf.Kind, &mf.FileName, &mf.MimeType, &mf.SizeBytes, &mf.SHA256, &mf.StorageKey, &mf.DurationMS, &mf.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &mf, err
}

func (s *PostgresStore) CreateRelease(ctx context.Context, rel *models.AppRelease) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO app_releases (platform, version_name, version_code, download_url, sha256, changelog, force_update)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, published_at
	`, rel.Platform, rel.VersionName, rel.VersionCode, rel.DownloadURL, rel.SHA256, rel.Changelog, rel.ForceUpdate).Scan(&rel.ID, &rel.PublishedAt)
}

func (s *PostgresStore) GetLatestRelease(ctx context.Context, platform string) (*models.AppRelease, error) {
	var rel models.AppRelease
	err := s.pool.QueryRow(ctx, `
		SELECT id, platform, version_name, version_code, download_url, sha256, changelog, force_update, published_at
		FROM app_releases WHERE platform = $1 ORDER BY version_code DESC, id DESC LIMIT 1
	`, platform).Scan(&rel.ID, &rel.Platform, &rel.VersionName, &rel.VersionCode, &rel.DownloadURL, &rel.SHA256, &rel.Changelog, &rel.ForceUpdate, &rel.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &rel, err
}
