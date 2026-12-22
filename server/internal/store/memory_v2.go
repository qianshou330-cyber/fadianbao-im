package store

import (
	"context"
	"fmt"
	"sort"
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
	cp := *poll
	cp.Options = append([]models.PollOption(nil), poll.Options...)
	cp.CorrectAnswers = append([]int(nil), poll.CorrectAnswers...)
	m.polls[poll.PollID] = &cp
	m.pollVotes[poll.PollID] = make(map[string][]int)
	return nil
}

func (m *MemoryStore) computePollLocked(pollID string) (*models.Poll, error) {
	orig, ok := m.polls[pollID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *orig
	if cp.IsQuiz && cp.CorrectOption >= 0 && len(cp.CorrectAnswers) == 0 {
		cp.CorrectAnswers = []int{cp.CorrectOption}
	} else {
		cp.CorrectAnswers = append([]int(nil), orig.CorrectAnswers...)
	}
	cp.Options = make([]models.PollOption, len(orig.Options))
	for i, opt := range orig.Options {
		cp.Options[i] = models.PollOption{
			Index:     opt.Index,
			Text:      opt.Text,
			VoterUIDs: []string{},
			VoteCount: 0,
		}
	}
	votesByUser := m.pollVotes[pollID]
	cp.TotalVoters = len(votesByUser)
	cp.UserVotes = make(map[string][]int, len(votesByUser))
	for uid, indices := range votesByUser {
		cp.UserVotes[uid] = append([]int(nil), indices...)
		for _, idx := range indices {
			if idx >= 0 && idx < len(cp.Options) {
				cp.Options[idx].VoteCount++
				if !cp.IsAnonymous {
					cp.Options[idx].VoterUIDs = append(cp.Options[idx].VoterUIDs, uid)
				}
			}
		}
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
	if p.IsQuiz && len(m.pollVotes[pollID][userUID]) > 0 {
		out, _ := m.computePollLocked(pollID)
		return out, ErrPollRevoteNotAllowed
	}
	if len(optionIndices) == 0 {
		delete(m.pollVotes[pollID], userUID)
	} else {
		clean := make([]int, 0, len(optionIndices))
		for _, idx := range optionIndices {
			if idx >= 0 && idx < len(p.Options) {
				clean = append(clean, idx)
				if !p.AllowMultiple {
					break
				}
			}
		}
		m.pollVotes[pollID][userUID] = clean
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
