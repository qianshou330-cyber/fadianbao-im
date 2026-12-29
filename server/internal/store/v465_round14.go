package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ==================== MemoryStore Round 14 / Round 30 Implementations ====================

func (m *MemoryStore) MarkMediaLocalEvicted(_ context.Context, fileID string, evicted bool) error {
	if fileID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if mf, ok := m.mediaFiles[fileID]; ok && mf != nil {
		mf.LocalEvicted = evicted
	}
	return nil
}

// pickGroupSuccessorLocked returns the earliest-joined non-banned admin (or earliest-joined non-banned
// regular member) from candidates. Caller must hold m.mu.
func (m *MemoryStore) pickGroupSuccessorLocked(groupID string, candidates []string) string {
	roles := m.groupMemberRoles[groupID]
	banned := m.groupBannedUIDs[groupID]
	var firstMember string
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if banned != nil {
			if _, isBanned := banned[cand]; isBanned {
				continue
			}
		}
		if roles != nil && roles[cand] == "admin" {
			return cand
		}
		if firstMember == "" {
			firstMember = cand
		}
	}
	if firstMember != "" {
		return firstMember
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return ""
}

// LeaveGroupWithSuccession removes uid from groupID. When the leaving member is the owner:
//   - If other members remain, ownership enters the official 7-day grace period: groups.owner_uid
//     remains set to the departing owner (so rejoin within 7 days restores ownership and day-7
//     SettlePendingGroupCreators performs the actual oldOwner -> pendingSuccessor transfer without
//     self-transfer), while the departing owner is removed from active members and PendingCreatorUID
//     + PendingCreatorAt are set to the earliest-joined admin (or earliest-joined member).
//   - If the leaving member was the sole remaining member, the group is dissolved to prevent orphan groups.
func (m *MemoryStore) LeaveGroupWithSuccession(_ context.Context, groupID, uid string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return "", false, ErrNotFound
	}
	if set := m.groupMemberSet[groupID]; set != nil {
		if _, isMember := set[uid]; !isMember {
			return "", false, nil
		}
	}
	remaining := make([]string, 0, len(g.MemberUIDs))
	for _, u := range g.MemberUIDs {
		if u != uid {
			remaining = append(remaining, u)
		}
	}
	if len(remaining) == 0 {
		// Sole member leaving: dissolve the group completely to prevent orphan groups.
		if ug := m.userGroups[uid]; ug != nil {
			delete(ug, groupID)
		}
		delete(m.groupMemberSet, groupID)
		delete(m.groupMemberRoles, groupID)
		delete(m.groupAdminRights, groupID)
		delete(m.groupMutedMembers, groupID)
		delete(m.groupMemberBannedRights, groupID)
		delete(m.groupMemberBannedUntil, groupID)
		delete(m.groupMemberPromotedBy, groupID)
		delete(m.groups, groupID)
		for tid, t := range m.forumTopics {
			if t.GroupID == groupID {
				delete(m.forumTopics, tid)
			}
		}
		for _, leftMap := range m.userLeftGroups {
			delete(leftMap, groupID)
		}
		return "", true, nil
	}

	now := time.Now().UTC()
	g.MemberUIDs = remaining
	g.MemberCount = len(remaining)
	if set := m.groupMemberSet[groupID]; set != nil {
		delete(set, uid)
	}
	if ug := m.userGroups[uid]; ug != nil {
		delete(ug, groupID)
	}
	if roles := m.groupMemberRoles[groupID]; roles != nil {
		delete(roles, uid)
	}
	if ar := m.groupAdminRights[groupID]; ar != nil {
		delete(ar, uid)
	}
	if m.userLeftGroups == nil {
		m.userLeftGroups = make(map[string]map[string]time.Time)
	}
	if m.userLeftGroups[uid] == nil {
		m.userLeftGroups[uid] = make(map[string]time.Time)
	}
	m.userLeftGroups[uid][groupID] = now

	if g.OwnerUID == uid {
		successor := m.pickGroupSuccessorLocked(groupID, remaining)
		// Official 2026-02 7-day grace period: preserve g.OwnerUID reference until day-7 settlement!
		g.PendingCreatorUID = successor
		t := now
		g.PendingCreatorAt = &t
		return successor, false, nil
	}
	// If the currently-pending successor left before day-7 settlement while owner is departed,
	// advance PendingCreatorUID to the next eligible remaining member.
	if g.PendingCreatorUID != "" && g.PendingCreatorUID == uid {
		nextSucc := m.pickGroupSuccessorLocked(groupID, remaining)
		g.PendingCreatorUID = nextSucc
		if nextSucc == "" {
			g.PendingCreatorAt = nil
		}
	}
	return "", false, nil
}

// ==================== PostgresStore Round 14 / Round 30 Implementations ====================

func (s *PostgresStore) MarkMediaLocalEvicted(ctx context.Context, fileID string, evicted bool) error {
	if fileID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE media_files SET local_evicted = $2 WHERE file_id = $1`, fileID, evicted)
	return err
}

func (s *PostgresStore) LeaveGroupWithSuccession(ctx context.Context, groupID, uid string) (string, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)

	var ownerUID, pendingUID string
	if err := tx.QueryRow(ctx, `SELECT owner_uid, COALESCE(pending_creator_uid, '') FROM groups WHERE group_id = $1 FOR UPDATE`, groupID).Scan(&ownerUID, &pendingUID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, ErrNotFound
		}
		return "", false, err
	}

	tag, err := tx.Exec(ctx, `DELETE FROM group_members WHERE group_id = $1 AND user_uid = $2`, groupID, uid)
	if err != nil {
		return "", false, err
	}
	if tag.RowsAffected() == 0 {
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return "", false, nil
	}

	var remainingCount int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM group_members WHERE group_id = $1`, groupID).Scan(&remainingCount); err != nil {
		return "", false, err
	}
	if remainingCount == 0 {
		// Sole member leaving: dissolve the group.
		if _, delErr := tx.Exec(ctx, `DELETE FROM groups WHERE group_id = $1`, groupID); delErr != nil {
			return "", false, delErr
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return "", true, nil
	}

	_, _ = tx.Exec(ctx, `
		INSERT INTO user_left_groups (user_uid, group_id, left_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (user_uid, group_id) DO UPDATE SET left_at = NOW()
	`, uid, groupID)

	if ownerUID == uid {
		var successor string
		err := tx.QueryRow(ctx, `
			SELECT user_uid
			FROM group_members
			WHERE group_id = $1 AND user_uid <> $2
			ORDER BY CASE WHEN role = 'admin' THEN 0 ELSE 1 END ASC, joined_at ASC, user_uid ASC
			LIMIT 1
		`, groupID, uid).Scan(&successor)
		if err != nil {
			return "", false, err
		}
		// Official 2026-02 7-day grace period: keep owner_uid until day-7 settlement!
		if _, err := tx.Exec(ctx, `
			UPDATE groups
			SET pending_creator_uid = $2,
			    pending_creator_at = NOW(),
			    member_count = $3
			WHERE group_id = $1
		`, groupID, successor, remainingCount); err != nil {
			return "", false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return successor, false, nil
	}

	if pendingUID != "" && pendingUID == uid {
		var nextSucc string
		_ = tx.QueryRow(ctx, `
			SELECT user_uid
			FROM group_members
			WHERE group_id = $1
			ORDER BY CASE WHEN role = 'admin' THEN 0 ELSE 1 END ASC, joined_at ASC, user_uid ASC
			LIMIT 1
		`, groupID).Scan(&nextSucc)
		if _, err := tx.Exec(ctx, `UPDATE groups SET pending_creator_uid = $2, member_count = $3 WHERE group_id = $1`, groupID, nextSucc, remainingCount); err != nil {
			return "", false, err
		}
	} else {
		if _, err := tx.Exec(ctx, `UPDATE groups SET member_count = $2 WHERE group_id = $1`, groupID, remainingCount); err != nil {
			return "", false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return "", false, nil
}
