package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// ==================== MemoryStore Round 14 (v4.6.5) Implementations ====================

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

// LeaveGroupWithSuccession removes uid from groupID. When the leaving member is the owner:
//   - If other members remain, ownership automatically transfers to the earliest-joined admin
//     (or earliest-joined regular member if there are no admins) and their role is promoted to "owner".
//   - If the owner was the sole remaining member, the group is dissolved (deleted) to prevent orphan groups.
func (m *MemoryStore) LeaveGroupWithSuccession(_ context.Context, groupID, uid string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return "", false, ErrNotFound
	}
	remaining := make([]string, 0, len(g.MemberUIDs))
	for _, u := range g.MemberUIDs {
		if u != uid {
			remaining = append(remaining, u)
		}
	}
	if g.OwnerUID == uid {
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
			return "", true, nil
		}
		// Pick earliest-joined admin first, else earliest-joined regular member.
		roles := m.groupMemberRoles[groupID]
		successor := ""
		for _, cand := range remaining {
			if roles != nil && roles[cand] == "admin" {
				successor = cand
				break
			}
		}
		if successor == "" {
			successor = remaining[0]
		}
		g.OwnerUID = successor
		if m.groupMemberRoles[groupID] == nil {
			m.groupMemberRoles[groupID] = make(map[string]string)
		}
		m.groupMemberRoles[groupID][successor] = "owner"
		delete(m.groupMemberRoles[groupID], uid)
		if ar := m.groupAdminRights[groupID]; ar != nil {
			delete(ar, uid)
		}
		g.MemberUIDs = remaining
		g.MemberCount = len(remaining)
		if set := m.groupMemberSet[groupID]; set != nil {
			delete(set, uid)
		}
		if ug := m.userGroups[uid]; ug != nil {
			delete(ug, groupID)
		}
		return successor, false, nil
	}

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
	return "", false, nil
}

// ==================== PostgresStore Round 14 (v4.6.5) Implementations ====================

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

	var ownerUID string
	if err := tx.QueryRow(ctx, `SELECT owner_uid FROM groups WHERE group_id = $1 FOR UPDATE`, groupID).Scan(&ownerUID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, ErrNotFound
		}
		return "", false, err
	}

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
			if errors.Is(err, pgx.ErrNoRows) {
				// Sole member leaving: dissolve the group.
				if _, delErr := tx.Exec(ctx, `DELETE FROM groups WHERE group_id = $1`, groupID); delErr != nil {
					return "", false, delErr
				}
				if err := tx.Commit(ctx); err != nil {
					return "", false, err
				}
				return "", true, nil
			}
			return "", false, err
		}

		if _, err := tx.Exec(ctx, `UPDATE groups SET owner_uid = $2 WHERE group_id = $1`, groupID, successor); err != nil {
			return "", false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE group_members SET role = 'owner' WHERE group_id = $1 AND user_uid = $2`, groupID, successor); err != nil {
			return "", false, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM group_members WHERE group_id = $1 AND user_uid = $2`, groupID, uid); err != nil {
			return "", false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE groups SET member_count = (SELECT COUNT(*) FROM group_members WHERE group_id = $1) WHERE group_id = $1`, groupID); err != nil {
			return "", false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return successor, false, nil
	}

	tag, err := tx.Exec(ctx, `DELETE FROM group_members WHERE group_id = $1 AND user_uid = $2`, groupID, uid)
	if err != nil {
		return "", false, err
	}
	if tag.RowsAffected() > 0 {
		if _, err := tx.Exec(ctx, `UPDATE groups SET member_count = (SELECT COUNT(*) FROM group_members WHERE group_id = $1) WHERE group_id = $1`, groupID); err != nil {
			return "", false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return "", false, nil
}
