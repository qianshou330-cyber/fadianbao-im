package models

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Round 29 (v4.6.21) protocol limits, quotas, and domain models.
const (
	MaxWelcomeMessagesPerGroup      = 5
	MaxMemberRankRunes              = 16
	MaxActiveRepeatSchedulesPerUser = 20
	DefaultAIDailyLimit             = 30
	MinAIDailyLimit                 = 1
	MaxAIDailyLimit                 = 5000
	DefaultAIRPMLimit               = 5
	MinAIRPMLimit                   = 1
	MaxAIRPMLimit                   = 300
	MaxAIComposeTonesPerUser        = 20
	MaxAIComposeToneTitleRunes      = 32
	MaxAIComposeTonePromptRunes     = 512
	AIComposeToneExamplesNum        = 3
	PendingCreatorGracePeriod       = 7 * 24 * time.Hour
)

// AllowedRepeatPeriodSec returns true if sec is 0 (non-repeating) or one of the standard
// >= 24h repeat intervals (daily, weekly, biweekly, monthly, yearly).
func IsAllowedRepeatPeriod(sec int) bool {
	switch sec {
	case 0, 86400, 604800, 1209600, 2592000, 31536000:
		return true
	default:
		return false
	}
}

func EffectiveAIFallbackToTranslate(s SystemSettings) bool {
	if s.AIFallbackToTranslate == nil {
		return true
	}
	return *s.AIFallbackToTranslate
}

func ClampAIDailyLimit(v int) int {
	if v <= 0 {
		return DefaultAIDailyLimit
	}
	if v < MinAIDailyLimit {
		return MinAIDailyLimit
	}
	if v > MaxAIDailyLimit {
		return MaxAIDailyLimit
	}
	return v
}

func ClampAIRPMLimit(v int) int {
	if v <= 0 {
		return DefaultAIRPMLimit
	}
	if v < MinAIRPMLimit {
		return MinAIRPMLimit
	}
	if v > MaxAIRPMLimit {
		return MaxAIRPMLimit
	}
	return v
}

func EffectiveAIDailyLimit(s SystemSettings) int {
	return ClampAIDailyLimit(s.AIDailyLimit)
}

func EffectiveAIRPMLimit(s SystemSettings) int {
	return ClampAIRPMLimit(s.AIRPMLimit)
}

// ResolveEffectiveAIConfig resolves the active OpenAI-compatible AI endpoint configuration.
// Returns usedFallback=true when ai_api_url/key are empty and ai_fallback_to_translate=true
// cleanly falls back to translate_api_url/key/model.
func ResolveEffectiveAIConfig(s SystemSettings) (apiURL, apiKey, model string, usedFallback bool) {
	aiURL := strings.TrimSpace(s.AIAPIURL)
	aiKey := strings.TrimSpace(s.AIAPIKey)
	aiModel := strings.TrimSpace(s.AIModel)
	if aiURL != "" && aiKey != "" {
		return aiURL, aiKey, aiModel, false
	}
	if aiURL == "" && EffectiveAIFallbackToTranslate(s) {
		trURL := strings.TrimSpace(s.TranslateAPIURL)
		trKey := strings.TrimSpace(s.TranslateAPIKey)
		trModel := strings.TrimSpace(s.TranslateModel)
		if trURL != "" && trKey != "" {
			if aiModel != "" {
				trModel = aiModel
			}
			return trURL, trKey, trModel, true
		}
	}
	return "", "", "", false
}

// HasEffectiveAIConfig returns true when a valid private AI model endpoint+key is configured
// either directly or via ai_fallback_to_translate.
func HasEffectiveAIConfig(s SystemSettings) bool {
	u, k, _, _ := ResolveEffectiveAIConfig(s)
	return u != "" && k != ""
}

// GroupWelcomeMessage represents one item (seq 1..5) in a group's new-member welcome pack.
type GroupWelcomeMessage struct {
	GroupID     string    `json:"group_id"`
	MsgSeq      int       `json:"msg_seq"`
	PayloadJSON string    `json:"payload_json"`
	CreatedBy   string    `json:"created_by"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PollVoteRecord holds an individual user's vote option index with real persisted timestamp.
type PollVoteRecord struct {
	PollID      string    `json:"poll_id"`
	UserUID     string    `json:"user_uid"`
	OptionIndex int       `json:"option_index"`
	VotedAt     time.Time `json:"voted_at"`
}

// User2FAPassword persists per-user Telegram SRP 2FA verifier and salts.
type User2FAPassword struct {
	UserUID   string    `json:"user_uid"`
	Salt1     []byte    `json:"-"`
	Salt2     []byte    `json:"-"`
	Verifier  []byte    `json:"-"`
	Hint      string    `json:"hint"`
	Enabled   bool      `json:"enabled"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AIComposeTone stores a user-defined private AI writing tone/style.
type AIComposeTone struct {
	ID            int64     `json:"id"`
	OwnerUID      string    `json:"owner_uid"`
	Slug          string    `json:"slug"`
	Title         string    `json:"title"`
	Prompt        string    `json:"prompt"`
	EmojiID       int64     `json:"emoji_id"`
	DisplayAuthor bool      `json:"display_author"`
	InstallsCount int       `json:"installs_count"`
	CreatedAt     time.Time `json:"created_at"`
}

// GroupCallMessage represents a live comment/reaction sent inside a group voice/video call.
type GroupCallMessage struct {
	ID           int       `json:"id"`
	CallID       string    `json:"call_id"`
	GroupID      string    `json:"group_id"`
	FromUID      string    `json:"from_uid"`
	FromAdmin    bool      `json:"from_admin"`
	MessageText  string    `json:"message_text"`
	EntitiesJSON string    `json:"entities_json"`
	CreatedAt    time.Time `json:"created_at"`
}

// SanitizePollForViewer returns a deep copy of p safe to return over REST or WS for viewerUID/viewerRole:
// - Never exposes UserVotes or VoteRecords.
// - Always strips VoterUIDs on anonymous polls and while HideResultsUntilClose is active for non-creators.
// - Zeroes VoteCount and TotalVoters when HideResultsUntilClose is active for non-creators before close.
// - Populates MyVotes and per-option IsChosen for viewerUID so voters can always see their own selection.
func SanitizePollForViewer(p *Poll, viewerUID, viewerRole string) *Poll {
	if p == nil {
		return nil
	}
	cp := *p
	cp.UserVotes = nil
	cp.VoteRecords = nil
	cp.MyVotes = nil
	if len(p.CorrectAnswers) > 0 {
		cp.CorrectAnswers = append([]int(nil), p.CorrectAnswers...)
	}
	if p.CloseDate != nil {
		cd := *p.CloseDate
		cp.CloseDate = &cd
	}

	isClosed := cp.IsClosed || (cp.CloseDate != nil && !cp.CloseDate.IsZero() && !time.Now().Before(*cp.CloseDate))
	canSeeResults := !cp.HideResultsUntilClose || isClosed || (viewerUID != "" && (cp.CreatorUID == viewerUID || IsAdminRole(viewerRole)))

	myVotesMap := make(map[int]bool)
	if viewerUID != "" && p.UserVotes != nil {
		if idxs := p.UserVotes[viewerUID]; len(idxs) > 0 {
			cp.MyVotes = append([]int(nil), idxs...)
			for _, idx := range idxs {
				myVotesMap[idx] = true
			}
		}
	}

	cp.Options = make([]PollOption, len(p.Options))
	for i, opt := range p.Options {
		o := opt
		if opt.AddedAt != nil {
			at := *opt.AddedAt
			o.AddedAt = &at
		}
		o.IsChosen = myVotesMap[o.Index]
		if cp.IsAnonymous || !canSeeResults {
			o.VoterUIDs = []string{}
		} else if len(opt.VoterUIDs) > 0 {
			o.VoterUIDs = append([]string(nil), opt.VoterUIDs...)
		} else {
			o.VoterUIDs = []string{}
		}
		if !canSeeResults {
			o.VoteCount = 0
		}
		cp.Options[i] = o
	}
	if !canSeeResults {
		cp.TotalVoters = 0
		if cp.IsQuiz {
			cp.Solution = ""
			cp.CorrectOption = -1
			cp.CorrectAnswers = nil
		}
	}
	return &cp
}

// ClonePollForDelivery returns a fresh, open Poll copy cloned from src and bound to newMsgID
// and channelID/channelType with 0 votes, IsClosed=false, all Round 29 super-poll fields &
// remapped option metadata preserved (ensuring PostgresStore <-> MemoryStore 1:1 parity even
// after option deletions or inline scheduled polls), quiz answers remapped across index shifts,
// and CloseDate recomputed relative to delivery time `now` when ClosePeriod > 0.
func ClonePollForDelivery(
	src *Poll,
	newPollID, newMsgID, channelID string,
	channelType uint8,
	creatorUID string,
	now time.Time,
) *Poll {
	if src == nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	closePeriod := src.ClosePeriod
	if closePeriod < 0 {
		closePeriod = 0
	} else if closePeriod > 31536000 {
		closePeriod = 31536000
	}
	allowMultiple := src.AllowMultiple && !src.IsQuiz

	var oldMeta map[string]map[string]any
	if trimmedMeta := strings.TrimSpace(src.OptionMetaJSON); trimmedMeta != "" && trimmedMeta != "{}" && trimmedMeta != "null" {
		_ = json.Unmarshal([]byte(trimmedMeta), &oldMeta)
	}

	// Detect whether caller supplied strictly distinct non-negative explicit indices
	// (e.g. [0, 2, 3] after DeletePollOption) vs zero-initialized literals or mixed/duplicate/negative indices.
	hasNonZeroIndex := false
	allValidDistinct := true
	seenIdx := make(map[int]struct{}, len(src.Options))
	for _, o := range src.Options {
		if o.Index < 0 {
			allValidDistinct = false
			break
		}
		if _, dup := seenIdx[o.Index]; dup {
			allValidDistinct = false
			break
		}
		seenIdx[o.Index] = struct{}{}
		if o.Index != 0 {
			hasNonZeroIndex = true
		}
	}
	useExplicitIndex := hasNonZeroIndex && allValidDistinct

	oldToNew := make(map[int]int, len(src.Options))
	clonedOpts := make([]PollOption, len(src.Options))
	newMeta := make(map[string]map[string]any)

	for idx, o := range src.Options {
		oldIdx := idx
		if useExplicitIndex {
			oldIdx = o.Index
		}
		oldToNew[oldIdx] = idx
		var addedAtCopy *time.Time
		if o.AddedAt != nil {
			t := *o.AddedAt
			addedAtCopy = &t
		}
		clonedOpt := PollOption{
			Index:        idx,
			Text:         o.Text,
			EntitiesJSON: o.EntitiesJSON,
			VoterUIDs:    []string{},
			VoteCount:    0,
			IsChosen:     false,
			AddedBy:      o.AddedBy,
			AddedAt:      addedAtCopy,
			MediaJSON:    o.MediaJSON,
			LinkURL:      o.LinkURL,
		}

		var entry map[string]any
		if oldMeta != nil {
			if prev := oldMeta[strconv.Itoa(oldIdx)]; len(prev) > 0 {
				entry = make(map[string]any, len(prev)+5)
				for k, v := range prev {
					entry[k] = v
				}
				if clonedOpt.AddedBy == "" {
					if s, ok := entry["added_by"].(string); ok && s != "" {
						clonedOpt.AddedBy = s
					}
				}
				if clonedOpt.AddedAt == nil {
					if s, ok := entry["added_at"].(string); ok && s != "" {
						if parsedT, pErr := time.Parse(time.RFC3339Nano, s); pErr == nil {
							clonedOpt.AddedAt = &parsedT
						}
					}
				}
				if clonedOpt.MediaJSON == "" {
					if s, ok := entry["media_json"].(string); ok && s != "" {
						clonedOpt.MediaJSON = s
					}
				}
				if clonedOpt.LinkURL == "" {
					if s, ok := entry["link_url"].(string); ok && s != "" {
						clonedOpt.LinkURL = s
					}
				}
				if clonedOpt.EntitiesJSON == "" {
					if s, ok := entry["entities_json"].(string); ok && s != "" {
						clonedOpt.EntitiesJSON = s
					}
				}
			}
		}
		if clonedOpt.AddedBy != "" || clonedOpt.AddedAt != nil || clonedOpt.MediaJSON != "" || clonedOpt.LinkURL != "" || clonedOpt.EntitiesJSON != "" {
			if entry == nil {
				entry = make(map[string]any, 5)
			}
			if clonedOpt.AddedBy != "" {
				entry["added_by"] = clonedOpt.AddedBy
			}
			if clonedOpt.AddedAt != nil {
				entry["added_at"] = clonedOpt.AddedAt
			}
			if clonedOpt.MediaJSON != "" {
				entry["media_json"] = clonedOpt.MediaJSON
			}
			if clonedOpt.LinkURL != "" {
				entry["link_url"] = clonedOpt.LinkURL
			}
			if clonedOpt.EntitiesJSON != "" {
				entry["entities_json"] = clonedOpt.EntitiesJSON
			}
		}
		if len(entry) > 0 {
			newMeta[strconv.Itoa(idx)] = entry
		}
		clonedOpts[idx] = clonedOpt
	}

	rebuiltOptionMetaJSON := "{}"
	if len(newMeta) > 0 {
		if b, err := json.Marshal(newMeta); err == nil {
			rebuiltOptionMetaJSON = string(b)
		}
	}

	var closeDate *time.Time
	if closePeriod > 0 {
		cd := now.Add(time.Duration(closePeriod) * time.Second)
		closeDate = &cd
	} else if src.CloseDate != nil && !src.CloseDate.IsZero() {
		cd := src.CloseDate.UTC()
		closeDate = &cd
	}

	correctOption := -1
	var correctAnswers []int
	if src.IsQuiz {
		seen := make(map[int]struct{}, len(src.CorrectAnswers)+1)
		if src.CorrectOption >= 0 {
			if mapped, ok := oldToNew[src.CorrectOption]; ok {
				correctOption = mapped
			}
		}
		for _, ca := range src.CorrectAnswers {
			if mapped, ok := oldToNew[ca]; ok {
				if _, dup := seen[mapped]; !dup {
					seen[mapped] = struct{}{}
					correctAnswers = append(correctAnswers, mapped)
				}
			}
		}
		if correctOption >= 0 {
			if _, dup := seen[correctOption]; !dup {
				correctAnswers = append([]int{correctOption}, correctAnswers...)
			}
		} else if len(correctAnswers) > 0 {
			correctOption = correctAnswers[0]
		}
	}

	return &Poll{
		PollID:                newPollID,
		MessageID:             newMsgID,
		ChannelID:             channelID,
		ChannelType:           channelType,
		CreatorUID:            creatorUID,
		Question:              src.Question,
		Description:           src.Description,
		AllowMultiple:         allowMultiple,
		IsAnonymous:           src.IsAnonymous,
		IsClosed:              false,
		IsQuiz:                src.IsQuiz,
		OpenAnswers:           src.OpenAnswers,
		ShuffleAnswers:        src.ShuffleAnswers,
		RevotingDisabled:      src.RevotingDisabled,
		HideResultsUntilClose: src.HideResultsUntilClose,
		OptionMetaJSON:        rebuiltOptionMetaJSON,
		CorrectOption:         correctOption,
		CorrectAnswers:        correctAnswers,
		Solution:              src.Solution,
		ClosePeriod:           closePeriod,
		CloseDate:             closeDate,
		Options:               clonedOpts,
		TotalVoters:           0,
		CreatedAt:             now,
	}
}


