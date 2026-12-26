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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func defaultNotificationSettings() models.NotificationSettings {
	return models.NotificationSettings{
		Private:  models.NotificationScopeSetting{ShowPreviews: true},
		Group:    models.NotificationScopeSetting{ShowPreviews: true},
		Channels: models.NotificationScopeSetting{ShowPreviews: true},
	}
}

func extractPayloadMap(payloadJSON string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(payloadJSON)
	if !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return nil, false
	}
	return m, true
}

func payloadStringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func payloadBoolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	switch v := m[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return false
}

func payloadHasExplicitLinkPreview(m map[string]any) bool {
	if m == nil {
		return false
	}
	lp, ok := m["link_preview"]
	if !ok || lp == nil {
		return false
	}
	switch v := lp.(type) {
	case string:
		t := strings.TrimSpace(v)
		return t != "" && t != "{}" && !strings.EqualFold(t, "null")
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

func containsHTTPURL(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "http://") || strings.Contains(low, "https://")
}

func matchesMediaFilter(m *models.AuditMessage, filter string) bool {
	if filter == "" {
		return true
	}
	p, isJSON := extractPayloadMap(m.PayloadJSON)
	low := strings.ToLower(m.PayloadJSON)
	mimeLower := strings.ToLower(strings.TrimSpace(payloadStringField(p, "mime_type")))
	fileNameLower := strings.ToLower(strings.TrimSpace(payloadStringField(p, "file_name")))
	typeLower := strings.ToLower(strings.TrimSpace(payloadStringField(p, "type")))
	kindLower := strings.ToLower(strings.TrimSpace(payloadStringField(p, "kind")))
	isGIF := m.MsgType != models.MsgTypeSticker && (mimeLower == "image/gif" ||
		payloadBoolField(p, "is_gif") ||
		payloadBoolField(p, "is_animated") ||
		typeLower == "gif" || typeLower == "animation" ||
		kindLower == "gif" || kindLower == "animation" ||
		strings.HasSuffix(fileNameLower, ".gif"))
	isRound := payloadBoolField(p, "round_message") || payloadBoolField(p, "is_round")

	switch strings.ToLower(strings.TrimSpace(filter)) {
	case "photo", "photos":
		return m.MsgType == models.MsgTypeImage || (m.MsgType == models.MsgTypeAlbum && !strings.Contains(low, `"video/"`))
	case "video", "videos":
		return m.MsgType == models.MsgTypeVideoNote || (m.MsgType == models.MsgTypeFile && strings.HasPrefix(mimeLower, "video/")) || strings.HasPrefix(mimeLower, "video/") || strings.Contains(low, `"mime_type":"video/`)
	case "media", "photo_video":
		return m.MsgType == models.MsgTypeImage || m.MsgType == models.MsgTypeAlbum || m.MsgType == models.MsgTypeVideoNote || strings.HasPrefix(mimeLower, "video/") || strings.Contains(low, `"mime_type":"video/`)
	case "document", "file", "documents":
		return m.MsgType == models.MsgTypeFile && !strings.HasPrefix(mimeLower, "video/") && !strings.HasPrefix(mimeLower, "audio/") && !strings.Contains(low, `"mime_type":"video/`) && !strings.Contains(low, `"mime_type":"audio/`)
	case "audio", "music":
		return m.MsgType == models.MsgTypeFile && (strings.HasPrefix(mimeLower, "audio/") || strings.Contains(low, `"mime_type":"audio/`))
	case "voice":
		return m.MsgType == models.MsgTypeVoice
	case "round", "round_video":
		return isRound
	case "round_voice":
		return m.MsgType == models.MsgTypeVoice || isRound
	case "gif", "gifs", "animation":
		return isGIF
	case "poll", "polls":
		return m.MsgType == models.MsgTypePoll
	case "link", "links", "url":
		lp := strings.TrimSpace(m.LinkPreviewJSON)
		if lp != "" && lp != "{}" && !strings.EqualFold(lp, "null") {
			return true
		}
		if isJSON {
			if payloadHasExplicitLinkPreview(p) {
				return true
			}
			return containsHTTPURL(payloadStringField(p, "text")) || containsHTTPURL(payloadStringField(p, "caption"))
		}
		return containsHTTPURL(m.PayloadJSON)
	case "chat_photos":
		return m.MsgType == models.MsgTypeService && (strings.EqualFold(strings.TrimSpace(payloadStringField(p, "service_action")), "chat_edit_photo") || strings.Contains(low, `"service_action":"chat_edit_photo"`))
	default:
		return true
	}
}

func extractSearchablePayloadText(payloadJSON string) string {
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "{") {
		return trimmed
	}
	if !strings.HasSuffix(trimmed, "}") {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return ""
	}
	var parts []string
	for _, k := range []string{"text", "caption", "file_name", "title", "question"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " ")
}

// =========================================================================
// MemoryStore v3.4.0 Implementations
// =========================================================================

func (s *MemoryStore) SearchMessagesV34(_ context.Context, f models.MessageSearchFilter) ([]models.AuditMessage, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	limit := f.Limit
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	qLower := strings.ToLower(strings.TrimSpace(f.Query))
	anchorID := strings.TrimSpace(f.AnchorID)
	if anchorID == "" {
		anchorID = strings.TrimSpace(f.BeforeID)
	}
	direction := strings.ToLower(strings.TrimSpace(f.Direction))
	if direction == "" && anchorID != "" {
		direction = "before"
	}
	var anchorTime *time.Time
	if anchorID != "" {
		if am, ok := s.messages[anchorID]; ok && am != nil {
			anchorAllowed := true
			if f.ChannelKey != "" {
				anchorAllowed = am.ChannelID == f.ChannelKey && am.ChannelType == f.ChannelType
			} else if f.AllowedKeys != nil {
				_, anchorAllowed = f.AllowedKeys[fmt.Sprintf("%d:%s", am.ChannelType, am.ChannelID)]
			}
			if anchorAllowed && !am.IsRecalled && !s.isHiddenForViewerLocked(f.UserUID, am.ChannelID, am) {
				t := am.CreatedAt
				anchorTime = &t
			}
		}
	}

	var candidates []*models.AuditMessage
	if f.ChannelKey != "" {
		ck := fmt.Sprintf("%d:%s", f.ChannelType, f.ChannelKey)
		if list, ok := s.msgsByChannel[ck]; ok {
			candidates = list
		} else {
			for _, id := range s.messageOrder {
				if m := s.messages[id]; m != nil && m.ChannelID == f.ChannelKey && m.ChannelType == f.ChannelType {
					candidates = append(candidates, m)
				}
			}
		}
	} else {
		for _, id := range s.messageOrder {
			if m := s.messages[id]; m != nil {
				if f.AllowedKeys != nil {
					if _, ok := f.AllowedKeys[fmt.Sprintf("%d:%s", m.ChannelType, m.ChannelID)]; !ok {
						continue
					}
				}
				candidates = append(candidates, m)
			}
		}
	}

	// Collect all matching messages newest-first so total & directional windows are exact.
	allMatched := make([]models.AuditMessage, 0)
	for i := len(candidates) - 1; i >= 0; i-- {
		m := candidates[i]
		if m == nil || m.IsRecalled {
			continue
		}
		if s.isHiddenForViewerLocked(f.UserUID, m.ChannelID, m) {
			continue
		}
		if f.FromUID != "" && m.FromUID != f.FromUID {
			continue
		}
		if f.MinDate != nil && m.CreatedAt.Before(*f.MinDate) {
			continue
		}
		if f.MaxDate != nil && m.CreatedAt.After(*f.MaxDate) {
			continue
		}
		if !matchesMediaFilter(m, f.MediaFilter) {
			continue
		}
		if qLower != "" && !strings.Contains(strings.ToLower(extractSearchablePayloadText(m.PayloadJSON)), qLower) {
			continue
		}
		allMatched = append(allMatched, *m)
	}
	total := len(allMatched)
	if total == 0 {
		return []models.AuditMessage{}, 0, nil
	}

	if anchorID == "" || anchorTime == nil {
		if len(allMatched) > limit {
			return allMatched[:limit], total, nil
		}
		return allMatched, total, nil
	}

	switch direction {
	case "after":
		// Strictly newer than anchor (closest limit messages after anchor, returned newest-first)
		newer := make([]models.AuditMessage, 0)
		for _, m := range allMatched {
			if m.MessageID == anchorID {
				break
			}
			if m.CreatedAt.After(*anchorTime) {
				newer = append(newer, m)
			}
		}
		if len(newer) > limit {
			newer = newer[len(newer)-limit:]
		}
		return newer, total, nil

	case "around":
		// Include anchor itself + up to limit/2 newer and remaining older (newest-first)
		anchorIdx := -1
		for i, m := range allMatched {
			if m.MessageID == anchorID {
				anchorIdx = i
				break
			}
			if anchorIdx == -1 && !m.CreatedAt.After(*anchorTime) {
				anchorIdx = i
			}
		}
		if anchorIdx == -1 {
			anchorIdx = len(allMatched) - 1
		}
		half := limit / 2
		start := anchorIdx - half
		if start < 0 {
			start = 0
		}
		end := start + limit
		if end > len(allMatched) {
			end = len(allMatched)
			if end-limit >= 0 {
				start = end - limit
			} else {
				start = 0
			}
		}
		return allMatched[start:end], total, nil

	default: // "before"
		older := make([]models.AuditMessage, 0, limit)
		seenAnchor := false
		for _, m := range allMatched {
			if m.MessageID == anchorID {
				seenAnchor = true
				continue
			}
			if seenAnchor || m.CreatedAt.Before(*anchorTime) {
				older = append(older, m)
				if len(older) >= limit {
					break
				}
			}
		}
		return older, total, nil
	}
}

func (s *MemoryStore) GetUserPrivacySettings(_ context.Context, uid string) (map[string]models.PrivacyRule, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]models.PrivacyRule)
	for k, v := range s.userPrivacy[uid] {
		out[k] = v
	}
	return out, nil
}

func (s *MemoryStore) SetUserPrivacyRule(_ context.Context, uid, key string, rule models.PrivacyRule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userPrivacy[uid] == nil {
		s.userPrivacy[uid] = make(map[string]models.PrivacyRule)
	}
	s.userPrivacy[uid][key] = rule
	if key == "lastSeen" {
		if u, ok := s.users[uid]; ok {
			switch rule.Visibility {
			case "nobody":
				u.OnlinePrivacy = "nobody"
			case "contacts":
				u.OnlinePrivacy = "contacts"
			default:
				u.OnlinePrivacy = "everyone"
			}
		}
	}
	return nil
}

func (s *MemoryStore) GetUserGlobalPrivacy(_ context.Context, uid string) (models.GlobalPrivacySettings, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.userGlobalPrivacy[uid], nil
}

func (s *MemoryStore) SetUserGlobalPrivacy(_ context.Context, uid string, g models.GlobalPrivacySettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userGlobalPrivacy[uid] = g
	return nil
}

func (s *MemoryStore) GetUserNotificationSettings(_ context.Context, uid string) (models.NotificationSettings, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if n, ok := s.userNotifications[uid]; ok {
		return n, nil
	}
	return defaultNotificationSettings(), nil
}

func (s *MemoryStore) SetUserNotificationSettings(_ context.Context, uid string, n models.NotificationSettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userNotifications[uid] = n
	return nil
}

func (s *MemoryStore) GetUserDefaultHistoryTTL(_ context.Context, uid string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u, ok := s.users[uid]; ok {
		return u.DefaultHistoryTTLSec, nil
	}
	return 0, nil
}

func (s *MemoryStore) SetUserDefaultHistoryTTL(_ context.Context, uid string, sec int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sec < 0 {
		sec = 0
	}
	if u, ok := s.users[uid]; ok {
		u.DefaultHistoryTTLSec = sec
	}
	return nil
}

func (s *MemoryStore) GetUserDefaultReaction(_ context.Context, uid string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u, ok := s.users[uid]; ok && u.DefaultReaction != "" {
		return u.DefaultReaction, nil
	}
	return "👍", nil
}

func (s *MemoryStore) SetUserDefaultReaction(_ context.Context, uid, emoji string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if emoji == "" {
		emoji = "👍"
	}
	if u, ok := s.users[uid]; ok {
		u.DefaultReaction = emoji
	}
	return nil
}

func (s *MemoryStore) SetUserBirthday(_ context.Context, uid, birthday string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.users[uid]; ok {
		u.Birthday = birthday
	}
	return nil
}

func (s *MemoryStore) UpdateUserPasswordHash(_ context.Context, uid, passwordHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[uid]
	if !ok {
		return ErrNotFound
	}
	u.PasswordHash = passwordHash
	return nil
}

func (s *MemoryStore) AddUserWallpaper(_ context.Context, wp *models.UserWallpaper) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if wp.ID == "" {
		wp.ID = "wp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	if wp.CreatedAt.IsZero() {
		wp.CreatedAt = time.Now().UTC()
	}
	s.userWallpapers[wp.UserUID] = append([]models.UserWallpaper{*wp}, s.userWallpapers[wp.UserUID]...)
	return nil
}

func (s *MemoryStore) ListUserWallpapers(_ context.Context, uid string) ([]models.UserWallpaper, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]models.UserWallpaper, len(s.userWallpapers[uid]))
	copy(out, s.userWallpapers[uid])
	return out, nil
}

func (s *MemoryStore) SetContactCustomPhoto(_ context.Context, userUID, peerUID, photoURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.contactPhotos[userUID] == nil {
		s.contactPhotos[userUID] = make(map[string]string)
	}
	if photoURL == "" {
		delete(s.contactPhotos[userUID], peerUID)
	} else {
		s.contactPhotos[userUID][peerUID] = photoURL
	}
	return nil
}

func (s *MemoryStore) ListContactCustomPhotos(_ context.Context, userUID string) (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]string)
	for k, v := range s.contactPhotos[userUID] {
		out[k] = v
	}
	return out, nil
}

func (s *MemoryStore) IsGroupUsernameAvailable(_ context.Context, username, excludeGroupID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	low := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))
	if low == "" {
		return false, nil
	}
	if _, usedByUser := s.usersByUsername[low]; usedByUser {
		return false, nil
	}
	for gid, g := range s.groups {
		if gid == excludeGroupID {
			continue
		}
		if strings.ToLower(g.PublicUsername) == low {
			return false, nil
		}
	}
	return true, nil
}

func (s *MemoryStore) SetGroupPublicUsername(_ context.Context, groupID, username string) (*models.Group, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	clean := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if clean != "" {
		low := strings.ToLower(clean)
		for gid, other := range s.groups {
			if gid != groupID && strings.ToLower(other.PublicUsername) == low {
				return nil, ErrConflict
			}
		}
	}
	g.PublicUsername = clean
	cp := *g
	return &cp, nil
}

func (s *MemoryStore) GetGroupByPublicUsername(_ context.Context, username string) (*models.Group, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	low := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))
	for _, g := range s.groups {
		if low != "" && strings.ToLower(g.PublicUsername) == low {
			cp := *g
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (s *MemoryStore) UpdateGroupV34Settings(_ context.Context, groupID string, preHistoryHidden *bool, enabledReactionsJSON *string, linkedDiscussionGroupID *string, joinToSend *bool, viewForumAsMessages *bool) (*models.Group, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	if preHistoryHidden != nil {
		g.PreHistoryHidden = *preHistoryHidden
	}
	if enabledReactionsJSON != nil {
		g.EnabledReactionsJSON = *enabledReactionsJSON
	}
	if linkedDiscussionGroupID != nil {
		g.LinkedDiscussionGroupID = *linkedDiscussionGroupID
	}
	if joinToSend != nil {
		g.JoinToSend = *joinToSend
	}
	if viewForumAsMessages != nil {
		g.ViewForumAsMessages = *viewForumAsMessages
	}
	cp := *g
	return &cp, nil
}

func (s *MemoryStore) DeleteParticipantMessages(_ context.Context, groupID, targetUID, operatorUID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	var ids []string
	ck := fmt.Sprintf("%d:%s", models.ChannelTypeGroup, groupID)
	for _, m := range s.msgsByChannel[ck] {
		if m != nil && m.FromUID == targetUID && !m.IsRecalled {
			m.IsRecalled = true
			m.RecalledBy = operatorUID
			m.RecalledAt = &now
			ids = append(ids, m.MessageID)
		}
	}
	return ids, nil
}

func (s *MemoryStore) ListMessageReactionDetails(_ context.Context, messageID string, emojiFilter string, limit int) ([]models.ReactionPeerDetail, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	out := make([]models.ReactionPeerDetail, 0)
	byEmoji := s.reactions[messageID]
	for emoji, uids := range byEmoji {
		if emojiFilter != "" && emoji != emojiFilter {
			continue
		}
		for _, uid := range uids {
			u := s.users[uid]
			d := models.ReactionPeerDetail{
				UID:       uid,
				Emoji:     emoji,
				ReactedAt: time.Now().UTC(),
			}
			if u != nil {
				d.Username = u.Username
				d.Nickname = u.Nickname
				d.AvatarURL = u.AvatarURL
			}
			out = append(out, d)
			if len(out) >= limit {
				return out, nil
			}
		}
	}
	return out, nil
}

func (s *MemoryStore) RemoveUserMessageReaction(_ context.Context, messageID, targetUID, emoji string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	byEmoji := s.reactions[messageID]
	if byEmoji == nil {
		return nil
	}
	for em, uids := range byEmoji {
		if emoji != "" && em != emoji {
			continue
		}
		filtered := make([]string, 0, len(uids))
		for _, u := range uids {
			if u != targetUID {
				filtered = append(filtered, u)
			}
		}
		if len(filtered) == 0 {
			delete(byEmoji, em)
		} else {
			byEmoji[em] = filtered
		}
	}
	return nil
}

func (s *MemoryStore) ListSavedReactionTags(_ context.Context, userUID string) ([]models.SavedReactionTag, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tagMap := make(map[string]*models.SavedReactionTag)
	for rawEmoji, title := range s.savedReactionTags[userUID] {
		key := normalizeSavedReactionKey(rawEmoji)
		if key == "" {
			continue
		}
		if cur, exists := tagMap[key]; exists {
			if cur.Title == "" && title != "" {
				cur.Title = title
			}
		} else {
			tagMap[key] = &models.SavedReactionTag{Emoji: key, Title: title, Count: 0}
		}
	}

	now := time.Now().UTC()
	savedChanKey := canonicalPersonAuditKey(userUID, userUID)
	bucket := s.msgsByChannel[memChannelKey(savedChanKey, models.ChannelTypePerson)]
	if len(bucket) == 0 {
		for _, id := range s.messageOrder {
			if m := s.messages[id]; m != nil && m.ChannelID == savedChanKey && m.ChannelType == models.ChannelTypePerson {
				bucket = append(bucket, m)
			}
		}
	}
	for _, msg := range bucket {
		if msg == nil || msg.IsRecalled {
			continue
		}
		if msg.ExpiresAt != nil && !msg.ExpiresAt.After(now) {
			continue
		}
		if s.isHiddenForViewerLocked(userUID, msg.ChannelID, msg) {
			continue
		}
		byEmoji := s.reactions[msg.MessageID]
		if len(byEmoji) == 0 {
			continue
		}
		seenOnMsg := make(map[string]struct{}, len(byEmoji))
		for rawEmoji, uids := range byEmoji {
			reactedByUser := false
			for _, u := range uids {
				if u == userUID {
					reactedByUser = true
					break
				}
			}
			if !reactedByUser {
				continue
			}
			key := normalizeSavedReactionKey(rawEmoji)
			if key == "" {
				continue
			}
			if _, dup := seenOnMsg[key]; dup {
				continue
			}
			seenOnMsg[key] = struct{}{}
			cur, exists := tagMap[key]
			if !exists {
				cur = &models.SavedReactionTag{Emoji: key, Count: 0}
				tagMap[key] = cur
			}
			cur.Count++
		}
	}

	out := make([]models.SavedReactionTag, 0, len(tagMap))
	for _, t := range tagMap {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Emoji < out[j].Emoji
	})
	return out, nil
}

func (s *MemoryStore) UpsertSavedReactionTag(_ context.Context, userUID, emoji, title string) error {
	key := normalizeSavedReactionKey(emoji)
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.savedReactionTags[userUID] == nil {
		s.savedReactionTags[userUID] = make(map[string]string)
	}
	if strings.HasPrefix(key, "ce:") {
		delete(s.savedReactionTags[userUID], "custom:"+strings.TrimPrefix(key, "ce:"))
	}
	s.savedReactionTags[userUID][key] = title
	return nil
}

func (s *MemoryStore) CreateTodoList(_ context.Context, todo *models.TodoList) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if todo.CreatedAt.IsZero() {
		todo.CreatedAt = now
	}
	todo.UpdatedAt = now
	cp := *todo
	cp.Items = append([]models.TodoItem(nil), todo.Items...)
	s.todoLists[todo.MessageID] = &cp
	return nil
}

func (s *MemoryStore) GetTodoList(_ context.Context, messageID string) (*models.TodoList, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.todoLists[messageID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *t
	cp.Items = append([]models.TodoItem(nil), t.Items...)
	return &cp, nil
}

func (s *MemoryStore) UpdateTodoList(_ context.Context, messageID, title string, items []models.TodoItem) (*models.TodoList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.todoLists[messageID]
	if !ok {
		return nil, ErrNotFound
	}
	if strings.TrimSpace(title) != "" {
		t.Title = strings.TrimSpace(title)
	}
	if items != nil {
		t.Items = append([]models.TodoItem(nil), items...)
	}
	t.UpdatedAt = time.Now().UTC()
	cp := *t
	cp.Items = append([]models.TodoItem(nil), t.Items...)
	return &cp, nil
}

func (s *MemoryStore) ToggleTodoItem(_ context.Context, messageID string, itemID int, actorUID string, completed bool) (*models.TodoList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.todoLists[messageID]
	if !ok {
		return nil, ErrNotFound
	}
	now := time.Now().UTC()
	for i := range t.Items {
		if t.Items[i].ItemID == itemID {
			if completed {
				t.Items[i].CompletedBy = actorUID
				t.Items[i].CompletedAt = &now
			} else {
				t.Items[i].CompletedBy = ""
				t.Items[i].CompletedAt = nil
			}
			break
		}
	}
	t.UpdatedAt = now
	cp := *t
	cp.Items = append([]models.TodoItem(nil), t.Items...)
	return &cp, nil
}

func (s *MemoryStore) CreateChatlistInvite(_ context.Context, inv *models.ChatlistInvite) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if inv.Slug == "" {
		inv.Slug = "cl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	}
	if inv.CreatedAt.IsZero() {
		inv.CreatedAt = time.Now().UTC()
	}
	cp := *inv
	cp.GroupIDs = append([]string(nil), inv.GroupIDs...)
	s.chatlistInvites[inv.Slug] = &cp
	return nil
}

func (s *MemoryStore) ListChatlistInvites(_ context.Context, ownerUID string) ([]models.ChatlistInvite, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]models.ChatlistInvite, 0)
	for _, inv := range s.chatlistInvites {
		if inv.OwnerUID == ownerUID {
			cp := *inv
			cp.GroupIDs = append([]string(nil), inv.GroupIDs...)
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *MemoryStore) GetChatlistInvite(_ context.Context, slug string) (*models.ChatlistInvite, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	inv, ok := s.chatlistInvites[slug]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *inv
	cp.GroupIDs = append([]string(nil), inv.GroupIDs...)
	for _, gid := range cp.GroupIDs {
		if g, exists := s.groups[gid]; exists {
			cp.Groups = append(cp.Groups, *g)
		}
	}
	return &cp, nil
}

func (s *MemoryStore) DeleteChatlistInvite(_ context.Context, ownerUID, slug string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if inv, ok := s.chatlistInvites[slug]; ok && inv.OwnerUID == ownerUID {
		delete(s.chatlistInvites, slug)
		}
	return nil
}

func (s *MemoryStore) CreateStory(_ context.Context, st *models.UserStory) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if st.StoryID == "" {
		st.StoryID = "st_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	if st.CreatedAt.IsZero() {
		st.CreatedAt = now
	}
	if st.ExpiresAt.IsZero() {
		st.ExpiresAt = now.Add(24 * time.Hour)
	}
	st.Privacy = normalizeStoryPrivacy(st.Privacy)
	cp := *st
	cp.AllowUserIDs = append([]string(nil), st.AllowUserIDs...)
	cp.BlockUserIDs = append([]string(nil), st.BlockUserIDs...)
	s.stories[st.StoryID] = &cp
	s.allocMTProtoMsgIDLocked(st.StoryID)
	return nil
}

func (s *MemoryStore) hydrateStoryLocked(st *models.UserStory, viewerUID string) models.UserStory {
	cp := *st
	cp.AllowUserIDs = append([]string(nil), st.AllowUserIDs...)
	cp.BlockUserIDs = append([]string(nil), st.BlockUserIDs...)
	cp.IsExpired = !st.ExpiresAt.After(time.Now().UTC())
	if cp.PosterURL == "" && cp.ThumbURL != "" {
		cp.PosterURL = cp.ThumbURL
	}
	if u := s.users[st.UserUID]; u != nil {
		cp.Username = u.Username
		cp.Nickname = u.Nickname
		cp.AvatarURL = u.AvatarURL
	}
	if vm := s.storyViews[st.StoryID]; vm != nil {
		cp.ViewsCount = len(vm)
		reacts := 0
		for _, v := range vm {
			if strings.TrimSpace(v.Reaction) != "" {
				reacts++
			}
		}
		cp.ReactionsCount = reacts
		if viewerUID != "" {
			if v, seen := vm[viewerUID]; seen {
				cp.ViewedByMe = true
				cp.MyReaction = v.Reaction
			}
		}
	}
	return cp
}

func (s *MemoryStore) ListActiveStories(_ context.Context, viewerUID string) ([]models.UserStory, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now().UTC()
	viewer := s.users[viewerUID]
	viewerIsAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	out := make([]models.UserStory, 0)
	for _, st := range s.stories {
		if st == nil || !st.ExpiresAt.After(now) {
			continue
		}
		// D4 Home Top Ribbon: strictly self + viewer's friends/contacts ONLY (never strangers).
		if st.UserUID != viewerUID && !s.hasContactLocked(viewerUID, st.UserUID) {
			continue
		}
		if !s.canViewerSeeStoryLocked(st, viewerUID, viewerIsAdmin) {
			continue
		}
		out = append(out, s.hydrateStoryLocked(st, viewerUID))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *MemoryStore) ListUserStories(_ context.Context, targetUID, viewerUID string, includeExpired bool) ([]models.UserStory, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now().UTC()
	viewer := s.users[viewerUID]
	viewerIsAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	isOwnerOrAdmin := viewerUID != "" && (viewerUID == targetUID || viewerIsAdmin)
	out := make([]models.UserStory, 0)
	for _, st := range s.stories {
		if st == nil || st.UserUID != targetUID {
			continue
		}
		if !isOwnerOrAdmin {
			// Strategy 1A (SRV-05): Active feeds strictly require expires_at > NOW(); pinned archive uses ListPinnedUserStories.
			if !st.ExpiresAt.After(now) {
				continue
			}
			if !s.canViewerSeeStoryLocked(st, viewerUID, viewerIsAdmin) {
				continue
			}
		} else if !includeExpired && !st.ExpiresAt.After(now) {
			continue
		}
		out = append(out, s.hydrateStoryLocked(st, viewerUID))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *MemoryStore) GetStory(_ context.Context, storyID string) (*models.UserStory, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.stories[storyID]
	if !ok || st == nil {
		return nil, ErrNotFound
	}
	cp := s.hydrateStoryLocked(st, "")
	return &cp, nil
}

func (s *MemoryStore) DeleteStory(_ context.Context, userUID, storyID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.stories[storyID]; ok && (st.UserUID == userUID || userUID == "") {
		delete(s.stories, storyID)
		delete(s.storyViews, storyID)
		}
	return nil
}

func (s *MemoryStore) MarkStoryViewed(_ context.Context, storyID, viewerUID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.stories[storyID]
	if !ok {
		return ErrNotFound
	}
	if s.storyViews[storyID] == nil {
		s.storyViews[storyID] = make(map[string]models.StoryViewer)
	}
	cur := s.storyViews[storyID][viewerUID]
	if cur.UID == "" {
		cur.UID = viewerUID
		cur.ViewedAt = time.Now().UTC()
		if u := s.users[viewerUID]; u != nil {
			cur.Username = u.Username
			cur.Nickname = u.Nickname
			cur.AvatarURL = u.AvatarURL
		}
		s.storyViews[storyID][viewerUID] = cur
		st.ViewsCount = len(s.storyViews[storyID])
		}
	return nil
}

func (s *MemoryStore) ReactStory(_ context.Context, storyID, viewerUID, reaction string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.stories[storyID]
	if !ok {
		return ErrNotFound
	}
	if s.storyViews[storyID] == nil {
		s.storyViews[storyID] = make(map[string]models.StoryViewer)
	}
	cur := s.storyViews[storyID][viewerUID]
	cur.UID = viewerUID
	cur.Reaction = reaction
	if cur.ViewedAt.IsZero() {
		cur.ViewedAt = time.Now().UTC()
	}
	if u := s.users[viewerUID]; u != nil {
		cur.Username = u.Username
		cur.Nickname = u.Nickname
		cur.AvatarURL = u.AvatarURL
	}
	s.storyViews[storyID][viewerUID] = cur
	st.ViewsCount = len(s.storyViews[storyID])
	return nil
}

func (s *MemoryStore) ListStoryViewers(_ context.Context, storyID string, limit int) ([]models.StoryViewer, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	out := make([]models.StoryViewer, 0)
	for _, v := range s.storyViews[storyID] {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ViewedAt.After(out[j].ViewedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemoryStore) hydrateGroupCallLocked(gc *models.GroupCall) *models.GroupCall {
	cp := *gc
	if gc.EndedAt != nil {
		t := *gc.EndedAt
		cp.EndedAt = &t
	}
	parts := make([]models.GroupCallParticipant, 0)
	for _, p := range s.groupCallMembers[gc.CallID] {
		if u := s.users[p.UID]; u != nil {
			p.Username = u.Username
			p.Nickname = u.Nickname
			p.AvatarURL = u.AvatarURL
		}
		parts = append(parts, p)
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].JoinedAt.Before(parts[j].JoinedAt) })
	cp.Participants = parts
	cp.ParticipantCount = len(parts)
	return &cp
}

func (s *MemoryStore) CreateOrGetGroupCall(_ context.Context, groupID, creatorUID, title string, isVideo bool) (*models.GroupCall, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, gc := range s.groupCalls {
		if gc.GroupID == groupID && gc.IsActive {
			return s.hydrateGroupCallLocked(gc), nil
		}
	}
	now := time.Now().UTC()
	gc := &models.GroupCall{
		CallID:     "gc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		GroupID:    groupID,
		CreatorUID: creatorUID,
		Title:      title,
		IsActive:   true,
		IsVideo:    isVideo,
		Version:    1,
		CreatedAt:  now,
	}
	s.groupCalls[gc.CallID] = gc
	s.groupCallMembers[gc.CallID] = map[string]models.GroupCallParticipant{
		creatorUID: {
			CallID:        gc.CallID,
			UID:           creatorUID,
			IsVideoOn:     isVideo,
			CanSelfUnmute: true,
			Volume:        10000,
			JoinedAt:      now,
		},
	}
	return s.hydrateGroupCallLocked(gc), nil
}

func (s *MemoryStore) GetActiveGroupCallByGroup(_ context.Context, groupID string) (*models.GroupCall, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, gc := range s.groupCalls {
		if gc.GroupID == groupID && gc.IsActive {
			return s.hydrateGroupCallLocked(gc), nil
		}
	}
	return nil, ErrNotFound
}

func (s *MemoryStore) GetGroupCall(_ context.Context, callID string) (*models.GroupCall, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	gc, ok := s.groupCalls[callID]
	if !ok {
		return nil, ErrNotFound
	}
	return s.hydrateGroupCallLocked(gc), nil
}

func (s *MemoryStore) JoinGroupCall(_ context.Context, callID, uid string, isMuted, isVideoOn bool) (*models.GroupCall, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gc, ok := s.groupCalls[callID]
	if !ok || !gc.IsActive {
		return nil, ErrNotFound
	}
	if s.groupCallMembers[callID] == nil {
		s.groupCallMembers[callID] = make(map[string]models.GroupCallParticipant)
	}
	if existing, exists := s.groupCallMembers[callID][uid]; exists {
		existing.IsMuted = isMuted
		existing.IsVideoOn = isVideoOn
		s.groupCallMembers[callID][uid] = existing
	} else {
		s.groupCallMembers[callID][uid] = models.GroupCallParticipant{
			CallID:        callID,
			UID:           uid,
			IsMuted:       isMuted,
			IsVideoOn:     isVideoOn,
			CanSelfUnmute: true,
			Volume:        10000,
			JoinedAt:      time.Now().UTC(),
		}
	}
	return s.hydrateGroupCallLocked(gc), nil
}

func (s *MemoryStore) LeaveGroupCall(_ context.Context, callID, uid string) (*models.GroupCall, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gc, ok := s.groupCalls[callID]
	if !ok {
		return nil, ErrNotFound
	}
	delete(s.groupCallMembers[callID], uid)
	if len(s.groupCallMembers[callID]) == 0 {
		gc.IsActive = false
		now := time.Now().UTC()
		gc.EndedAt = &now
	}
	return s.hydrateGroupCallLocked(gc), nil
}

func (s *MemoryStore) UpdateGroupCallParticipant(_ context.Context, callID, uid string, isMuted, isHandRaised, isPresenting, isVideoOn *bool) (*models.GroupCall, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gc, ok := s.groupCalls[callID]
	if !ok || !gc.IsActive {
		return nil, ErrNotFound
	}
	p, exists := s.groupCallMembers[callID][uid]
	if !exists {
		return nil, ErrNotFound
	}
	if isMuted != nil {
		p.IsMuted = *isMuted
	}
	if isHandRaised != nil {
		p.IsHandRaised = *isHandRaised
	}
	if isPresenting != nil {
		p.IsPresenting = *isPresenting
	}
	if isVideoOn != nil {
		p.IsVideoOn = *isVideoOn
	}
	s.groupCallMembers[callID][uid] = p
	return s.hydrateGroupCallLocked(gc), nil
}

func (s *MemoryStore) EndGroupCall(_ context.Context, callID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	gc, ok := s.groupCalls[callID]
	if !ok {
		return nil
	}
	now := time.Now().UTC()
	gc.IsActive = false
	gc.EndedAt = &now
	delete(s.groupCallMembers, callID)
	return nil
}

func (s *MemoryStore) GetChannelStatistics(_ context.Context, groupID string) (*models.ChannelStatistics, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	g, ok := s.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	now := time.Now().UTC()
	stats := &models.ChannelStatistics{
		GroupID:        groupID,
		MemberCount:    g.MemberCount,
		HourlyActivity: make([]int, 24),
	}
	dayMap := make(map[string]*models.ChannelStatsPoint)
	daySenders := make(map[string]map[string]struct{})
	for d := 13; d >= 0; d-- {
		ds := now.AddDate(0, 0, -d).Format("2006-01-02")
		dayMap[ds] = &models.ChannelStatsPoint{Date: ds}
		daySenders[ds] = make(map[string]struct{})
	}
	senders7d := make(map[string]struct{})
	posterCounts := make(map[string]int)
	cutoff7d := now.AddDate(0, 0, -7)

	ck := fmt.Sprintf("%d:%s", models.ChannelTypeGroup, groupID)
	for _, m := range s.msgsByChannel[ck] {
		if m == nil || m.IsRecalled {
			continue
		}
		stats.TotalMessages++
		stats.TotalViews += maxInt(m.ViewsCount, 1)
		stats.HourlyActivity[m.CreatedAt.UTC().Hour()]++
		posterCounts[m.FromUID]++
		if m.CreatedAt.After(cutoff7d) {
			senders7d[m.FromUID] = struct{}{}
		}
		ds := m.CreatedAt.UTC().Format("2006-01-02")
		if pt, ok := dayMap[ds]; ok {
			pt.Messages++
			pt.Views += maxInt(m.ViewsCount, 1)
			daySenders[ds][m.FromUID] = struct{}{}
		}
	}
	stats.ActiveSenders7d = len(senders7d)
	for d := 13; d >= 0; d-- {
		ds := now.AddDate(0, 0, -d).Format("2006-01-02")
		pt := dayMap[ds]
		pt.Senders = len(daySenders[ds])
		stats.MessagesPerDay = append(stats.MessagesPerDay, *pt)
	}
	for uid, cnt := range posterCounts {
		u := s.users[uid]
		c := models.Contact{UID: uid}
		if u != nil {
			c.Username = u.Username
			c.Nickname = u.Nickname
			c.AvatarURL = u.AvatarURL
		}
		stats.TopPosters = append(stats.TopPosters, models.TopPeer{User: c, Score: cnt})
	}
	sort.Slice(stats.TopPosters, func(i, j int) bool { return stats.TopPosters[i].Score > stats.TopPosters[j].Score })
	if len(stats.TopPosters) > 10 {
		stats.TopPosters = stats.TopPosters[:10]
	}
	return stats, nil
}

func (s *MemoryStore) UpsertWebPushSubscription(_ context.Context, sub *models.WebPushSubscription) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sub.CreatedAt.IsZero() {
		sub.CreatedAt = time.Now().UTC()
	}
	cp := *sub
	s.webPushSubs[sub.Endpoint] = &cp
	return nil
}

func (s *MemoryStore) DeleteWebPushSubscription(_ context.Context, userUID, endpoint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sub, ok := s.webPushSubs[endpoint]; ok && (userUID == "" || sub.UserUID == userUID) {
		delete(s.webPushSubs, endpoint)
		}
	return nil
}

func (s *MemoryStore) ListWebPushSubscriptions(_ context.Context, userUID string) ([]models.WebPushSubscription, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]models.WebPushSubscription, 0)
	for _, sub := range s.webPushSubs {
		if sub.UserUID == userUID {
			out = append(out, *sub)
		}
	}
	return out, nil
}

func (s *MemoryStore) CountWebPushSubscriptions(_ context.Context) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.webPushSubs), nil
}

func (s *MemoryStore) GetSystemKV(_ context.Context, key string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.systemKV[key]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (s *MemoryStore) SetSystemKV(_ context.Context, key, val string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.systemKV[key] = val
	return nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// =========================================================================
// PostgresStore v3.4.0 Implementations
// =========================================================================

func (s *PostgresStore) SearchMessagesV34(ctx context.Context, f models.MessageSearchFilter) ([]models.AuditMessage, int, error) {
	limit := f.Limit
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	var conds []string
	var args []any
	argIdx := 1
	addArg := func(v any) string {
		args = append(args, v)
		p := fmt.Sprintf("$%d", argIdx)
		argIdx++
		return p
	}

	conds = append(conds, "m.is_recalled = FALSE", "(m.expires_at IS NULL OR m.expires_at > NOW())")
	if f.ChannelKey != "" {
		conds = append(conds, fmt.Sprintf("m.channel_id = %s AND m.channel_type = %s", addArg(f.ChannelKey), addArg(f.ChannelType)))
	} else if f.AllowedKeys != nil {
		if len(f.AllowedKeys) == 0 {
			return []models.AuditMessage{}, 0, nil
		}
		var pairConds []string
		for key := range f.AllowedKeys {
			parts := strings.SplitN(key, ":", 2)
			if len(parts) != 2 {
				continue
			}
			ct := uint8(1)
			if parts[0] == "2" {
				ct = 2
			}
			pairConds = append(pairConds, fmt.Sprintf("(m.channel_type = %s AND m.channel_id = %s)", addArg(ct), addArg(parts[1])))
		}
		if len(pairConds) > 0 {
			conds = append(conds, "("+strings.Join(pairConds, " OR ")+")")
		}
	}
	if strings.TrimSpace(f.UserUID) != "" {
		vParam := addArg(strings.TrimSpace(f.UserUID))
		conds = append(conds,
			fmt.Sprintf("NOT EXISTS (SELECT 1 FROM user_hidden_messages uh WHERE uh.user_uid = %s AND uh.channel_id = m.channel_id AND uh.message_id = m.message_id)", vParam),
			sqlClearWatermarkOrScreenshot(fmt.Sprintf("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = %s AND cw.channel_id = m.channel_id), to_timestamp(0))", vParam), vParam),
			sqlPreHistoryVisibleCond(vParam),
		)
	}
	// Snapshot base access conditions (channel scope + viewer privacy) for anchorID ownership check.
	anchorBaseConds := append([]string(nil), conds...)
	anchorBaseArgs := append([]any(nil), args...)

	if f.FromUID != "" {
		conds = append(conds, fmt.Sprintf("m.from_uid = %s", addArg(f.FromUID)))
	}
	if f.MinDate != nil {
		conds = append(conds, fmt.Sprintf("m.created_at >= %s", addArg(*f.MinDate)))
	}
	if f.MaxDate != nil {
		conds = append(conds, fmt.Sprintf("m.created_at <= %s", addArg(*f.MaxDate)))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		likePattern := "%" + models.EscapeLikePattern(q) + "%"
		conds = append(conds, fmt.Sprintf(`(CASE WHEN pg_input_is_valid(m.payload_json, 'jsonb') AND left(btrim(m.payload_json), 1) = '{' AND right(btrim(m.payload_json), 1) = '}' THEN
			COALESCE(m.payload_json::jsonb->>'text', '') || ' ' ||
			COALESCE(m.payload_json::jsonb->>'caption', '') || ' ' ||
			COALESCE(m.payload_json::jsonb->>'file_name', '') || ' ' ||
			COALESCE(m.payload_json::jsonb->>'title', '') || ' ' ||
			COALESCE(m.payload_json::jsonb->>'question', '')
		ELSE CASE WHEN left(btrim(m.payload_json), 1) = '{' THEN '' ELSE m.payload_json END END) ILIKE %s ESCAPE '\'`, addArg(likePattern)))
	}
	switch strings.ToLower(strings.TrimSpace(f.MediaFilter)) {
	case "photo", "photos":
		conds = append(conds, fmt.Sprintf("(m.msg_type = %d OR (m.msg_type = %d AND m.payload_json NOT ILIKE '%%\"video/%%'))", models.MsgTypeImage, models.MsgTypeAlbum))
	case "video", "videos":
		conds = append(conds, fmt.Sprintf("(m.msg_type = %d OR m.payload_json ILIKE '%%\"mime_type\":\"video/%%' OR m.payload_json ILIKE '%%\"video/%%')", models.MsgTypeVideoNote))
	case "media", "photo_video":
		conds = append(conds, fmt.Sprintf("(m.msg_type IN (%d, %d, %d) OR m.payload_json ILIKE '%%\"mime_type\":\"video/%%')", models.MsgTypeImage, models.MsgTypeAlbum, models.MsgTypeVideoNote))
	case "document", "file", "documents":
		conds = append(conds, fmt.Sprintf("(m.msg_type = %d AND m.payload_json NOT ILIKE '%%\"mime_type\":\"video/%%' AND m.payload_json NOT ILIKE '%%\"mime_type\":\"audio/%%')", models.MsgTypeFile))
	case "audio", "music":
		conds = append(conds, fmt.Sprintf("(m.msg_type = %d AND m.payload_json ILIKE '%%\"mime_type\":\"audio/%%')", models.MsgTypeFile))
	case "voice":
		conds = append(conds, fmt.Sprintf("m.msg_type = %d", models.MsgTypeVoice))
	case "round", "round_video":
		conds = append(conds, `(CASE WHEN pg_input_is_valid(m.payload_json, 'jsonb') AND left(btrim(m.payload_json), 1) = '{' AND right(btrim(m.payload_json), 1) = '}' THEN
			LOWER(COALESCE(m.payload_json::jsonb->>'round_message', '')) = 'true'
			OR LOWER(COALESCE(m.payload_json::jsonb->>'is_round', '')) = 'true'
		ELSE FALSE END)`)
	case "round_voice":
		conds = append(conds, fmt.Sprintf(`(m.msg_type = %d OR (CASE WHEN pg_input_is_valid(m.payload_json, 'jsonb') AND left(btrim(m.payload_json), 1) = '{' AND right(btrim(m.payload_json), 1) = '}' THEN
			LOWER(COALESCE(m.payload_json::jsonb->>'round_message', '')) = 'true'
			OR LOWER(COALESCE(m.payload_json::jsonb->>'is_round', '')) = 'true'
		ELSE FALSE END))`, models.MsgTypeVoice))
	case "gif", "gifs", "animation":
		conds = append(conds, fmt.Sprintf(`(m.msg_type <> %d AND (CASE WHEN pg_input_is_valid(m.payload_json, 'jsonb') AND left(btrim(m.payload_json), 1) = '{' AND right(btrim(m.payload_json), 1) = '}' THEN
			LOWER(COALESCE(m.payload_json::jsonb->>'mime_type', '')) = 'image/gif'
			OR LOWER(COALESCE(m.payload_json::jsonb->>'is_gif', '')) = 'true'
			OR LOWER(COALESCE(m.payload_json::jsonb->>'is_animated', '')) = 'true'
			OR LOWER(COALESCE(m.payload_json::jsonb->>'type', '')) IN ('gif', 'animation')
			OR LOWER(COALESCE(m.payload_json::jsonb->>'kind', '')) IN ('gif', 'animation')
			OR LOWER(COALESCE(m.payload_json::jsonb->>'file_name', '')) LIKE '%%.gif'
		ELSE FALSE END))`, models.MsgTypeSticker))
	case "poll", "polls":
		conds = append(conds, fmt.Sprintf("m.msg_type = %d", models.MsgTypePoll))
	case "link", "links", "url":
		conds = append(conds, `(
			(btrim(m.link_preview_json) <> '' AND btrim(m.link_preview_json) <> '{}' AND LOWER(btrim(m.link_preview_json)) <> 'null')
			OR (CASE WHEN pg_input_is_valid(m.payload_json, 'jsonb') AND left(btrim(m.payload_json), 1) = '{' AND right(btrim(m.payload_json), 1) = '}' THEN
				COALESCE(m.payload_json::jsonb->>'text', '') ~* 'https?://'
				OR COALESCE(m.payload_json::jsonb->>'caption', '') ~* 'https?://'
				OR LOWER(btrim(COALESCE(m.payload_json::jsonb->>'link_preview', ''))) NOT IN ('', '{}', 'null')
			ELSE m.payload_json ~* 'https?://' END)
		)`)
	case "chat_photos":
		conds = append(conds, fmt.Sprintf(`(m.msg_type = %d AND LOWER(m.payload_json) LIKE '%%"service_action":"chat_edit_photo"%%')`, models.MsgTypeService))
	}

	whereSQL := strings.Join(conds, " AND ")
	var total int
	_ = s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM message_audit_logs m WHERE "+whereSQL, args...).Scan(&total)

	scanMsgs := func(querySQL string, qArgs []any) ([]models.AuditMessage, error) {
		rows, err := s.pool.Query(ctx, querySQL, qArgs...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make([]models.AuditMessage, 0)
		for rows.Next() {
			var m models.AuditMessage
			if err := rows.Scan(&m.MessageID, &m.TGMsgID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
				&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
				&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.CreatedAt); err != nil {
				return nil, err
			}
			out = append(out, m)
		}
		return out, rows.Err()
	}

	anchorID := strings.TrimSpace(f.AnchorID)
	if anchorID == "" {
		anchorID = strings.TrimSpace(f.BeforeID)
	}
	direction := strings.ToLower(strings.TrimSpace(f.Direction))
	if direction == "" && anchorID != "" {
		direction = "before"
	}

	var anchorTime *time.Time
	if anchorID != "" {
		anchorQArgs := append(append([]any(nil), anchorBaseArgs...), anchorID)
		anchorQConds := append(append([]string(nil), anchorBaseConds...), fmt.Sprintf("m.message_id = $%d", len(anchorQArgs)))
		var ts time.Time
		if err := s.pool.QueryRow(ctx, `SELECT m.created_at FROM message_audit_logs m WHERE `+strings.Join(anchorQConds, " AND ")+` LIMIT 1`, anchorQArgs...).Scan(&ts); err == nil {
			anchorTime = &ts
		}
	}

	const selectCols = `
		SELECT m.message_id,
		       COALESCE((SELECT mi.tg_msg_id FROM mtproto_msg_ids mi WHERE mi.message_id = m.message_id), 0),
		       m.channel_id, m.channel_type, m.topic_id, m.from_uid, m.msg_type, m.payload_json,
		       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
		       m.views_count, m.comment_count, m.link_preview_json, m.created_at
		FROM message_audit_logs m`

	if anchorTime != nil && direction == "after" {
		pageConds := append([]string(nil), conds...)
		pageArgs := append([]any(nil), args...)
		pageArgs = append(pageArgs, *anchorTime, anchorID, limit)
		pageConds = append(pageConds, fmt.Sprintf("(m.created_at > $%d OR (m.created_at = $%d AND m.message_id > $%d))", len(pageArgs)-2, len(pageArgs)-2, len(pageArgs)-1))
		querySQL := fmt.Sprintf(`%s WHERE %s ORDER BY m.created_at ASC, m.message_id ASC LIMIT $%d`,
			selectCols, strings.Join(pageConds, " AND "), len(pageArgs))
		out, err := scanMsgs(querySQL, pageArgs)
		if err != nil {
			return nil, 0, err
		}
		// Reverse to newest-first
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		return out, total, nil
	}

	if anchorTime != nil && direction == "around" {
		half := limit/2 + 1
		// Newer or equal (includes anchor itself if matching)
		upConds := append([]string(nil), conds...)
		upArgs := append([]any(nil), args...)
		upArgs = append(upArgs, *anchorTime, half)
		upConds = append(upConds, fmt.Sprintf("m.created_at >= $%d", len(upArgs)-1))
		upSQL := fmt.Sprintf(`%s WHERE %s ORDER BY m.created_at ASC, m.message_id ASC LIMIT $%d`,
			selectCols, strings.Join(upConds, " AND "), len(upArgs))
		upMsgs, err := scanMsgs(upSQL, upArgs)
		if err != nil {
			return nil, 0, err
		}

		// Older than anchor
		downLimit := limit - len(upMsgs)
		if downLimit < limit/2 {
			downLimit = limit / 2
		}
		if downLimit < 1 {
			downLimit = 1
		}
		downConds := append([]string(nil), conds...)
		downArgs := append([]any(nil), args...)
		downArgs = append(downArgs, *anchorTime, downLimit)
		downConds = append(downConds, fmt.Sprintf("m.created_at < $%d", len(downArgs)-1))
		downSQL := fmt.Sprintf(`%s WHERE %s ORDER BY m.created_at DESC, m.message_id DESC LIMIT $%d`,
			selectCols, strings.Join(downConds, " AND "), len(downArgs))
		downMsgs, err := scanMsgs(downSQL, downArgs)
		if err != nil {
			return nil, 0, err
		}

		// Merge & dedupe newest-first
		seen := make(map[string]struct{}, len(upMsgs)+len(downMsgs))
		merged := make([]models.AuditMessage, 0, len(upMsgs)+len(downMsgs))
		for i := len(upMsgs) - 1; i >= 0; i-- {
			if _, ok := seen[upMsgs[i].MessageID]; !ok {
				seen[upMsgs[i].MessageID] = struct{}{}
				merged = append(merged, upMsgs[i])
			}
		}
		for _, m := range downMsgs {
			if _, ok := seen[m.MessageID]; !ok {
				seen[m.MessageID] = struct{}{}
				merged = append(merged, m)
			}
		}
		sort.SliceStable(merged, func(i, j int) bool {
			return merged[i].CreatedAt.After(merged[j].CreatedAt)
		})
		if len(merged) > limit {
			merged = merged[:limit]
		}
		return merged, total, nil
	}

	// Default ("before" or no anchor)
	pageConds := append([]string(nil), conds...)
	pageArgs := append([]any(nil), args...)
	if anchorTime != nil {
		pageArgs = append(pageArgs, *anchorTime, anchorID)
		pageConds = append(pageConds, fmt.Sprintf("(m.created_at < $%d OR (m.created_at = $%d AND m.message_id < $%d))", len(pageArgs)-1, len(pageArgs)-1, len(pageArgs)))
	}
	pageArgs = append(pageArgs, limit)
	querySQL := fmt.Sprintf(`%s WHERE %s ORDER BY m.created_at DESC, m.message_id DESC LIMIT $%d`,
		selectCols, strings.Join(pageConds, " AND "), len(pageArgs))
	out, err := scanMsgs(querySQL, pageArgs)
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (s *PostgresStore) GetUserPrivacySettings(ctx context.Context, uid string) (map[string]models.PrivacyRule, error) {
	var raw string
	err := s.pool.QueryRow(ctx, `SELECT privacy_settings_json FROM users WHERE uid = $1`, uid).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return map[string]models.PrivacyRule{}, nil
		}
		return nil, err
	}
	out := make(map[string]models.PrivacyRule)
	_ = json.Unmarshal([]byte(raw), &out)
	return out, nil
}

func (s *PostgresStore) SetUserPrivacyRule(ctx context.Context, uid, key string, rule models.PrivacyRule) error {
	cur, err := s.GetUserPrivacySettings(ctx, uid)
	if err != nil {
		cur = make(map[string]models.PrivacyRule)
	}
	cur[key] = rule
	b, _ := json.Marshal(cur)
	if key == "lastSeen" {
		op := "everyone"
		if rule.Visibility == "nobody" {
			op = "nobody"
		} else if rule.Visibility == "contacts" {
			op = "contacts"
		}
		_, err = s.pool.Exec(ctx, `UPDATE users SET privacy_settings_json = $1, online_privacy = $2 WHERE uid = $3`, string(b), op, uid)
		return err
	}
	_, err = s.pool.Exec(ctx, `UPDATE users SET privacy_settings_json = $1 WHERE uid = $2`, string(b), uid)
	return err
}

func (s *PostgresStore) GetUserGlobalPrivacy(ctx context.Context, uid string) (models.GlobalPrivacySettings, error) {
	var raw string
	var g models.GlobalPrivacySettings
	err := s.pool.QueryRow(ctx, `SELECT global_privacy_json FROM users WHERE uid = $1`, uid).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return g, nil
		}
		return g, err
	}
	_ = json.Unmarshal([]byte(raw), &g)
	return g, nil
}

func (s *PostgresStore) SetUserGlobalPrivacy(ctx context.Context, uid string, g models.GlobalPrivacySettings) error {
	b, _ := json.Marshal(g)
	_, err := s.pool.Exec(ctx, `UPDATE users SET global_privacy_json = $1 WHERE uid = $2`, string(b), uid)
	return err
}

func (s *PostgresStore) GetUserNotificationSettings(ctx context.Context, uid string) (models.NotificationSettings, error) {
	var raw string
	n := defaultNotificationSettings()
	if err := s.pool.QueryRow(ctx, `SELECT notification_settings_json FROM users WHERE uid = $1`, uid).Scan(&raw); err == nil && raw != "" && raw != "{}" {
		_ = json.Unmarshal([]byte(raw), &n)
	}
	return n, nil
}

func (s *PostgresStore) SetUserNotificationSettings(ctx context.Context, uid string, n models.NotificationSettings) error {
	b, _ := json.Marshal(n)
	_, err := s.pool.Exec(ctx, `UPDATE users SET notification_settings_json = $1 WHERE uid = $2`, string(b), uid)
	return err
}

func (s *PostgresStore) GetUserDefaultHistoryTTL(ctx context.Context, uid string) (int, error) {
	var sec int
	_ = s.pool.QueryRow(ctx, `SELECT default_history_ttl_sec FROM users WHERE uid = $1`, uid).Scan(&sec)
	return sec, nil
}

func (s *PostgresStore) SetUserDefaultHistoryTTL(ctx context.Context, uid string, sec int) error {
	if sec < 0 {
		sec = 0
	}
	_, err := s.pool.Exec(ctx, `UPDATE users SET default_history_ttl_sec = $1 WHERE uid = $2`, sec, uid)
	return err
}

func (s *PostgresStore) GetUserDefaultReaction(ctx context.Context, uid string) (string, error) {
	var em string
	_ = s.pool.QueryRow(ctx, `SELECT default_reaction FROM users WHERE uid = $1`, uid).Scan(&em)
	if em == "" {
		return "👍", nil
	}
	return em, nil
}

func (s *PostgresStore) SetUserDefaultReaction(ctx context.Context, uid, emoji string) error {
	if emoji == "" {
		emoji = "👍"
	}
	_, err := s.pool.Exec(ctx, `UPDATE users SET default_reaction = $1 WHERE uid = $2`, emoji, uid)
	return err
}

func (s *PostgresStore) SetUserBirthday(ctx context.Context, uid, birthday string) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET birthday = $1 WHERE uid = $2`, birthday, uid)
	return err
}

func (s *PostgresStore) UpdateUserPasswordHash(ctx context.Context, uid, passwordHash string) error {
	ct, err := s.pool.Exec(ctx, `UPDATE users SET password_hash = $1 WHERE uid = $2`, passwordHash, uid)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) AddUserWallpaper(ctx context.Context, wp *models.UserWallpaper) error {
	if wp.ID == "" {
		wp.ID = "wp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO user_wallpapers (id, user_uid, slug, url, is_dark)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING created_at
	`, wp.ID, wp.UserUID, wp.Slug, wp.URL, wp.IsDark).Scan(&wp.CreatedAt)
}

func (s *PostgresStore) ListUserWallpapers(ctx context.Context, uid string) ([]models.UserWallpaper, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_uid, slug, url, is_dark, created_at
		FROM user_wallpapers WHERE user_uid = $1 ORDER BY created_at DESC LIMIT 50
	`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.UserWallpaper, 0)
	for rows.Next() {
		var wp models.UserWallpaper
		if err := rows.Scan(&wp.ID, &wp.UserUID, &wp.Slug, &wp.URL, &wp.IsDark, &wp.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, wp)
	}
	return out, rows.Err()
}

func (s *PostgresStore) SetContactCustomPhoto(ctx context.Context, userUID, peerUID, photoURL string) error {
	if photoURL == "" {
		_, err := s.pool.Exec(ctx, `DELETE FROM user_contact_photos WHERE user_uid = $1 AND peer_uid = $2`, userUID, peerUID)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_contact_photos (user_uid, peer_uid, photo_url, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (user_uid, peer_uid) DO UPDATE SET photo_url = EXCLUDED.photo_url, updated_at = NOW()
	`, userUID, peerUID, photoURL)
	return err
}

func (s *PostgresStore) ListContactCustomPhotos(ctx context.Context, userUID string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT peer_uid, photo_url FROM user_contact_photos WHERE user_uid = $1`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var p, u string
		if rows.Scan(&p, &u) == nil {
			out[p] = u
		}
	}
	return out, rows.Err()
}

func (s *PostgresStore) IsGroupUsernameAvailable(ctx context.Context, username, excludeGroupID string) (bool, error) {
	clean := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if clean == "" {
		return false, nil
	}
	var exists bool
	_ = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE LOWER(username) = LOWER($1))`, clean).Scan(&exists)
	if exists {
		return false, nil
	}
	_ = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM groups WHERE LOWER(public_username) = LOWER($1) AND group_id <> $2)`, clean, excludeGroupID).Scan(&exists)
	return !exists, nil
}

func (s *PostgresStore) SetGroupPublicUsername(ctx context.Context, groupID, username string) (*models.Group, error) {
	clean := strings.TrimPrefix(strings.TrimSpace(username), "@")
	_, err := s.pool.Exec(ctx, `UPDATE groups SET public_username = $1 WHERE group_id = $2`, clean, groupID)
	if isUniqueViolation(err) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	return s.GetGroup(ctx, groupID)
}

func (s *PostgresStore) GetGroupByPublicUsername(ctx context.Context, username string) (*models.Group, error) {
	clean := strings.TrimPrefix(strings.TrimSpace(username), "@")
	var gid string
	err := s.pool.QueryRow(ctx, `SELECT group_id FROM groups WHERE LOWER(public_username) = LOWER($1) LIMIT 1`, clean).Scan(&gid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetGroup(ctx, gid)
}

func (s *PostgresStore) UpdateGroupV34Settings(ctx context.Context, groupID string, preHistoryHidden *bool, enabledReactionsJSON *string, linkedDiscussionGroupID *string, joinToSend *bool, viewForumAsMessages *bool) (*models.Group, error) {
	var sets []string
	var args []any
	add := func(col string, val any) {
		args = append(args, val)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if preHistoryHidden != nil {
		add("pre_history_hidden", *preHistoryHidden)
	}
	if enabledReactionsJSON != nil {
		add("enabled_reactions_json", *enabledReactionsJSON)
	}
	if linkedDiscussionGroupID != nil {
		add("linked_discussion_group_id", *linkedDiscussionGroupID)
	}
	if joinToSend != nil {
		add("join_to_send", *joinToSend)
	}
	if viewForumAsMessages != nil {
		add("view_forum_as_messages", *viewForumAsMessages)
	}
	if len(sets) > 0 {
		args = append(args, groupID)
		_, err := s.pool.Exec(ctx, fmt.Sprintf("UPDATE groups SET %s WHERE group_id = $%d", strings.Join(sets, ", "), len(args)), args...)
		if err != nil {
			return nil, err
		}
	}
	return s.GetGroup(ctx, groupID)
}

func (s *PostgresStore) DeleteParticipantMessages(ctx context.Context, groupID, targetUID, operatorUID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		UPDATE message_audit_logs
		SET is_recalled = TRUE, recalled_by = $1, recalled_at = NOW()
		WHERE channel_id = $2 AND channel_type = $3 AND from_uid = $4 AND is_recalled = FALSE
		RETURNING message_id
	`, operatorUID, groupID, models.ChannelTypeGroup, targetUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (s *PostgresStore) ListMessageReactionDetails(ctx context.Context, messageID string, emojiFilter string, limit int) ([]models.ReactionPeerDetail, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var rows pgx.Rows
	var err error
	if emojiFilter != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT r.user_uid, COALESCE(u.username, ''), COALESCE(u.nickname, ''), COALESCE(u.avatar_url, ''), r.emoji, r.created_at
			FROM message_reactions r
			LEFT JOIN users u ON u.uid = r.user_uid
			WHERE r.message_id = $1 AND r.emoji = $2
			ORDER BY r.created_at DESC LIMIT $3
		`, messageID, emojiFilter, limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT r.user_uid, COALESCE(u.username, ''), COALESCE(u.nickname, ''), COALESCE(u.avatar_url, ''), r.emoji, r.created_at
			FROM message_reactions r
			LEFT JOIN users u ON u.uid = r.user_uid
			WHERE r.message_id = $1
			ORDER BY r.created_at DESC LIMIT $2
		`, messageID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ReactionPeerDetail, 0)
	for rows.Next() {
		var d models.ReactionPeerDetail
		if err := rows.Scan(&d.UID, &d.Username, &d.Nickname, &d.AvatarURL, &d.Emoji, &d.ReactedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *PostgresStore) RemoveUserMessageReaction(ctx context.Context, messageID, targetUID, emoji string) error {
	if emoji != "" {
		_, err := s.pool.Exec(ctx, `DELETE FROM message_reactions WHERE message_id = $1 AND user_uid = $2 AND emoji = $3`, messageID, targetUID, emoji)
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM message_reactions WHERE message_id = $1 AND user_uid = $2`, messageID, targetUID)
	return err
}

func (s *PostgresStore) ListSavedReactionTags(ctx context.Context, userUID string) ([]models.SavedReactionTag, error) {
	tagMap := make(map[string]*models.SavedReactionTag)

	rows, err := s.pool.Query(ctx, `SELECT emoji, title FROM saved_reaction_tags WHERE user_uid = $1 ORDER BY updated_at DESC`, userUID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var rawEmoji, title string
		if err := rows.Scan(&rawEmoji, &title); err != nil {
			rows.Close()
			return nil, err
		}
		key := normalizeSavedReactionKey(rawEmoji)
		if key == "" {
			continue
		}
		if cur, exists := tagMap[key]; exists {
			if cur.Title == "" && title != "" {
				cur.Title = title
			}
		} else {
			tagMap[key] = &models.SavedReactionTag{Emoji: key, Title: title, Count: 0}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	savedChanKey := canonicalPersonAuditKey(userUID, userUID)
	countRows, err := s.pool.Query(ctx, `
		SELECT
			CASE
				WHEN btrim(mr.emoji) LIKE 'custom:%' AND btrim(SUBSTRING(btrim(mr.emoji) FROM 8)) <> ''
					THEN 'ce:' || btrim(SUBSTRING(btrim(mr.emoji) FROM 8))
				ELSE btrim(mr.emoji)
			END AS norm_emoji,
			COUNT(DISTINCT mr.message_id)::int AS cnt
		FROM message_reactions mr
		JOIN message_audit_logs m ON m.message_id = mr.message_id
		WHERE mr.user_uid = $1
		  AND m.channel_id = $2
		  AND m.channel_type = $3
		  AND m.is_recalled = FALSE
		  AND (m.expires_at IS NULL OR m.expires_at > NOW())
		  AND NOT EXISTS (
			SELECT 1 FROM user_hidden_messages uh
			WHERE uh.user_uid = $1 AND uh.channel_id = m.channel_id AND uh.message_id = m.message_id
		  )
		  AND m.created_at > COALESCE((
			SELECT cw.cleared_before FROM user_channel_clear_watermarks cw
			WHERE cw.user_uid = $1 AND cw.channel_id = m.channel_id
		  ), to_timestamp(0))
		GROUP BY norm_emoji
	`, userUID, savedChanKey, models.ChannelTypePerson)
	if err != nil {
		return nil, err
	}
	defer countRows.Close()
	for countRows.Next() {
		var rawEmoji string
		var cnt int
		if err := countRows.Scan(&rawEmoji, &cnt); err != nil {
			return nil, err
		}
		key := normalizeSavedReactionKey(rawEmoji)
		if key == "" {
			continue
		}
		cur, exists := tagMap[key]
		if !exists {
			cur = &models.SavedReactionTag{Emoji: key}
			tagMap[key] = cur
		}
		cur.Count += cnt
	}
	if err := countRows.Err(); err != nil {
		return nil, err
	}

	out := make([]models.SavedReactionTag, 0, len(tagMap))
	for _, t := range tagMap {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Emoji < out[j].Emoji
	})
	return out, nil
}

func (s *PostgresStore) UpsertSavedReactionTag(ctx context.Context, userUID, emoji, title string) error {
	key := normalizeSavedReactionKey(emoji)
	if key == "" {
		return nil
	}
	if strings.HasPrefix(key, "ce:") {
		_, _ = s.pool.Exec(ctx, `DELETE FROM saved_reaction_tags WHERE user_uid = $1 AND emoji = $2`,
			userUID, "custom:"+strings.TrimPrefix(key, "ce:"))
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO saved_reaction_tags (user_uid, emoji, title, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (user_uid, emoji) DO UPDATE SET title = EXCLUDED.title, updated_at = NOW()
	`, userUID, key, title)
	return err
}

func (s *PostgresStore) CreateTodoList(ctx context.Context, todo *models.TodoList) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, `
		INSERT INTO todo_lists (message_id, channel_id, channel_type, creator_uid, title, others_can_append, others_can_complete)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING created_at, updated_at
	`, todo.MessageID, todo.ChannelID, todo.ChannelType, todo.CreatorUID, todo.Title, todo.OthersCanAppend, todo.OthersCanComplete).
		Scan(&todo.CreatedAt, &todo.UpdatedAt)
	if err != nil {
		return err
	}
	for idx, it := range todo.Items {
		itemID := it.ItemID
		if itemID <= 0 {
			itemID = idx + 1
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO todo_items (message_id, item_id, title, completed_by, completed_at, sort_order)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, todo.MessageID, itemID, it.Title, it.CompletedBy, it.CompletedAt, idx); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) GetTodoList(ctx context.Context, messageID string) (*models.TodoList, error) {
	var t models.TodoList
	err := s.pool.QueryRow(ctx, `
		SELECT message_id, channel_id, channel_type, creator_uid, title, others_can_append, others_can_complete, created_at, updated_at
		FROM todo_lists WHERE message_id = $1
	`, messageID).Scan(&t.MessageID, &t.ChannelID, &t.ChannelType, &t.CreatorUID, &t.Title, &t.OthersCanAppend, &t.OthersCanComplete, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT item_id, title, completed_by, completed_at, sort_order
		FROM todo_items WHERE message_id = $1 ORDER BY sort_order ASC, item_id ASC
	`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var it models.TodoItem
		if err := rows.Scan(&it.ItemID, &it.Title, &it.CompletedBy, &it.CompletedAt, &it.SortOrder); err != nil {
			return nil, err
		}
		t.Items = append(t.Items, it)
	}
	return &t, rows.Err()
}

func (s *PostgresStore) UpdateTodoList(ctx context.Context, messageID, title string, items []models.TodoItem) (*models.TodoList, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if strings.TrimSpace(title) != "" {
		if _, err := tx.Exec(ctx, `UPDATE todo_lists SET title = $1, updated_at = NOW() WHERE message_id = $2`, strings.TrimSpace(title), messageID); err != nil {
			return nil, err
		}
	} else {
		_, _ = tx.Exec(ctx, `UPDATE todo_lists SET updated_at = NOW() WHERE message_id = $1`, messageID)
	}
	if items != nil {
		if _, err := tx.Exec(ctx, `DELETE FROM todo_items WHERE message_id = $1`, messageID); err != nil {
			return nil, err
		}
		for idx, it := range items {
			itemID := it.ItemID
			if itemID <= 0 {
				itemID = idx + 1
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO todo_items (message_id, item_id, title, completed_by, completed_at, sort_order)
				VALUES ($1, $2, $3, $4, $5, $6)
			`, messageID, itemID, it.Title, it.CompletedBy, it.CompletedAt, idx); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetTodoList(ctx, messageID)
}

func (s *PostgresStore) ToggleTodoItem(ctx context.Context, messageID string, itemID int, actorUID string, completed bool) (*models.TodoList, error) {
	if completed {
		_, err := s.pool.Exec(ctx, `UPDATE todo_items SET completed_by = $1, completed_at = NOW() WHERE message_id = $2 AND item_id = $3`, actorUID, messageID, itemID)
		if err != nil {
			return nil, err
		}
	} else {
		_, err := s.pool.Exec(ctx, `UPDATE todo_items SET completed_by = '', completed_at = NULL WHERE message_id = $1 AND item_id = $2`, messageID, itemID)
		if err != nil {
			return nil, err
		}
	}
	_, _ = s.pool.Exec(ctx, `UPDATE todo_lists SET updated_at = NOW() WHERE message_id = $1`, messageID)
	return s.GetTodoList(ctx, messageID)
}

func (s *PostgresStore) CreateChatlistInvite(ctx context.Context, inv *models.ChatlistInvite) error {
	if inv.Slug == "" {
		inv.Slug = "cl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	}
	b, _ := json.Marshal(inv.GroupIDs)
	return s.pool.QueryRow(ctx, `
		INSERT INTO chatlist_invites (slug, owner_uid, folder_id, title, group_ids_json)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING created_at
	`, inv.Slug, inv.OwnerUID, inv.FolderID, inv.Title, string(b)).Scan(&inv.CreatedAt)
}

func (s *PostgresStore) ListChatlistInvites(ctx context.Context, ownerUID string) ([]models.ChatlistInvite, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT slug, owner_uid, folder_id, title, group_ids_json, created_at
		FROM chatlist_invites WHERE owner_uid = $1 ORDER BY created_at DESC LIMIT 50
	`, ownerUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ChatlistInvite, 0)
	for rows.Next() {
		var inv models.ChatlistInvite
		var raw string
		if err := rows.Scan(&inv.Slug, &inv.OwnerUID, &inv.FolderID, &inv.Title, &raw, &inv.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(raw), &inv.GroupIDs)
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetChatlistInvite(ctx context.Context, slug string) (*models.ChatlistInvite, error) {
	var inv models.ChatlistInvite
	var raw string
	err := s.pool.QueryRow(ctx, `
		SELECT slug, owner_uid, folder_id, title, group_ids_json, created_at
		FROM chatlist_invites WHERE slug = $1
	`, slug).Scan(&inv.Slug, &inv.OwnerUID, &inv.FolderID, &inv.Title, &raw, &inv.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(raw), &inv.GroupIDs)
	for _, gid := range inv.GroupIDs {
		if g, err := s.GetGroup(ctx, gid); err == nil {
			inv.Groups = append(inv.Groups, *g)
		}
	}
	return &inv, nil
}

func (s *PostgresStore) DeleteChatlistInvite(ctx context.Context, ownerUID, slug string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM chatlist_invites WHERE slug = $1 AND owner_uid = $2`, slug, ownerUID)
	return err
}

func (s *PostgresStore) CreateStory(ctx context.Context, st *models.UserStory) error {
	if st.StoryID == "" {
		st.StoryID = "st_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	if st.ExpiresAt.IsZero() {
		st.ExpiresAt = time.Now().UTC().Add(24 * time.Hour)
	}
	st.Privacy = normalizeStoryPrivacy(st.Privacy)
	allowJSON := marshalStringSliceJSON(st.AllowUserIDs)
	blockJSON := marshalStringSliceJSON(st.BlockUserIDs)
	err := s.pool.QueryRow(ctx, `
		INSERT INTO user_stories (
			story_id, user_uid, media_url, media_file_id, media_type, thumb_url, thumb_file_id,
			duration_ms, width, height, noforwards, caption, entities_json,
			privacy, allow_user_ids_json, block_user_ids_json, is_pinned, is_pinned_to_top, expires_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
		RETURNING created_at
	`, st.StoryID, st.UserUID, st.MediaURL, st.MediaFileID, st.MediaType, st.ThumbURL, st.ThumbFileID,
		st.DurationMS, st.Width, st.Height, st.NoForwards, st.Caption, st.EntitiesJSON,
		st.Privacy, allowJSON, blockJSON, st.IsPinned, st.IsPinnedToTop, st.ExpiresAt).Scan(&st.CreatedAt)
	if err == nil {
		_, _ = s.pool.Exec(ctx, `INSERT INTO mtproto_msg_ids (message_id) VALUES ($1) ON CONFLICT (message_id) DO NOTHING`, st.StoryID)
		s.invalidateActiveStoryOwnersCache()
	}
	return err
}

func (s *PostgresStore) ListActiveStories(ctx context.Context, viewerUID string) ([]models.UserStory, error) {
	viewerIsAdmin := s.isUserAdminPG(ctx, viewerUID)
	// D4 Home Top Ribbon: strictly active stories belonging to viewerUID itself OR viewerUID's contacts/friends.
	rows, err := s.pool.Query(ctx, `
		SELECT s.story_id, s.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''),
		       s.media_url, COALESCE(s.media_file_id,''), s.media_type, s.thumb_url, COALESCE(s.thumb_file_id,''),
		       COALESCE(s.duration_ms,0), COALESCE(s.width,0), COALESCE(s.height,0), COALESCE(s.noforwards,TRUE),
		       s.caption, COALESCE(s.entities_json,''), s.privacy, COALESCE(s.allow_user_ids_json,'[]'), COALESCE(s.block_user_ids_json,'[]'),
		       s.is_pinned, COALESCE(s.is_pinned_to_top,FALSE), COALESCE(s.is_edited,FALSE), s.edited_at,
		       s.views_count,
		       (SELECT COUNT(*) FROM story_views sv2 WHERE sv2.story_id = s.story_id AND sv2.reaction <> '') AS reactions_count,
		       (sv.viewer_uid IS NOT NULL) AS viewed_by_me, COALESCE(sv.reaction, ''),
		       s.created_at, s.expires_at
		FROM user_stories s
		LEFT JOIN users u ON u.uid = s.user_uid
		LEFT JOIN story_views sv ON sv.story_id = s.story_id AND sv.viewer_uid = $1
		WHERE s.expires_at > NOW()
		  AND (s.user_uid = $1 OR EXISTS (
		      SELECT 1 FROM friendships f WHERE f.user_uid = $1 AND f.peer_uid = s.user_uid
		  ))
		ORDER BY s.created_at DESC
		LIMIT 200
	`, viewerUID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	candidates := make([]models.UserStory, 0)
	for rows.Next() {
		st, err := scanStoryRow(rows, now)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, st)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out := s.filterVisibleStoriesPG(ctx, candidates, viewerUID, viewerIsAdmin)
	if out == nil {
		out = make([]models.UserStory, 0)
	}
	return out, nil
}

func (s *PostgresStore) ListUserStories(ctx context.Context, targetUID, viewerUID string, includeExpired bool) ([]models.UserStory, error) {
	viewerIsAdmin := s.isUserAdminPG(ctx, viewerUID)
	isOwnerOrAdmin := viewerUID != "" && (viewerUID == targetUID || viewerIsAdmin)
	// Strategy 1A (SRV-05): Active feeds strictly require expires_at > NOW(); pinned archive uses ListPinnedUserStories.
	filter := "AND s.expires_at > NOW()"
	if includeExpired && isOwnerOrAdmin {
		filter = ""
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT s.story_id, s.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''),
		       s.media_url, COALESCE(s.media_file_id,''), s.media_type, s.thumb_url, COALESCE(s.thumb_file_id,''),
		       COALESCE(s.duration_ms,0), COALESCE(s.width,0), COALESCE(s.height,0), COALESCE(s.noforwards,TRUE),
		       s.caption, COALESCE(s.entities_json,''), s.privacy, COALESCE(s.allow_user_ids_json,'[]'), COALESCE(s.block_user_ids_json,'[]'),
		       s.is_pinned, COALESCE(s.is_pinned_to_top,FALSE), COALESCE(s.is_edited,FALSE), s.edited_at,
		       s.views_count,
		       (SELECT COUNT(*) FROM story_views sv2 WHERE sv2.story_id = s.story_id AND sv2.reaction <> '') AS reactions_count,
		       (sv.viewer_uid IS NOT NULL) AS viewed_by_me, COALESCE(sv.reaction, ''),
		       s.created_at, s.expires_at
		FROM user_stories s
		LEFT JOIN users u ON u.uid = s.user_uid
		LEFT JOIN story_views sv ON sv.story_id = s.story_id AND sv.viewer_uid = $2
		WHERE s.user_uid = $1 %s
		ORDER BY s.created_at DESC
		LIMIT 100
	`, filter), targetUID, viewerUID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	candidates := make([]models.UserStory, 0)
	for rows.Next() {
		st, err := scanStoryRow(rows, now)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, st)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if isOwnerOrAdmin {
		return candidates, nil
	}
	out := s.filterVisibleStoriesPG(ctx, candidates, viewerUID, viewerIsAdmin)
	if out == nil {
		out = make([]models.UserStory, 0)
	}
	return out, nil
}

func (s *PostgresStore) GetStory(ctx context.Context, storyID string) (*models.UserStory, error) {
	var st models.UserStory
	var allowJSON, blockJSON string
	err := s.pool.QueryRow(ctx, `
		SELECT s.story_id, s.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''),
		       s.media_url, COALESCE(s.media_file_id,''), s.media_type, s.thumb_url, COALESCE(s.thumb_file_id,''),
		       COALESCE(s.duration_ms,0), COALESCE(s.width,0), COALESCE(s.height,0), COALESCE(s.noforwards,TRUE),
		       s.caption, COALESCE(s.entities_json,''), s.privacy, COALESCE(s.allow_user_ids_json,'[]'), COALESCE(s.block_user_ids_json,'[]'),
		       s.is_pinned, COALESCE(s.is_pinned_to_top,FALSE), COALESCE(s.is_edited,FALSE), s.edited_at,
		       s.views_count,
		       (SELECT COUNT(*) FROM story_views sv2 WHERE sv2.story_id = s.story_id AND sv2.reaction <> '') AS reactions_count,
		       s.created_at, s.expires_at
		FROM user_stories s
		LEFT JOIN users u ON u.uid = s.user_uid
		WHERE s.story_id = $1
	`, storyID).Scan(
		&st.StoryID, &st.UserUID, &st.Username, &st.Nickname, &st.AvatarURL,
		&st.MediaURL, &st.MediaFileID, &st.MediaType, &st.ThumbURL, &st.ThumbFileID,
		&st.DurationMS, &st.Width, &st.Height, &st.NoForwards,
		&st.Caption, &st.EntitiesJSON, &st.Privacy, &allowJSON, &blockJSON,
		&st.IsPinned, &st.IsPinnedToTop, &st.IsEdited, &st.EditedAt,
		&st.ViewsCount, &st.ReactionsCount,
		&st.CreatedAt, &st.ExpiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	st.AllowUserIDs = unmarshalStringSliceJSON(allowJSON)
	st.BlockUserIDs = unmarshalStringSliceJSON(blockJSON)
	st.IsExpired = !st.ExpiresAt.After(time.Now().UTC())
	if st.PosterURL == "" && st.ThumbURL != "" {
		st.PosterURL = st.ThumbURL
	}
	return &st, nil
}

func (s *PostgresStore) DeleteStory(ctx context.Context, userUID, storyID string) error {
	var err error
	if userUID == "" {
		_, err = s.pool.Exec(ctx, `DELETE FROM user_stories WHERE story_id = $1`, storyID)
	} else {
		_, err = s.pool.Exec(ctx, `DELETE FROM user_stories WHERE story_id = $1 AND user_uid = $2`, storyID, userUID)
	}
	if err == nil {
		s.invalidateActiveStoryOwnersCache()
	}
	return err
}

func (s *PostgresStore) MarkStoryViewed(ctx context.Context, storyID, viewerUID string) error {
	ct, err := s.pool.Exec(ctx, `
		INSERT INTO story_views (story_id, viewer_uid, viewed_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (story_id, viewer_uid) DO NOTHING
	`, storyID, viewerUID)
	if err != nil {
		return err
	}
	if ct.RowsAffected() > 0 {
		_, _ = s.pool.Exec(ctx, `UPDATE user_stories SET views_count = views_count + 1 WHERE story_id = $1`, storyID)
	}
	return nil
}

func (s *PostgresStore) ReactStory(ctx context.Context, storyID, viewerUID, reaction string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO story_views (story_id, viewer_uid, reaction, viewed_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (story_id, viewer_uid) DO UPDATE SET reaction = EXCLUDED.reaction
	`, storyID, viewerUID, reaction)
	if err != nil {
		return err
	}
	_, _ = s.pool.Exec(ctx, `UPDATE user_stories SET views_count = (SELECT COUNT(*) FROM story_views WHERE story_id = $1) WHERE story_id = $1`, storyID)
	return nil
}

func (s *PostgresStore) ListStoryViewers(ctx context.Context, storyID string, limit int) ([]models.StoryViewer, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT sv.viewer_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''), sv.reaction, sv.viewed_at
		FROM story_views sv
		LEFT JOIN users u ON u.uid = sv.viewer_uid
		WHERE sv.story_id = $1
		ORDER BY sv.viewed_at DESC LIMIT $2
	`, storyID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.StoryViewer, 0)
	for rows.Next() {
		var v models.StoryViewer
		if err := rows.Scan(&v.UID, &v.Username, &v.Nickname, &v.AvatarURL, &v.Reaction, &v.ViewedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *PostgresStore) hydrateGroupCallPG(ctx context.Context, gc *models.GroupCall) (*models.GroupCall, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT p.call_id, p.user_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''),
		       p.is_muted, p.is_hand_raised, p.is_presenting, p.is_video_on,
		       COALESCE(p.source,0), COALESCE(p.video_ssrcs_json,''), COALESCE(p.presentation_source,0),
		       COALESCE(p.video_paused,FALSE), COALESCE(p.presentation_paused,FALSE),
		       COALESCE(p.can_self_unmute,TRUE), COALESCE(p.raise_hand_rating,0), COALESCE(p.volume,10000),
		       p.joined_at
		FROM group_call_participants p
		LEFT JOIN users u ON u.uid = p.user_uid
		WHERE p.call_id = $1
		ORDER BY p.joined_at ASC
	`, gc.CallID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	parts := make([]models.GroupCallParticipant, 0)
	for rows.Next() {
		var p models.GroupCallParticipant
		if err := rows.Scan(&p.CallID, &p.UID, &p.Username, &p.Nickname, &p.AvatarURL,
			&p.IsMuted, &p.IsHandRaised, &p.IsPresenting, &p.IsVideoOn,
			&p.Source, &p.VideoSSRCsJSON, &p.PresentationSource,
			&p.VideoPaused, &p.PresentationPaused,
			&p.CanSelfUnmute, &p.RaiseHandRating, &p.Volume,
			&p.JoinedAt); err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	gc.Participants = parts
	gc.ParticipantCount = len(parts)
	return gc, rows.Err()
}

func (s *PostgresStore) CreateOrGetGroupCall(ctx context.Context, groupID, creatorUID, title string, isVideo bool) (*models.GroupCall, error) {
	if existing, err := s.GetActiveGroupCallByGroup(ctx, groupID); err == nil {
		return existing, nil
	}
	gc := &models.GroupCall{
		CallID:     "gc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		GroupID:    groupID,
		CreatorUID: creatorUID,
		Title:      title,
		IsActive:   true,
		IsVideo:    isVideo,
		Version:    1,
	}
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO group_calls (call_id, group_id, creator_uid, title, is_active, is_video, version)
		VALUES ($1, $2, $3, $4, TRUE, $5, 1)
		RETURNING created_at
	`, gc.CallID, gc.GroupID, gc.CreatorUID, gc.Title, gc.IsVideo).Scan(&gc.CreatedAt); err != nil {
		return nil, err
	}
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO group_call_participants (call_id, user_uid, is_muted, is_video_on)
		VALUES ($1, $2, FALSE, $3)
		ON CONFLICT (call_id, user_uid) DO NOTHING
	`, gc.CallID, creatorUID, isVideo)
	return s.hydrateGroupCallPG(ctx, gc)
}

func (s *PostgresStore) GetActiveGroupCallByGroup(ctx context.Context, groupID string) (*models.GroupCall, error) {
	var gc models.GroupCall
	err := s.pool.QueryRow(ctx, `
		SELECT call_id, COALESCE(int_id,0), group_id, creator_uid, title, is_active, is_video,
		       COALESCE(join_muted,FALSE), COALESCE(version,1), created_at, ended_at
		FROM group_calls WHERE group_id = $1 AND is_active = TRUE
		ORDER BY created_at DESC LIMIT 1
	`, groupID).Scan(&gc.CallID, &gc.IntID, &gc.GroupID, &gc.CreatorUID, &gc.Title, &gc.IsActive, &gc.IsVideo,
		&gc.JoinMuted, &gc.Version, &gc.CreatedAt, &gc.EndedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.hydrateGroupCallPG(ctx, &gc)
}

func (s *PostgresStore) GetGroupCall(ctx context.Context, callID string) (*models.GroupCall, error) {
	var gc models.GroupCall
	err := s.pool.QueryRow(ctx, `
		SELECT call_id, COALESCE(int_id,0), group_id, creator_uid, title, is_active, is_video,
		       COALESCE(join_muted,FALSE), COALESCE(version,1), created_at, ended_at
		FROM group_calls WHERE call_id = $1
	`, callID).Scan(&gc.CallID, &gc.IntID, &gc.GroupID, &gc.CreatorUID, &gc.Title, &gc.IsActive, &gc.IsVideo,
		&gc.JoinMuted, &gc.Version, &gc.CreatedAt, &gc.EndedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.hydrateGroupCallPG(ctx, &gc)
}

func (s *PostgresStore) JoinGroupCall(ctx context.Context, callID, uid string, isMuted, isVideoOn bool) (*models.GroupCall, error) {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO group_call_participants (call_id, user_uid, is_muted, is_video_on)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (call_id, user_uid) DO UPDATE SET is_muted = EXCLUDED.is_muted, is_video_on = EXCLUDED.is_video_on
	`, callID, uid, isMuted, isVideoOn)
	if err != nil {
		return nil, err
	}
	return s.GetGroupCall(ctx, callID)
}

func (s *PostgresStore) LeaveGroupCall(ctx context.Context, callID, uid string) (*models.GroupCall, error) {
	_, _ = s.pool.Exec(ctx, `DELETE FROM group_call_participants WHERE call_id = $1 AND user_uid = $2`, callID, uid)
	var cnt int
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM group_call_participants WHERE call_id = $1`, callID).Scan(&cnt)
	if cnt == 0 {
		_, _ = s.pool.Exec(ctx, `UPDATE group_calls SET is_active = FALSE, ended_at = NOW() WHERE call_id = $1`, callID)
	}
	return s.GetGroupCall(ctx, callID)
}

func (s *PostgresStore) UpdateGroupCallParticipant(ctx context.Context, callID, uid string, isMuted, isHandRaised, isPresenting, isVideoOn *bool) (*models.GroupCall, error) {
	var sets []string
	var args []any
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if isMuted != nil {
		add("is_muted", *isMuted)
	}
	if isHandRaised != nil {
		add("is_hand_raised", *isHandRaised)
	}
	if isPresenting != nil {
		add("is_presenting", *isPresenting)
	}
	if isVideoOn != nil {
		add("is_video_on", *isVideoOn)
	}
	if len(sets) > 0 {
		args = append(args, callID, uid)
		_, err := s.pool.Exec(ctx, fmt.Sprintf("UPDATE group_call_participants SET %s WHERE call_id = $%d AND user_uid = $%d", strings.Join(sets, ", "), len(args)-1, len(args)), args...)
		if err != nil {
			return nil, err
		}
	}
	return s.GetGroupCall(ctx, callID)
}

func (s *PostgresStore) EndGroupCall(ctx context.Context, callID string) error {
	_, _ = s.pool.Exec(ctx, `DELETE FROM group_call_participants WHERE call_id = $1`, callID)
	_, err := s.pool.Exec(ctx, `UPDATE group_calls SET is_active = FALSE, ended_at = NOW() WHERE call_id = $1`, callID)
	return err
}

func (s *PostgresStore) GetChannelStatistics(ctx context.Context, groupID string) (*models.ChannelStatistics, error) {
	g, err := s.GetGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	stats := &models.ChannelStatistics{
		GroupID:        groupID,
		MemberCount:    g.MemberCount,
		HourlyActivity: make([]int, 24),
	}
	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(SUM(GREATEST(views_count, 1)), 0),
		       COUNT(DISTINCT CASE WHEN created_at >= NOW() - INTERVAL '7 days' THEN from_uid END)
		FROM message_audit_logs
		WHERE channel_id = $1 AND channel_type = $2 AND is_recalled = FALSE
	`, groupID, models.ChannelTypeGroup).Scan(&stats.TotalMessages, &stats.TotalViews, &stats.ActiveSenders7d)

	now := time.Now().UTC()
	dayMap := make(map[string]models.ChannelStatsPoint)
	rows, err := s.pool.Query(ctx, `
		SELECT TO_CHAR(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS d,
		       COUNT(*), COALESCE(SUM(GREATEST(views_count, 1)), 0), COUNT(DISTINCT from_uid)
		FROM message_audit_logs
		WHERE channel_id = $1 AND channel_type = $2 AND is_recalled = FALSE
		  AND created_at >= NOW() - INTERVAL '14 days'
		GROUP BY d
	`, groupID, models.ChannelTypeGroup)
	if err == nil {
		for rows.Next() {
			var pt models.ChannelStatsPoint
			if rows.Scan(&pt.Date, &pt.Messages, &pt.Views, &pt.Senders) == nil {
				dayMap[pt.Date] = pt
			}
		}
		rows.Close()
	}
	for d := 13; d >= 0; d-- {
		ds := now.AddDate(0, 0, -d).Format("2006-01-02")
		if pt, ok := dayMap[ds]; ok {
			stats.MessagesPerDay = append(stats.MessagesPerDay, pt)
		} else {
			stats.MessagesPerDay = append(stats.MessagesPerDay, models.ChannelStatsPoint{Date: ds})
		}
	}

	hRows, err := s.pool.Query(ctx, `
		SELECT EXTRACT(HOUR FROM created_at AT TIME ZONE 'UTC')::INT AS hr, COUNT(*)
		FROM message_audit_logs
		WHERE channel_id = $1 AND channel_type = $2 AND is_recalled = FALSE
		GROUP BY hr
	`, groupID, models.ChannelTypeGroup)
	if err == nil {
		for hRows.Next() {
			var hr, cnt int
			if hRows.Scan(&hr, &cnt) == nil && hr >= 0 && hr < 24 {
				stats.HourlyActivity[hr] = cnt
			}
		}
		hRows.Close()
	}

	pRows, err := s.pool.Query(ctx, `
		SELECT m.from_uid, COALESCE(u.username,''), COALESCE(u.nickname,''), COALESCE(u.avatar_url,''), COUNT(*) AS cnt
		FROM message_audit_logs m
		LEFT JOIN users u ON u.uid = m.from_uid
		WHERE m.channel_id = $1 AND m.channel_type = $2 AND m.is_recalled = FALSE
		GROUP BY m.from_uid, u.username, u.nickname, u.avatar_url
		ORDER BY cnt DESC LIMIT 10
	`, groupID, models.ChannelTypeGroup)
	if err == nil {
		for pRows.Next() {
			var tp models.TopPeer
			if pRows.Scan(&tp.User.UID, &tp.User.Username, &tp.User.Nickname, &tp.User.AvatarURL, &tp.Score) == nil {
				stats.TopPosters = append(stats.TopPosters, tp)
			}
		}
		pRows.Close()
	}
	return stats, nil
}

func (s *PostgresStore) UpsertWebPushSubscription(ctx context.Context, sub *models.WebPushSubscription) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO web_push_subscriptions (endpoint, user_uid, p256dh, auth_secret, user_agent)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (endpoint) DO UPDATE SET user_uid = EXCLUDED.user_uid, p256dh = EXCLUDED.p256dh, auth_secret = EXCLUDED.auth_secret, user_agent = EXCLUDED.user_agent
	`, sub.Endpoint, sub.UserUID, sub.P256DH, sub.AuthSecret, sub.UserAgent)
	return err
}

func (s *PostgresStore) DeleteWebPushSubscription(ctx context.Context, userUID, endpoint string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM web_push_subscriptions WHERE endpoint = $1 AND ($2 = '' OR user_uid = $2)`, endpoint, userUID)
	return err
}

func (s *PostgresStore) ListWebPushSubscriptions(ctx context.Context, userUID string) ([]models.WebPushSubscription, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT endpoint, user_uid, p256dh, auth_secret, user_agent, created_at
		FROM web_push_subscriptions WHERE user_uid = $1
	`, userUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.WebPushSubscription, 0)
	for rows.Next() {
		var sub models.WebPushSubscription
		if err := rows.Scan(&sub.Endpoint, &sub.UserUID, &sub.P256DH, &sub.AuthSecret, &sub.UserAgent, &sub.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CountWebPushSubscriptions(ctx context.Context) (int, error) {
	var cnt int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM web_push_subscriptions`).Scan(&cnt); err != nil {
		return 0, err
	}
	return cnt, nil
}

func (s *PostgresStore) GetSystemKV(ctx context.Context, key string) (string, error) {
	var val string
	err := s.pool.QueryRow(ctx, `SELECT value FROM system_settings WHERE key = $1`, key).Scan(&val)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return val, err
}

func (s *PostgresStore) SetSystemKV(ctx context.Context, key, val string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO system_settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value
	`, key, val)
	s.invalidateSettingsCache()
	return err
}
