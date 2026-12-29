package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func attentionKey(uid, channelKey string, channelType uint8) string {
	return fmt.Sprintf("%s:%d:%s", uid, channelType, channelKey)
}

// ==================== MemoryStore v3.3.0 Implementations ====================

func (m *MemoryStore) SetGroupAdmin(_ context.Context, groupID, targetUID, promotedBy, role string, rights map[string]bool, customTitle string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	if _, member := m.groupMemberSet[groupID][targetUID]; !member {
		return ErrNotFound
	}
	if role != "admin" && role != "member" && role != "owner" {
		role = "member"
	}
	if m.groupMemberRoles[groupID] == nil {
		m.groupMemberRoles[groupID] = make(map[string]string)
	}
	m.groupMemberRoles[groupID][targetUID] = role
	if m.groupAdminRights[groupID] == nil {
		m.groupAdminRights[groupID] = make(map[string]map[string]bool)
	}
	if role == "member" {
		delete(m.groupAdminRights[groupID], targetUID)
	} else {
		cp := make(map[string]bool, len(rights))
		for k, v := range rights {
			cp[k] = v
		}
		m.groupAdminRights[groupID][targetUID] = cp
	}
	if role == "admin" || role == "owner" {
		if g.MemberTitles == nil {
			g.MemberTitles = make(map[string]string)
		}
		if customTitle == "" {
			delete(g.MemberTitles, targetUID)
		} else {
			g.MemberTitles[targetUID] = customTitle
		}
	} else if customTitle != "" {
		// SRV-P2-6: Demoting an admin to regular member preserves existing member rank unless explicitly set.
		if g.MemberTitles == nil {
			g.MemberTitles = make(map[string]string)
		}
		g.MemberTitles[targetUID] = customTitle
	}
	if m.groupMemberPromotedBy[groupID] == nil {
		m.groupMemberPromotedBy[groupID] = make(map[string]string)
	}
	if role == "member" {
		delete(m.groupMemberPromotedBy[groupID], targetUID)
	} else if promotedBy != "" {
		m.groupMemberPromotedBy[groupID][targetUID] = promotedBy
	}
	return nil
}

func (m *MemoryStore) IsGroupAdminOrOwner(_ context.Context, groupID, uid string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.groups[groupID]
	if !ok {
		return false
	}
	if set := m.groupMemberSet[groupID]; set != nil {
		if _, isMember := set[uid]; !isMember {
			return false
		}
	}
	if g.IsActiveOwner(uid) {
		return true
	}
	if roles := m.groupMemberRoles[groupID]; roles != nil {
		r := roles[uid]
		return r == "admin" || r == "owner"
	}
	return false
}

func (m *MemoryStore) TransferGroupOwner(_ context.Context, groupID, oldOwnerUID, newOwnerUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	if _, member := m.groupMemberSet[groupID][newOwnerUID]; !member {
		return ErrNotFound
	}
	g.OwnerUID = newOwnerUID
	g.PendingCreatorUID = ""
	g.PendingCreatorAt = nil
	if m.groupMemberRoles[groupID] == nil {
		m.groupMemberRoles[groupID] = make(map[string]string)
	}
	if oldOwnerUID != "" {
		if _, stillMember := m.groupMemberSet[groupID][oldOwnerUID]; stillMember {
			m.groupMemberRoles[groupID][oldOwnerUID] = "admin"
		} else {
			delete(m.groupMemberRoles[groupID], oldOwnerUID)
		}
	}
	m.groupMemberRoles[groupID][newOwnerUID] = "owner"
	return nil
}

func (m *MemoryStore) UpdateGroupV33Flags(_ context.Context, groupID string, participantsHidden, signaturesEnabled, joinRequestRequired *bool) (*models.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	if participantsHidden != nil {
		g.ParticipantsHidden = *participantsHidden
	}
	if signaturesEnabled != nil {
		g.SignaturesEnabled = *signaturesEnabled
	}
	if joinRequestRequired != nil {
		g.JoinRequestRequired = *joinRequestRequired
	}
	cp := *g
	return &cp, nil
}

func (m *MemoryStore) CreateGroupJoinRequest(_ context.Context, req *models.GroupJoinRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.groups[req.GroupID]; !ok {
		return ErrNotFound
	}
	if m.groupJoinRequests[req.GroupID] == nil {
		m.groupJoinRequests[req.GroupID] = make(map[string]*models.GroupJoinRequest)
	}
	req.ID = m.nextID
	m.nextID++
	req.Status = "pending"
	req.CreatedAt = time.Now()
	cp := *req
	m.groupJoinRequests[req.GroupID][req.UserUID] = &cp
	return nil
}

func (m *MemoryStore) ListGroupJoinRequests(_ context.Context, groupID string, status string, limit int) ([]models.GroupJoinRequest, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	reqs := m.groupJoinRequests[groupID]
	out := make([]models.GroupJoinRequest, 0, len(reqs))
	for _, r := range reqs {
		if status != "" && r.Status != status {
			continue
		}
		cp := *r
		if u := m.users[r.UserUID]; u != nil {
			cp.Username = u.Username
			cp.Nickname = u.Nickname
			cp.AvatarURL = u.AvatarURL
			if cp.Bio == "" {
				cp.Bio = u.Bio
			}
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) ReviewGroupJoinRequest(_ context.Context, groupID, userUID, reviewerUID string, approve bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	reqs := m.groupJoinRequests[groupID]
	if reqs == nil || reqs[userUID] == nil {
		return ErrNotFound
	}
	now := time.Now()
	if approve {
		reqs[userUID].Status = "approved"
		if m.groupMemberSet[groupID] == nil {
			m.groupMemberSet[groupID] = make(map[string]struct{})
		}
		if _, exists := m.groupMemberSet[groupID][userUID]; !exists {
			m.groupMemberSet[groupID][userUID] = struct{}{}
			g.MemberUIDs = append(g.MemberUIDs, userUID)
			g.MemberCount = len(g.MemberUIDs)
			if m.groupMemberJoinedAt == nil {
				m.groupMemberJoinedAt = make(map[string]map[string]time.Time)
			}
			if m.groupMemberJoinedAt[groupID] == nil {
				m.groupMemberJoinedAt[groupID] = make(map[string]time.Time)
			}
			m.groupMemberJoinedAt[groupID][userUID] = now
		}
		if m.userGroups[userUID] == nil {
			m.userGroups[userUID] = make(map[string]struct{})
		}
		m.userGroups[userUID][groupID] = struct{}{}
	} else {
		reqs[userUID].Status = "rejected"
	}
	reqs[userUID].ReviewedBy = reviewerUID
	reqs[userUID].ReviewedAt = &now
	return nil
}

func (m *MemoryStore) ReviewAllGroupJoinRequests(_ context.Context, groupID, reviewerUID string, approve bool) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return 0, ErrNotFound
	}
	reqs := m.groupJoinRequests[groupID]
	count := 0
	now := time.Now()
	for uid, r := range reqs {
		if r.Status != "pending" {
			continue
		}
		count++
		if approve {
			r.Status = "approved"
			if m.groupMemberSet[groupID] == nil {
				m.groupMemberSet[groupID] = make(map[string]struct{})
			}
			if _, exists := m.groupMemberSet[groupID][uid]; !exists {
				m.groupMemberSet[groupID][uid] = struct{}{}
				g.MemberUIDs = append(g.MemberUIDs, uid)
				g.MemberCount = len(g.MemberUIDs)
				if m.groupMemberJoinedAt == nil {
					m.groupMemberJoinedAt = make(map[string]map[string]time.Time)
				}
				if m.groupMemberJoinedAt[groupID] == nil {
					m.groupMemberJoinedAt[groupID] = make(map[string]time.Time)
				}
				m.groupMemberJoinedAt[groupID][uid] = now
			}
			if m.userGroups[uid] == nil {
				m.userGroups[uid] = make(map[string]struct{})
			}
			m.userGroups[uid][groupID] = struct{}{}
		} else {
			r.Status = "rejected"
		}
		r.ReviewedBy = reviewerUID
		r.ReviewedAt = &now
	}
	return count, nil
}

func (m *MemoryStore) CreateGroupInvite(_ context.Context, inv *models.GroupInvite) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.groups[inv.GroupID]; !ok {
		return ErrNotFound
	}
	if _, exists := m.groupInvites[inv.Slug]; exists {
		return ErrConflict
	}
	inv.CreatedAt = time.Now()
	cp := *inv
	m.groupInvites[inv.Slug] = &cp
	return nil
}

func (m *MemoryStore) ListGroupInvites(_ context.Context, groupID string, includeRevoked bool) ([]models.GroupInvite, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.GroupInvite, 0)
	for _, inv := range m.groupInvites {
		if inv.GroupID != groupID {
			continue
		}
		if !includeRevoked && inv.IsRevoked {
			continue
		}
		out = append(out, *inv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) GetGroupInviteBySlug(_ context.Context, slug string) (*models.GroupInvite, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	inv, ok := m.groupInvites[slug]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *inv
	return &cp, nil
}

func (m *MemoryStore) UpdateGroupInvite(_ context.Context, groupID, slug string, title *string, usageLimit *int, expiresAt *time.Time, requestNeeded, isRevoked *bool) (*models.GroupInvite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv, ok := m.groupInvites[slug]
	if !ok || inv.GroupID != groupID {
		return nil, ErrNotFound
	}
	if title != nil {
		inv.Title = *title
	}
	if usageLimit != nil {
		inv.UsageLimit = *usageLimit
	}
	if expiresAt != nil {
		inv.ExpiresAt = expiresAt
	}
	if requestNeeded != nil {
		inv.RequestNeeded = *requestNeeded
	}
	if isRevoked != nil {
		inv.IsRevoked = *isRevoked
	}
	cp := *inv
	return &cp, nil
}

func (m *MemoryStore) DeleteGroupInvite(_ context.Context, groupID, slug string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv, ok := m.groupInvites[slug]
	if !ok || inv.GroupID != groupID {
		return ErrNotFound
	}
	delete(m.groupInvites, slug)
	delete(m.groupInviteUses, slug)
	return nil
}

func (m *MemoryStore) DeleteRevokedGroupInvites(_ context.Context, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for slug, inv := range m.groupInvites {
		if inv.GroupID == groupID && inv.IsRevoked {
			delete(m.groupInvites, slug)
			delete(m.groupInviteUses, slug)
		}
	}
	return nil
}

func (m *MemoryStore) RecordGroupInviteUse(_ context.Context, slug, groupID, userUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv, ok := m.groupInvites[slug]
	if !ok {
		return ErrNotFound
	}
	for _, u := range m.groupInviteUses[slug] {
		if u.UserUID == userUID {
			return nil
		}
	}
	if inv.IsRevoked {
		return ErrNotFound
	}
	if inv.ExpiresAt != nil && time.Now().After(*inv.ExpiresAt) {
		return ErrNotFound
	}
	if inv.UsageLimit > 0 && inv.UsageCount >= inv.UsageLimit {
		return ErrConflict
	}
	inv.UsageCount++
	m.groupInviteUses[slug] = append(m.groupInviteUses[slug], models.GroupInviteUse{
		Slug:     slug,
		GroupID:  groupID,
		UserUID:  userUID,
		JoinedAt: time.Now(),
	})
	return nil
}

func (m *MemoryStore) ListGroupInviteUses(_ context.Context, groupID, slug string, limit int) ([]models.GroupInviteUse, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	uses := m.groupInviteUses[slug]
	out := make([]models.GroupInviteUse, 0, len(uses))
	for _, u := range uses {
		if groupID != "" && u.GroupID != groupID {
			continue
		}
		cp := u
		if usr := m.users[u.UserUID]; usr != nil {
			cp.Username = usr.Username
			cp.Nickname = usr.Nickname
			cp.AvatarURL = usr.AvatarURL
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JoinedAt.After(out[j].JoinedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) SaveUserGIF(_ context.Context, g *models.SavedGIF) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.userSavedGIFs[g.UserUID] == nil {
		m.userSavedGIFs[g.UserUID] = make(map[string]models.SavedGIF)
	}
	g.SavedAt = time.Now()
	m.userSavedGIFs[g.UserUID][g.GifID] = *g
	return nil
}

func (m *MemoryStore) DeleteUserGIF(_ context.Context, userUID, gifID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if gm := m.userSavedGIFs[userUID]; gm != nil {
		delete(gm, gifID)
	}
	return nil
}

func (m *MemoryStore) ListUserGIFs(_ context.Context, userUID string, limit int) ([]models.SavedGIF, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	gm := m.userSavedGIFs[userUID]
	out := make([]models.SavedGIF, 0, len(gm))
	for _, g := range gm {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SavedAt.After(out[j].SavedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) UpsertUserSticker(_ context.Context, st *models.UserSticker) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.userStickers[st.UserUID] == nil {
		m.userStickers[st.UserUID] = make(map[string]models.UserSticker)
	}
	st.UpdatedAt = time.Now()
	m.userStickers[st.UserUID][st.Kind+":"+st.StickerID] = *st
	return nil
}

func (m *MemoryStore) DeleteUserSticker(_ context.Context, userUID, kind, stickerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sm := m.userStickers[userUID]; sm != nil {
		delete(sm, kind+":"+stickerID)
	}
	return nil
}

func (m *MemoryStore) ClearUserStickers(_ context.Context, userUID, kind string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sm := m.userStickers[userUID]; sm != nil {
		for k, v := range sm {
			if v.Kind == kind {
				delete(sm, k)
			}
		}
	}
	return nil
}

func (m *MemoryStore) ListUserStickers(_ context.Context, userUID, kind string, limit int) ([]models.UserSticker, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	sm := m.userStickers[userUID]
	out := make([]models.UserSticker, 0)
	for _, st := range sm {
		if kind != "" && st.Kind != kind {
			continue
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) AddUserProfilePhoto(_ context.Context, ph *models.UserProfilePhoto) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ph.CreatedAt = time.Now()
	list := m.userProfilePhotos[ph.UserUID]
	if ph.IsPrimary {
		for i := range list {
			list[i].IsPrimary = false
		}
		if u := m.users[ph.UserUID]; u != nil {
			u.AvatarURL = ph.URL
		}
	}
	m.userProfilePhotos[ph.UserUID] = append([]models.UserProfilePhoto{*ph}, list...)
	return nil
}

func (m *MemoryStore) ListUserProfilePhotos(_ context.Context, userUID string) ([]models.UserProfilePhoto, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := m.userProfilePhotos[userUID]
	out := make([]models.UserProfilePhoto, len(list))
	copy(out, list)
	if len(out) == 0 {
		if u := m.users[userUID]; u != nil && (u.AvatarURL != "" || u.VideoFileID != "") {
			out = append(out, models.UserProfilePhoto{
				PhotoID:      "av_cur_" + userUID,
				UserUID:      userUID,
				URL:          u.AvatarURL,
				VideoFileID:  u.VideoFileID,
				VideoStartTS: u.VideoStartTS,
				IsPrimary:    true,
				CreatedAt:    u.CreatedAt,
			})
		}
	}
	return out, nil
}

func (m *MemoryStore) SetPrimaryProfilePhoto(_ context.Context, userUID, photoID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.userProfilePhotos[userUID]
	var chosen string
	found := false
	for i := range list {
		if list[i].PhotoID == photoID {
			list[i].IsPrimary = true
			chosen = list[i].URL
			found = true
		} else {
			list[i].IsPrimary = false
		}
	}
	if !found {
		return "", ErrNotFound
	}
	if u := m.users[userUID]; u != nil {
		u.AvatarURL = chosen
	}
	return chosen, nil
}

func (m *MemoryStore) ClearPrimaryProfilePhoto(_ context.Context, userUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.userProfilePhotos[userUID]
	for i := range list {
		list[i].IsPrimary = false
	}
	if u := m.users[userUID]; u != nil {
		u.AvatarURL = ""
		u.VideoFileID = ""
		u.VideoStartTS = 0
		u.AvatarVideoURL = ""
		u.HasVideoAvatar = false
		u.AvatarPhotoID = ""
	}
	return nil
}

func (m *MemoryStore) DeleteUserProfilePhoto(_ context.Context, userUID, photoID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.userProfilePhotos[userUID]
	next := make([]models.UserProfilePhoto, 0, len(list))
	for _, p := range list {
		if p.PhotoID == photoID {
			continue
		}
		next = append(next, p)
	}
	newAvatar := ""
	if len(next) > 0 {
		next[0].IsPrimary = true
		newAvatar = next[0].URL
	}
	m.userProfilePhotos[userUID] = next
	if u := m.users[userUID]; u != nil {
		u.AvatarURL = newAvatar
	}
	return newAvatar, nil
}

func (m *MemoryStore) ListCommonGroups(_ context.Context, uidA, uidB string, limit int) ([]models.Group, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	gA := m.userGroups[uidA]
	gB := m.userGroups[uidB]
	out := make([]models.Group, 0)
	for gid := range gA {
		if _, ok := gB[gid]; ok {
			if g := m.groups[gid]; g != nil {
				out = append(out, *g)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) GetUserByPhone(_ context.Context, phone string) (*models.User, error) {
	digits := models.ExtractDigits(phone)
	if len(digits) < 7 {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, u := range m.users {
		if u == nil || u.Phone == "" {
			continue
		}
		if models.MatchExactPhone(u.Phone, digits) {
			cp := *u
			models.PopulateUserFdbID(&cp)
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) UpdateContactNote(_ context.Context, userUID, peerUID, note string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.contactNotes[userUID] == nil {
		m.contactNotes[userUID] = make(map[string]string)
	}
	m.contactNotes[userUID][peerUID] = note
	m.touchFriendLocked(userUID, peerUID)
	return nil
}

func (m *MemoryStore) ListTopPeers(_ context.Context, userUID string, limit int) ([]models.TopPeer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 30 {
		limit = 15
	}
	scores := make(map[string]int)
	hidden := m.hiddenTopPeers[userUID]
	for _, msg := range m.messages {
		if msg.ChannelType != models.ChannelTypePerson {
			continue
		}
		var peer string
		if msg.FromUID == userUID {
			// extract other uid from canonical "p:a:b"
			parts := strings.Split(msg.ChannelID, ":")
			if len(parts) == 3 {
				if parts[1] == userUID {
					peer = parts[2]
				} else if parts[2] == userUID {
					peer = parts[1]
				}
			}
		} else if strings.Contains(msg.ChannelID, ":"+userUID) {
			peer = msg.FromUID
		}
		if peer != "" && peer != userUID && !hidden[peer] {
			scores[peer]++
		}
	}
	// Seed friends with base score 1 so brand-new accounts also see top contacts
	for peer := range m.friends[userUID] {
		if !hidden[peer] && scores[peer] == 0 {
			scores[peer] = 1
		}
	}
	out := make([]models.TopPeer, 0, len(scores))
	for peer, sc := range scores {
		u := m.users[peer]
		if u == nil {
			continue
		}
		out = append(out, models.TopPeer{
			User: models.Contact{
				UID:        u.UID,
				Username:   u.Username,
				Phone:      u.Phone,
				Nickname:   u.Nickname,
				AvatarURL:  u.AvatarURL,
				Bio:        u.Bio,
				Role:       u.Role,
				Remark:     m.friends[userUID][peer],
				Note:       m.contactNotes[userUID][peer],
				LastSeenAt: u.LastSeenAt,
			},
			Score: sc,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].User.UID < out[j].User.UID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) HideTopPeer(_ context.Context, userUID, peerUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hiddenTopPeers[userUID] == nil {
		m.hiddenTopPeers[userUID] = make(map[string]bool)
	}
	m.hiddenTopPeers[userUID][peerUID] = true
	return nil
}

func (m *MemoryStore) GetAccountTTL(_ context.Context, uid string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.users[uid]
	if !ok {
		return 365, ErrNotFound
	}
	if u.AccountTTLDays <= 0 {
		return 365, nil
	}
	return u.AccountTTLDays, nil
}

func (m *MemoryStore) SetAccountTTL(_ context.Context, uid string, days int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[uid]
	if !ok {
		return ErrNotFound
	}
	if days < 30 {
		days = 30
	}
	if days > 730 {
		days = 730
	}
	u.AccountTTLDays = days
	return nil
}

func (m *MemoryStore) SetChannelThemeAndTTL(_ context.Context, userUID, channelID string, channelType uint8, themeEmoticon *string, historyTTLSec *int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := fmt.Sprintf("%s:%d:%s", userUID, channelType, channelID)
	pref := m.channelPrefs[k]
	pref.UserUID = userUID
	pref.ChannelID = channelID
	pref.ChannelType = channelType
	if themeEmoticon != nil {
		pref.ThemeEmoticon = *themeEmoticon
	}
	if historyTTLSec != nil {
		ttl := *historyTTLSec
		if ttl < 0 {
			ttl = 0
		}
		pref.HistoryTTLSec = ttl
		pref.AutoDeleteTTLSec = ttl
		if channelType == models.ChannelTypeGroup {
			if g, ok := m.groups[channelID]; ok && g != nil {
				g.HistoryTTLSec = ttl
			}
		} else if channelType == models.ChannelTypePerson && channelID != "" && channelID != userUID {
			// SRV-07: Atomically update peer's 1v1 DM row with both TTL fields so either party can change/disable TTL.
			pk := fmt.Sprintf("%s:%d:%s", channelID, channelType, userUID)
			peerPref := m.channelPrefs[pk]
			peerPref.UserUID = channelID
			peerPref.ChannelID = userUID
			peerPref.ChannelType = channelType
			peerPref.HistoryTTLSec = ttl
			peerPref.AutoDeleteTTLSec = ttl
			m.channelPrefs[pk] = peerPref
		}
	}
	m.channelPrefs[k] = pref
	return nil
}

func (m *MemoryStore) ListUnreadMentions(_ context.Context, userUID, username, channelKey string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	if username == "" {
		return []models.AuditMessage{}, nil
	}
	mark := m.attentionMentionsAt[attentionKey(userUID, channelKey, channelType)]
	needle := "@" + strings.ToLower(username)
	msgs := m.msgsByChannel[fmt.Sprintf("%d:%s", channelType, channelKey)]
	out := make([]models.AuditMessage, 0)
	for i := len(msgs) - 1; i >= 0 && len(out) < limit; i-- {
		msg := msgs[i]
		if msg.IsRecalled || msg.FromUID == userUID || !msg.CreatedAt.After(mark) || m.isHiddenForViewerLocked(userUID, channelKey, msg) {
			continue
		}
		if strings.Contains(strings.ToLower(msg.PayloadJSON), needle) {
			out = append(out, *msg)
		}
	}
	return out, nil
}

func (m *MemoryStore) MarkMentionsRead(_ context.Context, userUID, channelKey string, channelType uint8) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attentionMentionsAt[attentionKey(userUID, channelKey, channelType)] = time.Now()
	return nil
}

func (m *MemoryStore) ListUnreadReactions(_ context.Context, userUID, channelKey string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	mark := m.attentionReactionsAt[attentionKey(userUID, channelKey, channelType)]
	msgs := m.msgsByChannel[fmt.Sprintf("%d:%s", channelType, channelKey)]
	out := make([]models.AuditMessage, 0)
	for i := len(msgs) - 1; i >= 0 && len(out) < limit; i-- {
		msg := msgs[i]
		if msg.IsRecalled || msg.FromUID != userUID || !msg.CreatedAt.After(mark) || m.isHiddenForViewerLocked(userUID, channelKey, msg) {
			continue
		}
		if reacts := m.reactions[msg.MessageID]; len(reacts) > 0 {
			out = append(out, *msg)
		}
	}
	return out, nil
}

func (m *MemoryStore) MarkReactionsRead(_ context.Context, userUID, channelKey string, channelType uint8) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attentionReactionsAt[attentionKey(userUID, channelKey, channelType)] = time.Now()
	return nil
}

func (m *MemoryStore) CreateModerationReport(_ context.Context, rep *models.ModerationReport) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rep.Status = "pending"
	rep.CreatedAt = time.Now()
	cp := *rep
	m.moderationReports[rep.ReportID] = &cp
	return nil
}

func (m *MemoryStore) ListModerationReports(_ context.Context, status string, limit int) ([]models.ModerationReport, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	out := make([]models.ModerationReport, 0, len(m.moderationReports))
	for _, r := range m.moderationReports {
		if status != "" && status != "all" && r.Status != status {
			continue
		}
		cp := *r
		if u := m.users[r.ReporterUID]; u != nil {
			cp.ReporterName = u.Nickname
			if cp.ReporterName == "" {
				cp.ReporterName = u.Username
			}
		}
		if u := m.users[r.TargetUID]; u != nil {
			cp.TargetName = u.Nickname
			if cp.TargetName == "" {
				cp.TargetName = u.Username
			}
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) GetModerationReport(_ context.Context, reportID string) (*models.ModerationReport, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.moderationReports[reportID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *r
	return &cp, nil
}

func (m *MemoryStore) ResolveModerationReport(_ context.Context, reportID, status, resolution, resolvedBy string) (*models.ModerationReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.moderationReports[reportID]
	if !ok {
		return nil, ErrNotFound
	}
	now := time.Now()
	r.Status = status
	r.Resolution = resolution
	r.ResolvedBy = resolvedBy
	r.ReviewedAt = &now
	cp := *r
	return &cp, nil
}

// ==================== PostgresStore v3.3.0 Implementations ====================

func (s *PostgresStore) SetGroupAdmin(ctx context.Context, groupID, targetUID, promotedBy, role string, rights map[string]bool, customTitle string) error {
	if role != "admin" && role != "member" && role != "owner" {
		role = "member"
	}
	rightsBytes, _ := json.Marshal(rights)
	if role == "member" {
		rightsBytes = []byte("{}")
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE group_members
		SET role = $3,
		    admin_rights_json = $4,
		    promoted_by = $5,
		    custom_title = CASE WHEN $3 IN ('admin','owner') OR $6 <> '' THEN $6 ELSE custom_title END,
		    custom_rank = CASE WHEN $3 IN ('admin','owner') OR $6 <> '' THEN $6 ELSE custom_rank END
		WHERE group_id = $1 AND user_uid = $2
	`, groupID, targetUID, role, string(rightsBytes), promotedBy, customTitle)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) IsGroupAdminOrOwner(ctx context.Context, groupID, uid string) bool {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM group_members gm
			JOIN groups g ON g.group_id = gm.group_id
			WHERE gm.group_id = $1 AND gm.user_uid = $2
			  AND (gm.role IN ('owner','admin') OR (g.owner_uid = $2 AND COALESCE(g.pending_creator_uid, '') = ''))
		)
	`, groupID, uid).Scan(&ok)
	return err == nil && ok
}

func (s *PostgresStore) TransferGroupOwner(ctx context.Context, groupID, oldOwnerUID, newOwnerUID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM group_members WHERE group_id = $1 AND user_uid = $2)`, groupID, newOwnerUID).Scan(&exists); err != nil || !exists {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx, `UPDATE groups SET owner_uid = $2, pending_creator_uid = '', pending_creator_at = NULL WHERE group_id = $1`, groupID, newOwnerUID); err != nil {
		return err
	}
	if oldOwnerUID != "" {
		_, _ = tx.Exec(ctx, `UPDATE group_members SET role = 'admin' WHERE group_id = $1 AND user_uid = $2`, groupID, oldOwnerUID)
	}
	if _, err := tx.Exec(ctx, `UPDATE group_members SET role = 'owner' WHERE group_id = $1 AND user_uid = $2`, groupID, newOwnerUID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) UpdateGroupV33Flags(ctx context.Context, groupID string, participantsHidden, signaturesEnabled, joinRequestRequired *bool) (*models.Group, error) {
	if participantsHidden != nil {
		if _, err := s.pool.Exec(ctx, `UPDATE groups SET participants_hidden = $2 WHERE group_id = $1`, groupID, *participantsHidden); err != nil {
			return nil, err
		}
	}
	if signaturesEnabled != nil {
		if _, err := s.pool.Exec(ctx, `UPDATE groups SET signatures_enabled = $2 WHERE group_id = $1`, groupID, *signaturesEnabled); err != nil {
			return nil, err
		}
	}
	if joinRequestRequired != nil {
		if _, err := s.pool.Exec(ctx, `UPDATE groups SET join_request_required = $2 WHERE group_id = $1`, groupID, *joinRequestRequired); err != nil {
			return nil, err
		}
	}
	g, err := s.GetGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	_ = s.pool.QueryRow(ctx, `
		SELECT participants_hidden, signatures_enabled, join_request_required FROM groups WHERE group_id = $1
	`, groupID).Scan(&g.ParticipantsHidden, &g.SignaturesEnabled, &g.JoinRequestRequired)
	return g, nil
}

func (s *PostgresStore) CreateGroupJoinRequest(ctx context.Context, req *models.GroupJoinRequest) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO group_join_requests (group_id, user_uid, invite_slug, bio, status)
		VALUES ($1, $2, $3, $4, 'pending')
		ON CONFLICT (group_id, user_uid) DO UPDATE
		SET status = 'pending', invite_slug = EXCLUDED.invite_slug, bio = EXCLUDED.bio, created_at = NOW(), reviewed_at = NULL
		RETURNING id, created_at
	`, req.GroupID, req.UserUID, req.InviteSlug, req.Bio).Scan(&req.ID, &req.CreatedAt)
}

func (s *PostgresStore) ListGroupJoinRequests(ctx context.Context, groupID string, status string, limit int) ([]models.GroupJoinRequest, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if status == "" {
		status = "pending"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.id, r.group_id, r.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''),
		       r.invite_slug, COALESCE(NULLIF(r.bio,''), COALESCE(u.bio,'')), r.status, r.reviewed_by, r.created_at, r.reviewed_at
		FROM group_join_requests r
		LEFT JOIN users u ON u.uid = r.user_uid
		WHERE r.group_id = $1 AND ($2 = 'all' OR r.status = $2)
		ORDER BY r.created_at DESC
		LIMIT $3
	`, groupID, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.GroupJoinRequest, 0)
	for rows.Next() {
		var item models.GroupJoinRequest
		if err := rows.Scan(&item.ID, &item.GroupID, &item.UserUID, &item.Username, &item.Nickname, &item.AvatarURL,
			&item.InviteSlug, &item.Bio, &item.Status, &item.ReviewedBy, &item.CreatedAt, &item.ReviewedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ReviewGroupJoinRequest(ctx context.Context, groupID, userUID, reviewerUID string, approve bool) error {
	status := "rejected"
	if approve {
		status = "approved"
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE group_join_requests
		SET status = $3, reviewed_by = $4, reviewed_at = NOW()
		WHERE group_id = $1 AND user_uid = $2
	`, groupID, userUID, status, reviewerUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if approve {
		return s.AddGroupMembers(ctx, groupID, []string{userUID})
	}
	return nil
}

func (s *PostgresStore) ReviewAllGroupJoinRequests(ctx context.Context, groupID, reviewerUID string, approve bool) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_uid FROM group_join_requests WHERE group_id = $1 AND status = 'pending'`, groupID)
	if err != nil {
		return 0, err
	}
	var uids []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err == nil {
			uids = append(uids, u)
		}
	}
	rows.Close()
	if len(uids) == 0 {
		return 0, nil
	}
	status := "rejected"
	if approve {
		status = "approved"
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE group_join_requests
		SET status = $2, reviewed_by = $3, reviewed_at = NOW()
		WHERE group_id = $1 AND status = 'pending'
	`, groupID, status, reviewerUID); err != nil {
		return 0, err
	}
	if approve {
		if err := s.AddGroupMembers(ctx, groupID, uids); err != nil {
			return len(uids), err
		}
	}
	return len(uids), nil
}

func (s *PostgresStore) CreateGroupInvite(ctx context.Context, inv *models.GroupInvite) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO group_invites (slug, group_id, creator_uid, title, usage_limit, usage_count, request_needed, is_revoked, is_permanent, expires_at)
		VALUES ($1, $2, $3, $4, $5, 0, $6, FALSE, $7, $8)
		RETURNING created_at
	`, inv.Slug, inv.GroupID, inv.CreatorUID, inv.Title, inv.UsageLimit, inv.RequestNeeded, inv.IsPermanent, inv.ExpiresAt).Scan(&inv.CreatedAt)
}

func (s *PostgresStore) ListGroupInvites(ctx context.Context, groupID string, includeRevoked bool) ([]models.GroupInvite, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT slug, group_id, creator_uid, title, usage_limit, usage_count, request_needed, is_revoked, is_permanent, expires_at, created_at
		FROM group_invites
		WHERE group_id = $1 AND ($2 OR is_revoked = FALSE)
		ORDER BY is_permanent DESC, created_at DESC
	`, groupID, includeRevoked)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.GroupInvite, 0)
	for rows.Next() {
		var inv models.GroupInvite
		if err := rows.Scan(&inv.Slug, &inv.GroupID, &inv.CreatorUID, &inv.Title, &inv.UsageLimit, &inv.UsageCount,
			&inv.RequestNeeded, &inv.IsRevoked, &inv.IsPermanent, &inv.ExpiresAt, &inv.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetGroupInviteBySlug(ctx context.Context, slug string) (*models.GroupInvite, error) {
	var inv models.GroupInvite
	err := s.pool.QueryRow(ctx, `
		SELECT slug, group_id, creator_uid, title, usage_limit, usage_count, request_needed, is_revoked, is_permanent, expires_at, created_at
		FROM group_invites WHERE slug = $1
	`, slug).Scan(&inv.Slug, &inv.GroupID, &inv.CreatorUID, &inv.Title, &inv.UsageLimit, &inv.UsageCount,
		&inv.RequestNeeded, &inv.IsRevoked, &inv.IsPermanent, &inv.ExpiresAt, &inv.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &inv, nil
}

func (s *PostgresStore) UpdateGroupInvite(ctx context.Context, groupID, slug string, title *string, usageLimit *int, expiresAt *time.Time, requestNeeded, isRevoked *bool) (*models.GroupInvite, error) {
	inv, err := s.GetGroupInviteBySlug(ctx, slug)
	if err != nil || inv.GroupID != groupID {
		return nil, ErrNotFound
	}
	if title != nil {
		inv.Title = *title
	}
	if usageLimit != nil {
		inv.UsageLimit = *usageLimit
	}
	if expiresAt != nil {
		inv.ExpiresAt = expiresAt
	}
	if requestNeeded != nil {
		inv.RequestNeeded = *requestNeeded
	}
	if isRevoked != nil {
		inv.IsRevoked = *isRevoked
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE group_invites
		SET title = $3, usage_limit = $4, expires_at = $5, request_needed = $6, is_revoked = $7
		WHERE group_id = $1 AND slug = $2
	`, groupID, slug, inv.Title, inv.UsageLimit, inv.ExpiresAt, inv.RequestNeeded, inv.IsRevoked)
	return inv, err
}

func (s *PostgresStore) DeleteGroupInvite(ctx context.Context, groupID, slug string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM group_invites WHERE group_id = $1 AND slug = $2`, groupID, slug)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) DeleteRevokedGroupInvites(ctx context.Context, groupID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM group_invites WHERE group_id = $1 AND is_revoked = TRUE`, groupID)
	return err
}

func (s *PostgresStore) RecordGroupInviteUse(ctx context.Context, slug, groupID, userUID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Idempotent if this user already joined via this slug
	var already bool
	_ = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM group_invite_uses WHERE slug = $1 AND user_uid = $2)`, slug, userUID).Scan(&already)
	if already {
		return nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE group_invites
		SET usage_count = usage_count + 1
		WHERE slug = $1
		  AND is_revoked = FALSE
		  AND (expires_at IS NULL OR expires_at > NOW())
		  AND (usage_limit = 0 OR usage_count < usage_limit)
	`, slug)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO group_invite_uses (slug, group_id, user_uid)
		VALUES ($1, $2, $3)
		ON CONFLICT (slug, user_uid) DO NOTHING
	`, slug, groupID, userUID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) ListGroupInviteUses(ctx context.Context, groupID, slug string, limit int) ([]models.GroupInviteUse, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT iu.slug, iu.group_id, iu.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''), iu.joined_at
		FROM group_invite_uses iu
		LEFT JOIN users u ON u.uid = iu.user_uid
		WHERE iu.slug = $1 AND iu.group_id = $2
		ORDER BY iu.joined_at DESC
		LIMIT $3
	`, slug, groupID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.GroupInviteUse, 0)
	for rows.Next() {
		var u models.GroupInviteUse
		if err := rows.Scan(&u.Slug, &u.GroupID, &u.UserUID, &u.Username, &u.Nickname, &u.AvatarURL, &u.JoinedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *PostgresStore) SaveUserGIF(ctx context.Context, g *models.SavedGIF) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO user_saved_gifs (user_uid, gif_id, title, tags, url, thumb_url, mime_type, width, height, size_bytes, saved_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NOW())
		ON CONFLICT (user_uid, gif_id) DO UPDATE
		SET title = EXCLUDED.title, tags = EXCLUDED.tags, url = EXCLUDED.url, thumb_url = EXCLUDED.thumb_url, saved_at = NOW()
		RETURNING saved_at
	`, g.UserUID, g.GifID, g.Title, g.Tags, g.URL, g.ThumbURL, g.MimeType, g.Width, g.Height, g.SizeBytes).Scan(&g.SavedAt)
}

func (s *PostgresStore) DeleteUserGIF(ctx context.Context, userUID, gifID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM user_saved_gifs WHERE user_uid = $1 AND gif_id = $2`, userUID, gifID)
	return err
}

func (s *PostgresStore) ListUserGIFs(ctx context.Context, userUID string, limit int) ([]models.SavedGIF, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	rows, err := s.pool.Query(ctx, `
		SELECT user_uid, gif_id, title, tags, url, thumb_url, mime_type, width, height, size_bytes, saved_at
		FROM user_saved_gifs
		WHERE user_uid = $1
		ORDER BY saved_at DESC
		LIMIT $2
	`, userUID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.SavedGIF, 0)
	for rows.Next() {
		var g models.SavedGIF
		if err := rows.Scan(&g.UserUID, &g.GifID, &g.Title, &g.Tags, &g.URL, &g.ThumbURL, &g.MimeType, &g.Width, &g.Height, &g.SizeBytes, &g.SavedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpsertUserSticker(ctx context.Context, st *models.UserSticker) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO user_stickers (user_uid, sticker_id, kind, set_id, emoji, updated_at)
		VALUES ($1,$2,$3,$4,$5,NOW())
		ON CONFLICT (user_uid, kind, sticker_id) DO UPDATE
		SET set_id = EXCLUDED.set_id, emoji = EXCLUDED.emoji, updated_at = NOW()
		RETURNING updated_at
	`, st.UserUID, st.StickerID, st.Kind, st.SetID, st.Emoji).Scan(&st.UpdatedAt)
}

func (s *PostgresStore) DeleteUserSticker(ctx context.Context, userUID, kind, stickerID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM user_stickers WHERE user_uid = $1 AND kind = $2 AND sticker_id = $3`, userUID, kind, stickerID)
	return err
}

func (s *PostgresStore) ClearUserStickers(ctx context.Context, userUID, kind string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM user_stickers WHERE user_uid = $1 AND kind = $2`, userUID, kind)
	return err
}

func (s *PostgresStore) ListUserStickers(ctx context.Context, userUID, kind string, limit int) ([]models.UserSticker, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	rows, err := s.pool.Query(ctx, `
		SELECT user_uid, sticker_id, kind, set_id, emoji, updated_at
		FROM user_stickers
		WHERE user_uid = $1 AND ($2 = '' OR kind = $2)
		ORDER BY updated_at DESC
		LIMIT $3
	`, userUID, kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.UserSticker, 0)
	for rows.Next() {
		var st models.UserSticker
		if err := rows.Scan(&st.UserUID, &st.StickerID, &st.Kind, &st.SetID, &st.Emoji, &st.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *PostgresStore) AddUserProfilePhoto(ctx context.Context, ph *models.UserProfilePhoto) error {
	if ph.IsPrimary {
		_, _ = s.pool.Exec(ctx, `UPDATE user_profile_photos SET is_primary = FALSE WHERE user_uid = $1`, ph.UserUID)
		_, _ = s.pool.Exec(ctx, `UPDATE users SET avatar_url = $2 WHERE uid = $1`, ph.UserUID, ph.URL)
	}
	var emojiArg any
	if strings.TrimSpace(ph.VideoEmojiMarkup) != "" {
		emojiArg = strings.TrimSpace(ph.VideoEmojiMarkup)
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO user_profile_photos (photo_id, user_uid, url, video_file_id, video_start_ts, video_emoji_markup, is_primary)
		VALUES ($1,$2,$3,$4,$5,$6::jsonb,$7)
		RETURNING created_at
	`, ph.PhotoID, ph.UserUID, ph.URL, ph.VideoFileID, ph.VideoStartTS, emojiArg, ph.IsPrimary).Scan(&ph.CreatedAt)
}

func (s *PostgresStore) ListUserProfilePhotos(ctx context.Context, userUID string) ([]models.UserProfilePhoto, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT photo_id, user_uid, url, COALESCE(video_file_id,''), COALESCE(video_start_ts,0), COALESCE(video_emoji_markup::text,''), is_primary, created_at
		FROM user_profile_photos
		WHERE user_uid = $1
		ORDER BY is_primary DESC, created_at DESC
		LIMIT 30
	`, userUID)
	if err != nil {
		return nil, err
	}
	out := make([]models.UserProfilePhoto, 0)
	for rows.Next() {
		var p models.UserProfilePhoto
		if err := rows.Scan(&p.PhotoID, &p.UserUID, &p.URL, &p.VideoFileID, &p.VideoStartTS, &p.VideoEmojiMarkup, &p.IsPrimary, &p.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(out) == 0 {
		if u, err := s.GetUserByUID(ctx, userUID); err == nil && u != nil && (u.AvatarURL != "" || u.VideoFileID != "") {
			out = append(out, models.UserProfilePhoto{
				PhotoID:      "av_cur_" + userUID,
				UserUID:      userUID,
				URL:          u.AvatarURL,
				VideoFileID:  u.VideoFileID,
				VideoStartTS: u.VideoStartTS,
				IsPrimary:    true,
				CreatedAt:    u.CreatedAt,
			})
		}
	}
	return out, nil
}

func (s *PostgresStore) SetPrimaryProfilePhoto(ctx context.Context, userUID, photoID string) (string, error) {
	var url string
	if err := s.pool.QueryRow(ctx, `SELECT url FROM user_profile_photos WHERE user_uid = $1 AND photo_id = $2`, userUID, photoID).Scan(&url); err != nil {
		return "", ErrNotFound
	}
	_, _ = s.pool.Exec(ctx, `UPDATE user_profile_photos SET is_primary = (photo_id = $2) WHERE user_uid = $1`, userUID, photoID)
	_, _ = s.pool.Exec(ctx, `UPDATE users SET avatar_url = $2 WHERE uid = $1`, userUID, url)
	return url, nil
}

func (s *PostgresStore) ClearPrimaryProfilePhoto(ctx context.Context, userUID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE user_profile_photos SET is_primary = FALSE WHERE user_uid = $1`, userUID)
	_, _ = s.pool.Exec(ctx, `UPDATE users SET avatar_url = '' WHERE uid = $1`, userUID)
	return err
}

func (s *PostgresStore) DeleteUserProfilePhoto(ctx context.Context, userUID, photoID string) (string, error) {
	_, _ = s.pool.Exec(ctx, `DELETE FROM user_profile_photos WHERE user_uid = $1 AND photo_id = $2`, userUID, photoID)
	var nextID, nextURL string
	err := s.pool.QueryRow(ctx, `
		SELECT photo_id, url FROM user_profile_photos WHERE user_uid = $1 ORDER BY is_primary DESC, created_at DESC LIMIT 1
	`, userUID).Scan(&nextID, &nextURL)
	if err == nil && nextID != "" {
		_, _ = s.pool.Exec(ctx, `UPDATE user_profile_photos SET is_primary = (photo_id = $2) WHERE user_uid = $1`, userUID, nextID)
	} else {
		nextURL = ""
	}
	_, _ = s.pool.Exec(ctx, `UPDATE users SET avatar_url = $2 WHERE uid = $1`, userUID, nextURL)
	return nextURL, nil
}

func (s *PostgresStore) ListCommonGroups(ctx context.Context, uidA, uidB string, limit int) ([]models.Group, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT g.group_id, g.name, COALESCE(g.kind,'group'), COALESCE(g.description,''), COALESCE(g.avatar_url,''),
		       g.owner_uid, COALESCE(g.announcement,''), COALESCE(g.invite_slug,''), g.slow_mode_sec,
		       g.is_muted_all, g.protect_content, g.participants_hidden, g.signatures_enabled, g.join_request_required,
		       COALESCE(g.default_banned_rights_json, ''), COALESCE(g.allow_member_edit_rank, TRUE), COALESCE(g.pending_creator_uid, ''), g.pending_creator_at,
		       (SELECT count(*) FROM group_members gm WHERE gm.group_id = g.group_id) AS member_count,
		       g.created_at
		FROM groups g
		INNER JOIN group_members m1 ON m1.group_id = g.group_id AND m1.user_uid = $1
		INNER JOIN group_members m2 ON m2.group_id = g.group_id AND m2.user_uid = $2
		ORDER BY g.created_at DESC
		LIMIT $3
	`, uidA, uidB, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.Group, 0)
	for rows.Next() {
		var g models.Group
		if err := rows.Scan(&g.GroupID, &g.Name, &g.Kind, &g.Description, &g.AvatarURL,
			&g.OwnerUID, &g.Announcement, &g.InviteSlug, &g.SlowModeSec,
			&g.IsMutedAll, &g.ProtectContent, &g.ParticipantsHidden, &g.SignaturesEnabled, &g.JoinRequestRequired,
			&g.DefaultBannedRightsJSON, &g.AllowMemberEditRank, &g.PendingCreatorUID, &g.PendingCreatorAt,
			&g.MemberCount, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetUserByPhone(ctx context.Context, phone string) (*models.User, error) {
	digits := models.ExtractDigits(phone)
	if len(digits) < 7 {
		return nil, ErrNotFound
	}
	alt := digits
	if len(digits) == 11 {
		alt = "86" + digits
	} else if len(digits) == 13 && strings.HasPrefix(digits, "86") {
		alt = digits[2:]
	}
	var u models.User
	err := s.pool.QueryRow(ctx, `
		SELECT id, uid, username, COALESCE(phone,''), nickname, COALESCE(avatar_url,''), COALESCE(bio,''),
		       role, status, COALESCE(disabled_reason,''), COALESCE(online_privacy,'everyone'),
		       COALESCE(account_ttl_days,365), last_seen_at, created_at, username_locked, username_changed_at, muted_until, muted_reason, admin_remark
		FROM users
		WHERE phone <> '' AND LTRIM(phone, '+') IN ($1, $2)
		LIMIT 1
	`, digits, alt).Scan(&u.ID, &u.UID, &u.Username, &u.Phone, &u.Nickname, &u.AvatarURL, &u.Bio,
		&u.Role, &u.Status, &u.DisabledReason, &u.OnlinePrivacy, &u.AccountTTLDays, &u.LastSeenAt, &u.CreatedAt, &u.UsernameLocked, &u.UsernameChangedAt, &u.MutedUntil, &u.MutedReason, &u.AdminRemark)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	models.PopulateUserFdbID(&u)
	return &u, nil
}

func (s *PostgresStore) UpdateContactNote(ctx context.Context, userUID, peerUID, note string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO friendships (user_uid, peer_uid, remark, note)
		VALUES ($1, $2, '', $3)
		ON CONFLICT (user_uid, peer_uid) DO UPDATE SET note = EXCLUDED.note, updated_at = NOW()
	`, userUID, peerUID, note)
	return err
}

func (s *PostgresStore) ListTopPeers(ctx context.Context, userUID string, limit int) ([]models.TopPeer, error) {
	if limit <= 0 || limit > 30 {
		limit = 15
	}
	rows, err := s.pool.Query(ctx, `
		SELECT u.uid, u.username, COALESCE(u.phone,''), u.nickname, COALESCE(u.avatar_url,''), COALESCE(u.bio,''),
		       u.role, COALESCE(f.remark,''), COALESCE(f.note,''), u.last_seen_at,
		       COALESCE(msg_cnt.cnt, 0) + 1 AS score
		FROM friendships f
		INNER JOIN users u ON u.uid = f.peer_uid
		LEFT JOIN hidden_top_peers h ON h.user_uid = $1 AND h.peer_uid = f.peer_uid
		LEFT JOIN LATERAL (
			SELECT COUNT(*)::int AS cnt
			FROM message_audit_logs m
			WHERE m.channel_type = 1
			  AND m.channel_id = 'p:' || LEAST($1, f.peer_uid) || ':' || GREATEST($1, f.peer_uid)
			  AND m.created_at > NOW() - INTERVAL '30 days'
		) msg_cnt ON TRUE
		WHERE f.user_uid = $1 AND h.peer_uid IS NULL
		ORDER BY score DESC, u.uid ASC
		LIMIT $2
	`, userUID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.TopPeer, 0)
	for rows.Next() {
		var tp models.TopPeer
		if err := rows.Scan(&tp.User.UID, &tp.User.Username, &tp.User.Phone, &tp.User.Nickname, &tp.User.AvatarURL,
			&tp.User.Bio, &tp.User.Role, &tp.User.Remark, &tp.User.Note, &tp.User.LastSeenAt, &tp.Score); err != nil {
			return nil, err
		}
		out = append(out, tp)
	}
	return out, rows.Err()
}

func (s *PostgresStore) HideTopPeer(ctx context.Context, userUID, peerUID string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO hidden_top_peers (user_uid, peer_uid) VALUES ($1, $2)
		ON CONFLICT (user_uid, peer_uid) DO UPDATE SET hidden_at = NOW()
	`, userUID, peerUID)
	return err
}

func (s *PostgresStore) GetAccountTTL(ctx context.Context, uid string) (int, error) {
	var days int
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(account_ttl_days, 365) FROM users WHERE uid = $1`, uid).Scan(&days)
	if errors.Is(err, pgx.ErrNoRows) {
		return 365, ErrNotFound
	}
	if days <= 0 {
		days = 365
	}
	return days, err
}

func (s *PostgresStore) SetAccountTTL(ctx context.Context, uid string, days int) error {
	if days < 30 {
		days = 30
	}
	if days > 730 {
		days = 730
	}
	_, err := s.pool.Exec(ctx, `UPDATE users SET account_ttl_days = $2 WHERE uid = $1`, uid, days)
	return err
}

func (s *PostgresStore) SetChannelThemeAndTTL(ctx context.Context, userUID, channelID string, channelType uint8, themeEmoticon *string, historyTTLSec *int) error {
	theme := ""
	hasTheme := false
	if themeEmoticon != nil {
		theme = *themeEmoticon
		hasTheme = true
	}
	ttl := 0
	hasTTL := false
	if historyTTLSec != nil {
		ttl = *historyTTLSec
		if ttl < 0 {
			ttl = 0
		}
		hasTTL = true
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO user_channel_prefs (user_uid, channel_id, channel_type, theme_emoticon, history_ttl_sec, auto_delete_ttl_sec)
		VALUES ($1, $2, $3, $4, $5, $5)
		ON CONFLICT (user_uid, channel_id, channel_type) DO UPDATE
		SET theme_emoticon = CASE WHEN $6 THEN EXCLUDED.theme_emoticon ELSE user_channel_prefs.theme_emoticon END,
		    history_ttl_sec = CASE WHEN $7 THEN EXCLUDED.history_ttl_sec ELSE user_channel_prefs.history_ttl_sec END,
		    auto_delete_ttl_sec = CASE WHEN $7 THEN EXCLUDED.auto_delete_ttl_sec ELSE user_channel_prefs.auto_delete_ttl_sec END
	`, userUID, channelID, channelType, theme, ttl, hasTheme, hasTTL); err != nil {
		return err
	}
	if hasTTL {
		if channelType == models.ChannelTypeGroup {
			if _, err := tx.Exec(ctx, `UPDATE groups SET history_ttl_sec = $2 WHERE group_id = $1`, channelID, ttl); err != nil {
				return err
			}
		} else if channelType == models.ChannelTypePerson && channelID != "" && channelID != userUID {
			// SRV-07: Atomically update peer's 1v1 DM row with both TTL fields so either party can change/disable TTL.
			if _, err := tx.Exec(ctx, `
				INSERT INTO user_channel_prefs (user_uid, channel_id, channel_type, history_ttl_sec, auto_delete_ttl_sec)
				VALUES ($1, $2, $3, $4, $4)
				ON CONFLICT (user_uid, channel_id, channel_type) DO UPDATE
				SET history_ttl_sec = EXCLUDED.history_ttl_sec,
				    auto_delete_ttl_sec = EXCLUDED.auto_delete_ttl_sec
			`, channelID, userUID, channelType, ttl); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) ListUnreadMentions(ctx context.Context, userUID, username, channelKey string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	if username == "" {
		return []models.AuditMessage{}, nil
	}
	var mark time.Time
	_ = s.pool.QueryRow(ctx, `
		SELECT mentions_read_at FROM channel_attention_watermarks
		WHERE user_uid = $1 AND channel_key = $2 AND channel_type = $3
	`, userUID, channelKey, channelType).Scan(&mark)

	pattern := "%@" + strings.ToLower(username) + "%"
	wmCond := sqlClearWatermarkOrScreenshot("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = $3 AND cw.channel_id = $1), to_timestamp(0))", "$3")
	rows, err := s.pool.Query(ctx, `
		SELECT m.message_id, COALESCE(mi.tg_msg_id, 0), m.channel_id, m.channel_type, m.from_uid, m.msg_type, m.payload_json,
		       m.is_edited, COALESCE(m.edit_history_json,'[]'), m.is_recalled, COALESCE(m.recalled_by,''), m.recalled_at,
		       COALESCE(m.topic_id,''), COALESCE(m.views_count,0), m.expires_at, m.created_at
		FROM message_audit_logs m
		LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		WHERE m.channel_id = $1 AND m.channel_type = $2
		  AND m.is_recalled = FALSE AND m.from_uid <> $3
		  AND (m.expires_at IS NULL OR m.expires_at > NOW())
		  AND NOT EXISTS (SELECT 1 FROM user_hidden_messages uh WHERE uh.user_uid = $3 AND uh.channel_id = $1 AND uh.message_id = m.message_id)
		  AND `+wmCond+`
		  AND `+sqlPreHistoryVisibleCond("$3")+`
		  AND m.created_at > $4
		  AND LOWER(m.payload_json) LIKE $5
		ORDER BY m.created_at DESC
		LIMIT $6
	`, channelKey, channelType, userUID, mark, pattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.TGMsgID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.TopicID, &m.ViewsCount,
			&m.ExpiresAt, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) MarkMentionsRead(ctx context.Context, userUID, channelKey string, channelType uint8) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO channel_attention_watermarks (user_uid, channel_key, channel_type, mentions_read_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (user_uid, channel_key, channel_type) DO UPDATE SET mentions_read_at = NOW()
	`, userUID, channelKey, channelType)
	return err
}

func (s *PostgresStore) ListUnreadReactions(ctx context.Context, userUID, channelKey string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var mark time.Time
	_ = s.pool.QueryRow(ctx, `
		SELECT reactions_read_at FROM channel_attention_watermarks
		WHERE user_uid = $1 AND channel_key = $2 AND channel_type = $3
	`, userUID, channelKey, channelType).Scan(&mark)

	wmCond := sqlClearWatermarkOrScreenshot("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = $3 AND cw.channel_id = $1), to_timestamp(0))", "$3")
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT m.message_id, COALESCE(mi.tg_msg_id, 0), m.channel_id, m.channel_type, m.from_uid, m.msg_type, m.payload_json,
		       m.is_edited, COALESCE(m.edit_history_json,'[]'), m.is_recalled, COALESCE(m.recalled_by,''), m.recalled_at,
		       COALESCE(m.topic_id,''), COALESCE(m.views_count,0), m.expires_at, m.created_at
		FROM message_audit_logs m
		LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		INNER JOIN message_reactions r ON r.message_id = m.message_id
		WHERE m.channel_id = $1 AND m.channel_type = $2
		  AND m.is_recalled = FALSE AND m.from_uid = $3
		  AND (m.expires_at IS NULL OR m.expires_at > NOW())
		  AND NOT EXISTS (SELECT 1 FROM user_hidden_messages uh WHERE uh.user_uid = $3 AND uh.channel_id = $1 AND uh.message_id = m.message_id)
		  AND `+wmCond+`
		  AND `+sqlPreHistoryVisibleCond("$3")+`
		  AND m.created_at > $4
		ORDER BY m.created_at DESC
		LIMIT $5
	`, channelKey, channelType, userUID, mark, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.TGMsgID, &m.ChannelID, &m.ChannelType, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.TopicID, &m.ViewsCount,
			&m.ExpiresAt, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) MarkReactionsRead(ctx context.Context, userUID, channelKey string, channelType uint8) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO channel_attention_watermarks (user_uid, channel_key, channel_type, reactions_read_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (user_uid, channel_key, channel_type) DO UPDATE SET reactions_read_at = NOW()
	`, userUID, channelKey, channelType)
	return err
}

func (s *PostgresStore) CreateModerationReport(ctx context.Context, rep *models.ModerationReport) error {
	return s.pool.QueryRow(ctx, `
		INSERT INTO moderation_reports (report_id, reporter_uid, target_uid, channel_id, channel_type, message_id, reason, comment, message_snippet, status)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'pending')
		RETURNING created_at
	`, rep.ReportID, rep.ReporterUID, rep.TargetUID, rep.ChannelID, rep.ChannelType, rep.MessageID, rep.Reason, rep.Comment, rep.MessageSnippet).Scan(&rep.CreatedAt)
}

func (s *PostgresStore) ListModerationReports(ctx context.Context, status string, limit int) ([]models.ModerationReport, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	if status == "" {
		status = "all"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.report_id, r.reporter_uid, COALESCE(NULLIF(u1.nickname,''), COALESCE(u1.username, r.reporter_uid)),
		       r.target_uid, COALESCE(NULLIF(u2.nickname,''), COALESCE(u2.username, r.target_uid)),
		       r.channel_id, r.channel_type, r.message_id, r.reason, r.comment, r.message_snippet,
		       r.status, r.resolution, r.resolved_by, r.created_at, r.resolved_at
		FROM moderation_reports r
		LEFT JOIN users u1 ON u1.uid = r.reporter_uid
		LEFT JOIN users u2 ON u2.uid = r.target_uid
		WHERE ($1 = 'all' OR r.status = $1)
		ORDER BY CASE WHEN r.status = 'pending' THEN 0 ELSE 1 END, r.created_at DESC
		LIMIT $2
	`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ModerationReport, 0)
	for rows.Next() {
		var rep models.ModerationReport
		if err := rows.Scan(&rep.ReportID, &rep.ReporterUID, &rep.ReporterName, &rep.TargetUID, &rep.TargetName,
			&rep.ChannelID, &rep.ChannelType, &rep.MessageID, &rep.Reason, &rep.Comment, &rep.MessageSnippet,
			&rep.Status, &rep.Resolution, &rep.ResolvedBy, &rep.CreatedAt, &rep.ReviewedAt); err != nil {
			return nil, err
		}
		out = append(out, rep)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetModerationReport(ctx context.Context, reportID string) (*models.ModerationReport, error) {
	var rep models.ModerationReport
	err := s.pool.QueryRow(ctx, `
		SELECT report_id, reporter_uid, target_uid, channel_id, channel_type, message_id, reason, comment,
		       message_snippet, status, resolution, resolved_by, created_at, resolved_at
		FROM moderation_reports WHERE report_id = $1
	`, reportID).Scan(&rep.ReportID, &rep.ReporterUID, &rep.TargetUID, &rep.ChannelID, &rep.ChannelType, &rep.MessageID,
		&rep.Reason, &rep.Comment, &rep.MessageSnippet, &rep.Status, &rep.Resolution, &rep.ResolvedBy, &rep.CreatedAt, &rep.ReviewedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rep, nil
}

func (s *PostgresStore) ResolveModerationReport(ctx context.Context, reportID, status, resolution, resolvedBy string) (*models.ModerationReport, error) {
	var rep models.ModerationReport
	err := s.pool.QueryRow(ctx, `
		UPDATE moderation_reports
		SET status = $2, resolution = $3, resolved_by = $4, resolved_at = NOW()
		WHERE report_id = $1
		RETURNING report_id, reporter_uid, target_uid, channel_id, channel_type, message_id, reason, comment,
		          message_snippet, status, resolution, resolved_by, created_at, resolved_at
	`, reportID, status, resolution, resolvedBy).Scan(&rep.ReportID, &rep.ReporterUID, &rep.TargetUID, &rep.ChannelID, &rep.ChannelType, &rep.MessageID,
		&rep.Reason, &rep.Comment, &rep.MessageSnippet, &rep.Status, &rep.Resolution, &rep.ResolvedBy, &rep.CreatedAt, &rep.ReviewedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &rep, err
}
