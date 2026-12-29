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

// ==================== MemoryStore Round 30 (v4.6.22) Implementations ====================

func (m *MemoryStore) SaveAIComposeToneForUser(_ context.Context, userUID string, toneID int64, save bool) (bool, error) {
	if strings.TrimSpace(userUID) == "" || toneID <= 0 {
		return false, ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.aiComposeTones[toneID]
	if !ok || t == nil {
		return false, ErrNotFound
	}
	if m.aiToneSaves == nil {
		m.aiToneSaves = make(map[string]map[int64]time.Time)
	}
	if save {
		if m.aiToneSaves[userUID] == nil {
			m.aiToneSaves[userUID] = make(map[int64]time.Time)
		}
		if _, exists := m.aiToneSaves[userUID][toneID]; exists {
			return false, nil
		}
		m.aiToneSaves[userUID][toneID] = time.Now().UTC()
		t.InstallsCount++
		return true, nil
	}
	if m.aiToneSaves[userUID] == nil {
		return false, nil
	}
	if _, exists := m.aiToneSaves[userUID][toneID]; !exists {
		return false, nil
	}
	delete(m.aiToneSaves[userUID], toneID)
	if t.InstallsCount > 0 {
		t.InstallsCount--
	}
	return true, nil
}

func (m *MemoryStore) ListSavedAIComposeTones(_ context.Context, userUID string) ([]models.AIComposeTone, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	saved := m.aiToneSaves[userUID]
	if len(saved) == 0 {
		return []models.AIComposeTone{}, nil
	}
	type item struct {
		tone    models.AIComposeTone
		savedAt time.Time
	}
	items := make([]item, 0, len(saved))
	for toneID, savedAt := range saved {
		if t, ok := m.aiComposeTones[toneID]; ok && t != nil {
			items = append(items, item{tone: *t, savedAt: savedAt})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].savedAt.Equal(items[j].savedAt) {
			return items[i].savedAt.Before(items[j].savedAt)
		}
		return items[i].tone.ID < items[j].tone.ID
	})
	out := make([]models.AIComposeTone, len(items))
	for i, it := range items {
		out[i] = it.tone
	}
	return out, nil
}

func (m *MemoryStore) ListUserAIChatStyles(_ context.Context, userUID string) (map[string]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	src := m.aiChatStyles[userUID]
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out, nil
}

func (m *MemoryStore) SetGroupTheme(_ context.Context, groupID, emoticon string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok || g == nil {
		return ErrNotFound
	}
	g.ThemeEmoticon = strings.TrimSpace(emoticon)
	return nil
}

func (m *MemoryStore) UpdateChatlistInvite(_ context.Context, ownerUID, slug, title string, groupIDs []string) (*models.ChatlistInvite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv, ok := m.chatlistInvites[slug]
	if !ok || inv == nil || inv.OwnerUID != ownerUID {
		return nil, ErrNotFound
	}
	if strings.TrimSpace(title) != "" {
		inv.Title = strings.TrimSpace(title)
	}
	if groupIDs != nil {
		inv.GroupIDs = append([]string(nil), groupIDs...)
	}
	cp := *inv
	cp.GroupIDs = append([]string(nil), inv.GroupIDs...)
	for _, gid := range cp.GroupIDs {
		if g, exists := m.groups[gid]; exists && g != nil {
			cp.Groups = append(cp.Groups, *g)
		}
	}
	return &cp, nil
}

func (m *MemoryStore) GetFutureGroupCreator(_ context.Context, groupID string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.groups[groupID]
	if !ok || g == nil {
		return "", ErrNotFound
	}
	candidates := make([]string, 0, len(g.MemberUIDs))
	for _, uid := range g.MemberUIDs {
		if uid != "" && uid != g.OwnerUID {
			candidates = append(candidates, uid)
		}
	}
	if len(candidates) == 0 {
		return "", nil
	}
	return m.pickGroupSuccessorLocked(groupID, candidates), nil
}

func (m *MemoryStore) ListLeftGroupsForUser(_ context.Context, userUID string, offset, limit int) ([]models.Group, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	leftMap := m.userLeftGroups[userUID]
	if len(leftMap) == 0 {
		return []models.Group{}, nil
	}
	type item struct {
		g      models.Group
		leftAt time.Time
	}
	items := make([]item, 0, len(leftMap))
	for gid, leftAt := range leftMap {
		if g, ok := m.groups[gid]; ok && g != nil {
			if set := m.groupMemberSet[gid]; set != nil {
				if _, active := set[userUID]; active {
					continue
				}
			}
			cp := *g
			cp.MemberCount = len(g.MemberUIDs)
			cp.MemberUIDs = nil
			items = append(items, item{g: cp, leftAt: leftAt})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].leftAt.Equal(items[j].leftAt) {
			return items[i].leftAt.After(items[j].leftAt)
		}
		return items[i].g.GroupID < items[j].g.GroupID
	})
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return []models.Group{}, nil
	}
	items = items[offset:]
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make([]models.Group, len(items))
	for i, it := range items {
		out[i] = it.g
	}
	return out, nil
}

// ==================== PostgresStore Round 30 (v4.6.22) Implementations ====================

func (s *PostgresStore) SaveAIComposeToneForUser(ctx context.Context, userUID string, toneID int64, save bool) (bool, error) {
	if strings.TrimSpace(userUID) == "" || toneID <= 0 {
		return false, ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var ownerUID string
	if err := tx.QueryRow(ctx, `SELECT owner_uid FROM ai_compose_tones WHERE id = $1`, toneID).Scan(&ownerUID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, err
	}
	if save {
		tag, err := tx.Exec(ctx, `
			INSERT INTO ai_tone_saves (user_uid, tone_id, created_at)
			VALUES ($1, $2, NOW())
			ON CONFLICT (user_uid, tone_id) DO NOTHING
		`, userUID, toneID)
		if err != nil {
			return false, err
		}
		changed := tag.RowsAffected() > 0
		if changed {
			if _, err := tx.Exec(ctx, `UPDATE ai_compose_tones SET installs_count = installs_count + 1 WHERE id = $1`, toneID); err != nil {
				return false, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return changed, nil
	}
	tag, err := tx.Exec(ctx, `DELETE FROM ai_tone_saves WHERE user_uid = $1 AND tone_id = $2`, userUID, toneID)
	if err != nil {
		return false, err
	}
	changed := tag.RowsAffected() > 0
	if changed {
		if _, err := tx.Exec(ctx, `UPDATE ai_compose_tones SET installs_count = GREATEST(0, installs_count - 1) WHERE id = $1`, toneID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return changed, nil
}

func (s *PostgresStore) ListSavedAIComposeTones(ctx context.Context, userUID string) ([]models.AIComposeTone, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.id, t.owner_uid, t.slug, t.title, t.prompt, t.emoji_id, t.display_author, t.installs_count, t.created_at
		FROM ai_tone_saves s
		JOIN ai_compose_tones t ON t.id = s.tone_id
		WHERE s.user_uid = $1
		ORDER BY s.created_at ASC, t.id ASC
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AIComposeTone, 0)
	for rows.Next() {
		var t models.AIComposeTone
		if err := rows.Scan(&t.ID, &t.OwnerUID, &t.Slug, &t.Title, &t.Prompt, &t.EmojiID, &t.DisplayAuthor, &t.InstallsCount, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListUserAIChatStyles(ctx context.Context, userUID string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT peer_key, style_json FROM ai_chat_styles WHERE user_uid = $1
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (s *PostgresStore) SetGroupTheme(ctx context.Context, groupID, emoticon string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE groups SET theme_emoticon = $2 WHERE group_id = $1`, groupID, strings.TrimSpace(emoticon))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) UpdateChatlistInvite(ctx context.Context, ownerUID, slug, title string, groupIDs []string) (*models.ChatlistInvite, error) {
	var curTitle, curGroupsJSON string
	if err := s.pool.QueryRow(ctx, `
		SELECT title, group_ids_json FROM chatlist_invites WHERE slug = $1 AND owner_uid = $2
	`, slug, ownerUID).Scan(&curTitle, &curGroupsJSON); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	nextTitle := curTitle
	if strings.TrimSpace(title) != "" {
		nextTitle = strings.TrimSpace(title)
	}
	nextGroupsJSON := curGroupsJSON
	if groupIDs != nil {
		b, _ := json.Marshal(groupIDs)
		nextGroupsJSON = string(b)
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE chatlist_invites SET title = $3, group_ids_json = $4
		WHERE slug = $1 AND owner_uid = $2
	`, slug, ownerUID, nextTitle, nextGroupsJSON); err != nil {
		return nil, err
	}
	return s.GetChatlistInvite(ctx, slug)
}

func (s *PostgresStore) GetFutureGroupCreator(ctx context.Context, groupID string) (string, error) {
	var ownerUID string
	if err := s.pool.QueryRow(ctx, `SELECT owner_uid FROM groups WHERE group_id = $1`, groupID).Scan(&ownerUID); err != nil {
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
	return successor, nil
}

func (s *PostgresStore) ListLeftGroupsForUser(ctx context.Context, userUID string, offset, limit int) ([]models.Group, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT g.group_id, g.name, g.kind, g.description, g.avatar_url,
		       COALESCE(g.video_file_id,''), COALESCE(g.video_start_ts,0), COALESCE(g.video_emoji_markup::text,''),
		       g.owner_uid,
		       g.announcement, g.invite_slug, g.public_username, g.slow_mode_sec, COALESCE(g.history_ttl_sec, 0), g.is_muted_all, g.protect_content,
		       g.participants_hidden, g.signatures_enabled, g.join_request_required,
		       g.pre_history_hidden, g.enabled_reactions_json, g.linked_discussion_group_id,
		       g.join_to_send, g.view_forum_as_messages, COALESCE(g.default_banned_rights_json, ''),
		       COALESCE(g.allow_member_edit_rank, TRUE), COALESCE(g.pending_creator_uid, ''), g.pending_creator_at,
		       COALESCE(g.theme_emoticon, ''),
		       g.member_count, g.created_at
		FROM user_left_groups ulg
		JOIN groups g ON g.group_id = ulg.group_id
		WHERE ulg.user_uid = $1
		  AND NOT EXISTS (
			SELECT 1 FROM group_members gm WHERE gm.group_id = g.group_id AND gm.user_uid = $1
		  )
		ORDER BY ulg.left_at DESC, g.group_id ASC
		LIMIT $2 OFFSET $3
	`, userUID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.Group, 0)
	for rows.Next() {
		var g models.Group
		if err := rows.Scan(&g.GroupID, &g.Name, &g.Kind, &g.Description, &g.AvatarURL,
			&g.VideoFileID, &g.VideoStartTS, &g.VideoEmojiMarkup,
			&g.OwnerUID,
			&g.Announcement, &g.InviteSlug, &g.PublicUsername, &g.SlowModeSec, &g.HistoryTTLSec, &g.IsMutedAll, &g.ProtectContent,
			&g.ParticipantsHidden, &g.SignaturesEnabled, &g.JoinRequestRequired,
			&g.PreHistoryHidden, &g.EnabledReactionsJSON, &g.LinkedDiscussionGroupID,
			&g.JoinToSend, &g.ViewForumAsMessages, &g.DefaultBannedRightsJSON,
			&g.AllowMemberEditRank, &g.PendingCreatorUID, &g.PendingCreatorAt,
			&g.ThemeEmoticon,
			&g.MemberCount, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
