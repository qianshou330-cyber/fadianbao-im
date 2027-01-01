package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
)

// MemoryStore provides a thread-safe in-memory store for fast unit & handler testing.
type MemoryStore struct {
	mu             sync.RWMutex
	nextID         int64
	users          map[string]*models.User
	invites        map[string]*models.InviteCode
	settings       models.SystemSettings
	friends        map[string]map[string]string
	groups         map[string]*models.Group
	messages       map[string]*models.AuditMessage
	messageOrder   []string
	folders        map[string]*models.Folder
	quickReplies   map[string]*models.QuickReply
	broadcastTasks map[string]*models.BroadcastTask
	mediaFiles     map[string]*models.MediaFile
	releases       []models.AppRelease
	pinned         map[string]*models.PinnedMessage
	reactions      map[string]map[string][]string
	polls          map[string]*models.Poll
	pollVotes      map[string]map[string][]int
	scheduled      map[string]*models.ScheduledMessage
	channelPrefs    map[string]models.ChannelPref
	stickerPacks    map[string]*models.StickerPack
	sessions        map[string]*models.UserSession
	forumTopics     map[string]*models.ForumTopic
	multiPins       map[string][]models.PinnedMessage   // "type:channelID" -> pins
	channelComments map[string][]models.ChannelComment  // postMsgID -> comments
	auditLogs       []models.AdminAuditLog
	snapshotPath    string

	// v3.1.0: O(log N) / O(1) 50K scale indexes & new capability state
	usersByUsername   map[string]string                       // lowercase username -> uid
	usersByPhone      map[string]string                       // phone -> uid
	msgsByChannel     map[string][]*models.AuditMessage       // "type:channelID" -> chronological slice
	userGroups        map[string]map[string]struct{}          // uid -> groupIDs
	groupMemberSet      map[string]map[string]struct{}          // groupID -> memberUIDs
	groupMemberJoinedAt map[string]map[string]time.Time         // groupID -> uid -> joinedAt
	groupMutedMembers   map[string]map[string]bool              // groupID -> uid -> muted
	drafts            map[string]models.UserDraft             // "uid:type:channelID" -> draft
	blocks            map[string]map[string]time.Time         // uid -> targetUID -> blockedAt
	readReceipts      map[string]map[string]time.Time         // messageID -> readerUID -> readAt

	// v3.2.0: O(1) channel read watermarks & SHA-256 media dedup index
	channelReadStates map[string]map[string]models.ChannelReadState // channelKey -> userUID -> state
	mediaBySHA256     map[string]string                             // sha256 -> fileID

	// v3.3.0: Multi-admin, join requests, multi-invites, GIFs/stickers, multi-avatars, reports & attention marks
	groupMemberRoles        map[string]map[string]string                // groupID -> uid -> owner|admin|member
	groupAdminRights        map[string]map[string]map[string]bool       // groupID -> uid -> rights
	groupMemberPromotedBy   map[string]map[string]string                // groupID -> uid -> promoterUID
	groupMemberBannedRights map[string]map[string]string                // groupID -> uid -> JSON
	groupMemberBannedUntil  map[string]map[string]*time.Time            // groupID -> uid -> until
	groupJoinRequests       map[string]map[string]*models.GroupJoinRequest // groupID -> uid -> req
	groupInvites            map[string]*models.GroupInvite              // slug -> invite
	groupInviteUses         map[string][]models.GroupInviteUse          // slug -> uses
	userSavedGIFs           map[string]map[string]models.SavedGIF       // uid -> gifID -> gif
	userStickers            map[string]map[string]models.UserSticker    // uid -> "kind:stickerID" -> sticker
	userProfilePhotos       map[string][]models.UserProfilePhoto        // uid -> photos
	contactNotes            map[string]map[string]string                // uid -> peerUID -> note
	hiddenTopPeers          map[string]map[string]bool                  // uid -> peerUID -> hidden
	moderationReports       map[string]*models.ModerationReport         // reportID -> report
	attentionMentionsAt     map[string]time.Time                        // "uid:type:channelKey" -> readAt
	attentionReactionsAt    map[string]time.Time                        // "uid:type:channelKey" -> readAt

	// v3.4.0: Privacy, notifications, wallpapers, contact photos, saved tags, todos, chatlists, stories, group calls, web push, KV
	userPrivacy        map[string]map[string]models.PrivacyRule          // uid -> key -> rule
	userGlobalPrivacy  map[string]models.GlobalPrivacySettings           // uid -> global privacy
	userNotifications  map[string]models.NotificationSettings            // uid -> notification settings
	userWallpapers     map[string][]models.UserWallpaper                 // uid -> wallpapers
	contactPhotos      map[string]map[string]string                      // uid -> peerUID -> url
	savedReactionTags  map[string]map[string]string                      // uid -> emoji -> title
	todoLists          map[string]*models.TodoList                       // msgID -> todo list
	chatlistInvites    map[string]*models.ChatlistInvite                 // slug -> invite
	stories            map[string]*models.UserStory                      // storyID -> story
	storyViews         map[string]map[string]models.StoryViewer          // storyID -> viewerUID -> viewer
	groupCalls         map[string]*models.GroupCall                      // callID -> call
	groupCallMembers   map[string]map[string]models.GroupCallParticipant // callID -> uid -> participant
	webPushSubs        map[string]*models.WebPushSubscription            // endpoint -> sub
	systemKV           map[string]string                                 // key -> val
	mtprotoAuthKeys    map[int64]*models.MTProtoAuthKey                  // authKeyID -> key
	mtprotoMsgGoToTG   map[string]int                                    // goMsgID -> tgMsgID
	mtprotoMsgTGToGo   map[int]string                                    // tgMsgID -> goMsgID
	mtprotoNextMsgID      int
	mtprotoFileGoToTG     map[string]int64                       // goFileID -> tgFileID
	mtprotoFileTGToGo     map[int64]string                       // tgFileID -> goFileID
	channelAdminLogs      map[string][]models.ChannelAdminLog       // groupID -> events
	nextChannelAdminLogID int64
	friendUpdatedAt       map[string]map[string]time.Time           // uid -> peerUID -> updatedAt
	auditArchive          map[string]models.ArchivedAuditMessage    // messageID -> archived audit row
	miniApps               map[int64]*models.MiniApp          // id -> mini app
	nextMiniAppID          int64
	pushTokens             map[string]*models.PushDeviceToken // "uid:type:token" -> device token
	nextPushTokenID        int64
	telemetryIssues        map[int64]*models.TelemetryIssue   // id -> issue
	telemetryByFingerprint map[string]int64                   // fingerprint -> id
	nextTelemetryIssueID   int64
	watchdogRuns           []*models.WatchdogRun              // chronological runs
	nextWatchdogRunID      int64
	groupBannedUIDs        map[string]map[string]struct{}     // groupID -> banned UIDs
	adminNotificationTasks []models.AdminNotificationTask     // official 777000 admin campaigns

	// v4.6 (Round 10): Persistent PTS state/log, inspector findings & repair jobs
	ptsState                  map[string]int64
	ptsLog                    map[string][]models.MTProtoPtsLogEntry
	nextPtsLogID              int64
	inspectorFindings         map[int64]*models.InspectorFinding
	inspectorByFingerprint    map[string]int64
	nextInspectorFindingID    int64
	repairJobs                []*models.RepairJob
	nextRepairJobID           int64

	// v4.6.2 (Round 11): Per-user DM local deletes & clear watermarks
	userHiddenMessages         map[string]map[string]time.Time // "userUID|channelID" -> messageID -> hiddenAt
	userChannelClearWatermarks map[string]time.Time            // "userUID|channelID" -> clearedBefore

	// v4.6.3 (Round 12): Persistent MTProto poll ID mappings
	mtprotoPollGoToTG map[string]int64

	// v4.6.8 (Round 17): Unified per-user story preferences (close friends, blocklist, hidden owners)
	storyPrefs map[string]models.UserStoryPreferences

	// v4.6.18 (Round 27): Mini App CloudStorage, Saved Dialog pins, burned view-once ttl_read media
	miniAppCloudStorage map[string]map[string]string    // "userUID:appID" -> key -> value
	savedDialogPins     map[string]map[string]time.Time // userUID -> peerKey -> pinnedAt
	burnedTTLMedia      map[string]string               // fileID -> messageID

	// v4.6.21 (Round 29): Welcome messages, poll vote timestamps, 2FA SRP passwords, AI tones/usage, group call messages
	groupWelcomeMessages map[string]map[int]models.GroupWelcomeMessage    // groupID -> seq -> msg
	pollVoteRecords      map[string][]models.PollVoteRecord               // pollID -> vote records
	user2FAPasswords     map[string]*models.User2FAPassword               // userUID -> 2FA password
	aiComposeTones       map[int64]*models.AIComposeTone                  // id -> tone
	aiComposeToneBySlug  map[string]int64                                 // slug -> id
	nextAIComposeToneID  int64
	aiUsageDaily         map[string]int                                   // "uid|dayKey" -> count
	aiChatStyles         map[string]map[string]string                     // userUID -> peerKey -> styleJSON
	groupCallMessages    map[string][]models.GroupCallMessage             // callID -> msgs
	nextGroupCallMsgID   int

	// v4.6.22 (Round 30): Per-user AI tone saves and user left groups history
	aiToneSaves    map[string]map[int64]time.Time  // userUID -> toneID -> savedAt
	userLeftGroups map[string]map[string]time.Time // userUID -> groupID -> leftAt
}

func NewMemoryStore() *MemoryStore {
	seedApp := defaultSeedMiniApp()
	sysUser := defaultSystemServiceUser()
	m := &MemoryStore{
		nextID:                  1,
		users:                   map[string]*models.User{sysUser.UID: sysUser},
		usersByUsername:         map[string]string{strings.ToLower(sysUser.Username): sysUser.UID},
		usersByPhone:            make(map[string]string),
		invites:                 make(map[string]*models.InviteCode),
		settings:                DefaultSettings(),
		friends:                 make(map[string]map[string]string),
		groups:                  make(map[string]*models.Group),
		messages:                make(map[string]*models.AuditMessage),
		folders:                 make(map[string]*models.Folder),
		quickReplies:            make(map[string]*models.QuickReply),
		broadcastTasks:          make(map[string]*models.BroadcastTask),
		mediaFiles:              make(map[string]*models.MediaFile),
		pinned:                  make(map[string]*models.PinnedMessage),
		reactions:               make(map[string]map[string][]string),
		polls:                   make(map[string]*models.Poll),
		pollVotes:               make(map[string]map[string][]int),
		scheduled:               make(map[string]*models.ScheduledMessage),
		channelPrefs:            make(map[string]models.ChannelPref),
		stickerPacks:            make(map[string]*models.StickerPack),
		sessions:                make(map[string]*models.UserSession),
		forumTopics:             make(map[string]*models.ForumTopic),
		multiPins:               make(map[string][]models.PinnedMessage),
		channelComments:         make(map[string][]models.ChannelComment),
		msgsByChannel:           make(map[string][]*models.AuditMessage),
		userGroups:              make(map[string]map[string]struct{}),
		groupMemberSet:          make(map[string]map[string]struct{}),
		groupMemberJoinedAt:     make(map[string]map[string]time.Time),
		groupMutedMembers:       make(map[string]map[string]bool),
		drafts:                  make(map[string]models.UserDraft),
		blocks:                  make(map[string]map[string]time.Time),
		readReceipts:            make(map[string]map[string]time.Time),
		channelReadStates:       make(map[string]map[string]models.ChannelReadState),
		mediaBySHA256:           make(map[string]string),
		groupMemberRoles:        make(map[string]map[string]string),
		groupAdminRights:        make(map[string]map[string]map[string]bool),
		groupMemberPromotedBy:   make(map[string]map[string]string),
		groupMemberBannedRights: make(map[string]map[string]string),
		groupMemberBannedUntil:  make(map[string]map[string]*time.Time),
		groupJoinRequests:       make(map[string]map[string]*models.GroupJoinRequest),
		groupInvites:            make(map[string]*models.GroupInvite),
		groupInviteUses:         make(map[string][]models.GroupInviteUse),
		userSavedGIFs:           make(map[string]map[string]models.SavedGIF),
		userStickers:            make(map[string]map[string]models.UserSticker),
		userProfilePhotos:       make(map[string][]models.UserProfilePhoto),
		contactNotes:            make(map[string]map[string]string),
		hiddenTopPeers:          make(map[string]map[string]bool),
		moderationReports:       make(map[string]*models.ModerationReport),
		attentionMentionsAt:     make(map[string]time.Time),
		attentionReactionsAt:    make(map[string]time.Time),
		userPrivacy:             make(map[string]map[string]models.PrivacyRule),
		userGlobalPrivacy:       make(map[string]models.GlobalPrivacySettings),
		userNotifications:       make(map[string]models.NotificationSettings),
		userWallpapers:          make(map[string][]models.UserWallpaper),
		contactPhotos:           make(map[string]map[string]string),
		savedReactionTags:       make(map[string]map[string]string),
		todoLists:               make(map[string]*models.TodoList),
		chatlistInvites:         make(map[string]*models.ChatlistInvite),
		stories:                 make(map[string]*models.UserStory),
		storyViews:              make(map[string]map[string]models.StoryViewer),
		groupCalls:              make(map[string]*models.GroupCall),
		groupCallMembers:        make(map[string]map[string]models.GroupCallParticipant),
		webPushSubs:             make(map[string]*models.WebPushSubscription),
		systemKV:                make(map[string]string),
		friendUpdatedAt:         make(map[string]map[string]time.Time),
		auditArchive:            make(map[string]models.ArchivedAuditMessage),
		miniApps:                map[int64]*models.MiniApp{seedApp.ID: seedApp},
		nextMiniAppID:           2,
		pushTokens:              make(map[string]*models.PushDeviceToken),
		nextPushTokenID:         1,
		telemetryIssues:         make(map[int64]*models.TelemetryIssue),
		telemetryByFingerprint:  make(map[string]int64),
		nextTelemetryIssueID:    1,
		watchdogRuns:            make([]*models.WatchdogRun, 0),
		nextWatchdogRunID:       1,
		groupBannedUIDs:         make(map[string]map[string]struct{}),
		adminNotificationTasks:  make([]models.AdminNotificationTask, 0),
		ptsState:                make(map[string]int64),
		ptsLog:                  make(map[string][]models.MTProtoPtsLogEntry),
		nextPtsLogID:            1,
		inspectorFindings:       make(map[int64]*models.InspectorFinding),
		inspectorByFingerprint:  make(map[string]int64),
		nextInspectorFindingID:  1,
		repairJobs:                 make([]*models.RepairJob, 0),
		nextRepairJobID:            1,
		userHiddenMessages:         make(map[string]map[string]time.Time),
		userChannelClearWatermarks: make(map[string]time.Time),
		storyPrefs:                 make(map[string]models.UserStoryPreferences),
		miniAppCloudStorage:        make(map[string]map[string]string),
		savedDialogPins:            make(map[string]map[string]time.Time),
		burnedTTLMedia:             make(map[string]string),
		groupWelcomeMessages:       make(map[string]map[int]models.GroupWelcomeMessage),
		pollVoteRecords:            make(map[string][]models.PollVoteRecord),
		user2FAPasswords:           make(map[string]*models.User2FAPassword),
		aiComposeTones:             make(map[int64]*models.AIComposeTone),
		aiComposeToneBySlug:        make(map[string]int64),
		nextAIComposeToneID:        1,
		aiUsageDaily:               make(map[string]int),
		aiChatStyles:               make(map[string]map[string]string),
		groupCallMessages:          make(map[string][]models.GroupCallMessage),
		nextGroupCallMsgID:         1,
		aiToneSaves:                make(map[string]map[int64]time.Time),
		userLeftGroups:             make(map[string]map[string]time.Time),
	}
	return m
}

func (m *MemoryStore) Close() {
	m.saveSnapshot()
}
func (m *MemoryStore) InitSchema(_ context.Context) error { return nil }

func (m *MemoryStore) CreateUser(_ context.Context, u *models.User) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	lk := strings.ToLower(strings.TrimSpace(u.Username))
	if lk != "" {
		if _, exists := m.usersByUsername[lk]; exists {
			return ErrConflict
		}
	}
	phone := strings.TrimSpace(u.Phone)
	if phone != "" {
		if _, exists := m.usersByPhone[phone]; exists {
			return ErrConflict
		}
	}
	u.Phone = phone
	u.ID = m.nextID
	m.nextID++
	models.PopulateUserFdbID(u)
	u.CreatedAt = time.Now()
	cp := *u
	m.users[u.UID] = &cp
	if lk != "" {
		m.usersByUsername[lk] = u.UID
	}
	if phone != "" {
		m.usersByPhone[phone] = u.UID
	}
	return nil
}

func (m *MemoryStore) GetUserByUsernameOrPhone(_ context.Context, login string) (*models.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if uid, ok := m.usersByUsername[strings.ToLower(strings.TrimSpace(login))]; ok {
		if u, ok2 := m.users[uid]; ok2 {
			cp := *u
			models.PopulateUserFdbID(&cp)
			return &cp, nil
		}
	}
	if uid, ok := m.usersByPhone[login]; ok {
		if u, ok2 := m.users[uid]; ok2 {
			cp := *u
			models.PopulateUserFdbID(&cp)
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) GetUserByUID(_ context.Context, uid string) (*models.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.users[uid]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *u
	models.PopulateUserFdbID(&cp)
	return &cp, nil
}

func (m *MemoryStore) ListUsers(_ context.Context, query string, limit int) ([]models.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	normQ := models.NormalizeSearchQuery(query)
	ql := strings.ToLower(normQ)
	digits := models.ExtractDigits(normQ)
	var numID int64
	if models.IsAllASCIIUnsignedDigits(normQ) {
		if parsed, err := strconv.ParseInt(normQ, 10, 64); err == nil && parsed > 0 {
			numID = parsed
		}
	}

	type rankedUser struct {
		user models.User
		rank int
	}
	matched := make([]rankedUser, 0)
	for _, u := range m.users {
		if u == nil || models.IsSystemUser(u.UID, u.Role) {
			continue
		}
		if u.Status != "" && u.Status != "active" {
			continue
		}
		cp := *u
		models.PopulateUserFdbID(&cp)
		if normQ == "" {
			matched = append(matched, rankedUser{user: cp, rank: 2})
			continue
		}
		unameLow := strings.ToLower(cp.Username)
		nickLow := strings.ToLower(cp.Nickname)
		exactID := cp.UID == normQ || (numID > 0 && cp.ID > 0 && (cp.ID == numID || 100000+cp.ID == numID))
		exactUsername := cp.Username != "" && unameLow == ql
		if exactID || exactUsername {
			matched = append(matched, rankedUser{user: cp, rank: 0})
			continue
		}
		if cp.Username != "" && strings.HasPrefix(unameLow, ql) {
			matched = append(matched, rankedUser{user: cp, rank: 1})
			continue
		}
		phoneExact := len(digits) >= 7 && models.MatchExactPhone(cp.Phone, digits)
		if strings.Contains(unameLow, ql) || strings.Contains(nickLow, ql) || phoneExact {
			matched = append(matched, rankedUser{user: cp, rank: 2})
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].rank != matched[j].rank {
			return matched[i].rank < matched[j].rank
		}
		return matched[i].user.ID > matched[j].user.ID
	})
	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	out := make([]models.User, len(matched))
	for i := range matched {
		out[i] = matched[i].user
	}
	return out, nil
}

func (m *MemoryStore) CreateInviteCode(_ context.Context, inv *models.InviteCode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	code := strings.TrimSpace(inv.Code)
	for existingCode := range m.invites {
		if strings.EqualFold(existingCode, code) {
			return ErrConflict
		}
	}
	inv.Code = code
	inv.CreatedAt = time.Now()
	cp := *inv
	m.invites[inv.Code] = &cp
	return nil
}

func (m *MemoryStore) enrichInviteLocked(inv models.InviteCode) models.InviteCode {
	if u, ok := m.users[inv.CreatedBy]; ok {
		inv.OwnerUsername = u.Username
		inv.OwnerNickname = u.Nickname
	}
	return inv
}

func (m *MemoryStore) GetInviteCode(_ context.Context, code string) (*models.InviteCode, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	trimmed := strings.TrimSpace(code)
	for k, inv := range m.invites {
		if strings.EqualFold(k, trimmed) {
			cp := m.enrichInviteLocked(*inv)
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) ListInviteCodes(_ context.Context) ([]models.InviteCode, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.InviteCode, 0, len(m.invites))
	for _, inv := range m.invites {
		out = append(out, m.enrichInviteLocked(*inv))
	}
	return out, nil
}

func (m *MemoryStore) ListInviteCodesByCreator(_ context.Context, creatorUID string) ([]models.InviteCode, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.InviteCode, 0)
	for _, inv := range m.invites {
		if inv.CreatedBy == creatorUID {
			out = append(out, m.enrichInviteLocked(*inv))
		}
	}
	return out, nil
}

func (m *MemoryStore) EnsureAdminInviteCode(ctx context.Context, adminUID string) (*models.InviteCode, error) {
	list, err := m.ListInviteCodesByCreator(ctx, adminUID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		inv := list[i]
		if !inv.Enabled || inv.UsedCount >= inv.MaxUses {
			continue
		}
		if inv.ExpiresAt != nil && inv.ExpiresAt.Before(time.Now()) {
			continue
		}
		if isSixDigitCode(inv.Code) {
			return &inv, nil
		}
	}
	for attempt := 0; attempt < 20; attempt++ {
		code := generateSixDigitCode()
		inv := &models.InviteCode{
			Code:      code,
			CreatedBy: adminUID,
			MaxUses:   999999,
			Enabled:   true,
		}
		if err := m.CreateInviteCode(ctx, inv); err != nil {
			if errors.Is(err, ErrConflict) {
				continue
			}
			return nil, err
		}
		return m.GetInviteCode(ctx, code)
	}
	return nil, errors.New("failed to generate unique 6-digit invite code")
}

func (m *MemoryStore) ConsumeInviteCode(_ context.Context, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	trimmed := strings.TrimSpace(code)
	var inv *models.InviteCode
	for k, v := range m.invites {
		if strings.EqualFold(k, trimmed) {
			inv = v
			break
		}
	}
	if inv == nil || !inv.Enabled || inv.UsedCount >= inv.MaxUses {
		return ErrNotFound
	}
	if inv.ExpiresAt != nil && inv.ExpiresAt.Before(time.Now()) {
		return ErrNotFound
	}
	inv.UsedCount++
	return nil
}

func (m *MemoryStore) GetSettings(_ context.Context) (models.SystemSettings, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := deepCopySystemSettings(m.settings)
	out.VoiceCallPolicy = models.EffectiveVoiceCallPolicy(out)
	out.Features.VoiceCallPolicy = out.VoiceCallPolicy
	out.AntiRecallMode = models.EffectiveAntiRecallMode(out)
	out.Features.AntiRecallMode = out.AntiRecallMode
	out.StoryDailyLimit = models.EffectiveStoryDailyLimit(out)
	out.StoryMaxVideoSec = models.EffectiveStoryMaxVideoSec(out)
	out.StoryArchiveRetentionDays = models.EffectiveStoryArchiveRetentionDays(out)
	effAIFallback := models.EffectiveAIFallbackToTranslate(out)
	out.AIFallbackToTranslate = &effAIFallback
	out.AIDailyLimit = models.EffectiveAIDailyLimit(out)
	out.AIRPMLimit = models.EffectiveAIRPMLimit(out)
	out.AIAPIKeyConfigured = strings.TrimSpace(out.AIAPIKey) != ""
	return out, nil
}

func (m *MemoryStore) UpdateSettings(_ context.Context, s models.SystemSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.RegistrationMode != "" {
		m.settings.RegistrationMode = s.RegistrationMode
	}
	if s.AntiRecallPolicy != "" {
		m.settings.AntiRecallPolicy = s.AntiRecallPolicy
	}
	if s.BroadcastPolicy != "" {
		m.settings.BroadcastPolicy = s.BroadcastPolicy
	}
	if strings.TrimSpace(s.InviteGreetingTemplate) != "" {
		m.settings.InviteGreetingTemplate = strings.TrimSpace(s.InviteGreetingTemplate)
	}
	m.settings.AdminBypassFlags = s.AdminBypassFlags
	m.settings.Features = s.Features
	m.settings.VoiceCallPolicy = models.EffectiveVoiceCallPolicy(s)
	m.settings.Features.VoiceCallPolicy = m.settings.VoiceCallPolicy
	m.settings.AntiRecallMode = models.EffectiveAntiRecallMode(s)
	m.settings.Features.AntiRecallMode = m.settings.AntiRecallMode
	m.settings.TranslateAPIURL = s.TranslateAPIURL
	m.settings.TranslateAPIKey = s.TranslateAPIKey
	m.settings.TranslateModel = s.TranslateModel
	if s.GroupMessageRetentionDays >= 0 {
		m.settings.GroupMessageRetentionDays = s.GroupMessageRetentionDays
	}
	if s.PrivateMessageRetentionDays >= 0 {
		m.settings.PrivateMessageRetentionDays = s.PrivateMessageRetentionDays
	}
	m.settings.SMSEnabled = s.SMSEnabled
	m.settings.SMSGatewayURL = s.SMSGatewayURL
	m.settings.SMSStatusURL = s.SMSStatusURL
	m.settings.SMSCallURL = s.SMSCallURL
	m.settings.SMSUserID = s.SMSUserID
	m.settings.SMSAccount = s.SMSAccount
	m.settings.SMSPassword = s.SMSPassword
	m.settings.SMSTemplate = s.SMSTemplate
	m.settings.SMSExtNo = s.SMSExtNo
	m.settings.LoginLogoTgsURL = s.LoginLogoTgsURL
	if len(s.MediaCDNURLs) > 0 {
		m.settings.MediaCDNURLs = append([]string(nil), s.MediaCDNURLs...)
	} else {
		m.settings.MediaCDNURLs = nil
	}
	m.settings.MediaCDNDirectOSSEnabled = s.MediaCDNDirectOSSEnabled
	if s.StoryDailyLimit > 0 {
		m.settings.StoryDailyLimit = models.ClampStoryDailyLimit(s.StoryDailyLimit)
	}
	if s.StoryMaxVideoSec > 0 {
		m.settings.StoryMaxVideoSec = models.ClampStoryMaxVideoSec(s.StoryMaxVideoSec)
	}
	if s.StoryArchiveRetentionDays > 0 {
		m.settings.StoryArchiveRetentionDays = models.ClampStoryArchiveRetentionDays(s.StoryArchiveRetentionDays)
	}
	m.settings.StoryDefaultNoForwards = s.StoryDefaultNoForwards
	if s.EnableScreenshotNotify != nil {
		v := *s.EnableScreenshotNotify
		m.settings.EnableScreenshotNotify = &v
		m.settings.Features.EnableScreenshotNotify = v
	} else {
		v := models.EffectiveEnableScreenshotNotify(m.settings)
		m.settings.EnableScreenshotNotify = &v
		m.settings.Features.EnableScreenshotNotify = v
	}
	if s.DirectOSSUploadEnabled != nil {
		v := *s.DirectOSSUploadEnabled
		m.settings.DirectOSSUploadEnabled = &v
	} else {
		v := models.EffectiveDirectOSSUploadEnabled(m.settings)
		m.settings.DirectOSSUploadEnabled = &v
	}
	m.settings.OSSUploadEndpoint = strings.TrimSpace(s.OSSUploadEndpoint)
	m.settings.AIAPIURL = strings.TrimSpace(s.AIAPIURL)
	m.settings.AIAPIKey = strings.TrimSpace(s.AIAPIKey)
	m.settings.AIAPIKeyConfigured = m.settings.AIAPIKey != ""
	m.settings.AIModel = strings.TrimSpace(s.AIModel)
	if s.AIFallbackToTranslate != nil {
		v := *s.AIFallbackToTranslate
		m.settings.AIFallbackToTranslate = &v
	} else {
		v := models.EffectiveAIFallbackToTranslate(m.settings)
		m.settings.AIFallbackToTranslate = &v
	}
	if s.AIDailyLimit > 0 {
		m.settings.AIDailyLimit = models.ClampAIDailyLimit(s.AIDailyLimit)
	}
	if s.AIRPMLimit > 0 {
		m.settings.AIRPMLimit = models.ClampAIRPMLimit(s.AIRPMLimit)
	}
	return nil
}

func (m *MemoryStore) AddFriend(_ context.Context, userUID, peerUID, remark string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.friends[userUID] == nil {
		m.friends[userUID] = make(map[string]string)
	}
	if existing, exists := m.friends[userUID][peerUID]; !exists || remark != "" {
		m.friends[userUID][peerUID] = remark
	} else {
		m.friends[userUID][peerUID] = existing
	}
	m.touchFriendLocked(userUID, peerUID)
	return nil
}

func (m *MemoryStore) IsFriend(ctx context.Context, userUID, peerUID string) bool {
	return m.HasContact(ctx, userUID, peerUID)
}

func (m *MemoryStore) ListContacts(_ context.Context, userUID string) ([]models.Contact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.Contact, 0, len(m.friends[userUID]))
	for peerUID, remark := range m.friends[userUID] {
		if u, ok := m.users[peerUID]; ok {
			_, peerHasMe := m.friends[peerUID][userUID]
			out = append(out, models.Contact{
				FdbID:           models.ComputeUserFdbID(u),
				UID:             u.UID,
				Username:        u.Username,
				Phone:           u.Phone,
				Nickname:        u.Nickname,
				AvatarURL:       u.AvatarURL,
				Bio:             u.Bio,
				Role:            u.Role,
				Remark:          remark,
				Note:            m.contactNotes[userUID][peerUID],
				IsMutualContact: peerHasMe,
				LastSeenAt:      u.LastSeenAt,
			})
		}
	}
	return out, nil
}

func (m *MemoryStore) CreateGroup(_ context.Context, g *models.Group) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g.CreatedAt = time.Now()
	allowRank := true
	if strings.TrimSpace(g.DefaultBannedRightsJSON) != "" {
		var br map[string]any
		if json.Unmarshal([]byte(g.DefaultBannedRightsJSON), &br) == nil {
			if er, ok := br["edit_rank"].(bool); ok && er {
				allowRank = false
			}
		}
	}
	g.AllowMemberEditRank = allowRank
	cp := *g
	cp.MemberUIDs = append([]string(nil), g.MemberUIDs...)
	cp.MemberCount = len(cp.MemberUIDs)
	g.MemberCount = cp.MemberCount
	m.groups[g.GroupID] = &cp
	if m.groupMemberSet[g.GroupID] == nil {
		m.groupMemberSet[g.GroupID] = make(map[string]struct{}, len(cp.MemberUIDs))
	}
	if m.groupMemberJoinedAt == nil {
		m.groupMemberJoinedAt = make(map[string]map[string]time.Time)
	}
	if m.groupMemberJoinedAt[g.GroupID] == nil {
		m.groupMemberJoinedAt[g.GroupID] = make(map[string]time.Time, len(cp.MemberUIDs))
	}
	for _, uid := range cp.MemberUIDs {
		m.groupMemberSet[g.GroupID][uid] = struct{}{}
		m.groupMemberJoinedAt[g.GroupID][uid] = g.CreatedAt
		if m.userGroups[uid] == nil {
			m.userGroups[uid] = make(map[string]struct{})
		}
		m.userGroups[uid][g.GroupID] = struct{}{}
	}
	return nil
}

func (m *MemoryStore) AddGroupMembers(_ context.Context, groupID string, memberUIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return ErrNotFound
	}
	set := m.groupMemberSet[groupID]
	if set == nil {
		set = make(map[string]struct{}, len(g.MemberUIDs)+len(memberUIDs))
		for _, u := range g.MemberUIDs {
			set[u] = struct{}{}
		}
		m.groupMemberSet[groupID] = set
	}
	if m.groupMemberJoinedAt == nil {
		m.groupMemberJoinedAt = make(map[string]map[string]time.Time)
	}
	if m.groupMemberJoinedAt[groupID] == nil {
		m.groupMemberJoinedAt[groupID] = make(map[string]time.Time)
	}
	now := time.Now()
	for _, u := range memberUIDs {
		if u == "" {
			continue
		}
		if _, exists := set[u]; !exists {
			g.MemberUIDs = append(g.MemberUIDs, u)
			set[u] = struct{}{}
			m.groupMemberJoinedAt[groupID][u] = now
			if m.userGroups[u] == nil {
				m.userGroups[u] = make(map[string]struct{})
			}
			m.userGroups[u][groupID] = struct{}{}
		}
		if g.OwnerUID != "" && g.OwnerUID == u {
			if m.groupMemberRoles[groupID] == nil {
				m.groupMemberRoles[groupID] = make(map[string]string)
			}
			m.groupMemberRoles[groupID][u] = "owner"
			if g.PendingCreatorUID != "" {
				g.PendingCreatorUID = ""
				g.PendingCreatorAt = nil
			}
		}
		if left := m.userLeftGroups[u]; left != nil {
			delete(left, groupID)
		}
	}
	g.MemberCount = len(g.MemberUIDs)
	return nil
}

func (m *MemoryStore) ListGroupsForUser(_ context.Context, userUID string) ([]models.Group, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	gids := m.userGroups[userUID]
	out := make([]models.Group, 0, len(gids))
	if len(gids) > 0 {
		for gid := range gids {
			if g, ok := m.groups[gid]; ok {
				cp := *g
				cp.MemberCount = len(g.MemberUIDs)
				// Omit full 50k member array in summary list when large
				if len(g.MemberUIDs) <= 200 {
					cp.MemberUIDs = append([]string(nil), g.MemberUIDs...)
				} else {
					cp.MemberUIDs = nil
				}
				out = append(out, cp)
			}
		}
		return out, nil
	}
	for _, g := range m.groups {
		for _, uid := range g.MemberUIDs {
			if uid == userUID {
				cp := *g
				cp.MemberCount = len(g.MemberUIDs)
				if len(g.MemberUIDs) <= 200 {
					cp.MemberUIDs = append([]string(nil), g.MemberUIDs...)
				} else {
					cp.MemberUIDs = nil
				}
				out = append(out, cp)
				break
			}
		}
	}
	return out, nil
}

func (m *MemoryStore) GetGroup(_ context.Context, groupID string) (*models.Group, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *g
	cp.MemberCount = len(g.MemberUIDs)
	if len(g.MemberUIDs) <= 500 {
		cp.MemberUIDs = append([]string(nil), g.MemberUIDs...)
	} else {
		cp.MemberUIDs = nil
	}
	return &cp, nil
}

func memChannelKey(channelID string, channelType uint8) string {
	if channelType == models.ChannelTypeGroup {
		return "2:" + channelID
	}
	return "1:" + channelID
}

func (m *MemoryStore) SaveAuditMessage(_ context.Context, msg *models.AuditMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, exists := m.messages[msg.MessageID]; exists {
		if existing != nil {
			if existing.FromUID != msg.FromUID || existing.ChannelID != msg.ChannelID || existing.ChannelType != msg.ChannelType {
				return ErrConflict
			}
			msg.CreatedAt = existing.CreatedAt
			msg.TGMsgID = m.mtprotoMsgGoToTG[msg.MessageID]
		}
		return nil
	}
	if msg.EditHistoryJSON == "" {
		msg.EditHistoryJSON = "[]"
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now()
	}
	tgID := m.allocMTProtoMsgIDLocked(msg.MessageID)
	msg.TGMsgID = tgID
	cp := *msg
	m.messages[msg.MessageID] = &cp
	m.messageOrder = append(m.messageOrder, msg.MessageID)
	ck := memChannelKey(msg.ChannelID, msg.ChannelType)
	m.msgsByChannel[ck] = append(m.msgsByChannel[ck], &cp)
	return nil
}

func (m *MemoryStore) GetAuditMessage(_ context.Context, messageID string) (*models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	msg, ok := m.messages[messageID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *msg
	if cp.TGMsgID == 0 {
		cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
	}
	return &cp, nil
}

// deriveLinkPreviewJSONFromPayload extracts the serialized link_preview JSON object from an audit payload.
// Returns "" when no_webpage is true or link_preview is absent/empty/null.
func deriveLinkPreviewJSONFromPayload(payloadJSON string) string {
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed == "" {
		return ""
	}
	var pm map[string]any
	if err := json.Unmarshal([]byte(trimmed), &pm); err != nil || pm == nil {
		return ""
	}
	if noWP, _ := pm["no_webpage"].(bool); noWP {
		return ""
	}
	raw, exists := pm["link_preview"]
	if !exists || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case map[string]any:
		if len(v) == 0 {
			return ""
		}
		b, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(b)
	case string:
		s := strings.TrimSpace(v)
		if s == "" || s == "{}" || strings.EqualFold(s, "null") {
			return ""
		}
		var check map[string]any
		if err := json.Unmarshal([]byte(s), &check); err != nil || len(check) == 0 {
			return ""
		}
		return s
	default:
		return ""
	}
}

func (m *MemoryStore) MarkMessageEdited(_ context.Context, messageID, newPayloadJSON, editHistoryJSON string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[messageID]
	if !ok {
		return ErrNotFound
	}
	msg.PayloadJSON = newPayloadJSON
	msg.IsEdited = true
	msg.EditHistoryJSON = editHistoryJSON
	msg.LinkPreviewJSON = deriveLinkPreviewJSONFromPayload(newPayloadJSON)
	return nil
}

func (m *MemoryStore) MarkMessageRecalled(_ context.Context, messageID, recalledBy string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[messageID]
	if !ok {
		return ErrNotFound
	}
	now := time.Now()
	msg.IsRecalled = true
	msg.RecalledBy = recalledBy
	msg.RecalledAt = &now
	return nil
}

func (m *MemoryStore) ListChannelMessages(_ context.Context, channelID string, channelType uint8, limit int) ([]models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ck := memChannelKey(channelID, channelType)
	bucket := m.msgsByChannel[ck]
	if len(bucket) == 0 {
		return []models.AuditMessage{}, nil
	}
	start := 0
	if limit > 0 && len(bucket) > limit {
		start = len(bucket) - limit
	}
	out := make([]models.AuditMessage, 0, len(bucket)-start)
	for i := start; i < len(bucket); i++ {
		cp := *bucket[i]
		if cp.TGMsgID == 0 {
			cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
		}
		out = append(out, cp)
	}
	return out, nil
}

func (m *MemoryStore) ListRecalledMessages(_ context.Context, limit int) ([]models.AuditMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.AuditMessage, 0)
	for i := len(m.messageOrder) - 1; i >= 0; i-- {
		msg := m.messages[m.messageOrder[i]]
		if msg.IsRecalled {
			out = append(out, *msg)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) CreateFolder(_ context.Context, f *models.Folder) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f.CreatedAt = time.Now()
	if f.Items == nil {
		f.Items = make([]models.FolderItem, 0)
	}
	if f.FilterJSON == "" && f.FiltersJSON != "" {
		f.FilterJSON = f.FiltersJSON
	}
	f.FiltersJSON = f.FilterJSON
	cp := *f
	m.folders[f.ID] = &cp
	return nil
}

func (m *MemoryStore) UpdateFolder(_ context.Context, ownerUID, folderID, name, colorHex, iconName string, sortOrder int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.folders[folderID]
	if !ok || f.OwnerUID != ownerUID {
		return ErrNotFound
	}
	f.Name = name
	f.ColorHex = colorHex
	f.IconName = iconName
	f.SortOrder = sortOrder
	return nil
}

func (m *MemoryStore) DeleteFolder(_ context.Context, ownerUID, folderID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.folders[folderID]
	if !ok || f.OwnerUID != ownerUID {
		return ErrNotFound
	}
	delete(m.folders, folderID)
	return nil
}

func (m *MemoryStore) SetFolderItems(_ context.Context, ownerUID, folderID string, items []models.FolderItem) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.folders[folderID]
	if !ok || f.OwnerUID != ownerUID {
		return ErrNotFound
	}
	f.Items = append([]models.FolderItem(nil), items...)
	return nil
}

func (m *MemoryStore) ListFolders(_ context.Context, ownerUID string) ([]models.Folder, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.Folder, 0)
	for _, f := range m.folders {
		if f.OwnerUID == ownerUID {
			cp := *f
			cp.FiltersJSON = cp.FilterJSON
			cp.Items = append([]models.FolderItem(nil), f.Items...)
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SortOrder < out[j].SortOrder })
	return out, nil
}

func (m *MemoryStore) CreateQuickReply(_ context.Context, qr *models.QuickReply) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	qr.CreatedAt = time.Now()
	cp := *qr
	m.quickReplies[qr.ID] = &cp
	return nil
}

func (m *MemoryStore) ListQuickReplies(_ context.Context, ownerUID string) ([]models.QuickReply, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.QuickReply, 0)
	for _, qr := range m.quickReplies {
		if qr.OwnerUID == ownerUID {
			out = append(out, *qr)
		}
	}
	return out, nil
}

func (m *MemoryStore) DeleteQuickReply(_ context.Context, ownerUID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	qr, ok := m.quickReplies[id]
	if !ok || qr.OwnerUID != ownerUID {
		return ErrNotFound
	}
	delete(m.quickReplies, id)
	return nil
}

func (m *MemoryStore) CreateBroadcastTask(_ context.Context, task *models.BroadcastTask, targets []models.BroadcastTarget) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	task.CreatedAt = time.Now()
	task.TotalCount = len(targets)
	tCopy := make([]models.BroadcastTarget, len(targets))
	for i := range targets {
		targets[i].ID = m.nextID
		m.nextID++
		targets[i].TaskID = task.ID
		tCopy[i] = targets[i]
	}
	task.Targets = tCopy
	cp := *task
	cp.Targets = append([]models.BroadcastTarget(nil), tCopy...)
	m.broadcastTasks[task.ID] = &cp
	return nil
}

func (m *MemoryStore) ListBroadcastTasks(_ context.Context, ownerUID string, limit int) ([]models.BroadcastTask, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.BroadcastTask, 0)
	for _, t := range m.broadcastTasks {
		if t.OwnerUID == ownerUID {
			cp := *t
			cp.Targets = nil
			out = append(out, cp)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) GetBroadcastTask(_ context.Context, ownerUID, taskID string) (*models.BroadcastTask, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.broadcastTasks[taskID]
	if !ok || t.OwnerUID != ownerUID {
		return nil, ErrNotFound
	}
	cp := *t
	cp.Targets = append([]models.BroadcastTarget(nil), t.Targets...)
	return &cp, nil
}

func (m *MemoryStore) UpdateBroadcastTarget(_ context.Context, targetID int64, status, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.broadcastTasks {
		for i := range t.Targets {
			if t.Targets[i].ID == targetID {
				t.Targets[i].Status = status
				t.Targets[i].ErrorMessage = errMsg
				if status == "sent" {
					now := time.Now()
					t.Targets[i].SentAt = &now
				}
				return nil
			}
		}
	}
	return ErrNotFound
}

func (m *MemoryStore) UpdateBroadcastTaskStats(_ context.Context, taskID, status string, sentCount, failedCount int, done bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.broadcastTasks[taskID]
	if !ok {
		return ErrNotFound
	}
	t.Status = status
	t.SentCount = sentCount
	t.FailedCount = failedCount
	if done {
		now := time.Now()
		t.CompletedAt = &now
	}
	return nil
}

func (m *MemoryStore) SaveMediaFile(_ context.Context, mf *models.MediaFile) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mf.CreatedAt.IsZero() {
		mf.CreatedAt = time.Now()
	}
	cp := *mf
	m.mediaFiles[mf.FileID] = &cp
	if mf.SHA256 != "" {
		if m.mediaBySHA256 == nil {
			m.mediaBySHA256 = make(map[string]string)
		}
		prevID, exists := m.mediaBySHA256[mf.SHA256]
		if !exists {
			m.mediaBySHA256[mf.SHA256] = mf.FileID
		} else if mf.Kind == "voice" && strings.HasPrefix(strings.ToLower(mf.MimeType), "audio/") {
			if prev, ok := m.mediaFiles[prevID]; !ok || prev == nil || !strings.HasPrefix(strings.ToLower(prev.MimeType), "audio/") {
				m.mediaBySHA256[mf.SHA256] = mf.FileID
			}
		} else if mf.Kind == "gif" {
			if prev, ok := m.mediaFiles[prevID]; !ok || prev == nil || prev.Kind != "gif" || !strings.EqualFold(prev.MimeType, "video/mp4") {
				m.mediaBySHA256[mf.SHA256] = mf.FileID
			}
		}
	}
	return nil
}

func (m *MemoryStore) GetMediaFile(_ context.Context, fileID string) (*models.MediaFile, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	mf, ok := m.mediaFiles[fileID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *mf
	return &cp, nil
}

func (m *MemoryStore) CreateRelease(_ context.Context, rel *models.AppRelease) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rel.ID = m.nextID
	m.nextID++
	rel.PublishedAt = time.Now()
	m.releases = append(m.releases, *rel)
	return nil
}

func (m *MemoryStore) GetLatestRelease(_ context.Context, platform string) (*models.AppRelease, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var best *models.AppRelease
	for i := range m.releases {
		r := m.releases[i]
		if r.Platform == platform {
			if best == nil || r.VersionCode > best.VersionCode || (r.VersionCode == best.VersionCode && r.ID > best.ID) {
				cp := r
				best = &cp
			}
		}
	}
	if best == nil {
		return nil, ErrNotFound
	}
	return best, nil
}

func (m *MemoryStore) UpsertMTProtoAuthKey(_ context.Context, k *models.MTProtoAuthKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mtprotoAuthKeys == nil {
		m.mtprotoAuthKeys = make(map[int64]*models.MTProtoAuthKey)
	}
	cp := *k
	cp.AuthKey = append([]byte(nil), k.AuthKey...)
	if cp.Layer <= 0 {
		cp.Layer = 236
	}
	if prev, ok := m.mtprotoAuthKeys[k.AuthKeyID]; ok {
		if cp.UserUID == "" {
			cp.UserUID = prev.UserUID
		}
		if cp.PermAuthKeyID == 0 {
			cp.PermAuthKeyID = prev.PermAuthKeyID
		}
		if prev.IsTemp {
			cp.IsTemp = true
		}
	}
	cp.UpdatedAt = time.Now()
	m.mtprotoAuthKeys[k.AuthKeyID] = &cp
	k.UpdatedAt = cp.UpdatedAt
	return nil
}

func (m *MemoryStore) GetMTProtoAuthKey(_ context.Context, authKeyID int64) (*models.MTProtoAuthKey, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.mtprotoAuthKeys == nil {
		return nil, ErrNotFound
	}
	k, ok := m.mtprotoAuthKeys[authKeyID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *k
	cp.AuthKey = append([]byte(nil), k.AuthKey...)
	return &cp, nil
}

func (m *MemoryStore) BindMTProtoAuthKeyUser(_ context.Context, authKeyID int64, userUID string, layer int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mtprotoAuthKeys == nil {
		return ErrNotFound
	}
	k, ok := m.mtprotoAuthKeys[authKeyID]
	if !ok {
		return ErrNotFound
	}
	k.UserUID = userUID
	if layer > 0 {
		k.Layer = layer
	}
	k.UpdatedAt = time.Now()
	return nil
}

func (m *MemoryStore) BindMTProtoTempKey(_ context.Context, tempAuthKeyID, permAuthKeyID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mtprotoAuthKeys == nil {
		return ErrNotFound
	}
	k, ok := m.mtprotoAuthKeys[tempAuthKeyID]
	if !ok {
		return ErrNotFound
	}
	k.PermAuthKeyID = permAuthKeyID
	k.UpdatedAt = time.Now()
	return nil
}

func (m *MemoryStore) DeleteMTProtoAuthKey(_ context.Context, authKeyID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mtprotoAuthKeys != nil {
		delete(m.mtprotoAuthKeys, authKeyID)
	}
	return nil
}

func (m *MemoryStore) UnbindMTProtoKeysByPermID(_ context.Context, permAuthKeyID int64) error {
	if permAuthKeyID == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for kid, k := range m.mtprotoAuthKeys {
		if kid == permAuthKeyID || k.PermAuthKeyID == permAuthKeyID {
			k.UserUID = ""
			k.UpdatedAt = time.Now()
		}
	}
	return nil
}

func (m *MemoryStore) UnbindMTProtoKeysByUser(_ context.Context, userUID string) error {
	if userUID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.mtprotoAuthKeys {
		if k.UserUID == userUID {
			k.UserUID = ""
			k.UpdatedAt = time.Now()
		}
	}
	return nil
}

func (m *MemoryStore) allocMTProtoMsgIDLocked(goMsgID string) int {
	if goMsgID == "" {
		return 0
	}
	if m.mtprotoMsgGoToTG == nil {
		m.mtprotoMsgGoToTG = make(map[string]int)
		m.mtprotoMsgTGToGo = make(map[int]string)
		m.mtprotoNextMsgID = 1000
	}
	if id, ok := m.mtprotoMsgGoToTG[goMsgID]; ok {
		return id
	}
	m.mtprotoNextMsgID++
	id := m.mtprotoNextMsgID
	m.mtprotoMsgGoToTG[goMsgID] = id
	m.mtprotoMsgTGToGo[id] = goMsgID
	return id
}

func (m *MemoryStore) GetOrCreateMTProtoMsgID(_ context.Context, goMsgID string) (int, error) {
	if goMsgID == "" {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.allocMTProtoMsgIDLocked(goMsgID), nil
}

func (m *MemoryStore) ResolveMTProtoMsgID(_ context.Context, tgMsgID int) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.mtprotoMsgTGToGo == nil {
		return "", ErrNotFound
	}
	id, ok := m.mtprotoMsgTGToGo[tgMsgID]
	if !ok {
		return "", ErrNotFound
	}
	return id, nil
}

func (m *MemoryStore) UpsertMTProtoFileID(_ context.Context, tgFileID int64, goFileID string) error {
	if tgFileID == 0 || goFileID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mtprotoFileGoToTG == nil {
		m.mtprotoFileGoToTG = make(map[string]int64)
		m.mtprotoFileTGToGo = make(map[int64]string)
	}
	if existing, ok := m.mtprotoFileGoToTG[goFileID]; ok && existing != tgFileID {
		return nil
	}
	m.mtprotoFileGoToTG[goFileID] = tgFileID
	m.mtprotoFileTGToGo[tgFileID] = goFileID
	return nil
}

func (m *MemoryStore) ResolveMTProtoFileID(_ context.Context, tgFileID int64) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.mtprotoFileTGToGo == nil {
		return "", ErrNotFound
	}
	fid, ok := m.mtprotoFileTGToGo[tgFileID]
	if !ok {
		return "", ErrNotFound
	}
	return fid, nil
}

func (m *MemoryStore) ListMTProtoIDMappings(_ context.Context) (map[string]int, map[string]int64, []string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	msgMap := make(map[string]int, len(m.mtprotoMsgGoToTG))
	for k, v := range m.mtprotoMsgGoToTG {
		msgMap[k] = v
	}
	fileMap := make(map[string]int64, len(m.mtprotoFileGoToTG))
	for k, v := range m.mtprotoFileGoToTG {
		fileMap[k] = v
	}
	mediaIDs := make([]string, 0, len(m.mediaFiles))
	for fid := range m.mediaFiles {
		mediaIDs = append(mediaIDs, fid)
	}
	return msgMap, fileMap, mediaIDs, nil
}

func (m *MemoryStore) DeleteUser(_ context.Context, uid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[uid]
	if !ok {
		return ErrNotFound
	}
	delete(m.users, uid)
	if u.Username != "" {
		delete(m.usersByUsername, strings.ToLower(u.Username))
	}
	if u.Phone != "" {
		delete(m.usersByPhone, u.Phone)
	}
	delete(m.friends, uid)
	for _, fm := range m.friends {
		delete(fm, uid)
	}
	if gids, ok := m.userGroups[uid]; ok {
		for gid := range gids {
			if g, exists := m.groups[gid]; exists {
				next := make([]string, 0, len(g.MemberUIDs))
				for _, mid := range g.MemberUIDs {
					if mid != uid {
						next = append(next, mid)
					}
				}
				g.MemberUIDs = next
				g.MemberCount = len(next)
			}
			if ms, exists := m.groupMemberSet[gid]; exists {
				delete(ms, uid)
			}
		}
		delete(m.userGroups, uid)
	}
	delete(m.user2FAPasswords, uid)
	delete(m.aiChatStyles, uid)
	for id, tone := range m.aiComposeTones {
		if tone != nil && tone.OwnerUID == uid {
			delete(m.aiComposeToneBySlug, tone.Slug)
			delete(m.aiComposeTones, id)
		}
	}
	for k := range m.aiUsageDaily {
		if strings.HasPrefix(k, uid+"|") {
			delete(m.aiUsageDaily, k)
		}
	}
	for sid, sess := range m.sessions {
		if sess.UID == uid {
			delete(m.sessions, sid)
		}
	}
	for _, ak := range m.mtprotoAuthKeys {
		if ak.UserUID == uid {
			ak.UserUID = ""
		}
	}
	for code, inv := range m.invites {
		if inv.CreatedBy == uid {
			delete(m.invites, code)
		}
	}
	return nil
}

func (m *MemoryStore) CountChannelMessages(_ context.Context, channelID string, channelType uint8) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.msgsByChannel[memChannelKey(channelID, channelType)]), nil
}

func (m *MemoryStore) MaxMTProtoMsgID(_ context.Context) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.mtprotoNextMsgID > 0 {
		return m.mtprotoNextMsgID, nil
	}
	return 1000, nil
}

func (m *MemoryStore) ListChannelMessagesAfterTGID(_ context.Context, channelID string, channelType uint8, afterTGID int, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket := m.msgsByChannel[memChannelKey(channelID, channelType)]
	out := make([]models.AuditMessage, 0, limit)
	for _, msg := range bucket {
		tgID := m.mtprotoMsgGoToTG[msg.MessageID]
		if tgID > afterTGID {
			cp := *msg
			cp.TGMsgID = tgID
			out = append(out, cp)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *MemoryStore) IsGroupMember(_ context.Context, groupID, uid string) bool {
	if groupID == "" || uid == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if set := m.groupMemberSet[groupID]; set != nil {
		_, ok := set[uid]
		return ok
	}
	if g, ok := m.groups[groupID]; ok && g != nil {
		if g.IsActiveOwner(uid) {
			return true
		}
		for _, member := range g.MemberUIDs {
			if member == uid {
				return true
			}
		}
	}
	return false
}

func (m *MemoryStore) ListGroupMemberUIDs(_ context.Context, groupID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if set := m.groupMemberSet[groupID]; len(set) > 0 {
		out := make([]string, 0, len(set))
		for uid := range set {
			out = append(out, uid)
		}
		sort.Strings(out)
		return out, nil
	}
	g, ok := m.groups[groupID]
	if !ok || g == nil {
		return nil, ErrNotFound
	}
	out := make([]string, len(g.MemberUIDs))
	copy(out, g.MemberUIDs)
	return out, nil
}

func (m *MemoryStore) ListAllUsersForSync(_ context.Context, limit int) ([]models.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.User, 0, len(m.users))
	for _, u := range m.users {
		if u != nil {
			out = append(out, *u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) LookupMTProtoMsgID(_ context.Context, goMsgID string) (int, error) {
	if goMsgID == "" {
		return 0, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if id, ok := m.mtprotoMsgGoToTG[goMsgID]; ok && id > 0 {
		return id, nil
	}
	return 0, ErrNotFound
}


