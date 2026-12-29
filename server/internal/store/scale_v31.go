package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func canonicalPersonAuditKey(uidA, uidB string) string {
	if uidA < uidB {
		return "p:" + uidA + ":" + uidB
	}
	return "p:" + uidB + ":" + uidA
}

func draftMapKey(userUID, channelID string, channelType uint8) string {
	return fmt.Sprintf("%s:%d:%s", userUID, channelType, channelID)
}

func prefMapKey(userUID, channelID string, channelType uint8) string {
	return fmt.Sprintf("%s:%d:%s", userUID, channelType, channelID)
}

func parseOffsetCursor(cursor string) int {
	n, err := strconv.Atoi(strings.TrimSpace(cursor))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ============================================================================
// MemoryStore v3.1 Implementations (O(1) / O(log N) for 50K+ Scale)
// ============================================================================

func (m *MemoryStore) ListDialogs(_ context.Context, userUID string, archived bool, cursor string, limit int) ([]models.DialogSummary, string, error) {
	if limit <= 0 {
		limit = 30
	} else if limit > 500 {
		limit = 500
	}
	offset := parseOffsetCursor(cursor)

	m.mu.RLock()
	defer m.mu.RUnlock()

	// Helper to look up pref & draft without allocations
	getPref := func(chID string, chType uint8) models.ChannelPref {
		return m.channelPrefs[prefMapKey(userUID, chID, chType)]
	}
	getDraft := func(chID string, chType uint8) models.UserDraft {
		return m.drafts[draftMapKey(userUID, chID, chType)]
	}

	// Determine whether recalled messages remain visible to viewerUID under active AntiRecall settings.
	retainRecalled := false
	if models.EffectiveAntiRecallMode(m.settings) == models.AntiRecallModeKeepWithNotice {
		switch m.settings.AntiRecallPolicy {
		case models.PolicyAllUsers:
			retainRecalled = true
		case models.PolicyAdminsOnly:
			if vu := m.users[userUID]; vu != nil && models.IsAdminRole(vu.Role) {
				retainRecalled = true
			}
		}
	}
	latestVisible := func(auditChID string, bucket []*models.AuditMessage) (*models.AuditMessage, []*models.AuditMessage) {
		if len(bucket) == 0 {
			return nil, nil
		}
		var visible []*models.AuditMessage
		var last *models.AuditMessage
		for i := len(bucket) - 1; i >= 0; i-- {
			msg := bucket[i]
			if msg == nil {
				continue
			}
			if !retainRecalled && msg.IsRecalled {
				continue
			}
			if m.isHiddenForViewerLocked(userUID, auditChID, msg) {
				continue
			}
			if last == nil {
				cp := *msg
				last = &cp
			}
			visible = append(visible, msg)
			if len(visible) >= 100 {
				break
			}
		}
		// Reverse visible slice to chronological order for unread scan
		for l, r := 0, len(visible)-1; l < r; l, r = l+1, r-1 {
			visible[l], visible[r] = visible[r], visible[l]
		}
		return last, visible
	}

	// Collect active dialogs (groups + friends with messages/pins/drafts) first
	active := make([]models.DialogSummary, 0, 64)
	seenPeer := make(map[string]struct{}, 64)

	// 1. User's groups via O(G) userGroups index
	if gids := m.userGroups[userUID]; len(gids) > 0 {
		for gid := range gids {
			g, ok := m.groups[gid]
			if !ok {
				continue
			}
			pref := getPref(gid, models.ChannelTypeGroup)
			if pref.IsArchived != archived {
				continue
			}
			cp := *g
			cp.MemberCount = len(g.MemberUIDs)
			cp.MemberUIDs = nil // Never embed 50k UIDs in dialog list
			lastAt := g.CreatedAt
			bucket := m.msgsByChannel[memChannelKey(gid, models.ChannelTypeGroup)]
			lastMsg, visBucket := latestVisible(gid, bucket)
			if lastMsg != nil {
				lastAt = lastMsg.CreatedAt
			}
			d := getDraft(gid, models.ChannelTypeGroup)
			if !d.UpdatedAt.IsZero() && d.UpdatedAt.After(lastAt) && d.Text != "" {
				lastAt = d.UpdatedAt
			}
			var draftAt *time.Time
			if d.Text != "" && !d.UpdatedAt.IsZero() {
				dt := d.UpdatedAt
				draftAt = &dt
			}
			ds := models.DialogSummary{
				ChannelID:      gid,
				ChannelType:    models.ChannelTypeGroup,
				Group:          &cp,
				LastMessage:    lastMsg,
				LastMessageAt:  lastAt,
				IsPinned:       pref.IsPinned,
				IsArchived:     pref.IsArchived,
				IsMuted:        pref.IsMuted,
				MuteUntil:      pref.MuteUntil,
				MarkedUnread:   pref.MarkedUnread,
				ProtectContent: pref.ProtectContent || g.ProtectContent,
				DraftText:      d.Text,
				DraftReplyTo:   d.ReplyToMsgID,
				DraftUpdatedAt: draftAt,
			}
			m.enrichMemoryDialogReadStateLocked(&ds, gid, userUID, visBucket)
			active = append(active, ds)
		}
	}

	// 2. Friends: fast-path scan only checks bucket existence O(1) per friend,
	// avoiding sorting 50,000 silent friends unless offset reaches into them!
	friendsMap := m.friends[userUID]
	silentPeerUIDs := make([]string, 0)
	for peerUID, remark := range friendsMap {
		u, ok := m.users[peerUID]
		if !ok {
			continue
		}
		pref := getPref(peerUID, models.ChannelTypePerson)
		if pref.IsArchived != archived {
			continue
		}
		auditKey := canonicalPersonAuditKey(userUID, peerUID)
		bucket := m.msgsByChannel[memChannelKey(auditKey, models.ChannelTypePerson)]
		lastMsg, visBucket := latestVisible(auditKey, bucket)
		d := getDraft(peerUID, models.ChannelTypePerson)
		if lastMsg != nil || pref.IsPinned || pref.MarkedUnread || d.Text != "" {
			seenPeer[peerUID] = struct{}{}
			lastAt := u.CreatedAt
			if lastMsg != nil {
				lastAt = lastMsg.CreatedAt
			}
			if !d.UpdatedAt.IsZero() && d.UpdatedAt.After(lastAt) && d.Text != "" {
				lastAt = d.UpdatedAt
			}
			contact := models.Contact{
				UID:        u.UID,
				Username:   u.Username,
				Phone:      u.Phone,
				Nickname:   u.Nickname,
				AvatarURL:  u.AvatarURL,
				Bio:        u.Bio,
				Role:       u.Role,
				Remark:     remark,
				Note:       m.contactNotes[userUID][peerUID],
				LastSeenAt: u.LastSeenAt,
			}
			var draftAt *time.Time
			if d.Text != "" && !d.UpdatedAt.IsZero() {
				dt := d.UpdatedAt
				draftAt = &dt
			}
			ds := models.DialogSummary{
				ChannelID:      peerUID,
				ChannelType:    models.ChannelTypePerson,
				PeerUser:       &contact,
				LastMessage:    lastMsg,
				LastMessageAt:  lastAt,
				IsPinned:       pref.IsPinned,
				IsArchived:     pref.IsArchived,
				IsMuted:        pref.IsMuted,
				MuteUntil:      pref.MuteUntil,
				MarkedUnread:   pref.MarkedUnread,
				ProtectContent: pref.ProtectContent,
				DraftText:      d.Text,
				DraftReplyTo:   d.ReplyToMsgID,
				DraftUpdatedAt: draftAt,
			}
			m.enrichMemoryDialogReadStateLocked(&ds, auditKey, userUID, visBucket)
			active = append(active, ds)
		} else {
			silentPeerUIDs = append(silentPeerUIDs, peerUID)
		}
	}

	// 2b. Include Saved Messages (self-chat) and historical non-friend DMs that have messages
	// so restarting after a language-pack switch NEVER drops Saved Messages or past DM history!
	for key, bucket := range m.msgsByChannel {
		if len(bucket) == 0 || !strings.HasPrefix(key, "1:p:") {
			continue
		}
		auditKey := strings.TrimPrefix(key, "1:")
		parts := strings.Split(auditKey, ":")
		if len(parts) != 3 {
			continue
		}
		var peerUID string
		if parts[1] == userUID && parts[2] == userUID {
			peerUID = userUID
		} else if parts[1] == userUID {
			peerUID = parts[2]
		} else if parts[2] == userUID {
			peerUID = parts[1]
		} else {
			continue
		}
		if _, exists := seenPeer[peerUID]; exists {
			continue
		}
		u, ok := m.users[peerUID]
		if !ok {
			continue
		}
		pref := getPref(peerUID, models.ChannelTypePerson)
		if pref.IsArchived != archived {
			continue
		}
		lastMsg, visBucket := latestVisible(auditKey, bucket)
		d := getDraft(peerUID, models.ChannelTypePerson)
		if lastMsg == nil && !pref.IsPinned && !pref.MarkedUnread && d.Text == "" {
			continue
		}
		seenPeer[peerUID] = struct{}{}
		lastAt := u.CreatedAt
		if lastMsg != nil {
			lastAt = lastMsg.CreatedAt
		}
		if !d.UpdatedAt.IsZero() && d.UpdatedAt.After(lastAt) && d.Text != "" {
			lastAt = d.UpdatedAt
		}
		contact := models.Contact{
			UID:        u.UID,
			Username:   u.Username,
			Phone:      u.Phone,
			Nickname:   u.Nickname,
			AvatarURL:  u.AvatarURL,
			Bio:        u.Bio,
			Role:       u.Role,
			Remark:     friendsMap[peerUID],
			Note:       m.contactNotes[userUID][peerUID],
			LastSeenAt: u.LastSeenAt,
		}
		var draftAt *time.Time
		if d.Text != "" && !d.UpdatedAt.IsZero() {
			dt := d.UpdatedAt
			draftAt = &dt
		}
		ds := models.DialogSummary{
			ChannelID:      peerUID,
			ChannelType:    models.ChannelTypePerson,
			PeerUser:       &contact,
			LastMessage:    lastMsg,
			LastMessageAt:  lastAt,
			IsPinned:       pref.IsPinned,
			IsArchived:     pref.IsArchived,
			IsMuted:        pref.IsMuted,
			MuteUntil:      pref.MuteUntil,
			MarkedUnread:   pref.MarkedUnread,
			ProtectContent: pref.ProtectContent,
			DraftText:      d.Text,
			DraftReplyTo:   d.ReplyToMsgID,
			DraftUpdatedAt: draftAt,
		}
		m.enrichMemoryDialogReadStateLocked(&ds, auditKey, userUID, visBucket)
		active = append(active, ds)
	}

	// Sort only the active dialogs (usually dozens/hundreds, sub-millisecond!)
	sort.Slice(active, func(i, j int) bool {
		if active[i].IsPinned != active[j].IsPinned {
			return active[i].IsPinned
		}
		if !active[i].LastMessageAt.Equal(active[j].LastMessageAt) {
			return active[i].LastMessageAt.After(active[j].LastMessageAt)
		}
		return active[i].ChannelID < active[j].ChannelID
	})

	totalCount := len(active) + len(silentPeerUIDs)
	if offset >= totalCount {
		return []models.DialogSummary{}, "", nil
	}

	end := offset + limit
	if end > totalCount {
		end = totalCount
	}

	out := make([]models.DialogSummary, 0, end-offset)
	if offset < len(active) {
		aEnd := end
		if aEnd > len(active) {
			aEnd = len(active)
		}
		out = append(out, active[offset:aEnd]...)
	}

	if len(out) < limit && len(silentPeerUIDs) > 0 {
		// Sort silent UIDs deterministically only when needed for pagination into silent contacts
		sort.Strings(silentPeerUIDs)
		sStart := 0
		if offset > len(active) {
			sStart = offset - len(active)
		}
		need := limit - len(out)
		sEnd := sStart + need
		if sEnd > len(silentPeerUIDs) {
			sEnd = len(silentPeerUIDs)
		}
		for i := sStart; i < sEnd; i++ {
			peerUID := silentPeerUIDs[i]
			if _, dup := seenPeer[peerUID]; dup {
				continue
			}
			u := m.users[peerUID]
			if u == nil {
				continue
			}
			pref := getPref(peerUID, models.ChannelTypePerson)
			contact := models.Contact{
				UID:        u.UID,
				Username:   u.Username,
				Phone:      u.Phone,
				Nickname:   u.Nickname,
				AvatarURL:  u.AvatarURL,
				Bio:        u.Bio,
				Role:       u.Role,
				Remark:     friendsMap[peerUID],
				Note:       m.contactNotes[userUID][peerUID],
				LastSeenAt: u.LastSeenAt,
			}
			out = append(out, models.DialogSummary{
				ChannelID:      peerUID,
				ChannelType:    models.ChannelTypePerson,
				PeerUser:       &contact,
				LastMessageAt:  u.CreatedAt,
				IsPinned:       pref.IsPinned,
				IsArchived:     pref.IsArchived,
				IsMuted:        pref.IsMuted,
				MuteUntil:      pref.MuteUntil,
				MarkedUnread:   pref.MarkedUnread,
				ProtectContent: pref.ProtectContent,
			})
		}
	}

	nextCursor := ""
	if end < totalCount {
		nextCursor = strconv.Itoa(end)
	}
	return out, nextCursor, nil
}

func (m *MemoryStore) ListContactsPaginated(_ context.Context, userUID, query, cursor string, limit int) ([]models.Contact, string, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := parseOffsetCursor(cursor)
	q := strings.ToLower(strings.TrimSpace(query))

	m.mu.RLock()
	defer m.mu.RUnlock()

	fmap := m.friends[userUID]
	matched := make([]models.Contact, 0)
	if q == "" {
		total := len(fmap)
		if offset >= total {
			return []models.Contact{}, "", total, nil
		}
		uids := make([]string, 0, total)
		for peerUID := range fmap {
			uids = append(uids, peerUID)
		}
		sort.Strings(uids)
		end := offset + limit
		if end > len(uids) {
			end = len(uids)
		}
		for i := offset; i < end; i++ {
			peerUID := uids[i]
			if u, ok := m.users[peerUID]; ok {
				_, peerHasMe := m.friends[peerUID][userUID]
				matched = append(matched, models.Contact{
					FdbID:           models.ComputeUserFdbID(u),
					UID:             u.UID,
					Username:        u.Username,
					Phone:           u.Phone,
					Nickname:        u.Nickname,
					AvatarURL:       u.AvatarURL,
					Bio:             u.Bio,
					Role:            u.Role,
					Remark:          fmap[peerUID],
					Note:            m.contactNotes[userUID][peerUID],
					IsMutualContact: peerHasMe,
					LastSeenAt:      u.LastSeenAt,
				})
			}
		}
		next := ""
		if end < total {
			next = strconv.Itoa(end)
		}
		return matched, next, total, nil
	}

	for peerUID, remark := range fmap {
		u, ok := m.users[peerUID]
		if !ok {
			continue
		}
		note := m.contactNotes[userUID][peerUID]
		if strings.Contains(strings.ToLower(u.Username), q) ||
			strings.Contains(strings.ToLower(u.Nickname), q) ||
			strings.Contains(strings.ToLower(remark), q) ||
			strings.Contains(strings.ToLower(note), q) {
			_, peerHasMe := m.friends[peerUID][userUID]
			matched = append(matched, models.Contact{
				FdbID:           models.ComputeUserFdbID(u),
				UID:             u.UID,
				Username:        u.Username,
				Phone:           u.Phone,
				Nickname:        u.Nickname,
				AvatarURL:       u.AvatarURL,
				Bio:             u.Bio,
				Role:            u.Role,
				Remark:          remark,
				Note:            note,
				IsMutualContact: peerHasMe,
				LastSeenAt:      u.LastSeenAt,
			})
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].UID < matched[j].UID })
	total := len(matched)
	if offset >= total {
		return []models.Contact{}, "", total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	next := ""
	if end < total {
		next = strconv.Itoa(end)
	}
	return matched[offset:end], next, total, nil
}

func (m *MemoryStore) UpdateContactRemark(_ context.Context, userUID, peerUID, remark string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.friends[userUID] == nil {
		return ErrNotFound
	}
	if _, ok := m.friends[userUID][peerUID]; !ok {
		return ErrNotFound
	}
	m.friends[userUID][peerUID] = remark
	m.touchFriendLocked(userUID, peerUID)
	return nil
}

func (m *MemoryStore) DeleteContact(_ context.Context, userUID, peerUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.friends[userUID] != nil {
		delete(m.friends[userUID], peerUID)
	}
	return nil
}

func (m *MemoryStore) ListGroupIDsForUser(_ context.Context, userUID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	gids := m.userGroups[userUID]
	out := make([]string, 0, len(gids))
	for gid := range gids {
		out = append(out, gid)
	}
	return out, nil
}

func (m *MemoryStore) ListGroupMembersPaginated(_ context.Context, groupID, query, cursor string, limit int) ([]models.GroupMemberInfo, string, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := parseOffsetCursor(cursor)
	q := strings.ToLower(strings.TrimSpace(query))

	m.mu.RLock()
	defer m.mu.RUnlock()

	g, ok := m.groups[groupID]
	if !ok {
		return nil, "", 0, ErrNotFound
	}

	mutedMap := m.groupMutedMembers[groupID]
	buildInfo := func(uid string) models.GroupMemberInfo {
		u := m.users[uid]
		role := "member"
		if uid == g.OwnerUID {
			role = "owner"
		} else if roles := m.groupMemberRoles[groupID]; roles != nil && roles[uid] != "" {
			role = roles[uid]
		}
		var rights map[string]bool
		if rm := m.groupAdminRights[groupID]; rm != nil && rm[uid] != nil {
			rights = make(map[string]bool, len(rm[uid]))
			for k, v := range rm[uid] {
				rights[k] = v
			}
		}
		var promotedBy, bannedJSON string
		var bannedUntil *time.Time
		if pm := m.groupMemberPromotedBy[groupID]; pm != nil {
			promotedBy = pm[uid]
		}
		if bm := m.groupMemberBannedRights[groupID]; bm != nil {
			bannedJSON = bm[uid]
		}
		if um := m.groupMemberBannedUntil[groupID]; um != nil && um[uid] != nil {
			t := *um[uid]
			bannedUntil = &t
		}
		joinedAt := g.CreatedAt
		if jm := m.groupMemberJoinedAt[groupID]; jm != nil {
			if jt, ok := jm[uid]; ok && !jt.IsZero() {
				joinedAt = jt
			}
		}
		info := models.GroupMemberInfo{
			UID:              uid,
			Role:             role,
			CustomTitle:      g.MemberTitles[uid],
			CustomRank:       g.MemberTitles[uid],
			IsMuted:          mutedMap[uid],
			AdminRights:      rights,
			PromotedBy:       promotedBy,
			BannedRightsJSON: bannedJSON,
			BannedUntil:      bannedUntil,
			JoinedAt:         joinedAt,
		}
		if u != nil {
			info.Username = u.Username
			info.Phone = u.Phone
			info.Nickname = u.Nickname
			info.AvatarURL = u.AvatarURL
			info.Bio = u.Bio
			info.LastSeenAt = u.LastSeenAt
		}
		return info
	}
	if q == "" {
		total := len(g.MemberUIDs)
		if offset >= total {
			return []models.GroupMemberInfo{}, "", total, nil
		}
		end := offset + limit
		if end > total {
			end = total
		}
		out := make([]models.GroupMemberInfo, 0, end-offset)
		for i := offset; i < end; i++ {
			out = append(out, buildInfo(g.MemberUIDs[i]))
		}
		next := ""
		if end < total {
			next = strconv.Itoa(end)
		}
		return out, next, total, nil
	}

	matched := make([]models.GroupMemberInfo, 0)
	for _, uid := range g.MemberUIDs {
		u := m.users[uid]
		if u == nil {
			continue
		}
		if strings.Contains(strings.ToLower(u.Username), q) ||
			strings.Contains(strings.ToLower(u.Nickname), q) {
			matched = append(matched, buildInfo(uid))
		}
	}
	total := len(matched)
	if offset >= total {
		return []models.GroupMemberInfo{}, "", total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	next := ""
	if end < total {
		next = strconv.Itoa(end)
	}
	return matched[offset:end], next, total, nil
}

func (m *MemoryStore) GetGroupMemberInfo(_ context.Context, groupID, uid string) (*models.GroupMemberInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	if _, member := m.groupMemberSet[groupID][uid]; !member {
		return nil, ErrNotFound
	}
	role := "member"
	if uid == g.OwnerUID {
		role = "owner"
	} else if roles := m.groupMemberRoles[groupID]; roles != nil && roles[uid] != "" {
		role = roles[uid]
	}
	var rights map[string]bool
	if rm := m.groupAdminRights[groupID]; rm != nil && rm[uid] != nil {
		rights = make(map[string]bool, len(rm[uid]))
		for k, v := range rm[uid] {
			rights[k] = v
		}
	}
	var promotedBy, bannedJSON string
	var bannedUntil *time.Time
	if pm := m.groupMemberPromotedBy[groupID]; pm != nil {
		promotedBy = pm[uid]
	}
	if bm := m.groupMemberBannedRights[groupID]; bm != nil {
		bannedJSON = bm[uid]
	}
	if um := m.groupMemberBannedUntil[groupID]; um != nil && um[uid] != nil {
		t := *um[uid]
		bannedUntil = &t
	}
	joinedAt := g.CreatedAt
	if jm := m.groupMemberJoinedAt[groupID]; jm != nil {
		if jt, ok := jm[uid]; ok && !jt.IsZero() {
			joinedAt = jt
		}
	}
	info := &models.GroupMemberInfo{
		UID:              uid,
		Role:             role,
		CustomTitle:      g.MemberTitles[uid],
		CustomRank:       g.MemberTitles[uid],
		IsMuted:          m.groupMutedMembers[groupID][uid],
		AdminRights:      rights,
		PromotedBy:       promotedBy,
		BannedRightsJSON: bannedJSON,
		BannedUntil:      bannedUntil,
		JoinedAt:         joinedAt,
	}
	if u := m.users[uid]; u != nil {
		info.Username = u.Username
		info.Phone = u.Phone
		info.Nickname = u.Nickname
		info.AvatarURL = u.AvatarURL
		info.Bio = u.Bio
		info.LastSeenAt = u.LastSeenAt
	}
	return info, nil
}

func (m *MemoryStore) UpdateGroupMemberBannedRights(_ context.Context, groupID, uid string, isMuted bool, bannedRightsJSON string, bannedUntil *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.groups[groupID]; !ok {
		return ErrNotFound
	}
	if m.groupMutedMembers[groupID] == nil {
		m.groupMutedMembers[groupID] = make(map[string]bool)
	}
	m.groupMutedMembers[groupID][uid] = isMuted
	if m.groupMemberBannedRights[groupID] == nil {
		m.groupMemberBannedRights[groupID] = make(map[string]string)
	}
	m.groupMemberBannedRights[groupID][uid] = bannedRightsJSON
	if m.groupMemberBannedUntil[groupID] == nil {
		m.groupMemberBannedUntil[groupID] = make(map[string]*time.Time)
	}
	if bannedUntil != nil {
		t := *bannedUntil
		m.groupMemberBannedUntil[groupID][uid] = &t
	} else {
		delete(m.groupMemberBannedUntil[groupID], uid)
	}
	return nil
}

func (m *MemoryStore) UpdateGroupDefaultBannedRights(_ context.Context, groupID string, isMutedAll bool, defaultBannedRightsJSON string) (*models.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	g.IsMutedAll = isMutedAll
	g.DefaultBannedRightsJSON = defaultBannedRightsJSON
	allowRank := true
	if strings.TrimSpace(defaultBannedRightsJSON) != "" {
		var br map[string]any
		if json.Unmarshal([]byte(defaultBannedRightsJSON), &br) == nil {
			if er, ok := br["edit_rank"].(bool); ok && er {
				allowRank = false
			}
		}
	}
	g.AllowMemberEditRank = allowRank
	cp := *g
	cp.MemberCount = len(g.MemberUIDs)
	if len(g.MemberUIDs) > 200 {
		cp.MemberUIDs = nil
	}
	return &cp, nil
}

func (m *MemoryStore) UpdateGroupMember(_ context.Context, groupID, uid string, customTitle *string, isMuted *bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	if customTitle != nil {
		if g.MemberTitles == nil {
			g.MemberTitles = make(map[string]string)
		}
		g.MemberTitles[uid] = strings.TrimSpace(*customTitle)
	}
	if isMuted != nil {
		if m.groupMutedMembers[groupID] == nil {
			m.groupMutedMembers[groupID] = make(map[string]bool)
		}
		m.groupMutedMembers[groupID][uid] = *isMuted
	}
	return nil
}

func (m *MemoryStore) IsGroupMemberMuted(_ context.Context, groupID, uid string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.groupMutedMembers[groupID][uid] {
		return false
	}
	if um := m.groupMemberBannedUntil[groupID]; um != nil && um[uid] != nil && !um[uid].IsZero() && time.Now().After(*um[uid]) {
		return false
	}
	return true
}

func (m *MemoryStore) UpdateGroupExtra(_ context.Context, groupID string, avatarURL, kind *string, protectContent *bool) (*models.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	if avatarURL != nil {
		g.AvatarURL = *avatarURL
	}
	if kind != nil && (*kind == models.GroupKindGroup || *kind == models.GroupKindChannel || *kind == models.GroupKindForum) {
		g.Kind = *kind
	}
	if protectContent != nil {
		g.ProtectContent = *protectContent
	}
	cp := *g
	cp.MemberCount = len(g.MemberUIDs)
	if len(g.MemberUIDs) > 200 {
		cp.MemberUIDs = nil
	}
	return &cp, nil
}

// ListChannelMessagesKeyset uses O(log N) binary search over per-channel bucket!
func (m *MemoryStore) ListChannelMessagesKeyset(_ context.Context, channelID string, channelType uint8, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	bucket := m.msgsByChannel[memChannelKey(channelID, channelType)]
	n := len(bucket)
	if n == 0 {
		return []models.AuditMessage{}, nil
	}

	if beforeTS != nil {
		// Find first index where CreatedAt >= beforeTS
		end := sort.Search(n, func(i int) bool {
			return !bucket[i].CreatedAt.Before(*beforeTS)
		})
		start := end - limit
		if start < 0 {
			start = 0
		}
		out := make([]models.AuditMessage, 0, end-start)
		for i := start; i < end; i++ {
			cp := *bucket[i]
			if cp.TGMsgID == 0 {
				cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
			}
			out = append(out, cp)
		}
		return out, nil
	}

	if afterTS != nil {
		// Find first index where CreatedAt > afterTS
		start := sort.Search(n, func(i int) bool {
			return bucket[i].CreatedAt.After(*afterTS)
		})
		end := start + limit
		if end > n {
			end = n
		}
		out := make([]models.AuditMessage, 0, end-start)
		for i := start; i < end; i++ {
			cp := *bucket[i]
			if cp.TGMsgID == 0 {
				cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
			}
			out = append(out, cp)
		}
		return out, nil
	}

	start := n - limit
	if start < 0 {
		start = 0
	}
	out := make([]models.AuditMessage, 0, n-start)
	for i := start; i < n; i++ {
		cp := *bucket[i]
		if cp.TGMsgID == 0 {
			cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
		}
		out = append(out, cp)
	}
	return out, nil
}

func (m *MemoryStore) FindFirstMessageAfterDate(_ context.Context, channelID string, channelType uint8, after time.Time) (*models.AuditMessage, error) {
	return m.FindFirstMessageAfterDateForViewer(context.Background(), "", channelID, channelType, after)
}

func (m *MemoryStore) ClearChannelHistory(_ context.Context, channelID string, channelType uint8) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ck := memChannelKey(channelID, channelType)
	bucket := m.msgsByChannel[ck]
	removed := make([]models.AuditMessage, 0, len(bucket))
	for _, msg := range bucket {
		if msg != nil {
			removed = append(removed, *msg)
			delete(m.messages, msg.MessageID)
		}
	}
	delete(m.msgsByChannel, ck)
	m.finalizeMemoryDeletionsLocked(removed)
	return nil
}

func (m *MemoryStore) ClearAllChannelPins(_ context.Context, channelID string, channelType uint8) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ck := memChannelKey(channelID, channelType)
	delete(m.multiPins, ck)
	delete(m.pinned, ck)
	return nil
}

func (m *MemoryStore) UpsertDraft(_ context.Context, d models.UserDraft) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := draftMapKey(d.UserUID, d.ChannelID, d.ChannelType)
	if strings.TrimSpace(d.Text) == "" && d.ReplyToMsgID == "" {
		delete(m.drafts, k)
		return nil
	}
	d.UpdatedAt = time.Now()
	m.drafts[k] = d
	return nil
}

func (m *MemoryStore) ListDrafts(_ context.Context, userUID string) ([]models.UserDraft, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.UserDraft, 0)
	for _, d := range m.drafts {
		if d.UserUID == userUID {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m *MemoryStore) BlockUser(_ context.Context, userUID, targetUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blocks[userUID] == nil {
		m.blocks[userUID] = make(map[string]time.Time)
	}
	m.blocks[userUID][targetUID] = time.Now()
	return nil
}

func (m *MemoryStore) UnblockUser(_ context.Context, userUID, targetUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blocks[userUID] != nil {
		delete(m.blocks[userUID], targetUID)
	}
	return nil
}

func (m *MemoryStore) ListBlockedUsers(_ context.Context, userUID string) ([]models.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.User, 0)
	for tid := range m.blocks[userUID] {
		if u, ok := m.users[tid]; ok {
			out = append(out, *u)
		}
	}
	return out, nil
}

func (m *MemoryStore) IsBlocked(_ context.Context, userUID, targetUID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.blocks[userUID] == nil {
		return false
	}
	_, ok := m.blocks[userUID][targetUID]
	return ok
}

func (m *MemoryStore) RecordMessageRead(_ context.Context, messageID, _ string, _ uint8, readerUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readReceipts[messageID] == nil {
		m.readReceipts[messageID] = make(map[string]time.Time)
	}
	if _, exists := m.readReceipts[messageID][readerUID]; !exists {
		m.readReceipts[messageID][readerUID] = time.Now()
	}
	return nil
}

func (m *MemoryStore) ListMessageSeenBy(_ context.Context, messageID string, limit int) ([]models.MessageSeenBy, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rm := m.readReceipts[messageID]
	out := make([]models.MessageSeenBy, 0, len(rm))
	for uid, ts := range rm {
		item := models.MessageSeenBy{UID: uid, ReadAt: ts}
		if u, ok := m.users[uid]; ok {
			item.Username = u.Username
			item.Nickname = u.Nickname
			item.AvatarURL = u.AvatarURL
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ReadAt.After(out[j].ReadAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) UpdateUsername(_ context.Context, uid, newUsername string) (*models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	newUsername = strings.TrimSpace(newUsername)
	lk := strings.ToLower(newUsername)
	if existingUID, ok := m.usersByUsername[lk]; ok && existingUID != uid {
		return nil, ErrConflict
	}
	u, ok := m.users[uid]
	if !ok {
		return nil, ErrNotFound
	}
	oldKey := strings.ToLower(strings.TrimSpace(u.Username))
	if oldKey != "" {
		delete(m.usersByUsername, oldKey)
	}
	u.Username = newUsername
	if lk != "" {
		m.usersByUsername[lk] = uid
	}
	cp := *u
	return &cp, nil
}

func (m *MemoryStore) IsUsernameAvailable(_ context.Context, username string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	lk := strings.ToLower(strings.TrimSpace(username))
	_, exists := m.usersByUsername[lk]
	return !exists, nil
}

func (m *MemoryStore) DeleteForumTopic(_ context.Context, groupID, topicID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.forumTopics[topicID]
	if !ok || t.GroupID != groupID {
		return ErrNotFound
	}
	delete(m.forumTopics, topicID)
	return nil
}

func (m *MemoryStore) UpdateScheduledMessageTime(_ context.Context, ownerUID, id string, sendAt time.Time) (*models.ScheduledMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sm, ok := m.scheduled[id]
	if !ok || sm.OwnerUID != ownerUID || sm.Status != "pending" {
		return nil, ErrNotFound
	}
	sm.SendAt = sendAt
	cp := *sm
	return &cp, nil
}

// ============================================================================
// PostgresStore v3.1 Implementations (Composite-Indexed 50K+ Scale)
// ============================================================================

func (s *PostgresStore) ListDialogs(ctx context.Context, userUID string, archived bool, cursor string, limit int) ([]models.DialogSummary, string, error) {
	if limit <= 0 {
		limit = 30
	} else if limit > 500 {
		limit = 500
	}
	offset := parseOffsetCursor(cursor)

	retainRecalled := false
	if sys, err := s.GetSettings(ctx); err == nil && models.EffectiveAntiRecallMode(sys) == models.AntiRecallModeKeepWithNotice {
		switch sys.AntiRecallPolicy {
		case models.PolicyAllUsers:
			retainRecalled = true
		case models.PolicyAdminsOnly:
			if vu, uErr := s.GetUserByUID(ctx, userUID); uErr == nil && vu != nil && models.IsAdminRole(vu.Role) {
				retainRecalled = true
			}
		}
	}

	// Single indexed query combining user's groups + contacts with LATERAL last message, prefs & drafts (Zero N+1!)
	rows, err := s.pool.Query(ctx, `
		WITH raw_candidates AS (
			SELECT
				g.group_id AS channel_id,
				2::smallint AS channel_type,
				g.group_id AS audit_channel_id,
				g.created_at AS base_ts,
				g.protect_content AS group_protect,
				1 AS prio
			FROM groups g
			JOIN group_members gm ON gm.group_id = g.group_id
			WHERE gm.user_uid = $1
			UNION ALL
			SELECT
				f.peer_uid AS channel_id,
				1::smallint AS channel_type,
				CASE WHEN $1 < f.peer_uid THEN 'p:' || $1 || ':' || f.peer_uid ELSE 'p:' || f.peer_uid || ':' || $1 END AS audit_channel_id,
				f.created_at AS base_ts,
				FALSE AS group_protect,
				1 AS prio
			FROM friendships f
			WHERE f.user_uid = $1
			UNION ALL
			SELECT
				split_part(m.channel_id, ':', 3) AS channel_id,
				1::smallint AS channel_type,
				m.channel_id AS audit_channel_id,
				MAX(m.created_at) AS base_ts,
				FALSE AS group_protect,
				2 AS prio
			FROM message_audit_logs m
			WHERE m.channel_type = 1
			  AND split_part(m.channel_id, ':', 2) = $1
			GROUP BY m.channel_id
			UNION ALL
			SELECT
				split_part(m.channel_id, ':', 2) AS channel_id,
				1::smallint AS channel_type,
				m.channel_id AS audit_channel_id,
				MAX(m.created_at) AS base_ts,
				FALSE AS group_protect,
				2 AS prio
			FROM message_audit_logs m
			WHERE m.channel_type = 1
			  AND split_part(m.channel_id, ':', 3) = $1
			GROUP BY m.channel_id
		),
		candidates AS (
			SELECT DISTINCT ON (channel_id, channel_type)
				channel_id, channel_type, audit_channel_id, base_ts, group_protect
			FROM raw_candidates
			WHERE channel_id <> ''
			ORDER BY channel_id, channel_type, prio ASC
		),
		enriched AS (
			SELECT
				c.channel_id,
				c.channel_type,
				c.audit_channel_id,
				c.group_protect,
				COALESCE(p.is_pinned, FALSE) AS is_pinned,
				COALESCE(p.is_archived, FALSE) AS is_archived,
				COALESCE(p.is_muted, FALSE) AS is_muted,
				p.mute_until AS mute_until,
				COALESCE(p.marked_unread, FALSE) AS marked_unread,
				COALESCE(p.protect_content, FALSE) AS pref_protect,
				COALESCE(d.text, '') AS draft_text,
				COALESCE(d.reply_to_msg_id, '') AS draft_reply_to,
				CASE WHEN COALESCE(d.text, '') <> '' THEN d.updated_at ELSE NULL END AS draft_updated_at,
				lm.message_id AS lm_id,
				lm.tg_msg_id AS lm_tg_id,
				lm.from_uid AS lm_from,
				lm.msg_type AS lm_type,
				lm.payload_json AS lm_payload,
				lm.is_edited AS lm_edited,
				lm.is_recalled AS lm_recalled,
				lm.created_at AS lm_created,
				GREATEST(
					COALESCE(lm.created_at, c.base_ts),
					COALESCE(CASE WHEN COALESCE(d.text, '') <> '' THEN d.updated_at END, c.base_ts)
				) AS sort_ts
			FROM candidates c
			LEFT JOIN user_channel_prefs p
				ON p.user_uid = $1 AND p.channel_id = c.channel_id AND p.channel_type = c.channel_type
			LEFT JOIN user_drafts d
				ON d.user_uid = $1 AND d.channel_id = c.channel_id AND d.channel_type = c.channel_type
			LEFT JOIN user_channel_clear_watermarks cw
				ON cw.user_uid = $1 AND cw.channel_id = c.audit_channel_id
			LEFT JOIN LATERAL (
				SELECT m.message_id, COALESCE(mi.tg_msg_id, 0) AS tg_msg_id, m.from_uid, m.msg_type, m.payload_json, m.is_edited, m.is_recalled, m.created_at
				FROM message_audit_logs m
				LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
				WHERE m.channel_id = c.audit_channel_id
				  AND m.channel_type = c.channel_type
				  AND (m.expires_at IS NULL OR m.expires_at > NOW())
				  AND ($5 OR m.is_recalled = FALSE)
				  AND ` + sqlClearWatermarkOrScreenshot("(cw.cleared_before IS NULL OR m.created_at > cw.cleared_before)", "$1") + `
				  AND ` + sqlPreHistoryVisibleCond("$1") + `
				  AND NOT EXISTS (
					SELECT 1 FROM user_hidden_messages uh
					WHERE uh.user_uid = $1 AND uh.channel_id = c.audit_channel_id AND uh.message_id = m.message_id
				  )
				ORDER BY m.created_at DESC, m.message_id DESC
				LIMIT 1
			) lm ON TRUE
			WHERE COALESCE(p.is_archived, FALSE) = $2
		),
		paged AS (
			SELECT *
			FROM enriched
			ORDER BY is_pinned DESC, sort_ts DESC, channel_id ASC
			LIMIT $3 OFFSET $4
		)
		SELECT
			e.channel_id, e.audit_channel_id, e.channel_type, e.is_pinned, e.is_archived, e.is_muted, e.mute_until, e.marked_unread,
			(e.pref_protect OR e.group_protect) AS protect_content,
			e.draft_text, e.draft_reply_to, e.draft_updated_at, e.sort_ts,
			e.lm_id, e.lm_tg_id, e.lm_from, e.lm_type, e.lm_payload, e.lm_edited, e.lm_recalled, e.lm_created,
			-- v3.2.0 read watermarks & bounded unread count (evaluated ONLY on paged rows!)
			COALESCE(peer_rs.last_read_msg_id, ''), COALESCE(peer_mi.tg_msg_id, 0), peer_rs.last_read_msg_ts,
			COALESCE(my_rs.last_read_msg_id, ''), COALESCE(my_mi.tg_msg_id, 0), my_rs.last_read_msg_ts,
			COALESCE(uc.cnt, 0),
			-- peer user fields (when channel_type = 1)
			u.username, COALESCE(u.phone, ''), u.nickname, u.avatar_url, u.bio, u.role, u.last_seen_at, COALESCE(f.remark, ''), COALESCE(f.note, ''),
			-- group fields (when channel_type = 2)
			g.name, g.kind, g.description, g.avatar_url, g.owner_uid, g.announcement, g.invite_slug,
			g.slow_mode_sec, g.is_muted_all, g.protect_content, g.member_count, g.created_at
		FROM paged e
		LEFT JOIN channel_read_states my_rs
			ON my_rs.channel_key = e.audit_channel_id AND my_rs.user_uid = $1
		LEFT JOIN mtproto_msg_ids my_mi
			ON my_mi.message_id = my_rs.last_read_msg_id
		LEFT JOIN user_channel_clear_watermarks cw2
			ON cw2.user_uid = $1 AND cw2.channel_id = e.audit_channel_id
		LEFT JOIN LATERAL (
			SELECT last_read_msg_id, last_read_msg_ts
			FROM channel_read_states
			WHERE channel_key = e.audit_channel_id AND user_uid <> $1
			ORDER BY last_read_msg_ts DESC
			LIMIT 1
		) peer_rs ON TRUE
		LEFT JOIN mtproto_msg_ids peer_mi
			ON peer_mi.message_id = peer_rs.last_read_msg_id
		LEFT JOIN LATERAL (
			SELECT COUNT(*)::int AS cnt FROM (
				SELECT 1 FROM message_audit_logs m
				WHERE m.channel_id = e.audit_channel_id
				  AND m.channel_type = e.channel_type
				  AND m.from_uid <> $1
				  AND (m.expires_at IS NULL OR m.expires_at > NOW())
				  AND ($5 OR m.is_recalled = FALSE)
				  AND ` + sqlClearWatermarkOrScreenshot("(cw2.cleared_before IS NULL OR m.created_at > cw2.cleared_before)", "$1") + `
				  AND ` + sqlPreHistoryVisibleCond("$1") + `
				  AND NOT EXISTS (
					SELECT 1 FROM user_hidden_messages uh
					WHERE uh.user_uid = $1 AND uh.channel_id = e.audit_channel_id AND uh.message_id = m.message_id
				  )
				  AND (my_rs.last_read_msg_ts IS NULL OR m.created_at > my_rs.last_read_msg_ts)
				ORDER BY m.created_at DESC
				LIMIT 100
			) sub
		) uc ON TRUE
		LEFT JOIN users u ON e.channel_type = 1 AND u.uid = e.channel_id
		LEFT JOIN friendships f ON e.channel_type = 1 AND f.user_uid = $1 AND f.peer_uid = e.channel_id
		LEFT JOIN groups g ON e.channel_type = 2 AND g.group_id = e.channel_id
		ORDER BY e.is_pinned DESC, e.sort_ts DESC, e.channel_id ASC
	`, userUID, archived, limit+1, offset, retainRecalled)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	out := make([]models.DialogSummary, 0, limit)
	for rows.Next() {
		var d models.DialogSummary
		var auditChannelID string
		var (
			lmID, lmFrom, lmPayload *string
			lmTGID, lmType          *int
			lmEdited, lmRecalled    *bool
			lmCreated               *time.Time

			uUsername, uNickname, uAvatar, uBio, uRole *string
			uPhone                                     string
			uLastSeen                                  *time.Time
			fRemark, fNote                             string

			gName, gKind, gDesc, gAvatar, gOwner, gAnn, gSlug *string
			gSlow, gMemCount                                  *int
			gMutedAll, gProtect                               *bool
			gCreated                                          *time.Time
		)
		if err := rows.Scan(
			&d.ChannelID, &auditChannelID, &d.ChannelType, &d.IsPinned, &d.IsArchived, &d.IsMuted, &d.MuteUntil, &d.MarkedUnread,
			&d.ProtectContent, &d.DraftText, &d.DraftReplyTo, &d.DraftUpdatedAt, &d.LastMessageAt,
			&lmID, &lmTGID, &lmFrom, &lmType, &lmPayload, &lmEdited, &lmRecalled, &lmCreated,
			&d.LastReadOutboxMsgID, &d.LastReadOutboxTGMsgID, &d.LastReadOutboxMsgAt,
			&d.LastReadInboxMsgID, &d.LastReadInboxTGMsgID, &d.LastReadInboxMsgAt,
			&d.UnreadCount,
			&uUsername, &uPhone, &uNickname, &uAvatar, &uBio, &uRole, &uLastSeen, &fRemark, &fNote,
			&gName, &gKind, &gDesc, &gAvatar, &gOwner, &gAnn, &gSlug,
			&gSlow, &gMutedAll, &gProtect, &gMemCount, &gCreated,
		); err != nil {
			return nil, "", err
		}
		if lmID != nil && *lmID != "" {
			msgChannelID := auditChannelID
			if msgChannelID == "" {
				msgChannelID = d.ChannelID
			}
			msg := &models.AuditMessage{
				MessageID:   *lmID,
				TGMsgID:     derefInt(lmTGID),
				ChannelID:   msgChannelID,
				ChannelType: d.ChannelType,
				FromUID:     derefStr(lmFrom),
				MsgType:     derefInt(lmType),
				PayloadJSON: derefStr(lmPayload),
				IsEdited:    derefBool(lmEdited),
				IsRecalled:  derefBool(lmRecalled),
			}
			if lmCreated != nil {
				msg.CreatedAt = *lmCreated
			}
			d.LastMessage = msg
		}
		if d.ChannelType == models.ChannelTypePerson && uUsername != nil {
			d.PeerUser = &models.Contact{
				UID:        d.ChannelID,
				Username:   *uUsername,
				Phone:      uPhone,
				Nickname:   derefStr(uNickname),
				AvatarURL:  derefStr(uAvatar),
				Bio:        derefStr(uBio),
				Role:       derefStr(uRole),
				Remark:     fRemark,
				Note:       fNote,
				LastSeenAt: uLastSeen,
			}
		} else if d.ChannelType == models.ChannelTypeGroup && gName != nil {
			grp := &models.Group{
				GroupID:        d.ChannelID,
				Name:           *gName,
				Kind:           derefStr(gKind),
				Description:    derefStr(gDesc),
				AvatarURL:      derefStr(gAvatar),
				OwnerUID:       derefStr(gOwner),
				Announcement:   derefStr(gAnn),
				InviteSlug:     derefStr(gSlug),
				SlowModeSec:    derefInt(gSlow),
				IsMutedAll:     derefBool(gMutedAll),
				ProtectContent: derefBool(gProtect),
				MemberCount:    derefInt(gMemCount),
			}
			if gCreated != nil {
				grp.CreatedAt = *gCreated
			}
			d.Group = grp
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = strconv.Itoa(offset + limit)
	}
	return out, nextCursor, nil
}

func (s *PostgresStore) ListContactsPaginated(ctx context.Context, userUID, query, cursor string, limit int) ([]models.Contact, string, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := parseOffsetCursor(cursor)
	like := "%" + models.EscapeLikePattern(strings.TrimSpace(query)) + "%"

	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM friendships f
		JOIN users u ON u.uid = f.peer_uid
		WHERE f.user_uid = $1
		  AND ($2 = '%%' OR u.username ILIKE $2 ESCAPE '\' OR u.nickname ILIKE $2 ESCAPE '\' OR f.remark ILIKE $2 ESCAPE '\' OR f.note ILIKE $2 ESCAPE '\')
	`, userUID, like).Scan(&total); err != nil {
		return nil, "", 0, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT u.id, u.uid, u.username, u.phone, u.nickname, u.avatar_url, u.bio, u.role, f.remark, f.note, u.last_seen_at,
		       EXISTS(SELECT 1 FROM friendships f2 WHERE f2.user_uid = f.peer_uid AND f2.peer_uid = f.user_uid) AS is_mutual
		FROM friendships f
		JOIN users u ON u.uid = f.peer_uid
		WHERE f.user_uid = $1
		  AND ($2 = '%%' OR u.username ILIKE $2 ESCAPE '\' OR u.nickname ILIKE $2 ESCAPE '\' OR f.remark ILIKE $2 ESCAPE '\' OR f.note ILIKE $2 ESCAPE '\')
		ORDER BY f.created_at DESC, f.peer_uid ASC
		LIMIT $3 OFFSET $4
	`, userUID, like, limit, offset)
	if err != nil {
		return nil, "", 0, err
	}
	defer rows.Close()

	out := make([]models.Contact, 0, limit)
	for rows.Next() {
		var c models.Contact
		var dbID int64
		if err := rows.Scan(&dbID, &c.UID, &c.Username, &c.Phone, &c.Nickname, &c.AvatarURL, &c.Bio, &c.Role, &c.Remark, &c.Note, &c.LastSeenAt, &c.IsMutualContact); err != nil {
			return nil, "", 0, err
		}
		if dbID > 0 {
			c.FdbID = 100000 + dbID
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, "", 0, err
	}
	next := ""
	if offset+len(out) < total {
		next = strconv.Itoa(offset + len(out))
	}
	return out, next, total, nil
}

func (s *PostgresStore) UpdateContactRemark(ctx context.Context, userUID, peerUID, remark string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE friendships SET remark = $3, updated_at = NOW() WHERE user_uid = $1 AND peer_uid = $2`, userUID, peerUID, remark)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) DeleteContact(ctx context.Context, userUID, peerUID string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM friendships
		WHERE user_uid = $1 AND peer_uid = $2
	`, userUID, peerUID)
	return err
}

func (s *PostgresStore) ListGroupIDsForUser(ctx context.Context, userUID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT group_id FROM group_members WHERE user_uid = $1`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var gid string
		if err := rows.Scan(&gid); err != nil {
			return nil, err
		}
		out = append(out, gid)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ListGroupMembersPaginated(ctx context.Context, groupID, query, cursor string, limit int) ([]models.GroupMemberInfo, string, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := parseOffsetCursor(cursor)
	like := "%" + strings.TrimSpace(query) + "%"

	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM group_members gm
		JOIN users u ON u.uid = gm.user_uid
		WHERE gm.group_id = $1
		  AND ($2 = '%%' OR u.username ILIKE $2 OR u.nickname ILIKE $2)
	`, groupID, like).Scan(&total); err != nil {
		return nil, "", 0, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT u.uid, u.username, COALESCE(u.phone, ''), u.nickname, u.avatar_url, u.bio, gm.role,
		       COALESCE(NULLIF(gm.custom_rank, ''), gm.custom_title, ''),
		       gm.is_muted,
		       COALESCE(gm.admin_rights_json, '{}'), COALESCE(gm.promoted_by, ''), COALESCE(gm.banned_rights_json, ''), gm.banned_until,
		       u.last_seen_at, gm.joined_at
		FROM group_members gm
		JOIN users u ON u.uid = gm.user_uid
		WHERE gm.group_id = $1
		  AND ($2 = '%%' OR u.username ILIKE $2 OR u.nickname ILIKE $2)
		ORDER BY CASE WHEN gm.role = 'owner' THEN 0 WHEN gm.role = 'admin' THEN 1 ELSE 2 END, gm.joined_at DESC, gm.user_uid ASC
		LIMIT $3 OFFSET $4
	`, groupID, like, limit, offset)
	if err != nil {
		return nil, "", 0, err
	}
	defer rows.Close()

	out := make([]models.GroupMemberInfo, 0, limit)
	for rows.Next() {
		var item models.GroupMemberInfo
		var adminRightsRaw string
		if err := rows.Scan(&item.UID, &item.Username, &item.Phone, &item.Nickname, &item.AvatarURL, &item.Bio, &item.Role, &item.CustomTitle, &item.IsMuted,
			&adminRightsRaw, &item.PromotedBy, &item.BannedRightsJSON, &item.BannedUntil,
			&item.LastSeenAt, &item.JoinedAt); err != nil {
			return nil, "", 0, err
		}
		item.CustomRank = item.CustomTitle
		if adminRightsRaw != "" && adminRightsRaw != "{}" {
			var rights map[string]bool
			if json.Unmarshal([]byte(adminRightsRaw), &rights) == nil {
				item.AdminRights = rights
			}
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, "", 0, err
	}
	next := ""
	if offset+len(out) < total {
		next = strconv.Itoa(offset + len(out))
	}
	return out, next, total, nil
}

func (s *PostgresStore) GetGroupMemberInfo(ctx context.Context, groupID, uid string) (*models.GroupMemberInfo, error) {
	var item models.GroupMemberInfo
	var adminRightsRaw string
	err := s.pool.QueryRow(ctx, `
		SELECT u.uid, u.username, COALESCE(u.phone, ''), u.nickname, u.avatar_url, u.bio, gm.role,
		       COALESCE(NULLIF(gm.custom_rank, ''), gm.custom_title, ''),
		       gm.is_muted,
		       COALESCE(gm.admin_rights_json, '{}'), COALESCE(gm.promoted_by, ''), COALESCE(gm.banned_rights_json, ''), gm.banned_until,
		       u.last_seen_at, gm.joined_at
		FROM group_members gm
		JOIN users u ON u.uid = gm.user_uid
		WHERE gm.group_id = $1 AND gm.user_uid = $2
	`, groupID, uid).Scan(&item.UID, &item.Username, &item.Phone, &item.Nickname, &item.AvatarURL, &item.Bio, &item.Role, &item.CustomTitle, &item.IsMuted,
		&adminRightsRaw, &item.PromotedBy, &item.BannedRightsJSON, &item.BannedUntil,
		&item.LastSeenAt, &item.JoinedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	item.CustomRank = item.CustomTitle
	if adminRightsRaw != "" && adminRightsRaw != "{}" {
		var rights map[string]bool
		if json.Unmarshal([]byte(adminRightsRaw), &rights) == nil {
			item.AdminRights = rights
		}
	}
	return &item, nil
}

func (s *PostgresStore) UpdateGroupMemberBannedRights(ctx context.Context, groupID, uid string, isMuted bool, bannedRightsJSON string, bannedUntil *time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE group_members
		SET is_muted = $3, banned_rights_json = $4, banned_until = $5
		WHERE group_id = $1 AND user_uid = $2
	`, groupID, uid, isMuted, bannedRightsJSON, bannedUntil)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) UpdateGroupDefaultBannedRights(ctx context.Context, groupID string, isMutedAll bool, defaultBannedRightsJSON string) (*models.Group, error) {
	allowRank := true
	if strings.TrimSpace(defaultBannedRightsJSON) != "" {
		var br map[string]any
		if json.Unmarshal([]byte(defaultBannedRightsJSON), &br) == nil {
			if er, ok := br["edit_rank"].(bool); ok && er {
				allowRank = false
			}
		}
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE groups SET is_muted_all = $2, default_banned_rights_json = $3, allow_member_edit_rank = $4 WHERE group_id = $1
	`, groupID, isMutedAll, defaultBannedRightsJSON, allowRank)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.GetGroup(ctx, groupID)
}

func (s *PostgresStore) UpdateGroupMember(ctx context.Context, groupID, uid string, customTitle *string, isMuted *bool) error {
	sets := []string{}
	args := []any{groupID, uid}
	idx := 3
	if customTitle != nil {
		trimmed := strings.TrimSpace(*customTitle)
		sets = append(sets, fmt.Sprintf("custom_title = $%d, custom_rank = $%d", idx, idx))
		args = append(args, trimmed)
		idx++
	}
	if isMuted != nil {
		sets = append(sets, fmt.Sprintf("is_muted = $%d", idx))
		args = append(args, *isMuted)
		idx++
	}
	if len(sets) == 0 {
		return nil
	}
	tag, err := s.pool.Exec(ctx, "UPDATE group_members SET "+strings.Join(sets, ", ")+" WHERE group_id = $1 AND user_uid = $2", args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) IsGroupMemberMuted(ctx context.Context, groupID, uid string) bool {
	var muted bool
	var until *time.Time
	err := s.pool.QueryRow(ctx, `SELECT is_muted, banned_until FROM group_members WHERE group_id = $1 AND user_uid = $2`, groupID, uid).Scan(&muted, &until)
	if err != nil || !muted {
		return false
	}
	if until != nil && !until.IsZero() && time.Now().After(*until) {
		return false
	}
	return true
}

func (s *PostgresStore) UpdateGroupExtra(ctx context.Context, groupID string, avatarURL, kind *string, protectContent *bool) (*models.Group, error) {
	sets := []string{}
	args := []any{groupID}
	idx := 2
	if avatarURL != nil {
		sets = append(sets, fmt.Sprintf("avatar_url = $%d", idx))
		args = append(args, *avatarURL)
		idx++
	}
	if kind != nil && (*kind == models.GroupKindGroup || *kind == models.GroupKindChannel || *kind == models.GroupKindForum) {
		sets = append(sets, fmt.Sprintf("kind = $%d", idx))
		args = append(args, *kind)
		idx++
	}
	if protectContent != nil {
		sets = append(sets, fmt.Sprintf("protect_content = $%d", idx))
		args = append(args, *protectContent)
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

func (s *PostgresStore) ListChannelMessagesKeyset(ctx context.Context, channelID string, channelType uint8, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows pgx.Rows
		err  error
	)
	if beforeTS != nil {
		rows, err = s.pool.Query(ctx, `
			SELECT sub.message_id, sub.channel_id, sub.channel_type, sub.topic_id, sub.from_uid, sub.msg_type, sub.payload_json,
			       sub.is_edited, sub.edit_history_json, sub.is_recalled, sub.recalled_by, sub.recalled_at, sub.expires_at,
			       sub.views_count, sub.comment_count, sub.link_preview_json, sub.created_at, COALESCE(mi.tg_msg_id, 0)
			FROM (
				SELECT message_id, channel_id, channel_type, topic_id, from_uid, msg_type, payload_json,
				       is_edited, edit_history_json, is_recalled, recalled_by, recalled_at, expires_at,
				       views_count, comment_count, link_preview_json, created_at
				FROM message_audit_logs
				WHERE channel_id = $1 AND channel_type = $2 AND created_at < $3
				ORDER BY created_at DESC, message_id DESC
				LIMIT $4
			) sub
			LEFT JOIN mtproto_msg_ids mi ON mi.message_id = sub.message_id
			ORDER BY sub.created_at ASC, sub.message_id ASC
		`, channelID, channelType, *beforeTS, limit)
	} else if afterTS != nil {
		rows, err = s.pool.Query(ctx, `
			SELECT m.message_id, m.channel_id, m.channel_type, m.topic_id, m.from_uid, m.msg_type, m.payload_json,
			       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
			       m.views_count, m.comment_count, m.link_preview_json, m.created_at, COALESCE(mi.tg_msg_id, 0)
			FROM message_audit_logs m
			LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
			WHERE m.channel_id = $1 AND m.channel_type = $2 AND m.created_at > $3
			ORDER BY m.created_at ASC, m.message_id ASC
			LIMIT $4
		`, channelID, channelType, *afterTS, limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT sub.message_id, sub.channel_id, sub.channel_type, sub.topic_id, sub.from_uid, sub.msg_type, sub.payload_json,
			       sub.is_edited, sub.edit_history_json, sub.is_recalled, sub.recalled_by, sub.recalled_at, sub.expires_at,
			       sub.views_count, sub.comment_count, sub.link_preview_json, sub.created_at, COALESCE(mi.tg_msg_id, 0)
			FROM (
				SELECT message_id, channel_id, channel_type, topic_id, from_uid, msg_type, payload_json,
				       is_edited, edit_history_json, is_recalled, recalled_by, recalled_at, expires_at,
				       views_count, comment_count, link_preview_json, created_at
				FROM message_audit_logs
				WHERE channel_id = $1 AND channel_type = $2
				ORDER BY created_at DESC, message_id DESC
				LIMIT $3
			) sub
			LEFT JOIN mtproto_msg_ids mi ON mi.message_id = sub.message_id
			ORDER BY sub.created_at ASC, sub.message_id ASC
		`, channelID, channelType, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]models.AuditMessage, 0, limit)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.CreatedAt, &m.TGMsgID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) FindFirstMessageAfterDate(ctx context.Context, channelID string, channelType uint8, after time.Time) (*models.AuditMessage, error) {
	return s.FindFirstMessageAfterDateForViewer(ctx, "", channelID, channelType, after)
}

func (s *PostgresStore) ClearChannelHistory(ctx context.Context, channelID string, channelType uint8) error {
	rows, err := s.pool.Query(ctx, `
		DELETE FROM message_audit_logs
		WHERE channel_id = $1 AND channel_type = $2
		RETURNING message_id, channel_id, channel_type, from_uid, msg_type, payload_json, created_at
	`, channelID, channelType)
	if err != nil {
		return err
	}
	var removed []models.AuditMessage
	for rows.Next() {
		var m models.AuditMessage
		if sErr := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON, &m.CreatedAt); sErr != nil {
			rows.Close()
			return sErr
		}
		removed = append(removed, m)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return rErr
	}
	rows.Close()
	if len(removed) > 0 {
		s.cleanupDeletedMessages(ctx, removed)
	}
	return nil
}

func (s *PostgresStore) ClearAllChannelPins(ctx context.Context, channelID string, channelType uint8) error {
	_, _ = s.pool.Exec(ctx, `DELETE FROM channel_pins WHERE channel_id = $1 AND channel_type = $2`, channelID, channelType)
	_, err := s.pool.Exec(ctx, `DELETE FROM pinned_messages WHERE channel_id = $1 AND channel_type = $2`, channelID, channelType)
	return err
}

func (s *PostgresStore) UpsertDraft(ctx context.Context, d models.UserDraft) error {
	if strings.TrimSpace(d.Text) == "" && d.ReplyToMsgID == "" {
		_, err := s.pool.Exec(ctx, `DELETE FROM user_drafts WHERE user_uid = $1 AND channel_id = $2 AND channel_type = $3`, d.UserUID, d.ChannelID, d.ChannelType)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_drafts (user_uid, channel_id, channel_type, text, reply_to_msg_id, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (user_uid, channel_id, channel_type)
		DO UPDATE SET text = EXCLUDED.text, reply_to_msg_id = EXCLUDED.reply_to_msg_id, updated_at = NOW()
	`, d.UserUID, d.ChannelID, d.ChannelType, d.Text, d.ReplyToMsgID)
	return err
}

func (s *PostgresStore) ListDrafts(ctx context.Context, userUID string) ([]models.UserDraft, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT user_uid, channel_id, channel_type, text, reply_to_msg_id, updated_at
		FROM user_drafts WHERE user_uid = $1 ORDER BY updated_at DESC
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.UserDraft, 0)
	for rows.Next() {
		var d models.UserDraft
		if err := rows.Scan(&d.UserUID, &d.ChannelID, &d.ChannelType, &d.Text, &d.ReplyToMsgID, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *PostgresStore) BlockUser(ctx context.Context, userUID, targetUID string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_blocks (user_uid, target_uid) VALUES ($1, $2) ON CONFLICT DO NOTHING
	`, userUID, targetUID)
	return err
}

func (s *PostgresStore) UnblockUser(ctx context.Context, userUID, targetUID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM user_blocks WHERE user_uid = $1 AND target_uid = $2`, userUID, targetUID)
	return err
}

func (s *PostgresStore) ListBlockedUsers(ctx context.Context, userUID string) ([]models.User, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT u.id, u.uid, u.username, u.phone, u.nickname, u.avatar_url, u.bio, u.online_privacy, u.role, u.status, u.created_at
		FROM user_blocks b
		JOIN users u ON u.uid = b.target_uid
		WHERE b.user_uid = $1
		ORDER BY b.created_at DESC
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.User, 0)
	for rows.Next() {
		var u models.User
		if err := rows.Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Bio, &u.OnlinePrivacy, &u.Role, &u.Status, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *PostgresStore) IsBlocked(ctx context.Context, userUID, targetUID string) bool {
	var exists int
	err := s.pool.QueryRow(ctx, `SELECT 1 FROM user_blocks WHERE user_uid = $1 AND target_uid = $2 LIMIT 1`, userUID, targetUID).Scan(&exists)
	return err == nil && exists == 1
}

func (s *PostgresStore) RecordMessageRead(ctx context.Context, messageID, channelID string, channelType uint8, readerUID string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO message_read_receipts (message_id, channel_id, channel_type, reader_uid)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (message_id, reader_uid) DO NOTHING
	`, messageID, channelID, channelType, readerUID)
	return err
}

func (s *PostgresStore) ListMessageSeenBy(ctx context.Context, messageID string, limit int) ([]models.MessageSeenBy, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.reader_uid, u.username, u.nickname, u.avatar_url, r.read_at
		FROM message_read_receipts r
		JOIN users u ON u.uid = r.reader_uid
		WHERE r.message_id = $1
		ORDER BY r.read_at DESC
		LIMIT $2
	`, messageID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.MessageSeenBy, 0)
	for rows.Next() {
		var item models.MessageSeenBy
		if err := rows.Scan(&item.UID, &item.Username, &item.Nickname, &item.AvatarURL, &item.ReadAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpdateUsername(ctx context.Context, uid, newUsername string) (*models.User, error) {
	newUsername = strings.TrimSpace(newUsername)
	_, err := s.pool.Exec(ctx, `UPDATE users SET username = $2 WHERE uid = $1`, uid, newUsername)
	if isUniqueViolation(err) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	return s.GetUserByUID(ctx, uid)
}

func (s *PostgresStore) IsUsernameAvailable(ctx context.Context, username string) (bool, error) {
	var cnt int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE LOWER(username) = LOWER($1)`, strings.TrimSpace(username)).Scan(&cnt)
	return cnt == 0, err
}

func (s *PostgresStore) DeleteForumTopic(ctx context.Context, groupID, topicID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM forum_topics WHERE group_id = $1 AND topic_id = $2`, groupID, topicID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) UpdateScheduledMessageTime(ctx context.Context, ownerUID, id string, sendAt time.Time) (*models.ScheduledMessage, error) {
	var sm models.ScheduledMessage
	err := s.pool.QueryRow(ctx, `
		UPDATE scheduled_messages SET send_at = $3
		WHERE id = $1 AND owner_uid = $2 AND status = 'pending'
		RETURNING id, owner_uid, channel_id, channel_type, payload_json, send_at, COALESCE(repeat_period_sec, 0), COALESCE(silent, FALSE), status, error_message, created_at, sent_at
	`, id, ownerUID, sendAt).Scan(&sm.ID, &sm.OwnerUID, &sm.ChannelID, &sm.ChannelType, &sm.PayloadJSON, &sm.SendAt, &sm.RepeatPeriodSec, &sm.Silent, &sm.Status, &sm.ErrorMessage, &sm.CreatedAt, &sm.SentAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &sm, err
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func derefBool(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
}
