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

type pollOptionMetaEntry struct {
	AddedBy      string     `json:"added_by,omitempty"`
	AddedAt      *time.Time `json:"added_at,omitempty"`
	MediaJSON    string     `json:"media_json,omitempty"`
	LinkURL      string     `json:"link_url,omitempty"`
	EntitiesJSON string     `json:"entities_json,omitempty"`
}

// parsePollOptionMetaStrict decodes polls.option_meta_json using strictly exact lowercase ASCII
// keys ("added_by", "added_at", "media_json", "link_url", "entities_json") matching
// store.pollOptionMetaReferencesFileID 1:1. This eliminates Go encoding/json case-insensitive
// and Unicode SimpleFold struct-tag canonicalization (e.g. "Media_Json" / "media_j\u017fon" -> "media_json").
func parsePollOptionMetaStrict(rawJSON string) map[string]pollOptionMetaEntry {
	out := map[string]pollOptionMetaEntry{}
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "{}" {
		return out
	}
	var rawMap map[string]map[string]any
	if err := json.Unmarshal([]byte(trimmed), &rawMap); err != nil || len(rawMap) == 0 {
		return out
	}
	for idxKey, entryMap := range rawMap {
		if entryMap == nil {
			continue
		}
		var entry pollOptionMetaEntry
		hasAny := false
		if v, ok := entryMap["added_by"].(string); ok && v != "" {
			entry.AddedBy = v
			hasAny = true
		}
		if v, ok := entryMap["added_at"].(string); ok && strings.TrimSpace(v) != "" {
			ts := strings.TrimSpace(v)
			if parsedTime, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				entry.AddedAt = &parsedTime
				hasAny = true
			} else if parsedTime, err := time.Parse(time.RFC3339, ts); err == nil {
				entry.AddedAt = &parsedTime
				hasAny = true
			}
		}
		if v, ok := entryMap["media_json"].(string); ok && v != "" {
			entry.MediaJSON = v
			hasAny = true
		}
		if v, ok := entryMap["link_url"].(string); ok && v != "" {
			entry.LinkURL = v
			hasAny = true
		}
		if v, ok := entryMap["entities_json"].(string); ok && v != "" {
			entry.EntitiesJSON = v
			hasAny = true
		}
		if hasAny {
			out[idxKey] = entry
		}
	}
	return out
}

func applyPollOptionMeta(p *models.Poll) {
	if p == nil || strings.TrimSpace(p.OptionMetaJSON) == "" || p.OptionMetaJSON == "{}" {
		return
	}
	meta := parsePollOptionMetaStrict(p.OptionMetaJSON)
	if len(meta) == 0 {
		return
	}
	for i := range p.Options {
		key := strconv.Itoa(p.Options[i].Index)
		if entry, ok := meta[key]; ok {
			if p.Options[i].AddedBy == "" {
				p.Options[i].AddedBy = entry.AddedBy
			}
			if p.Options[i].AddedAt == nil && entry.AddedAt != nil {
				t := *entry.AddedAt
				p.Options[i].AddedAt = &t
			}
			if p.Options[i].MediaJSON == "" {
				p.Options[i].MediaJSON = entry.MediaJSON
			}
			if p.Options[i].LinkURL == "" {
				p.Options[i].LinkURL = entry.LinkURL
			}
			if p.Options[i].EntitiesJSON == "" {
				p.Options[i].EntitiesJSON = entry.EntitiesJSON
			}
		}
	}
}

func mergePollOptionMeta(existingJSON string, optionIndex int, opt models.PollOption) string {
	meta := parsePollOptionMetaStrict(existingJSON)
	if opt.AddedBy != "" || opt.AddedAt != nil || opt.MediaJSON != "" || opt.LinkURL != "" || opt.EntitiesJSON != "" {
		meta[strconv.Itoa(optionIndex)] = pollOptionMetaEntry{
			AddedBy:      opt.AddedBy,
			AddedAt:      opt.AddedAt,
			MediaJSON:    opt.MediaJSON,
			LinkURL:      opt.LinkURL,
			EntitiesJSON: opt.EntitiesJSON,
		}
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func deletePollOptionMeta(existingJSON string, optionIndex int) string {
	meta := parsePollOptionMetaStrict(existingJSON)
	delete(meta, strconv.Itoa(optionIndex))
	b, err := json.Marshal(meta)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// ==================== MemoryStore Round 29 (v4.6.21) Implementations ====================

func (m *MemoryStore) ListGroupWelcomeMessages(_ context.Context, groupID string) ([]models.GroupWelcomeMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	bySeq := m.groupWelcomeMessages[groupID]
	out := make([]models.GroupWelcomeMessage, 0, len(bySeq))
	for _, wm := range bySeq {
		out = append(out, wm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MsgSeq < out[j].MsgSeq })
	return out, nil
}

func (m *MemoryStore) UpsertGroupWelcomeMessage(_ context.Context, msg *models.GroupWelcomeMessage) error {
	if msg == nil || strings.TrimSpace(msg.GroupID) == "" || msg.MsgSeq <= 0 {
		return errors.New("invalid welcome message")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.groupWelcomeMessages == nil {
		m.groupWelcomeMessages = make(map[string]map[int]models.GroupWelcomeMessage)
	}
	if m.groupWelcomeMessages[msg.GroupID] == nil {
		m.groupWelcomeMessages[msg.GroupID] = make(map[int]models.GroupWelcomeMessage)
	}
	msg.UpdatedAt = time.Now().UTC()
	if strings.TrimSpace(msg.PayloadJSON) == "" {
		msg.PayloadJSON = "{}"
	}
	m.groupWelcomeMessages[msg.GroupID][msg.MsgSeq] = *msg
	return nil
}

func (m *MemoryStore) DeleteGroupWelcomeMessage(_ context.Context, groupID string, msgSeq int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	bySeq := m.groupWelcomeMessages[groupID]
	if bySeq == nil {
		return ErrNotFound
	}
	if _, ok := bySeq[msgSeq]; !ok {
		return ErrNotFound
	}
	delete(bySeq, msgSeq)
	return nil
}

func (m *MemoryStore) DeleteAllGroupWelcomeMessages(_ context.Context, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.groupWelcomeMessages, groupID)
	return nil
}

func (m *MemoryStore) SetGroupAllowMemberEditRank(_ context.Context, groupID string, allow bool) (*models.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	g.AllowMemberEditRank = allow
	// Keep DefaultBannedRightsJSON["edit_rank"] inversely synced (edit_rank=true means restricted).
	br := map[string]any{}
	if strings.TrimSpace(g.DefaultBannedRightsJSON) != "" {
		_ = json.Unmarshal([]byte(g.DefaultBannedRightsJSON), &br)
	}
	if br == nil {
		br = map[string]any{}
	}
	if allow {
		delete(br, "edit_rank")
	} else {
		br["edit_rank"] = true
	}
	if len(br) == 0 {
		g.DefaultBannedRightsJSON = ""
	} else if raw, err := json.Marshal(br); err == nil {
		g.DefaultBannedRightsJSON = string(raw)
	}
	cp := *g
	return &cp, nil
}

func (m *MemoryStore) SetGroupMemberRank(_ context.Context, groupID, uid, rank string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	if _, member := m.groupMemberSet[groupID][uid]; !member && !g.IsActiveOwner(uid) {
		return ErrNotFound
	}
	if g.MemberTitles == nil {
		g.MemberTitles = make(map[string]string)
	}
	trimmed := strings.TrimSpace(rank)
	if trimmed == "" {
		delete(g.MemberTitles, uid)
	} else {
		g.MemberTitles[uid] = trimmed
	}
	return nil
}

func (m *MemoryStore) GetUser2FAPassword(_ context.Context, userUID string) (*models.User2FAPassword, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	pw, ok := m.user2FAPasswords[userUID]
	if !ok || pw == nil {
		return nil, ErrNotFound
	}
	cp := *pw
	cp.Salt1 = append([]byte(nil), pw.Salt1...)
	cp.Salt2 = append([]byte(nil), pw.Salt2...)
	cp.Verifier = append([]byte(nil), pw.Verifier...)
	return &cp, nil
}

func (m *MemoryStore) UpsertUser2FAPassword(_ context.Context, pw *models.User2FAPassword) error {
	if pw == nil || strings.TrimSpace(pw.UserUID) == "" {
		return errors.New("invalid 2fa password")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.user2FAPasswords == nil {
		m.user2FAPasswords = make(map[string]*models.User2FAPassword)
	}
	pw.UpdatedAt = time.Now().UTC()
	cp := *pw
	cp.Salt1 = append([]byte(nil), pw.Salt1...)
	cp.Salt2 = append([]byte(nil), pw.Salt2...)
	cp.Verifier = append([]byte(nil), pw.Verifier...)
	m.user2FAPasswords[pw.UserUID] = &cp
	return nil
}

func (m *MemoryStore) DeleteUser2FAPassword(_ context.Context, userUID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.user2FAPasswords, userUID)
	return nil
}

func (m *MemoryStore) SetGroupPendingCreator(_ context.Context, groupID, pendingUID string, pendingAt *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	g.PendingCreatorUID = strings.TrimSpace(pendingUID)
	if pendingAt != nil {
		t := *pendingAt
		g.PendingCreatorAt = &t
	} else {
		g.PendingCreatorAt = nil
	}
	return nil
}

func (m *MemoryStore) ListDuePendingCreatorGroups(_ context.Context, cutoff time.Time, limit int) ([]models.Group, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 {
		limit = 50
	}
	out := make([]models.Group, 0)
	for _, g := range m.groups {
		if g.PendingCreatorUID != "" && g.PendingCreatorAt != nil && !g.PendingCreatorAt.After(cutoff) {
			out = append(out, *g)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *MemoryStore) ClearGroupPendingCreator(_ context.Context, groupID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	g.PendingCreatorUID = ""
	g.PendingCreatorAt = nil
	return nil
}

func (m *MemoryStore) AddPollOption(_ context.Context, pollID string, opt models.PollOption, maxOptions int) (*models.Poll, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.polls[pollID]
	if !ok {
		return nil, ErrNotFound
	}
	if p.IsClosed || (p.CloseDate != nil && !p.CloseDate.IsZero() && time.Now().After(*p.CloseDate)) {
		out, _ := m.computePollLocked(pollID)
		return out, ErrPollClosed
	}
	if maxOptions > 0 && len(p.Options) >= maxOptions {
		return nil, fmt.Errorf("poll options limit reached (%d)", maxOptions)
	}
	nextIdx := 0
	for _, existing := range p.Options {
		if existing.Index >= nextIdx {
			nextIdx = existing.Index + 1
		}
	}
	now := time.Now().UTC()
	opt.Index = nextIdx
	opt.VoterUIDs = []string{}
	opt.VoteCount = 0
	if opt.AddedAt == nil {
		opt.AddedAt = &now
	} else {
		t := *opt.AddedAt
		opt.AddedAt = &t
	}
	p.Options = append(p.Options, opt)
	p.OptionMetaJSON = mergePollOptionMeta(p.OptionMetaJSON, nextIdx, opt)
	return m.computePollLocked(pollID)
}

func (m *MemoryStore) DeletePollOption(_ context.Context, pollID string, optionIndex int) (*models.Poll, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.polls[pollID]
	if !ok {
		return nil, ErrNotFound
	}
	if p.IsClosed || (p.CloseDate != nil && !p.CloseDate.IsZero() && time.Now().After(*p.CloseDate)) {
		out, _ := m.computePollLocked(pollID)
		return out, ErrPollClosed
	}
	if len(p.Options) <= 2 {
		return nil, errors.New("poll must retain at least 2 options")
	}
	found := -1
	for i, opt := range p.Options {
		if opt.Index == optionIndex {
			found = i
			break
		}
	}
	if found < 0 {
		return nil, ErrNotFound
	}
	if p.IsQuiz {
		if p.CorrectOption == optionIndex {
			return nil, ErrPollCorrectOptionProtected
		}
		for _, ca := range p.CorrectAnswers {
			if ca == optionIndex {
				return nil, ErrPollCorrectOptionProtected
			}
		}
	}
	p.Options = append(p.Options[:found], p.Options[found+1:]...)
	p.OptionMetaJSON = deletePollOptionMeta(p.OptionMetaJSON, optionIndex)
	// Clean votes for deleted option
	if byUser := m.pollVotes[pollID]; byUser != nil {
		for uid, idxs := range byUser {
			kept := idxs[:0]
			for _, idx := range idxs {
				if idx != optionIndex {
					kept = append(kept, idx)
				}
			}
			if len(kept) == 0 {
				delete(byUser, uid)
			} else {
				byUser[uid] = kept
			}
		}
	}
	if recs := m.pollVoteRecords[pollID]; len(recs) > 0 {
		kept := make([]models.PollVoteRecord, 0, len(recs))
		for _, rec := range recs {
			if rec.OptionIndex != optionIndex {
				kept = append(kept, rec)
			}
		}
		m.pollVoteRecords[pollID] = kept
	}
	return m.computePollLocked(pollID)
}

func (m *MemoryStore) ListPollVotes(_ context.Context, pollID string, optionIndex *int) ([]models.PollVoteRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.polls[pollID]; !ok {
		return nil, ErrNotFound
	}
	recs := m.pollVoteRecords[pollID]
	out := make([]models.PollVoteRecord, 0, len(recs))
	for _, rec := range recs {
		if optionIndex != nil && rec.OptionIndex != *optionIndex {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VotedAt.Before(out[j].VotedAt) })
	return out, nil
}

func (m *MemoryStore) CountActiveRepeatingScheduledMessages(_ context.Context, ownerUID string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cnt := 0
	for _, sm := range m.scheduled {
		if sm.OwnerUID == ownerUID && sm.Status == "pending" && sm.RepeatPeriodSec > 0 {
			cnt++
		}
	}
	return cnt, nil
}

func (m *MemoryStore) RemoveUserChannelReactions(_ context.Context, channelID string, channelType uint8, targetUID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var affected []string
	for msgID, emojiMap := range m.reactions {
		msg := m.messages[msgID]
		if msg == nil || msg.ChannelID != channelID || msg.ChannelType != channelType {
			continue
		}
		changed := false
		for emo, uids := range emojiMap {
			kept := make([]string, 0, len(uids))
			for _, u := range uids {
				if u == targetUID {
					changed = true
					continue
				}
				kept = append(kept, u)
			}
			if len(kept) == 0 {
				delete(emojiMap, emo)
			} else {
				emojiMap[emo] = kept
			}
		}
		if changed {
			affected = append(affected, msgID)
		}
	}
	return affected, nil
}

func (m *MemoryStore) CreateGroupCallMessage(_ context.Context, msg *models.GroupCallMessage) error {
	if msg == nil || strings.TrimSpace(msg.CallID) == "" {
		return errors.New("invalid group call message")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.groupCallMessages == nil {
		m.groupCallMessages = make(map[string][]models.GroupCallMessage)
	}
	if m.nextGroupCallMsgID <= 0 {
		m.nextGroupCallMsgID = 1
	}
	msg.ID = m.nextGroupCallMsgID
	m.nextGroupCallMsgID++
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	}
	if strings.TrimSpace(msg.EntitiesJSON) == "" {
		msg.EntitiesJSON = "[]"
	}
	m.groupCallMessages[msg.CallID] = append(m.groupCallMessages[msg.CallID], *msg)
	return nil
}

func (m *MemoryStore) ListGroupCallMessages(_ context.Context, callID string, limit int) ([]models.GroupCallMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := m.groupCallMessages[callID]
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if len(list) == 0 {
		return []models.GroupCallMessage{}, nil
	}
	start := 0
	if len(list) > limit {
		start = len(list) - limit
	}
	out := make([]models.GroupCallMessage, len(list)-start)
	copy(out, list[start:])
	return out, nil
}

func (m *MemoryStore) DeleteGroupCallMessages(_ context.Context, callID string, ids []int) ([]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delSet := make(map[int]bool, len(ids))
	for _, id := range ids {
		delSet[id] = true
	}
	list := m.groupCallMessages[callID]
	kept := make([]models.GroupCallMessage, 0, len(list))
	deleted := make([]int, 0, len(ids))
	for _, item := range list {
		if delSet[item.ID] {
			deleted = append(deleted, item.ID)
			continue
		}
		kept = append(kept, item)
	}
	m.groupCallMessages[callID] = kept
	return deleted, nil
}

func (m *MemoryStore) GetGroupCallMessageByID(_ context.Context, callID string, id int) (*models.GroupCallMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, item := range m.groupCallMessages[callID] {
		if item.ID == id {
			cp := item
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) CreateAIComposeTone(_ context.Context, tone *models.AIComposeTone) error {
	if tone == nil || strings.TrimSpace(tone.OwnerUID) == "" || strings.TrimSpace(tone.Slug) == "" {
		return errors.New("invalid ai compose tone")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.aiComposeTones == nil {
		m.aiComposeTones = make(map[int64]*models.AIComposeTone)
	}
	if m.aiComposeToneBySlug == nil {
		m.aiComposeToneBySlug = make(map[string]int64)
	}
	if _, exists := m.aiComposeToneBySlug[tone.Slug]; exists {
		return ErrConflict
	}
	if m.nextAIComposeToneID <= 0 {
		m.nextAIComposeToneID = 1
	}
	tone.ID = m.nextAIComposeToneID
	m.nextAIComposeToneID++
	tone.CreatedAt = time.Now().UTC()
	cp := *tone
	m.aiComposeTones[tone.ID] = &cp
	m.aiComposeToneBySlug[tone.Slug] = tone.ID
	return nil
}

func (m *MemoryStore) UpdateAIComposeTone(_ context.Context, tone *models.AIComposeTone) (*models.AIComposeTone, error) {
	if tone == nil || tone.ID <= 0 {
		return nil, ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.aiComposeTones[tone.ID]
	if !ok || cur == nil || (tone.OwnerUID != "" && cur.OwnerUID != tone.OwnerUID) {
		return nil, ErrNotFound
	}
	if strings.TrimSpace(tone.Title) != "" {
		cur.Title = strings.TrimSpace(tone.Title)
	}
	if strings.TrimSpace(tone.Prompt) != "" {
		cur.Prompt = strings.TrimSpace(tone.Prompt)
	}
	cur.EmojiID = tone.EmojiID
	cur.DisplayAuthor = tone.DisplayAuthor
	cp := *cur
	return &cp, nil
}

func (m *MemoryStore) DeleteAIComposeTone(_ context.Context, ownerUID string, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.aiComposeTones[id]
	if !ok || cur == nil || (ownerUID != "" && cur.OwnerUID != ownerUID) {
		return ErrNotFound
	}
	delete(m.aiComposeToneBySlug, cur.Slug)
	delete(m.aiComposeTones, id)
	return nil
}

func (m *MemoryStore) GetAIComposeToneByID(_ context.Context, id int64) (*models.AIComposeTone, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cur, ok := m.aiComposeTones[id]
	if !ok || cur == nil {
		return nil, ErrNotFound
	}
	cp := *cur
	return &cp, nil
}

func (m *MemoryStore) GetAIComposeToneBySlug(_ context.Context, slug string) (*models.AIComposeTone, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.aiComposeToneBySlug[strings.TrimSpace(slug)]
	if !ok {
		return nil, ErrNotFound
	}
	cur, ok := m.aiComposeTones[id]
	if !ok || cur == nil {
		return nil, ErrNotFound
	}
	cp := *cur
	return &cp, nil
}

func (m *MemoryStore) ListAIComposeTones(_ context.Context, ownerUID string) ([]models.AIComposeTone, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.AIComposeTone, 0)
	for _, t := range m.aiComposeTones {
		if t != nil && t.OwnerUID == ownerUID {
			out = append(out, *t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MemoryStore) IncrementAIComposeToneInstalls(_ context.Context, id int64, delta int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.aiComposeTones[id]
	if !ok || cur == nil {
		return ErrNotFound
	}
	cur.InstallsCount += delta
	if cur.InstallsCount < 0 {
		cur.InstallsCount = 0
	}
	return nil
}

func (m *MemoryStore) GetAIUsageDaily(_ context.Context, userUID, dayKey string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.aiUsageDaily[userUID+"|"+dayKey], nil
}

func (m *MemoryStore) IncrementAIUsageDaily(_ context.Context, userUID, dayKey string, limit int) (int, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.aiUsageDaily == nil {
		m.aiUsageDaily = make(map[string]int)
	}
	k := userUID + "|" + dayKey
	cur := m.aiUsageDaily[k]
	if limit > 0 && cur >= limit {
		return cur, false, nil
	}
	cur++
	m.aiUsageDaily[k] = cur
	return cur, true, nil
}

func (m *MemoryStore) UpdateScheduledMessageOptions(_ context.Context, id, senderUID, newPayloadJSON string, newSendAt *time.Time, repeatPeriodSec *int, silent *bool) (*models.ScheduledMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sm, ok := m.scheduled[id]
	if !ok || sm == nil || sm.OwnerUID != senderUID || sm.Status != "pending" {
		return nil, ErrNotFound
	}
	if strings.TrimSpace(newPayloadJSON) != "" {
		sm.PayloadJSON = newPayloadJSON
	}
	if newSendAt != nil && !newSendAt.IsZero() {
		sm.SendAt = *newSendAt
	}
	if repeatPeriodSec != nil {
		sm.RepeatPeriodSec = *repeatPeriodSec
	}
	if silent != nil {
		sm.Silent = *silent
	}
	cp := *sm
	if sm.SentAt != nil {
		t := *sm.SentAt
		cp.SentAt = &t
	}
	return &cp, nil
}

func (m *MemoryStore) SetAIChatStyle(_ context.Context, userUID, peerKey, styleJSON string) error {
	if strings.TrimSpace(userUID) == "" || strings.TrimSpace(peerKey) == "" {
		return errors.New("invalid ai chat style key")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.aiChatStyles == nil {
		m.aiChatStyles = make(map[string]map[string]string)
	}
	trimmed := strings.TrimSpace(styleJSON)
	if trimmed == "" || trimmed == "null" {
		if perUser := m.aiChatStyles[userUID]; perUser != nil {
			delete(perUser, peerKey)
			if len(perUser) == 0 {
				delete(m.aiChatStyles, userUID)
			}
		}
		return nil
	}
	if m.aiChatStyles[userUID] == nil {
		m.aiChatStyles[userUID] = make(map[string]string)
	}
	m.aiChatStyles[userUID][peerKey] = trimmed
	return nil
}

func (m *MemoryStore) GetAIChatStyle(_ context.Context, userUID, peerKey string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.aiChatStyles == nil {
		return "", ErrNotFound
	}
	perUser := m.aiChatStyles[userUID]
	if perUser == nil {
		return "", ErrNotFound
	}
	v, ok := perUser[peerKey]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

// ==================== PostgresStore Round 29 (v4.6.21) Implementations ====================

func (s *PostgresStore) ListGroupWelcomeMessages(ctx context.Context, groupID string) ([]models.GroupWelcomeMessage, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT group_id, msg_seq, payload_json, created_by, updated_at
		FROM group_welcome_messages
		WHERE group_id = $1
		ORDER BY msg_seq ASC
	`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.GroupWelcomeMessage, 0)
	for rows.Next() {
		var wm models.GroupWelcomeMessage
		if err := rows.Scan(&wm.GroupID, &wm.MsgSeq, &wm.PayloadJSON, &wm.CreatedBy, &wm.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, wm)
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpsertGroupWelcomeMessage(ctx context.Context, msg *models.GroupWelcomeMessage) error {
	if msg == nil || strings.TrimSpace(msg.GroupID) == "" || msg.MsgSeq <= 0 {
		return errors.New("invalid welcome message")
	}
	payload := strings.TrimSpace(msg.PayloadJSON)
	if payload == "" {
		payload = "{}"
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO group_welcome_messages (group_id, msg_seq, payload_json, created_by, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (group_id, msg_seq) DO UPDATE
		SET payload_json = EXCLUDED.payload_json,
		    created_by = EXCLUDED.created_by,
		    updated_at = NOW()
		RETURNING updated_at
	`, msg.GroupID, msg.MsgSeq, payload, msg.CreatedBy).Scan(&msg.UpdatedAt)
}

func (s *PostgresStore) DeleteGroupWelcomeMessage(ctx context.Context, groupID string, msgSeq int) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM group_welcome_messages WHERE group_id = $1 AND msg_seq = $2`, groupID, msgSeq)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) DeleteAllGroupWelcomeMessages(ctx context.Context, groupID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM group_welcome_messages WHERE group_id = $1`, groupID)
	return err
}

func (s *PostgresStore) SetGroupAllowMemberEditRank(ctx context.Context, groupID string, allow bool) (*models.Group, error) {
	g, err := s.GetGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	br := map[string]any{}
	if strings.TrimSpace(g.DefaultBannedRightsJSON) != "" {
		_ = json.Unmarshal([]byte(g.DefaultBannedRightsJSON), &br)
	}
	if br == nil {
		br = map[string]any{}
	}
	if allow {
		delete(br, "edit_rank")
	} else {
		br["edit_rank"] = true
	}
	newBR := ""
	if len(br) > 0 {
		if raw, mErr := json.Marshal(br); mErr == nil {
			newBR = string(raw)
		}
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE groups SET allow_member_edit_rank = $2, default_banned_rights_json = $3 WHERE group_id = $1
	`, groupID, allow, newBR)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.GetGroup(ctx, groupID)
}

func (s *PostgresStore) SetGroupMemberRank(ctx context.Context, groupID, uid, rank string) error {
	trimmed := strings.TrimSpace(rank)
	tag, err := s.pool.Exec(ctx, `
		UPDATE group_members
		SET custom_rank = $3, custom_title = $3
		WHERE group_id = $1 AND user_uid = $2
	`, groupID, uid, trimmed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) GetUser2FAPassword(ctx context.Context, userUID string) (*models.User2FAPassword, error) {
	var pw models.User2FAPassword
	err := s.pool.QueryRow(ctx, `
		SELECT user_uid, salt1, salt2, verifier, hint, enabled, updated_at
		FROM user_2fa_passwords
		WHERE user_uid = $1
	`, userUID).Scan(&pw.UserUID, &pw.Salt1, &pw.Salt2, &pw.Verifier, &pw.Hint, &pw.Enabled, &pw.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &pw, nil
}

func (s *PostgresStore) UpsertUser2FAPassword(ctx context.Context, pw *models.User2FAPassword) error {
	if pw == nil || strings.TrimSpace(pw.UserUID) == "" {
		return errors.New("invalid 2fa password")
	}
	salt1 := pw.Salt1
	if salt1 == nil {
		salt1 = []byte{}
	}
	salt2 := pw.Salt2
	if salt2 == nil {
		salt2 = []byte{}
	}
	verifier := pw.Verifier
	if verifier == nil {
		verifier = []byte{}
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO user_2fa_passwords (user_uid, salt1, salt2, verifier, hint, enabled, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW())
		ON CONFLICT (user_uid) DO UPDATE
		SET salt1 = EXCLUDED.salt1,
		    salt2 = EXCLUDED.salt2,
		    verifier = EXCLUDED.verifier,
		    hint = EXCLUDED.hint,
		    enabled = EXCLUDED.enabled,
		    updated_at = NOW()
		RETURNING updated_at
	`, pw.UserUID, salt1, salt2, verifier, pw.Hint, pw.Enabled).Scan(&pw.UpdatedAt)
}

func (s *PostgresStore) DeleteUser2FAPassword(ctx context.Context, userUID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM user_2fa_passwords WHERE user_uid = $1`, userUID)
	return err
}

func (s *PostgresStore) SetGroupPendingCreator(ctx context.Context, groupID, pendingUID string, pendingAt *time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE groups SET pending_creator_uid = $2, pending_creator_at = $3 WHERE group_id = $1
	`, groupID, strings.TrimSpace(pendingUID), pendingAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) ListDuePendingCreatorGroups(ctx context.Context, cutoff time.Time, limit int) ([]models.Group, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT group_id
		FROM groups
		WHERE pending_creator_uid <> '' AND pending_creator_at IS NOT NULL AND pending_creator_at <= $1
		ORDER BY pending_creator_at ASC
		LIMIT $2
	`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var gid string
		if err := rows.Scan(&gid); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, gid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out := make([]models.Group, 0, len(ids))
	for _, gid := range ids {
		if g, err := s.GetGroup(ctx, gid); err == nil && g != nil {
			out = append(out, *g)
		}
	}
	return out, nil
}

func (s *PostgresStore) ClearGroupPendingCreator(ctx context.Context, groupID string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE groups SET pending_creator_uid = '', pending_creator_at = NULL WHERE group_id = $1
	`, groupID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) AddPollOption(ctx context.Context, pollID string, opt models.PollOption, maxOptions int) (*models.Poll, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var isClosed bool
	var closeDate *time.Time
	var optMetaJSON string
	if err := tx.QueryRow(ctx, `SELECT is_closed, close_date, COALESCE(option_meta_json, '{}') FROM polls WHERE poll_id = $1 FOR UPDATE`, pollID).Scan(&isClosed, &closeDate, &optMetaJSON); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if isClosed || (closeDate != nil && !closeDate.IsZero() && time.Now().After(*closeDate)) {
		return nil, ErrPollClosed
	}
	var count, maxIdx int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*), COALESCE(MAX(option_index), -1) FROM poll_options WHERE poll_id = $1`, pollID).Scan(&count, &maxIdx); err != nil {
		return nil, err
	}
	if maxOptions > 0 && count >= maxOptions {
		return nil, fmt.Errorf("poll options limit reached (%d)", maxOptions)
	}
	nextIdx := maxIdx + 1
	now := time.Now().UTC()
	if opt.AddedAt == nil {
		opt.AddedAt = &now
	}
	if _, err := tx.Exec(ctx, `INSERT INTO poll_options (poll_id, option_index, option_text) VALUES ($1, $2, $3)`, pollID, nextIdx, opt.Text); err != nil {
		return nil, err
	}
	newMeta := mergePollOptionMeta(optMetaJSON, nextIdx, opt)
	if _, err := tx.Exec(ctx, `UPDATE polls SET option_meta_json = $2 WHERE poll_id = $1`, pollID, newMeta); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetPoll(ctx, pollID)
}

func (s *PostgresStore) DeletePollOption(ctx context.Context, pollID string, optionIndex int) (*models.Poll, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var isClosed, isQuiz bool
	var closeDate *time.Time
	var optMetaJSON, correctAnsRaw string
	var correctOpt int
	if err := tx.QueryRow(ctx, `SELECT is_closed, close_date, COALESCE(is_quiz, FALSE), COALESCE(correct_option, -1), COALESCE(correct_answers::text, '[]'), COALESCE(option_meta_json, '{}') FROM polls WHERE poll_id = $1 FOR UPDATE`, pollID).Scan(&isClosed, &closeDate, &isQuiz, &correctOpt, &correctAnsRaw, &optMetaJSON); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if isClosed || (closeDate != nil && !closeDate.IsZero() && time.Now().After(*closeDate)) {
		return nil, ErrPollClosed
	}
	if isQuiz {
		if correctOpt == optionIndex {
			return nil, ErrPollCorrectOptionProtected
		}
		var correctAns []int
		_ = json.Unmarshal([]byte(correctAnsRaw), &correctAns)
		for _, ca := range correctAns {
			if ca == optionIndex {
				return nil, ErrPollCorrectOptionProtected
			}
		}
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM poll_options WHERE poll_id = $1`, pollID).Scan(&count); err != nil {
		return nil, err
	}
	if count <= 2 {
		return nil, errors.New("poll must retain at least 2 options")
	}
	tag, err := tx.Exec(ctx, `DELETE FROM poll_options WHERE poll_id = $1 AND option_index = $2`, pollID, optionIndex)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	if _, err := tx.Exec(ctx, `DELETE FROM poll_votes WHERE poll_id = $1 AND option_index = $2`, pollID, optionIndex); err != nil {
		return nil, err
	}
	newMeta := deletePollOptionMeta(optMetaJSON, optionIndex)
	if _, err := tx.Exec(ctx, `UPDATE polls SET option_meta_json = $2 WHERE poll_id = $1`, pollID, newMeta); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetPoll(ctx, pollID)
}

func (s *PostgresStore) ListPollVotes(ctx context.Context, pollID string, optionIndex *int) ([]models.PollVoteRecord, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM polls WHERE poll_id = $1)`, pollID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	var (
		rows pgx.Rows
		err  error
	)
	if optionIndex != nil {
		rows, err = s.pool.Query(ctx, `
			SELECT poll_id, user_uid, option_index, COALESCE(voted_at, NOW())
			FROM poll_votes
			WHERE poll_id = $1 AND option_index = $2
			ORDER BY voted_at ASC
		`, pollID, *optionIndex)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT poll_id, user_uid, option_index, COALESCE(voted_at, NOW())
			FROM poll_votes
			WHERE poll_id = $1
			ORDER BY voted_at ASC
		`, pollID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.PollVoteRecord, 0)
	for rows.Next() {
		var rec models.PollVoteRecord
		if err := rows.Scan(&rec.PollID, &rec.UserUID, &rec.OptionIndex, &rec.VotedAt); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CountActiveRepeatingScheduledMessages(ctx context.Context, ownerUID string) (int, error) {
	var cnt int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM scheduled_messages
		WHERE owner_uid = $1 AND status = 'pending' AND COALESCE(repeat_period_sec, 0) > 0
	`, ownerUID).Scan(&cnt)
	return cnt, err
}

func (s *PostgresStore) RemoveUserChannelReactions(ctx context.Context, channelID string, channelType uint8, targetUID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		DELETE FROM message_reactions r
		USING message_audit_logs a
		WHERE r.message_id = a.message_id
		  AND a.channel_id = $1
		  AND a.channel_type = $2
		  AND r.user_uid = $3
		RETURNING r.message_id
	`, channelID, channelType, targetUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	var affected []string
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			return nil, err
		}
		if !seen[mid] {
			seen[mid] = true
			affected = append(affected, mid)
		}
	}
	return affected, rows.Err()
}

func (s *PostgresStore) CreateGroupCallMessage(ctx context.Context, msg *models.GroupCallMessage) error {
	if msg == nil || strings.TrimSpace(msg.CallID) == "" {
		return errors.New("invalid group call message")
	}
	ent := strings.TrimSpace(msg.EntitiesJSON)
	if ent == "" {
		ent = "[]"
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO group_call_messages (call_id, group_id, from_uid, from_admin, message_text, entities_json)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id, created_at
	`, msg.CallID, msg.GroupID, msg.FromUID, msg.FromAdmin, msg.MessageText, ent).Scan(&msg.ID, &msg.CreatedAt)
}

func (s *PostgresStore) ListGroupCallMessages(ctx context.Context, callID string, limit int) ([]models.GroupCallMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, call_id, group_id, from_uid, from_admin, message_text, entities_json, created_at
		FROM group_call_messages
		WHERE call_id = $1
		ORDER BY id DESC
		LIMIT $2
	`, callID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.GroupCallMessage, 0)
	for rows.Next() {
		var m models.GroupCallMessage
		if err := rows.Scan(&m.ID, &m.CallID, &m.GroupID, &m.FromUID, &m.FromAdmin, &m.MessageText, &m.EntitiesJSON, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

func (s *PostgresStore) DeleteGroupCallMessages(ctx context.Context, callID string, ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ids32 := make([]int32, 0, len(ids))
	for _, id := range ids {
		ids32 = append(ids32, int32(id))
	}
	rows, err := s.pool.Query(ctx, `
		DELETE FROM group_call_messages
		WHERE call_id = $1 AND id = ANY($2)
		RETURNING id
	`, callID, ids32)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deleted []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted = append(deleted, id)
	}
	return deleted, rows.Err()
}

func (s *PostgresStore) GetGroupCallMessageByID(ctx context.Context, callID string, id int) (*models.GroupCallMessage, error) {
	var m models.GroupCallMessage
	err := s.pool.QueryRow(ctx, `
		SELECT id, call_id, group_id, from_uid, from_admin, message_text, entities_json, created_at
		FROM group_call_messages
		WHERE call_id = $1 AND id = $2
	`, callID, id).Scan(&m.ID, &m.CallID, &m.GroupID, &m.FromUID, &m.FromAdmin, &m.MessageText, &m.EntitiesJSON, &m.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (s *PostgresStore) CreateAIComposeTone(ctx context.Context, tone *models.AIComposeTone) error {
	if tone == nil || strings.TrimSpace(tone.OwnerUID) == "" || strings.TrimSpace(tone.Slug) == "" {
		return errors.New("invalid ai compose tone")
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO ai_compose_tones (owner_uid, slug, title, prompt, emoji_id, display_author, installs_count)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, created_at
	`, tone.OwnerUID, tone.Slug, tone.Title, tone.Prompt, tone.EmojiID, tone.DisplayAuthor, tone.InstallsCount).Scan(&tone.ID, &tone.CreatedAt)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func (s *PostgresStore) UpdateAIComposeTone(ctx context.Context, tone *models.AIComposeTone) (*models.AIComposeTone, error) {
	if tone == nil || tone.ID <= 0 {
		return nil, ErrNotFound
	}
	var out models.AIComposeTone
	err := s.pool.QueryRow(ctx, `
		UPDATE ai_compose_tones
		SET title = CASE WHEN $3 <> '' THEN $3 ELSE title END,
		    prompt = CASE WHEN $4 <> '' THEN $4 ELSE prompt END,
		    emoji_id = $5,
		    display_author = $6
		WHERE id = $1 AND ($2 = '' OR owner_uid = $2)
		RETURNING id, owner_uid, slug, title, prompt, emoji_id, display_author, installs_count, created_at
	`, tone.ID, tone.OwnerUID, strings.TrimSpace(tone.Title), strings.TrimSpace(tone.Prompt), tone.EmojiID, tone.DisplayAuthor).Scan(
		&out.ID, &out.OwnerUID, &out.Slug, &out.Title, &out.Prompt, &out.EmojiID, &out.DisplayAuthor, &out.InstallsCount, &out.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PostgresStore) DeleteAIComposeTone(ctx context.Context, ownerUID string, id int64) error {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM ai_compose_tones WHERE id = $1 AND ($2 = '' OR owner_uid = $2)
	`, id, ownerUID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) GetAIComposeToneByID(ctx context.Context, id int64) (*models.AIComposeTone, error) {
	var out models.AIComposeTone
	err := s.pool.QueryRow(ctx, `
		SELECT id, owner_uid, slug, title, prompt, emoji_id, display_author, installs_count, created_at
		FROM ai_compose_tones WHERE id = $1
	`, id).Scan(&out.ID, &out.OwnerUID, &out.Slug, &out.Title, &out.Prompt, &out.EmojiID, &out.DisplayAuthor, &out.InstallsCount, &out.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PostgresStore) GetAIComposeToneBySlug(ctx context.Context, slug string) (*models.AIComposeTone, error) {
	var out models.AIComposeTone
	err := s.pool.QueryRow(ctx, `
		SELECT id, owner_uid, slug, title, prompt, emoji_id, display_author, installs_count, created_at
		FROM ai_compose_tones WHERE slug = $1
	`, strings.TrimSpace(slug)).Scan(&out.ID, &out.OwnerUID, &out.Slug, &out.Title, &out.Prompt, &out.EmojiID, &out.DisplayAuthor, &out.InstallsCount, &out.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PostgresStore) ListAIComposeTones(ctx context.Context, ownerUID string) ([]models.AIComposeTone, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, owner_uid, slug, title, prompt, emoji_id, display_author, installs_count, created_at
		FROM ai_compose_tones
		WHERE owner_uid = $1
		ORDER BY id ASC
	`, ownerUID)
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

func (s *PostgresStore) IncrementAIComposeToneInstalls(ctx context.Context, id int64, delta int) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE ai_compose_tones
		SET installs_count = GREATEST(0, installs_count + $2)
		WHERE id = $1
	`, id, delta)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) GetAIUsageDaily(ctx context.Context, userUID, dayKey string) (int, error) {
	var cnt int
	err := s.pool.QueryRow(ctx, `
		SELECT count FROM ai_usage_daily WHERE user_uid = $1 AND day_key = $2
	`, userUID, dayKey).Scan(&cnt)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return cnt, err
}

func (s *PostgresStore) IncrementAIUsageDaily(ctx context.Context, userUID, dayKey string, limit int) (int, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO ai_usage_daily (user_uid, day_key, count)
		VALUES ($1, $2, 0)
		ON CONFLICT (user_uid, day_key) DO NOTHING
	`, userUID, dayKey); err != nil {
		return 0, false, err
	}
	var cur int
	if err := tx.QueryRow(ctx, `
		SELECT count FROM ai_usage_daily WHERE user_uid = $1 AND day_key = $2 FOR UPDATE
	`, userUID, dayKey).Scan(&cur); err != nil {
		return 0, false, err
	}
	if limit > 0 && cur >= limit {
		_ = tx.Commit(ctx)
		return cur, false, nil
	}
	cur++
	if _, err := tx.Exec(ctx, `
		UPDATE ai_usage_daily SET count = $3 WHERE user_uid = $1 AND day_key = $2
	`, userUID, dayKey, cur); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, err
	}
	return cur, true, nil
}

func (s *PostgresStore) UpdateScheduledMessageOptions(ctx context.Context, id, senderUID, newPayloadJSON string, newSendAt *time.Time, repeatPeriodSec *int, silent *bool) (*models.ScheduledMessage, error) {
	var sendAtParam any
	if newSendAt != nil && !newSendAt.IsZero() {
		sendAtParam = *newSendAt
	}
	var repeatParam any
	if repeatPeriodSec != nil {
		repeatParam = *repeatPeriodSec
	}
	var silentParam any
	if silent != nil {
		silentParam = *silent
	}
	var sm models.ScheduledMessage
	err := s.pool.QueryRow(ctx, `
		UPDATE scheduled_messages
		SET payload_json = CASE WHEN $3 <> '' THEN $3 ELSE payload_json END,
		    send_at = COALESCE($4, send_at),
		    repeat_period_sec = COALESCE($5, repeat_period_sec),
		    silent = COALESCE($6, silent)
		WHERE id = $1 AND owner_uid = $2 AND status = 'pending'
		RETURNING id, owner_uid, channel_id, channel_type, payload_json, send_at,
		          COALESCE(repeat_period_sec, 0), COALESCE(silent, FALSE),
		          status, error_message, created_at, sent_at
	`, id, senderUID, strings.TrimSpace(newPayloadJSON), sendAtParam, repeatParam, silentParam).Scan(
		&sm.ID, &sm.OwnerUID, &sm.ChannelID, &sm.ChannelType, &sm.PayloadJSON, &sm.SendAt,
		&sm.RepeatPeriodSec, &sm.Silent, &sm.Status, &sm.ErrorMessage, &sm.CreatedAt, &sm.SentAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sm, nil
}

func (s *PostgresStore) SetAIChatStyle(ctx context.Context, userUID, peerKey, styleJSON string) error {
	if strings.TrimSpace(userUID) == "" || strings.TrimSpace(peerKey) == "" {
		return errors.New("invalid ai chat style key")
	}
	trimmed := strings.TrimSpace(styleJSON)
	if trimmed == "" || trimmed == "null" {
		_, err := s.pool.Exec(ctx, `DELETE FROM ai_chat_styles WHERE user_uid = $1 AND peer_key = $2`, userUID, peerKey)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO ai_chat_styles (user_uid, peer_key, style_json, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (user_uid, peer_key) DO UPDATE
		SET style_json = EXCLUDED.style_json, updated_at = NOW()
	`, userUID, peerKey, trimmed)
	return err
}

func (s *PostgresStore) GetAIChatStyle(ctx context.Context, userUID, peerKey string) (string, error) {
	var styleJSON string
	err := s.pool.QueryRow(ctx, `
		SELECT style_json FROM ai_chat_styles WHERE user_uid = $1 AND peer_key = $2
	`, userUID, peerKey).Scan(&styleJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return styleJSON, err
}

