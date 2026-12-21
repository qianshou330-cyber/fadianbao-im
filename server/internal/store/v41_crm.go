package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

// ============================================================================
// MemoryStore v4.1 Implementations (Admin CRM, Username Lock, Mute/Freeze, Batch)
// ============================================================================

func (m *MemoryStore) touchFriendLocked(userUID, peerUID string) {
	if userUID == "" || peerUID == "" {
		return
	}
	if m.friendUpdatedAt == nil {
		m.friendUpdatedAt = make(map[string]map[string]time.Time)
	}
	if m.friendUpdatedAt[userUID] == nil {
		m.friendUpdatedAt[userUID] = make(map[string]time.Time)
	}
	m.friendUpdatedAt[userUID][peerUID] = time.Now()
}

func (m *MemoryStore) GetFriendship(_ context.Context, userUID, peerUID string) (string, string, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var remark, note string
	var isFriend bool
	if fm := m.friends[userUID]; fm != nil {
		remark, isFriend = fm[peerUID]
	}
	if nm := m.contactNotes[userUID]; nm != nil {
		note = nm[peerUID]
	}
	return remark, note, isFriend, nil
}

func (m *MemoryStore) UpdateUsernameWithLock(_ context.Context, uid, newUsername string, lockAfter bool) (*models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	newUsername = strings.TrimSpace(newUsername)
	u, ok := m.users[uid]
	if !ok {
		return nil, ErrNotFound
	}
	// Saving the identical username is a no-op and must never consume the one-time lock.
	if strings.EqualFold(strings.TrimSpace(u.Username), newUsername) {
		cp := *u
		return &cp, nil
	}
	if lockAfter && u.UsernameLocked {
		return nil, ErrUsernameLocked
	}
	lk := strings.ToLower(newUsername)
	if existingUID, exists := m.usersByUsername[lk]; exists && existingUID != uid {
		return nil, ErrConflict
	}
	oldKey := strings.ToLower(strings.TrimSpace(u.Username))
	if oldKey != "" {
		delete(m.usersByUsername, oldKey)
	}
	u.Username = newUsername
	if lk != "" {
		m.usersByUsername[lk] = uid
	}
	if lockAfter {
		now := time.Now()
		u.UsernameLocked = true
		u.UsernameChangedAt = &now
	}
	cp := *u
	return &cp, nil
}

func (m *MemoryStore) SetUserUsernameLock(_ context.Context, uid string, locked bool) (*models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[uid]
	if !ok {
		return nil, ErrNotFound
	}
	u.UsernameLocked = locked
	cp := *u
	return &cp, nil
}

func (m *MemoryStore) AdminUpdateUserExtra(_ context.Context, uid string, patch models.AdminUserExtraPatch) (*models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[uid]
	if !ok {
		return nil, ErrNotFound
	}
	if patch.Username != nil {
		nu := strings.TrimSpace(*patch.Username)
		if nu != "" {
			lk := strings.ToLower(nu)
			if existingUID, exists := m.usersByUsername[lk]; exists && existingUID != uid {
				return nil, ErrConflict
			}
			oldKey := strings.ToLower(strings.TrimSpace(u.Username))
			if oldKey != "" {
				delete(m.usersByUsername, oldKey)
			}
			u.Username = nu
			m.usersByUsername[lk] = uid
		}
	}
	if patch.Phone != nil {
		np := strings.TrimSpace(*patch.Phone)
		if np != u.Phone {
			if np != "" {
				if existingUID, exists := m.usersByPhone[np]; exists && existingUID != uid {
					return nil, ErrConflict
				}
			}
			if u.Phone != "" {
				delete(m.usersByPhone, u.Phone)
			}
			u.Phone = np
			if np != "" {
				m.usersByPhone[np] = uid
			}
		}
	}
	if patch.UsernameLocked != nil {
		u.UsernameLocked = *patch.UsernameLocked
	}
	if patch.AdminRemark != nil {
		u.AdminRemark = strings.TrimSpace(*patch.AdminRemark)
	}
	if patch.SetMutedUntil {
		if patch.MutedUntil == nil {
			u.MutedUntil = nil
			if patch.MutedReason == nil {
				u.MutedReason = ""
			}
		} else {
			t := patch.MutedUntil.UTC()
			u.MutedUntil = &t
		}
	}
	if patch.MutedReason != nil {
		u.MutedReason = strings.TrimSpace(*patch.MutedReason)
	}
	if patch.Status != nil && strings.TrimSpace(*patch.Status) != "" {
		u.Status = strings.TrimSpace(*patch.Status)
	}
	cp := *u
	return &cp, nil
}

func roleFilterMatches(userRole, filterRole string) bool {
	fr := strings.TrimSpace(filterRole)
	if fr == "" {
		return true
	}
	for _, part := range strings.Split(fr, ",") {
		if strings.EqualFold(strings.TrimSpace(part), userRole) {
			return true
		}
	}
	return false
}

func (m *MemoryStore) collectStaffRemarksLocked(peerUID string, includeMembers bool) []models.StaffRemark {
	authors := make(map[string]struct{})
	for authorUID, fm := range m.friends {
		if _, ok := fm[peerUID]; ok {
			authors[authorUID] = struct{}{}
		}
	}
	for authorUID, nm := range m.contactNotes {
		if _, ok := nm[peerUID]; ok {
			authors[authorUID] = struct{}{}
		}
	}
	out := make([]models.StaffRemark, 0)
	for authorUID := range authors {
		author := m.users[authorUID]
		if author == nil {
			continue
		}
		if !includeMembers && !models.IsAdminRole(author.Role) {
			continue
		}
		var rem, note string
		if fm := m.friends[authorUID]; fm != nil {
			rem = strings.TrimSpace(fm[peerUID])
		}
		if nm := m.contactNotes[authorUID]; nm != nil {
			note = strings.TrimSpace(nm[peerUID])
		}
		if rem == "" && note == "" {
			continue
		}
		var upd time.Time
		if tm := m.friendUpdatedAt[authorUID]; tm != nil {
			upd = tm[peerUID]
		}
		if upd.IsZero() {
			upd = author.CreatedAt
		}
		out = append(out, models.StaffRemark{
			AuthorUID:      author.UID,
			AuthorUsername: author.Username,
			AuthorNickname: author.Nickname,
			AuthorRole:     author.Role,
			Remark:         rem,
			Note:           note,
			UpdatedAt:      upd,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].AuthorUID < out[j].AuthorUID
	})
	return out
}

func (m *MemoryStore) SearchAdminUsersCRM(_ context.Context, filter models.AdminUserCRMFilter) ([]models.AdminUserCRMRow, int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	now := time.Now()
	keywords := filter.Keywords()
	lowKWs := make([]string, len(keywords))
	for i, kw := range keywords {
		lowKWs[i] = strings.ToLower(kw)
	}
	var uidSet map[string]struct{}
	if len(filter.UIDs) > 0 {
		uidSet = make(map[string]struct{}, len(filter.UIDs))
		for _, id := range filter.UIDs {
			if id = strings.TrimSpace(id); id != "" {
				uidSet[id] = struct{}{}
			}
		}
	}
	stFilter := strings.ToLower(strings.TrimSpace(filter.Status))

	matched := make([]models.AdminUserCRMRow, 0)
	for _, u := range m.users {
		if models.IsSystemUser(u.UID, u.Role) {
			continue
		}
		if uidSet != nil {
			if _, ok := uidSet[u.UID]; !ok {
				continue
			}
		}
		if !roleFilterMatches(u.Role, filter.Role) {
			continue
		}
		switch stFilter {
		case "":
		case "muted":
			if !u.IsMuted(now) {
				continue
			}
		default:
			if !strings.EqualFold(u.Status, stFilter) {
				continue
			}
		}

		remarks := m.collectStaffRemarksLocked(u.UID, filter.IncludeMemberRemarks)
		if filter.RemarkOnly && strings.TrimSpace(u.AdminRemark) == "" && len(remarks) == 0 {
			continue
		}

		if len(lowKWs) > 0 {
			// Build searchable haystack slices per keyword (AND across keywords).
			allMatch := true
			for _, kw := range lowKWs {
				hit := strings.Contains(strings.ToLower(u.UID), kw) ||
					strings.Contains(strings.ToLower(u.Username), kw) ||
					strings.Contains(strings.ToLower(u.Nickname), kw) ||
					strings.Contains(strings.ToLower(u.Phone), kw) ||
					strings.Contains(strings.ToLower(u.InvitedByCode), kw) ||
					strings.Contains(strings.ToLower(u.AdminRemark), kw)
				if !hit {
					for _, sr := range remarks {
						if strings.Contains(strings.ToLower(sr.Remark), kw) ||
							strings.Contains(strings.ToLower(sr.Note), kw) {
							hit = true
							break
						}
					}
				}
				if !hit {
					allMatch = false
					break
				}
			}
			if !allMatch {
				continue
			}
		}

		row := models.NewAdminUserCRMRow(u)
		row.StaffRemarks = remarks
		matched = append(matched, row)
	}

	sort.Slice(matched, func(i, j int) bool { return matched[i].ID > matched[j].ID })
	total := len(matched)

	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return []models.AdminUserCRMRow{}, total, nil
	}
	if filter.Limit > 0 {
		end := offset + filter.Limit
		if end > total {
			end = total
		}
		return matched[offset:end], total, nil
	}
	return matched[offset:], total, nil
}

func (m *MemoryStore) BatchSetUserMute(_ context.Context, uids []string, mutedUntil *time.Time, reason string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	affected := 0
	trimmedReason := strings.TrimSpace(reason)
	for _, uid := range uids {
		u, ok := m.users[uid]
		if !ok || models.IsSystemUser(u.UID, u.Role) {
			continue
		}
		if mutedUntil == nil {
			u.MutedUntil = nil
			u.MutedReason = ""
		} else {
			t := mutedUntil.UTC()
			u.MutedUntil = &t
			u.MutedReason = trimmedReason
		}
		affected++
	}
	return affected, nil
}

func (m *MemoryStore) BatchSetUserStatus(_ context.Context, uids []string, status, reason string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	affected := 0
	trimmedStatus := strings.TrimSpace(status)
	trimmedReason := strings.TrimSpace(reason)
	for _, uid := range uids {
		u, ok := m.users[uid]
		if !ok || models.IsSystemUser(u.UID, u.Role) {
			continue
		}
		u.Status = trimmedStatus
		if trimmedStatus == "active" {
			u.DisabledReason = ""
		} else if trimmedReason != "" {
			u.DisabledReason = trimmedReason
		}
		affected++
	}
	return affected, nil
}

func (m *MemoryStore) BatchSetUsernameLock(_ context.Context, uids []string, locked bool) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	affected := 0
	for _, uid := range uids {
		u, ok := m.users[uid]
		if !ok || models.IsSystemUser(u.UID, u.Role) {
			continue
		}
		u.UsernameLocked = locked
		affected++
	}
	return affected, nil
}

func parsePersonChannelParticipants(channelID string) (string, string, bool) {
	if !strings.HasPrefix(channelID, "p:") {
		return "", "", false
	}
	parts := strings.Split(channelID, ":")
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

func (m *MemoryStore) BatchClearUserChatHistory(_ context.Context, uids []string, scope string, keepAudit bool, clearedBy, reason string) ([]models.ClearedChannel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(uids) == 0 {
		return []models.ClearedChannel{}, nil
	}
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope != "private" && scope != "group" {
		scope = "all"
	}
	uidSet := make(map[string]struct{}, len(uids))
	for _, uid := range uids {
		if uid != "" && uid != models.SystemServiceUID {
			uidSet[uid] = struct{}{}
		}
	}
	if len(uidSet) == 0 {
		return []models.ClearedChannel{}, nil
	}

	now := time.Now().UTC()
	if keepAudit && m.auditArchive == nil {
		m.auditArchive = make(map[string]models.ArchivedAuditMessage)
	}

	type chAccum struct {
		channelID   string
		channelType uint8
		clearAll    bool
		msgIDs      []string
		partSet     map[string]struct{}
	}
	accums := make(map[string]*chAccum)
	deletedMsgIDs := make(map[string]struct{})

	for msgID, msg := range m.messages {
		if msg == nil {
			continue
		}
		shouldDelete := false
		clearAll := false
		var participants []string

		if msg.ChannelType == models.ChannelTypePerson && (scope == "private" || scope == "all") {
			a, b, ok := parsePersonChannelParticipants(msg.ChannelID)
			if ok {
				_, hitA := uidSet[a]
				_, hitB := uidSet[b]
				if hitA || hitB {
					shouldDelete = true
					clearAll = true
					participants = []string{a, b}
				}
			} else if _, hitFrom := uidSet[msg.FromUID]; hitFrom {
				shouldDelete = true
				clearAll = true
				participants = []string{msg.FromUID}
			}
		} else if msg.ChannelType == models.ChannelTypeGroup && (scope == "group" || scope == "all") {
			if _, hitFrom := uidSet[msg.FromUID]; hitFrom {
				shouldDelete = true
				clearAll = false
				if grp := m.groups[msg.ChannelID]; grp != nil {
					participants = append(participants, grp.MemberUIDs...)
				}
				participants = append(participants, msg.FromUID)
			}
		}

		if !shouldDelete {
			continue
		}
		if keepAudit {
			m.auditArchive[msgID] = models.ArchivedAuditMessage{
				AuditMessage:  *msg,
				ClearedBy:     clearedBy,
				ClearedReason: reason,
				ArchivedAt:    now,
			}
		}
		deletedMsgIDs[msgID] = struct{}{}
		k := memChannelKey(msg.ChannelID, msg.ChannelType)
		ac, ok := accums[k]
		if !ok {
			ac = &chAccum{
				channelID:   msg.ChannelID,
				channelType: msg.ChannelType,
				clearAll:    clearAll,
				partSet:     make(map[string]struct{}),
			}
			accums[k] = ac
		}
		ac.msgIDs = append(ac.msgIDs, msgID)
		for _, p := range participants {
			if p != "" {
				ac.partSet[p] = struct{}{}
			}
		}
	}

	if len(deletedMsgIDs) == 0 {
		return []models.ClearedChannel{}, nil
	}

	// Remove from primary maps and channel buckets.
	for msgID := range deletedMsgIDs {
		delete(m.messages, msgID)
	}
	keptOrder := make([]string, 0, len(m.messageOrder))
	for _, msgID := range m.messageOrder {
		if _, gone := deletedMsgIDs[msgID]; !gone {
			keptOrder = append(keptOrder, msgID)
		}
	}
	m.messageOrder = keptOrder

	for k, ac := range accums {
		if ac.clearAll {
			delete(m.msgsByChannel, k)
		} else if bucket := m.msgsByChannel[k]; len(bucket) > 0 {
			kept := make([]*models.AuditMessage, 0, len(bucket))
			for _, msg := range bucket {
				if _, gone := deletedMsgIDs[msg.MessageID]; !gone {
					kept = append(kept, msg)
				}
			}
			if len(kept) == 0 {
				delete(m.msgsByChannel, k)
			} else {
				m.msgsByChannel[k] = kept
			}
		}
	}

	out := make([]models.ClearedChannel, 0, len(accums))
	for _, ac := range accums {
		parts := make([]string, 0, len(ac.partSet))
		for p := range ac.partSet {
			parts = append(parts, p)
		}
		sort.Strings(parts)
		out = append(out, models.ClearedChannel{
			ChannelID:    ac.channelID,
			ChannelType:  ac.channelType,
			MessageIDs:   ac.msgIDs,
			ClearAll:     ac.clearAll,
			Participants: parts,
		})
	}
	return out, nil
}

// ArchivedAuditCount is a helper for tests to verify keep_audit preservation on MemoryStore.
func (m *MemoryStore) ArchivedAuditCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.auditArchive)
}

// ============================================================================
// PostgresStore v4.1 Implementations
// ============================================================================

func (s *PostgresStore) GetFriendship(ctx context.Context, userUID, peerUID string) (string, string, bool, error) {
	var remark, note string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(remark, ''), COALESCE(note, '')
		FROM friendships
		WHERE user_uid = $1 AND peer_uid = $2
	`, userUID, peerUID).Scan(&remark, &note)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return remark, note, true, nil
}

func (s *PostgresStore) UpdateUsernameWithLock(ctx context.Context, uid, newUsername string, lockAfter bool) (*models.User, error) {
	newUsername = strings.TrimSpace(newUsername)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var curUsername string
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT username, username_locked FROM users WHERE uid = $1 FOR UPDATE`, uid).Scan(&curUsername, &locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	// Saving the identical username is a no-op and must never consume the one-time lock.
	if strings.EqualFold(strings.TrimSpace(curUsername), newUsername) {
		_ = tx.Rollback(ctx)
		return s.GetUserByUID(ctx, uid)
	}
	if lockAfter && locked {
		return nil, ErrUsernameLocked
	}
	var cnt int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE LOWER(username) = LOWER($1) AND uid <> $2`, newUsername, uid).Scan(&cnt); err != nil {
		return nil, err
	}
	if cnt > 0 {
		return nil, ErrConflict
	}
	if lockAfter {
		_, err = tx.Exec(ctx, `UPDATE users SET username = $2, username_locked = TRUE, username_changed_at = NOW() WHERE uid = $1`, uid, newUsername)
	} else {
		_, err = tx.Exec(ctx, `UPDATE users SET username = $2 WHERE uid = $1`, uid, newUsername)
	}
	if isUniqueViolation(err) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetUserByUID(ctx, uid)
}

func (s *PostgresStore) SetUserUsernameLock(ctx context.Context, uid string, locked bool) (*models.User, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE users SET username_locked = $2 WHERE uid = $1`, uid, locked)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.GetUserByUID(ctx, uid)
}

func (s *PostgresStore) AdminUpdateUserExtra(ctx context.Context, uid string, patch models.AdminUserExtraPatch) (*models.User, error) {
	sets := make([]string, 0, 8)
	args := []any{uid}
	idx := 2

	if patch.Username != nil && strings.TrimSpace(*patch.Username) != "" {
		nu := strings.TrimSpace(*patch.Username)
		var cnt int
		if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE LOWER(username) = LOWER($1) AND uid <> $2`, nu, uid).Scan(&cnt); err != nil {
			return nil, err
		}
		if cnt > 0 {
			return nil, ErrConflict
		}
		sets = append(sets, fmt.Sprintf("username = $%d", idx))
		args = append(args, nu)
		idx++
	}
	if patch.Phone != nil {
		np := strings.TrimSpace(*patch.Phone)
		if np != "" {
			var cnt int
			if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE phone = $1 AND uid <> $2`, np, uid).Scan(&cnt); err != nil {
				return nil, err
			}
			if cnt > 0 {
				return nil, ErrConflict
			}
		}
		sets = append(sets, fmt.Sprintf("phone = $%d", idx))
		args = append(args, np)
		idx++
	}
	if patch.UsernameLocked != nil {
		sets = append(sets, fmt.Sprintf("username_locked = $%d", idx))
		args = append(args, *patch.UsernameLocked)
		idx++
	}
	if patch.AdminRemark != nil {
		sets = append(sets, fmt.Sprintf("admin_remark = $%d", idx))
		args = append(args, strings.TrimSpace(*patch.AdminRemark))
		idx++
	}
	if patch.SetMutedUntil {
		if patch.MutedUntil == nil {
			sets = append(sets, "muted_until = NULL")
			if patch.MutedReason == nil {
				sets = append(sets, "muted_reason = ''")
			}
		} else {
			sets = append(sets, fmt.Sprintf("muted_until = $%d", idx))
			args = append(args, patch.MutedUntil.UTC())
			idx++
		}
	}
	if patch.MutedReason != nil {
		sets = append(sets, fmt.Sprintf("muted_reason = $%d", idx))
		args = append(args, strings.TrimSpace(*patch.MutedReason))
		idx++
	}
	if patch.Status != nil && strings.TrimSpace(*patch.Status) != "" {
		sets = append(sets, fmt.Sprintf("status = $%d", idx))
		args = append(args, strings.TrimSpace(*patch.Status))
		idx++
	}

	if len(sets) > 0 {
		q := "UPDATE users SET " + strings.Join(sets, ", ") + " WHERE uid = $1"
		tag, err := s.pool.Exec(ctx, q, args...)
		if isUniqueViolation(err) {
			return nil, ErrConflict
		}
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, ErrNotFound
		}
	}
	return s.GetUserByUID(ctx, uid)
}

func (s *PostgresStore) SearchAdminUsersCRM(ctx context.Context, filter models.AdminUserCRMFilter) ([]models.AdminUserCRMRow, int, error) {
	where := []string{"u.role <> 'system'", "u.uid <> 'sys_777000'"}
	args := make([]any, 0, 12)
	idx := 1

	if len(filter.UIDs) > 0 {
		cleanUIDs := make([]string, 0, len(filter.UIDs))
		for _, id := range filter.UIDs {
			if id = strings.TrimSpace(id); id != "" {
				cleanUIDs = append(cleanUIDs, id)
			}
		}
		if len(cleanUIDs) > 0 {
			where = append(where, fmt.Sprintf("u.uid = ANY($%d)", idx))
			args = append(args, cleanUIDs)
			idx++
		}
	}

	if fr := strings.TrimSpace(filter.Role); fr != "" {
		roles := make([]string, 0, 3)
		for _, part := range strings.Split(fr, ",") {
			if p := strings.TrimSpace(part); p != "" {
				roles = append(roles, p)
			}
		}
		if len(roles) == 1 {
			where = append(where, fmt.Sprintf("u.role = $%d", idx))
			args = append(args, roles[0])
			idx++
		} else if len(roles) > 1 {
			where = append(where, fmt.Sprintf("u.role = ANY($%d)", idx))
			args = append(args, roles)
			idx++
		}
	}

	switch strings.ToLower(strings.TrimSpace(filter.Status)) {
	case "":
	case "muted":
		where = append(where, "u.muted_until IS NOT NULL AND u.muted_until > NOW()")
	default:
		where = append(where, fmt.Sprintf("u.status = $%d", idx))
		args = append(args, strings.ToLower(strings.TrimSpace(filter.Status)))
		idx++
	}

	authorRoleCond := "a.role IN ('super_admin', 'admin')"
	if filter.IncludeMemberRemarks {
		authorRoleCond = "TRUE"
	}

	if filter.RemarkOnly {
		where = append(where, fmt.Sprintf(`(
			u.admin_remark <> '' OR EXISTS (
				SELECT 1 FROM friendships f
				JOIN users a ON a.uid = f.user_uid
				WHERE f.peer_uid = u.uid AND %s
				  AND (COALESCE(f.remark, '') <> '' OR COALESCE(f.note, '') <> '')
			)
		)`, authorRoleCond))
	}

	for _, kw := range filter.Keywords() {
		pat := "%" + kw + "%"
		where = append(where, fmt.Sprintf(`(
			u.uid ILIKE $%d OR u.username ILIKE $%d OR u.nickname ILIKE $%d OR
			u.phone ILIKE $%d OR u.invited_by_code ILIKE $%d OR u.admin_remark ILIKE $%d OR
			EXISTS (
				SELECT 1 FROM friendships f
				JOIN users a ON a.uid = f.user_uid
				WHERE f.peer_uid = u.uid AND %s
				  AND (f.remark ILIKE $%d OR f.note ILIKE $%d)
			)
		)`, idx, idx, idx, idx, idx, idx, authorRoleCond, idx, idx))
		args = append(args, pat)
		idx++
	}

	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM users u"+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return []models.AdminUserCRMRow{}, 0, nil
	}

	selectSQL := `
		SELECT u.id, u.uid, u.username, COALESCE(u.phone,''), u.nickname, COALESCE(u.avatar_url,''),
		       COALESCE(u.bio,''), u.role, u.status, COALESCE(u.disabled_reason,''), COALESCE(u.online_privacy,'everyone'),
		       u.username_locked, u.username_changed_at, u.muted_until, COALESCE(u.muted_reason,''),
		       COALESCE(u.admin_remark,''), COALESCE(u.invited_by_code,''), COALESCE(u.invited_by_uid,''),
		       u.created_at, u.last_seen_at
		FROM users u` + whereSQL + " ORDER BY u.id DESC"

	queryArgs := append([]any(nil), args...)
	if filter.Limit > 0 {
		selectSQL += fmt.Sprintf(" LIMIT $%d OFFSET $%d", idx, idx+1)
		off := filter.Offset
		if off < 0 {
			off = 0
		}
		queryArgs = append(queryArgs, filter.Limit, off)
	} else if filter.Offset > 0 {
		selectSQL += fmt.Sprintf(" OFFSET $%d", idx)
		queryArgs = append(queryArgs, filter.Offset)
	}

	rows, err := s.pool.Query(ctx, selectSQL, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	out := make([]models.AdminUserCRMRow, 0)
	uidIdx := make(map[string]int)
	uids := make([]string, 0)
	for rows.Next() {
		var r models.AdminUserCRMRow
		if err := rows.Scan(
			&r.ID, &r.UID, &r.Username, &r.Phone, &r.Nickname, &r.AvatarURL,
			&r.Bio, &r.Role, &r.Status, &r.DisabledReason, &r.OnlinePrivacy,
			&r.UsernameLocked, &r.UsernameChangedAt, &r.MutedUntil, &r.MutedReason,
			&r.AdminRemark, &r.InvitedByCode, &r.InvitedByUID,
			&r.CreatedAt, &r.LastSeenAt,
		); err != nil {
			rows.Close()
			return nil, 0, err
		}
		r.StaffRemarks = []models.StaffRemark{}
		uidIdx[r.UID] = len(out)
		uids = append(uids, r.UID)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()
	if len(uids) == 0 {
		return out, total, nil
	}

	remSQL := fmt.Sprintf(`
		SELECT f.peer_uid, a.uid, a.username, a.nickname, a.role,
		       COALESCE(f.remark, ''), COALESCE(f.note, ''), COALESCE(f.updated_at, f.created_at)
		FROM friendships f
		JOIN users a ON a.uid = f.user_uid
		WHERE f.peer_uid = ANY($1)
		  AND %s
		  AND (COALESCE(f.remark, '') <> '' OR COALESCE(f.note, '') <> '')
		ORDER BY COALESCE(f.updated_at, f.created_at) DESC, a.uid ASC
	`, authorRoleCond)
	rRows, err := s.pool.Query(ctx, remSQL, uids)
	if err != nil {
		return nil, 0, err
	}
	defer rRows.Close()
	for rRows.Next() {
		var peerUID string
		var sr models.StaffRemark
		if err := rRows.Scan(&peerUID, &sr.AuthorUID, &sr.AuthorUsername, &sr.AuthorNickname, &sr.AuthorRole, &sr.Remark, &sr.Note, &sr.UpdatedAt); err != nil {
			return nil, 0, err
		}
		if pos, ok := uidIdx[peerUID]; ok {
			out[pos].StaffRemarks = append(out[pos].StaffRemarks, sr)
		}
	}
	return out, total, rRows.Err()
}

func (s *PostgresStore) BatchSetUserMute(ctx context.Context, uids []string, mutedUntil *time.Time, reason string) (int, error) {
	if len(uids) == 0 {
		return 0, nil
	}
	if mutedUntil == nil {
		tag, err := s.pool.Exec(ctx, `UPDATE users SET muted_until = NULL, muted_reason = '' WHERE uid = ANY($1) AND role <> 'system' AND uid <> 'sys_777000'`, uids)
		return int(tag.RowsAffected()), err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE users SET muted_until = $2, muted_reason = $3 WHERE uid = ANY($1) AND role <> 'system' AND uid <> 'sys_777000'`, uids, mutedUntil.UTC(), strings.TrimSpace(reason))
	return int(tag.RowsAffected()), err
}

func (s *PostgresStore) BatchSetUserStatus(ctx context.Context, uids []string, status, reason string) (int, error) {
	if len(uids) == 0 {
		return 0, nil
	}
	status = strings.TrimSpace(status)
	reason = strings.TrimSpace(reason)
	if status == "active" {
		tag, err := s.pool.Exec(ctx, `UPDATE users SET status = 'active', disabled_reason = '' WHERE uid = ANY($1) AND role <> 'system' AND uid <> 'sys_777000'`, uids)
		return int(tag.RowsAffected()), err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE users SET status = $2, disabled_reason = CASE WHEN $3 <> '' THEN $3 ELSE disabled_reason END WHERE uid = ANY($1) AND role <> 'system' AND uid <> 'sys_777000'`, uids, status, reason)
	return int(tag.RowsAffected()), err
}

func (s *PostgresStore) BatchSetUsernameLock(ctx context.Context, uids []string, locked bool) (int, error) {
	if len(uids) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `UPDATE users SET username_locked = $2 WHERE uid = ANY($1) AND role <> 'system' AND uid <> 'sys_777000'`, uids, locked)
	return int(tag.RowsAffected()), err
}

func (s *PostgresStore) BatchClearUserChatHistory(ctx context.Context, uids []string, scope string, keepAudit bool, clearedBy, reason string) ([]models.ClearedChannel, error) {
	cleanUIDs := make([]string, 0, len(uids))
	for _, uid := range uids {
		if uid != "" && uid != models.SystemServiceUID {
			cleanUIDs = append(cleanUIDs, uid)
		}
	}
	uids = cleanUIDs
	if len(uids) == 0 {
		return []models.ClearedChannel{}, nil
	}
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope != "private" && scope != "group" {
		scope = "all"
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cond string
	switch scope {
	case "private":
		cond = `channel_type = 1 AND (split_part(channel_id, ':', 2) = ANY($1) OR split_part(channel_id, ':', 3) = ANY($1) OR from_uid = ANY($1))`
	case "group":
		cond = `channel_type = 2 AND from_uid = ANY($1)`
	default:
		cond = `(channel_type = 1 AND (split_part(channel_id, ':', 2) = ANY($1) OR split_part(channel_id, ':', 3) = ANY($1) OR from_uid = ANY($1))) OR (channel_type = 2 AND from_uid = ANY($1))`
	}

	if keepAudit {
		_, err = tx.Exec(ctx, `
			INSERT INTO message_audit_archive (message_id, channel_id, channel_type, from_uid, msg_type, payload_json, original_created_at, cleared_by, cleared_reason)
			SELECT message_id, channel_id, channel_type, from_uid, msg_type, payload_json, created_at, $2, $3
			FROM message_audit_logs
			WHERE `+cond+`
			ON CONFLICT (message_id) DO NOTHING
		`, uids, clearedBy, reason)
		if err != nil {
			return nil, err
		}
	}

	rows, err := tx.Query(ctx, `
		DELETE FROM message_audit_logs
		WHERE `+cond+`
		RETURNING message_id, channel_id, channel_type, from_uid
	`, uids)
	if err != nil {
		return nil, err
	}

	type chAccum struct {
		channelID   string
		channelType uint8
		clearAll    bool
		msgIDs      []string
		partSet     map[string]struct{}
	}
	accums := make(map[string]*chAccum)
	groupIDs := make(map[string]struct{})
	var allDeleted []models.AuditMessage
	for rows.Next() {
		var msgID, chID, fromUID string
		var chType uint8
		if err := rows.Scan(&msgID, &chID, &chType, &fromUID); err != nil {
			rows.Close()
			return nil, err
		}
		allDeleted = append(allDeleted, models.AuditMessage{
			MessageID:   msgID,
			ChannelID:   chID,
			ChannelType: chType,
			FromUID:     fromUID,
		})
		k := fmt.Sprintf("%d:%s", chType, chID)
		ac, ok := accums[k]
		if !ok {
			ac = &chAccum{
				channelID:   chID,
				channelType: chType,
				clearAll:    chType == models.ChannelTypePerson,
				partSet:     make(map[string]struct{}),
			}
			accums[k] = ac
		}
		ac.msgIDs = append(ac.msgIDs, msgID)
		if chType == models.ChannelTypePerson {
			if a, b, ok := parsePersonChannelParticipants(chID); ok {
				ac.partSet[a] = struct{}{}
				ac.partSet[b] = struct{}{}
			} else if fromUID != "" {
				ac.partSet[fromUID] = struct{}{}
			}
		} else if chType == models.ChannelTypeGroup {
			groupIDs[chID] = struct{}{}
			if fromUID != "" {
				ac.partSet[fromUID] = struct{}{}
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(groupIDs) > 0 {
		gList := make([]string, 0, len(groupIDs))
		for gid := range groupIDs {
			gList = append(gList, gid)
		}
		mRows, err := tx.Query(ctx, `SELECT group_id, user_uid FROM group_members WHERE group_id = ANY($1)`, gList)
		if err == nil {
			for mRows.Next() {
				var gid, memberUID string
				if mRows.Scan(&gid, &memberUID) == nil {
					if ac := accums[fmt.Sprintf("%d:%s", models.ChannelTypeGroup, gid)]; ac != nil && memberUID != "" {
						ac.partSet[memberUID] = struct{}{}
					}
				}
			}
			mRows.Close()
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	// SRV-20: Cascade-clean pins, reactions, comments, read receipts, hidden records, polls & mtproto_msg_ids.
	if len(allDeleted) > 0 {
		s.cleanupDeletedMessages(ctx, allDeleted)
	}

	out := make([]models.ClearedChannel, 0, len(accums))
	for _, ac := range accums {
		parts := make([]string, 0, len(ac.partSet))
		for p := range ac.partSet {
			parts = append(parts, p)
		}
		sort.Strings(parts)
		out = append(out, models.ClearedChannel{
			ChannelID:    ac.channelID,
			ChannelType:  ac.channelType,
			MessageIDs:   ac.msgIDs,
			ClearAll:     ac.clearAll,
			Participants: parts,
		})
	}
	return out, nil
}
