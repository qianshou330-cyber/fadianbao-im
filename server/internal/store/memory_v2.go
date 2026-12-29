package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"
)

func pinKey(chID string, chType uint8) string {
	return fmt.Sprintf("%d:%s", chType, chID)
}

func (m *MemoryStore) SetPinnedMessage(_ context.Context, pin *models.PinnedMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	pin.PinnedAt = time.Now()
	cp := *pin
	m.pinned[pinKey(pin.ChannelID, pin.ChannelType)] = &cp
	return nil
}

func (m *MemoryStore) ClearPinnedMessage(_ context.Context, channelID string, channelType uint8) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pinned, pinKey(channelID, channelType))
	return nil
}

func (m *MemoryStore) GetPinnedMessage(_ context.Context, channelID string, channelType uint8) (*models.PinnedMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.pinned[pinKey(channelID, channelType)]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *p
	return &cp, nil
}

func (m *MemoryStore) ToggleReaction(_ context.Context, messageID, userUID, emoji string) (map[string][]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reactions[messageID] == nil {
		m.reactions[messageID] = make(map[string][]string)
	}
	list := m.reactions[messageID][emoji]
	found := -1
	for i, u := range list {
		if u == userUID {
			found = i
			break
		}
	}
	if found >= 0 {
		list = append(list[:found], list[found+1:]...)
		if len(list) == 0 {
			delete(m.reactions[messageID], emoji)
		} else {
			m.reactions[messageID][emoji] = list
		}
	} else {
		m.reactions[messageID][emoji] = append(list, userUID)
	}
	out := make(map[string][]string, len(m.reactions[messageID]))
	for k, v := range m.reactions[messageID] {
		out[k] = append([]string(nil), v...)
	}
	return out, nil
}

func (m *MemoryStore) GetReactions(_ context.Context, messageID string) (map[string][]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string][]string)
	for k, v := range m.reactions[messageID] {
		out[k] = append([]string(nil), v...)
	}
	return out, nil
}

func (m *MemoryStore) CreatePoll(_ context.Context, poll *models.Poll) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	poll.CreatedAt = time.Now()
	for i := range poll.Options {
		poll.Options[i].Index = i
		poll.Options[i].VoterUIDs = []string{}
		poll.Options[i].VoteCount = 0
	}
	if poll.IsQuiz && poll.CorrectOption >= 0 && len(poll.CorrectAnswers) == 0 {
		poll.CorrectAnswers = []int{poll.CorrectOption}
	}
	optMetaJSON := strings.TrimSpace(poll.OptionMetaJSON)
	if optMetaJSON == "" || optMetaJSON == "null" {
		optMetaJSON = "{}"
	}
	for i, opt := range poll.Options {
		if opt.MediaJSON != "" || opt.LinkURL != "" || opt.EntitiesJSON != "" {
			optMetaJSON = mergePollOptionMeta(optMetaJSON, i, opt)
		}
	}
	poll.OptionMetaJSON = optMetaJSON
	cp := *poll
	if poll.CloseDate != nil {
		cd := *poll.CloseDate
		cp.CloseDate = &cd
	}
	cp.Options = make([]models.PollOption, len(poll.Options))
	for i, opt := range poll.Options {
		var addedAt *time.Time
		if opt.AddedAt != nil {
			t := *opt.AddedAt
			addedAt = &t
		}
		cp.Options[i] = opt
		cp.Options[i].AddedAt = addedAt
		cp.Options[i].VoterUIDs = append([]string{}, opt.VoterUIDs...)
	}
	cp.CorrectAnswers = append([]int(nil), poll.CorrectAnswers...)
	m.polls[poll.PollID] = &cp
	m.pollVotes[poll.PollID] = make(map[string][]int)
	if m.pollVoteRecords == nil {
		m.pollVoteRecords = make(map[string][]models.PollVoteRecord)
	}
	m.pollVoteRecords[poll.PollID] = nil
	return nil
}

func (m *MemoryStore) computePollLocked(pollID string) (*models.Poll, error) {
	orig, ok := m.polls[pollID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *orig
	if orig.CloseDate != nil {
		cd := *orig.CloseDate
		cp.CloseDate = &cd
	}
	if cp.IsQuiz && cp.CorrectOption >= 0 && len(cp.CorrectAnswers) == 0 {
		cp.CorrectAnswers = []int{cp.CorrectOption}
	} else {
		cp.CorrectAnswers = append([]int(nil), orig.CorrectAnswers...)
	}
	cp.Options = make([]models.PollOption, len(orig.Options))
	idxToPos := make(map[int]int, len(orig.Options))
	for i, opt := range orig.Options {
		var addedAt *time.Time
		if opt.AddedAt != nil {
			t := *opt.AddedAt
			addedAt = &t
		}
		cp.Options[i] = models.PollOption{
			Index:        opt.Index,
			Text:         opt.Text,
			EntitiesJSON: opt.EntitiesJSON,
			VoterUIDs:    []string{},
			VoteCount:    0,
			AddedBy:      opt.AddedBy,
			AddedAt:      addedAt,
			MediaJSON:    opt.MediaJSON,
			LinkURL:      opt.LinkURL,
		}
		idxToPos[opt.Index] = i
	}
	applyPollOptionMeta(&cp)
	votesByUser := m.pollVotes[pollID]
	cp.UserVotes = make(map[string][]int, len(votesByUser))
	voterCount := 0
	for uid, indices := range votesByUser {
		if len(indices) == 0 {
			continue
		}
		voterCount++
		cp.UserVotes[uid] = append([]int(nil), indices...)
		for _, idx := range indices {
			if pos, ok := idxToPos[idx]; ok {
				cp.Options[pos].VoteCount++
				if !cp.IsAnonymous {
					cp.Options[pos].VoterUIDs = append(cp.Options[pos].VoterUIDs, uid)
				}
			}
		}
	}
	cp.TotalVoters = voterCount
	if !cp.IsAnonymous && m.pollVoteRecords != nil && len(m.pollVoteRecords[pollID]) > 0 {
		cp.VoteRecords = append([]models.PollVoteRecord(nil), m.pollVoteRecords[pollID]...)
	}
	return &cp, nil
}

func (m *MemoryStore) GetPoll(_ context.Context, pollID string) (*models.Poll, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.computePollLocked(pollID)
}

func (m *MemoryStore) VotePoll(_ context.Context, pollID, userUID string, optionIndices []int) (*models.Poll, error) {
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
	if m.pollVotes[pollID] == nil {
		m.pollVotes[pollID] = make(map[string][]int)
	}
	if m.pollVoteRecords == nil {
		m.pollVoteRecords = make(map[string][]models.PollVoteRecord)
	}
	if (p.IsQuiz || p.RevotingDisabled) && len(m.pollVotes[pollID][userUID]) > 0 {
		out, _ := m.computePollLocked(pollID)
		return out, ErrPollRevoteNotAllowed
	}
	validIndices := make(map[int]bool, len(p.Options))
	for _, opt := range p.Options {
		validIndices[opt.Index] = true
	}
	for _, idx := range optionIndices {
		if !validIndices[idx] {
			out, _ := m.computePollLocked(pollID)
			return out, ErrPollOptionInvalid
		}
	}
	// Remove previous vote records for userUID
	kept := make([]models.PollVoteRecord, 0, len(m.pollVoteRecords[pollID]))
	for _, rec := range m.pollVoteRecords[pollID] {
		if rec.UserUID != userUID {
			kept = append(kept, rec)
		}
	}
	if len(optionIndices) == 0 {
		delete(m.pollVotes[pollID], userUID)
		m.pollVoteRecords[pollID] = kept
	} else {
		now := time.Now().UTC()
		seen := make(map[int]bool, len(optionIndices))
		clean := make([]int, 0, len(optionIndices))
		for _, idx := range optionIndices {
			if validIndices[idx] && !seen[idx] {
				seen[idx] = true
				clean = append(clean, idx)
				kept = append(kept, models.PollVoteRecord{
					PollID:      pollID,
					UserUID:     userUID,
					OptionIndex: idx,
					VotedAt:     now,
				})
				if !p.AllowMultiple {
					break
				}
			}
		}
		if len(clean) == 0 {
			delete(m.pollVotes[pollID], userUID)
		} else {
			m.pollVotes[pollID][userUID] = clean
		}
		m.pollVoteRecords[pollID] = kept
	}
	return m.computePollLocked(pollID)
}

func (m *MemoryStore) ClosePoll(_ context.Context, pollID, _ string) (*models.Poll, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.polls[pollID]
	if !ok {
		return nil, ErrNotFound
	}
	p.IsClosed = true
	return m.computePollLocked(pollID)
}

func (m *MemoryStore) CreateScheduledMessage(_ context.Context, sm *models.ScheduledMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sm.CreatedAt = time.Now()
	sm.Status = "pending"
	cp := *sm
	m.scheduled[sm.ID] = &cp
	return nil
}

func (m *MemoryStore) ListScheduledMessages(_ context.Context, ownerUID string) ([]models.ScheduledMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.ScheduledMessage, 0)
	for _, sm := range m.scheduled {
		if sm.OwnerUID == ownerUID && sm.Status == "pending" {
			out = append(out, *sm)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SendAt.Before(out[j].SendAt) })
	return out, nil
}

func (m *MemoryStore) CancelScheduledMessage(_ context.Context, ownerUID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sm, ok := m.scheduled[id]
	if !ok || sm.OwnerUID != ownerUID || sm.Status != "pending" {
		return ErrNotFound
	}
	sm.Status = "cancelled"
	return nil
}

func (m *MemoryStore) ListDueScheduledMessages(_ context.Context, limit int) ([]models.ScheduledMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now()
	out := make([]models.ScheduledMessage, 0)
	for _, sm := range m.scheduled {
		if sm.Status == "pending" && !sm.SendAt.After(now) {
			out = append(out, *sm)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) MarkScheduledMessageResult(_ context.Context, id, status, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sm, ok := m.scheduled[id]
	if !ok {
		return ErrNotFound
	}
	sm.Status = status
	sm.ErrorMessage = errMsg
	if status == "sent" {
		now := time.Now()
		sm.SentAt = &now
	}
	return nil
}

func (m *MemoryStore) UpsertChannelPref(_ context.Context, pref models.ChannelPref) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := fmt.Sprintf("%s:%d:%s", pref.UserUID, pref.ChannelType, pref.ChannelID)
	m.channelPrefs[k] = pref
	return nil
}

func (m *MemoryStore) ListChannelPrefs(_ context.Context, userUID string) ([]models.ChannelPref, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.ChannelPref, 0)
	for _, p := range m.channelPrefs {
		if p.UserUID == userUID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *MemoryStore) UpsertStickerPack(_ context.Context, pack *models.StickerPack) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.stickerPacks[pack.PackID]; ok && existing != nil {
		if existing.OwnerUID != "" && existing.OwnerUID != pack.OwnerUID {
			return ErrForbidden
		}
		if pack.CreatedAt.IsZero() {
			pack.CreatedAt = existing.CreatedAt
		}
	}
	if pack.CreatedAt.IsZero() {
		pack.CreatedAt = time.Now()
	}
	cp := *pack
	cp.Items = append([]models.StickerItem(nil), pack.Items...)
	m.stickerPacks[pack.PackID] = &cp
	return nil
}

func (m *MemoryStore) ListStickerPacks(_ context.Context, userUID string) ([]models.StickerPack, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.StickerPack, 0)
	for _, p := range m.stickerPacks {
		if p.IsPublic || p.OwnerUID == userUID {
			cp := *p
			cp.Items = append([]models.StickerItem(nil), p.Items...)
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) DeleteStickerPack(_ context.Context, ownerUID, packID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.stickerPacks[packID]
	if !ok || (ownerUID != "" && p.OwnerUID != ownerUID) {
		return ErrNotFound
	}
	delete(m.stickerPacks, packID)
	return nil
}
