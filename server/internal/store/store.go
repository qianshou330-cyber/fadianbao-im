package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fadianbao/server/internal/models"
)

var (
	ErrNotFound             = errors.New("not found")
	ErrConflict             = errors.New("already exists")
	ErrForbidden            = errors.New("forbidden")
	ErrUsernameLocked       = errors.New("username change locked")
	ErrPollClosed                 = errors.New("poll closed")
	ErrPollRevoteNotAllowed       = errors.New("revote not allowed")
	ErrPollOptionInvalid          = errors.New("poll option invalid")
	ErrPollCorrectOptionProtected = errors.New("cannot delete quiz correct answer")
	ErrInvalidCloudStorageKey     = errors.New("invalid cloud storage key: must match ^[A-Za-z0-9_-]{1,128}$")
	ErrCloudStorageValueTooLarge  = errors.New("cloud storage value exceeds 4096 bytes")
	ErrCloudStorageQuotaExceeded  = errors.New("cloud storage key limit exceeded (max 1024 keys)")
)

type Store interface {
	Close()
	InitSchema(ctx context.Context) error

	// Users & Auth
	CreateUser(ctx context.Context, u *models.User) error
	GetUserByUsernameOrPhone(ctx context.Context, login string) (*models.User, error)
	GetUserByUID(ctx context.Context, uid string) (*models.User, error)
	ListUsers(ctx context.Context, query string, limit int) ([]models.User, error)

	// Invite Codes (Admin-only)
	CreateInviteCode(ctx context.Context, inv *models.InviteCode) error
	GetInviteCode(ctx context.Context, code string) (*models.InviteCode, error)
	ListInviteCodes(ctx context.Context) ([]models.InviteCode, error)
	ListInviteCodesByCreator(ctx context.Context, creatorUID string) ([]models.InviteCode, error)
	EnsureAdminInviteCode(ctx context.Context, adminUID string) (*models.InviteCode, error)
	ConsumeInviteCode(ctx context.Context, code string) error

	// Settings
	GetSettings(ctx context.Context) (models.SystemSettings, error)
	UpdateSettings(ctx context.Context, s models.SystemSettings) error

	// Contacts & Groups
	AddFriend(ctx context.Context, userUID, peerUID, remark string) error
	IsFriend(ctx context.Context, userUID, peerUID string) bool
	ListContacts(ctx context.Context, userUID string) ([]models.Contact, error)
	CreateGroup(ctx context.Context, g *models.Group) error
	AddGroupMembers(ctx context.Context, groupID string, memberUIDs []string) error
	ListGroupsForUser(ctx context.Context, userUID string) ([]models.Group, error)
	GetGroup(ctx context.Context, groupID string) (*models.Group, error)

	// Messages & Audit (Anti-Recall Retention)
	SaveAuditMessage(ctx context.Context, m *models.AuditMessage) error
	GetAuditMessage(ctx context.Context, messageID string) (*models.AuditMessage, error)
	MarkMessageEdited(ctx context.Context, messageID, newPayloadJSON, editHistoryJSON string) error
	MarkMessageRecalled(ctx context.Context, messageID, recalledBy string) error
	ListChannelMessages(ctx context.Context, channelID string, channelType uint8, limit int) ([]models.AuditMessage, error)
	ListRecalledMessages(ctx context.Context, limit int) ([]models.AuditMessage, error)

	// Folders & Tags
	CreateFolder(ctx context.Context, f *models.Folder) error
	UpdateFolder(ctx context.Context, ownerUID, folderID, name, colorHex, iconName string, sortOrder int) error
	DeleteFolder(ctx context.Context, ownerUID, folderID string) error
	SetFolderItems(ctx context.Context, ownerUID, folderID string, items []models.FolderItem) error
	ListFolders(ctx context.Context, ownerUID string) ([]models.Folder, error)

	// Quick Replies & Broadcast
	CreateQuickReply(ctx context.Context, qr *models.QuickReply) error
	ListQuickReplies(ctx context.Context, ownerUID string) ([]models.QuickReply, error)
	DeleteQuickReply(ctx context.Context, ownerUID, id string) error

	CreateBroadcastTask(ctx context.Context, task *models.BroadcastTask, targets []models.BroadcastTarget) error
	ListBroadcastTasks(ctx context.Context, ownerUID string, limit int) ([]models.BroadcastTask, error)
	GetBroadcastTask(ctx context.Context, ownerUID, taskID string) (*models.BroadcastTask, error)
	UpdateBroadcastTarget(ctx context.Context, targetID int64, status, errMsg string) error
	UpdateBroadcastTaskStats(ctx context.Context, taskID, status string, sentCount, failedCount int, done bool) error

	// Media
	SaveMediaFile(ctx context.Context, mf *models.MediaFile) error
	GetMediaFile(ctx context.Context, fileID string) (*models.MediaFile, error)

	// App Releases
	CreateRelease(ctx context.Context, rel *models.AppRelease) error
	GetLatestRelease(ctx context.Context, platform string) (*models.AppRelease, error)

	// v2.0.0: Pinned Messages, Reactions, Polls, Scheduled Messages & Channel Prefs
	SetPinnedMessage(ctx context.Context, pin *models.PinnedMessage) error
	ClearPinnedMessage(ctx context.Context, channelID string, channelType uint8) error
	GetPinnedMessage(ctx context.Context, channelID string, channelType uint8) (*models.PinnedMessage, error)

	ToggleReaction(ctx context.Context, messageID, userUID, emoji string) (map[string][]string, error)
	GetReactions(ctx context.Context, messageID string) (map[string][]string, error)

	CreatePoll(ctx context.Context, poll *models.Poll) error
	GetPoll(ctx context.Context, pollID string) (*models.Poll, error)
	VotePoll(ctx context.Context, pollID, userUID string, optionIndices []int) (*models.Poll, error)
	ClosePoll(ctx context.Context, pollID, operatorUID string) (*models.Poll, error)

	CreateScheduledMessage(ctx context.Context, sm *models.ScheduledMessage) error
	ListScheduledMessages(ctx context.Context, ownerUID string) ([]models.ScheduledMessage, error)
	CancelScheduledMessage(ctx context.Context, ownerUID, id string) error
	ListDueScheduledMessages(ctx context.Context, limit int) ([]models.ScheduledMessage, error)
	MarkScheduledMessageResult(ctx context.Context, id, status, errMsg string) error

	UpsertChannelPref(ctx context.Context, pref models.ChannelPref) error
	ListChannelPrefs(ctx context.Context, userUID string) ([]models.ChannelPref, error)

	// v2.2.0: Custom Sticker Packs cross-device sync
	UpsertStickerPack(ctx context.Context, pack *models.StickerPack) error
	ListStickerPacks(ctx context.Context, userUID string) ([]models.StickerPack, error)
	DeleteStickerPack(ctx context.Context, ownerUID, packID string) error

	// v3.0.0: User Profile, Presence, Multi-Device Sessions, Channels, Forum Topics,
	// Multi-Pins, Auto-Delete Expiry, Channel Comments, Admin Console & Audit Logs
	UpdateUserProfile(ctx context.Context, uid string, nickname, bio, avatarURL, onlinePrivacy *string) (*models.User, error)
	AdminUpdateUser(ctx context.Context, uid string, nickname, role, status, disabledReason, newPasswordHash *string) (*models.User, error)
	UpdateUserLastSeen(ctx context.Context, uid string, ts time.Time) error

	CreateSession(ctx context.Context, sess *models.UserSession) error
	ListSessions(ctx context.Context, uid string) ([]models.UserSession, error)
	TouchSession(ctx context.Context, sessionID string) error
	RevokeSession(ctx context.Context, uid, sessionID string) error
	RevokeOtherSessions(ctx context.Context, uid, keepSessionID string) error
	RevokeAllUserSessions(ctx context.Context, uid string) error
	IsSessionRevoked(ctx context.Context, sessionID string) (bool, error)

	ListAllGroups(ctx context.Context, query string, limit int) ([]models.Group, error)
	GetGroupByInviteSlug(ctx context.Context, slug string) (*models.Group, error)
	UpdateGroupSettings(ctx context.Context, groupID string, name, desc, announcement, inviteSlug *string, slowModeSec *int, isMutedAll *bool) (*models.Group, error)
	RemoveGroupMember(ctx context.Context, groupID, uid string) error
	DeleteGroup(ctx context.Context, groupID string) error

	CreateForumTopic(ctx context.Context, topic *models.ForumTopic) error
	ListForumTopics(ctx context.Context, groupID string) ([]models.ForumTopic, error)
	UpdateForumTopic(ctx context.Context, groupID, topicID string, title *string, isPinned, isClosed *bool) (*models.ForumTopic, error)

	AddChannelPin(ctx context.Context, pin *models.PinnedMessage) error
	RemoveChannelPin(ctx context.Context, channelID string, channelType uint8, messageID string) error
	ListChannelPins(ctx context.Context, channelID string, channelType uint8) ([]models.PinnedMessage, error)

	DeleteExpiredMessages(ctx context.Context, now time.Time) ([]models.AuditMessage, error)
	IncrementMessageViews(ctx context.Context, messageID string) (int, error)
	AddChannelComment(ctx context.Context, c *models.ChannelComment) error
	ListChannelComments(ctx context.Context, postMsgID string, limit int) ([]models.ChannelComment, error)

	SearchAllMessages(ctx context.Context, query, fromUID, channelID string, limit int) ([]models.AuditMessage, error)
	ListReleases(ctx context.Context, limit int) ([]models.AppRelease, error)
	SetInviteEnabled(ctx context.Context, code string, enabled bool) error
	AppendAdminAuditLog(ctx context.Context, entry *models.AdminAuditLog) error
	ListAdminAuditLogs(ctx context.Context, limit int) ([]models.AdminAuditLog, error)
	GetDashboardStats(ctx context.Context) (models.DashboardStats, error)

	// v3.1.0: 50K Scale Pagination, Cloud Drafts, User Blocks, Read Receipts & Extended Group/User Ops
	ListDialogs(ctx context.Context, userUID string, archived bool, cursor string, limit int) ([]models.DialogSummary, string, error)
	ListContactsPaginated(ctx context.Context, userUID, query, cursor string, limit int) ([]models.Contact, string, int, error)
	UpdateContactRemark(ctx context.Context, userUID, peerUID, remark string) error
	DeleteContact(ctx context.Context, userUID, peerUID string) error

	ListGroupIDsForUser(ctx context.Context, userUID string) ([]string, error)
	ListGroupMembersPaginated(ctx context.Context, groupID, query, cursor string, limit int) ([]models.GroupMemberInfo, string, int, error)
	UpdateGroupMember(ctx context.Context, groupID, uid string, customTitle *string, isMuted *bool) error
	UpdateGroupExtra(ctx context.Context, groupID string, avatarURL, kind *string, protectContent *bool) (*models.Group, error)
	IsGroupMemberMuted(ctx context.Context, groupID, uid string) bool

	ListChannelMessagesKeyset(ctx context.Context, channelID string, channelType uint8, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error)
	FindFirstMessageAfterDate(ctx context.Context, channelID string, channelType uint8, after time.Time) (*models.AuditMessage, error)
	ClearChannelHistory(ctx context.Context, channelID string, channelType uint8) error
	ClearAllChannelPins(ctx context.Context, channelID string, channelType uint8) error

	UpsertDraft(ctx context.Context, d models.UserDraft) error
	ListDrafts(ctx context.Context, userUID string) ([]models.UserDraft, error)

	BlockUser(ctx context.Context, userUID, targetUID string) error
	UnblockUser(ctx context.Context, userUID, targetUID string) error
	ListBlockedUsers(ctx context.Context, userUID string) ([]models.User, error)
	IsBlocked(ctx context.Context, userUID, targetUID string) bool

	RecordMessageRead(ctx context.Context, messageID, channelID string, channelType uint8, readerUID string) error
	ListMessageSeenBy(ctx context.Context, messageID string, limit int) ([]models.MessageSeenBy, error)

	UpdateUsername(ctx context.Context, uid, newUsername string) (*models.User, error)
	IsUsernameAvailable(ctx context.Context, username string) (bool, error)
	DeleteForumTopic(ctx context.Context, groupID, topicID string) error
	UpdateScheduledMessageTime(ctx context.Context, ownerUID, id string, sendAt time.Time) (*models.ScheduledMessage, error)

	// v3.2.0: SHA-256 Media Dedup & O(1) Channel Read Watermarks (Double Check ✓✓)
	GetMediaFileBySHA256(ctx context.Context, sha256 string) (*models.MediaFile, error)
	FindSyncedMediaByUploaderSHA256(ctx context.Context, uploaderUID, sha256 string, sizeBytes int64) (*models.MediaFile, error)
	UpsertChannelReadState(ctx context.Context, channelKey string, channelType uint8, readerUID, msgID string, msgTS time.Time, msgSenderUID string) (advancedPeerMax bool, err error)
	GetChannelLatestMessage(ctx context.Context, channelKey string, channelType uint8) (*models.AuditMessage, error)
	GetMessageByID(ctx context.Context, messageID string) (*models.AuditMessage, error)

	// v3.3.0: Official Parity, Multi-Admin, Join Requests, Multi-Invites, GIFs/Stickers, Multi-Avatars & Moderation Reports
	SetGroupAdmin(ctx context.Context, groupID, targetUID, promotedBy, role string, rights map[string]bool, customTitle string) error
	IsGroupAdminOrOwner(ctx context.Context, groupID, uid string) bool
	TransferGroupOwner(ctx context.Context, groupID, oldOwnerUID, newOwnerUID string) error
	UpdateGroupV33Flags(ctx context.Context, groupID string, participantsHidden, signaturesEnabled, joinRequestRequired *bool) (*models.Group, error)

	CreateGroupJoinRequest(ctx context.Context, req *models.GroupJoinRequest) error
	ListGroupJoinRequests(ctx context.Context, groupID string, status string, limit int) ([]models.GroupJoinRequest, error)
	ReviewGroupJoinRequest(ctx context.Context, groupID, userUID, reviewerUID string, approve bool) error
	ReviewAllGroupJoinRequests(ctx context.Context, groupID, reviewerUID string, approve bool) (int, error)

	CreateGroupInvite(ctx context.Context, inv *models.GroupInvite) error
	ListGroupInvites(ctx context.Context, groupID string, includeRevoked bool) ([]models.GroupInvite, error)
	GetGroupInviteBySlug(ctx context.Context, slug string) (*models.GroupInvite, error)
	UpdateGroupInvite(ctx context.Context, groupID, slug string, title *string, usageLimit *int, expiresAt *time.Time, requestNeeded, isRevoked *bool) (*models.GroupInvite, error)
	DeleteGroupInvite(ctx context.Context, groupID, slug string) error
	DeleteRevokedGroupInvites(ctx context.Context, groupID string) error
	RecordGroupInviteUse(ctx context.Context, slug, groupID, userUID string) error
	ListGroupInviteUses(ctx context.Context, groupID, slug string, limit int) ([]models.GroupInviteUse, error)

	SaveUserGIF(ctx context.Context, g *models.SavedGIF) error
	DeleteUserGIF(ctx context.Context, userUID, gifID string) error
	ListUserGIFs(ctx context.Context, userUID string, limit int) ([]models.SavedGIF, error)

	UpsertUserSticker(ctx context.Context, st *models.UserSticker) error
	DeleteUserSticker(ctx context.Context, userUID, kind, stickerID string) error
	ClearUserStickers(ctx context.Context, userUID, kind string) error
	ListUserStickers(ctx context.Context, userUID, kind string, limit int) ([]models.UserSticker, error)

	AddUserProfilePhoto(ctx context.Context, ph *models.UserProfilePhoto) error
	ListUserProfilePhotos(ctx context.Context, userUID string) ([]models.UserProfilePhoto, error)
	SetPrimaryProfilePhoto(ctx context.Context, userUID, photoID string) (string, error)
	ClearPrimaryProfilePhoto(ctx context.Context, userUID string) error
	DeleteUserProfilePhoto(ctx context.Context, userUID, photoID string) (string, error)

	ListCommonGroups(ctx context.Context, uidA, uidB string, limit int) ([]models.Group, error)
	GetUserByPhone(ctx context.Context, phone string) (*models.User, error)
	UpdateContactNote(ctx context.Context, userUID, peerUID, note string) error
	ListTopPeers(ctx context.Context, userUID string, limit int) ([]models.TopPeer, error)
	HideTopPeer(ctx context.Context, userUID, peerUID string) error

	GetAccountTTL(ctx context.Context, uid string) (int, error)
	SetAccountTTL(ctx context.Context, uid string, days int) error
	SetChannelThemeAndTTL(ctx context.Context, userUID, channelID string, channelType uint8, themeEmoticon *string, historyTTLSec *int) error

	ListUnreadMentions(ctx context.Context, userUID, username, channelKey string, channelType uint8, limit int) ([]models.AuditMessage, error)
	MarkMentionsRead(ctx context.Context, userUID, channelKey string, channelType uint8) error
	ListUnreadReactions(ctx context.Context, userUID, channelKey string, channelType uint8, limit int) ([]models.AuditMessage, error)
	MarkReactionsRead(ctx context.Context, userUID, channelKey string, channelType uint8) error

	CreateModerationReport(ctx context.Context, rep *models.ModerationReport) error
	ListModerationReports(ctx context.Context, status string, limit int) ([]models.ModerationReport, error)
	GetModerationReport(ctx context.Context, reportID string) (*models.ModerationReport, error)
	ResolveModerationReport(ctx context.Context, reportID, status, resolution, resolvedBy string) (*models.ModerationReport, error)

	// v3.4.0: Full P0 + P1 Parity (Search, Privacy, Notifications, Password, Wallpapers, Group Governance, Reactions, Todos, Chatlists, Stories, Group Calls, Stats, WebPush)
	SearchMessagesV34(ctx context.Context, f models.MessageSearchFilter) ([]models.AuditMessage, int, error)
	GetUserPrivacySettings(ctx context.Context, uid string) (map[string]models.PrivacyRule, error)
	SetUserPrivacyRule(ctx context.Context, uid, key string, rule models.PrivacyRule) error
	GetUserGlobalPrivacy(ctx context.Context, uid string) (models.GlobalPrivacySettings, error)
	SetUserGlobalPrivacy(ctx context.Context, uid string, g models.GlobalPrivacySettings) error
	GetUserNotificationSettings(ctx context.Context, uid string) (models.NotificationSettings, error)
	SetUserNotificationSettings(ctx context.Context, uid string, n models.NotificationSettings) error
	GetUserDefaultHistoryTTL(ctx context.Context, uid string) (int, error)
	SetUserDefaultHistoryTTL(ctx context.Context, uid string, sec int) error
	GetUserDefaultReaction(ctx context.Context, uid string) (string, error)
	SetUserDefaultReaction(ctx context.Context, uid, emoji string) error
	SetUserBirthday(ctx context.Context, uid, birthday string) error
	UpdateUserPasswordHash(ctx context.Context, uid, passwordHash string) error
	AddUserWallpaper(ctx context.Context, wp *models.UserWallpaper) error
	ListUserWallpapers(ctx context.Context, uid string) ([]models.UserWallpaper, error)
	SetContactCustomPhoto(ctx context.Context, userUID, peerUID, photoURL string) error
	ListContactCustomPhotos(ctx context.Context, userUID string) (map[string]string, error)

	IsGroupUsernameAvailable(ctx context.Context, username, excludeGroupID string) (bool, error)
	SetGroupPublicUsername(ctx context.Context, groupID, username string) (*models.Group, error)
	GetGroupByPublicUsername(ctx context.Context, username string) (*models.Group, error)
	UpdateGroupV34Settings(ctx context.Context, groupID string, preHistoryHidden *bool, enabledReactionsJSON *string, linkedDiscussionGroupID *string, joinToSend *bool, viewForumAsMessages *bool) (*models.Group, error)
	DeleteParticipantMessages(ctx context.Context, groupID, targetUID, operatorUID string) ([]string, error)
	ListMessageReactionDetails(ctx context.Context, messageID string, emojiFilter string, limit int) ([]models.ReactionPeerDetail, error)
	RemoveUserMessageReaction(ctx context.Context, messageID, targetUID, emoji string) error

	ListSavedReactionTags(ctx context.Context, userUID string) ([]models.SavedReactionTag, error)
	UpsertSavedReactionTag(ctx context.Context, userUID, emoji, title string) error

	CreateTodoList(ctx context.Context, todo *models.TodoList) error
	GetTodoList(ctx context.Context, messageID string) (*models.TodoList, error)
	UpdateTodoList(ctx context.Context, messageID, title string, items []models.TodoItem) (*models.TodoList, error)
	ToggleTodoItem(ctx context.Context, messageID string, itemID int, actorUID string, completed bool) (*models.TodoList, error)

	CreateChatlistInvite(ctx context.Context, inv *models.ChatlistInvite) error
	ListChatlistInvites(ctx context.Context, ownerUID string) ([]models.ChatlistInvite, error)
	GetChatlistInvite(ctx context.Context, slug string) (*models.ChatlistInvite, error)
	DeleteChatlistInvite(ctx context.Context, ownerUID, slug string) error

	CreateStory(ctx context.Context, st *models.UserStory) error
	ListActiveStories(ctx context.Context, viewerUID string) ([]models.UserStory, error)
	ListUserStories(ctx context.Context, targetUID, viewerUID string, includeExpired bool) ([]models.UserStory, error)
	GetStory(ctx context.Context, storyID string) (*models.UserStory, error)
	DeleteStory(ctx context.Context, userUID, storyID string) error
	MarkStoryViewed(ctx context.Context, storyID, viewerUID string) error
	ReactStory(ctx context.Context, storyID, viewerUID, reaction string) error
	ListStoryViewers(ctx context.Context, storyID string, limit int) ([]models.StoryViewer, error)

	CreateOrGetGroupCall(ctx context.Context, groupID, creatorUID, title string, isVideo bool) (*models.GroupCall, error)
	GetActiveGroupCallByGroup(ctx context.Context, groupID string) (*models.GroupCall, error)
	GetGroupCall(ctx context.Context, callID string) (*models.GroupCall, error)
	JoinGroupCall(ctx context.Context, callID, uid string, isMuted, isVideoOn bool) (*models.GroupCall, error)
	LeaveGroupCall(ctx context.Context, callID, uid string) (*models.GroupCall, error)
	UpdateGroupCallParticipant(ctx context.Context, callID, uid string, isMuted, isHandRaised, isPresenting, isVideoOn *bool) (*models.GroupCall, error)
	EndGroupCall(ctx context.Context, callID string) error

	GetChannelStatistics(ctx context.Context, groupID string) (*models.ChannelStatistics, error)

	UpsertWebPushSubscription(ctx context.Context, sub *models.WebPushSubscription) error
	DeleteWebPushSubscription(ctx context.Context, userUID, endpoint string) error
	ListWebPushSubscriptions(ctx context.Context, userUID string) ([]models.WebPushSubscription, error)
	CountWebPushSubscriptions(ctx context.Context) (int, error)
	GetSystemKV(ctx context.Context, key string) (string, error)
	SetSystemKV(ctx context.Context, key, val string) error

	// v4.0.0: Persistent MTProto 2.0 Auth Keys for native C++/Qt Desktop clients
	UpsertMTProtoAuthKey(ctx context.Context, k *models.MTProtoAuthKey) error
	GetMTProtoAuthKey(ctx context.Context, authKeyID int64) (*models.MTProtoAuthKey, error)
	BindMTProtoAuthKeyUser(ctx context.Context, authKeyID int64, userUID string, layer int) error
	BindMTProtoTempKey(ctx context.Context, tempAuthKeyID, permAuthKeyID int64) error
	DeleteMTProtoAuthKey(ctx context.Context, authKeyID int64) error
	UnbindMTProtoKeysByPermID(ctx context.Context, permAuthKeyID int64) error
	UnbindMTProtoKeysByUser(ctx context.Context, userUID string) error

	// v4.0.1: Persistent MTProto Message & File ID Mappings (restart-proof)
	GetOrCreateMTProtoMsgID(ctx context.Context, goMsgID string) (int, error)
	ResolveMTProtoMsgID(ctx context.Context, tgMsgID int) (string, error)
	UpsertMTProtoFileID(ctx context.Context, tgFileID int64, goFileID string) error
	ResolveMTProtoFileID(ctx context.Context, tgFileID int64) (string, error)
	ListMTProtoIDMappings(ctx context.Context) (msgMap map[string]int, fileMap map[string]int64, mediaFileIDs []string, err error)

	// v4.0.2: Restart-proof sync, exact history counts & Admin user deletion
	DeleteUser(ctx context.Context, uid string) error
	CountChannelMessages(ctx context.Context, channelID string, channelType uint8) (int, error)
	MaxMTProtoMsgID(ctx context.Context) (int, error)
	ListChannelMessagesAfterTGID(ctx context.Context, channelID string, channelType uint8, afterTGID int, limit int) ([]models.AuditMessage, error)

	// v4.0.4: Unbounded group member lookup & ACL checks + full user seeding (>50 users) + policy retention
	IsGroupMember(ctx context.Context, groupID, uid string) bool
	ListGroupMemberUIDs(ctx context.Context, groupID string) ([]string, error)
	ListAllUsersForSync(ctx context.Context, limit int) ([]models.User, error)
	DeleteMessagesByRetention(ctx context.Context, now time.Time, groupDays, privateDays int) ([]models.AuditMessage, error)

	// v4.0.5 (Round 3): Read-only MTProto lookup, session governance, media GC, granular group bans & read states
	LookupMTProtoMsgID(ctx context.Context, goMsgID string) (int, error)
	RevokeStaleSessions(ctx context.Context, cutoff time.Time) (int, error)
	DeleteUnreferencedMediaFiles(ctx context.Context, fileIDs []string) ([]models.MediaFile, error)
	GetGroupMemberInfo(ctx context.Context, groupID, uid string) (*models.GroupMemberInfo, error)
	UpdateGroupMemberBannedRights(ctx context.Context, groupID, uid string, isMuted bool, bannedRightsJSON string, bannedUntil *time.Time) error
	UpdateGroupDefaultBannedRights(ctx context.Context, groupID string, isMutedAll bool, defaultBannedRightsJSON string) (*models.Group, error)
	GetChannelReadStates(ctx context.Context, channelKey string, channelType uint8) (map[string]models.ChannelReadState, error)

	// v4.0.6 (Round 4): Full DialogFilter flags, audio transcription payload caching, story pin toggle & group admin audit logs
	UpdateFolderFilterJSON(ctx context.Context, ownerUID, folderID, filterJSON string) error
	UpdateAuditMessagePayload(ctx context.Context, messageID, payloadJSON string) error
	SetStoryPinned(ctx context.Context, userUID, storyID string, pinned bool) error
	AppendChannelAdminLog(ctx context.Context, entry *models.ChannelAdminLog) error
	ListChannelAdminLogs(ctx context.Context, groupID, query string, maxID, minID int64, limit int) ([]models.ChannelAdminLog, error)

	// v4.1 (Round 5): Admin CRM, privacy, one-time username lock, mute/freeze & batch history clear
	GetFriendship(ctx context.Context, userUID, peerUID string) (remark string, note string, isFriend bool, err error)
	UpdateUsernameWithLock(ctx context.Context, uid, newUsername string, lockAfter bool) (*models.User, error)
	SetUserUsernameLock(ctx context.Context, uid string, locked bool) (*models.User, error)
	AdminUpdateUserExtra(ctx context.Context, uid string, patch models.AdminUserExtraPatch) (*models.User, error)
	SearchAdminUsersCRM(ctx context.Context, filter models.AdminUserCRMFilter) ([]models.AdminUserCRMRow, int, error)
	BatchSetUserMute(ctx context.Context, uids []string, mutedUntil *time.Time, reason string) (int, error)
	BatchSetUserStatus(ctx context.Context, uids []string, status, reason string) (int, error)
	BatchSetUsernameLock(ctx context.Context, uids []string, locked bool) (int, error)
	BatchClearUserChatHistory(ctx context.Context, uids []string, scope string, keepAudit bool, clearedBy, reason string) ([]models.ClearedChannel, error)

	// v4.2 (Round 6): Official Mini Apps & Push Device Tokens
	ListMiniApps(ctx context.Context, includeDisabled bool) ([]models.MiniApp, error)
	GetMiniAppByID(ctx context.Context, id int64) (*models.MiniApp, error)
	GetMiniAppBySlug(ctx context.Context, slug string) (*models.MiniApp, error)
	GetMiniAppByBotUsername(ctx context.Context, botUsername string) (*models.MiniApp, error)
	CreateMiniApp(ctx context.Context, app *models.MiniApp) error
	UpdateMiniApp(ctx context.Context, app *models.MiniApp) (*models.MiniApp, error)
	DeleteMiniApp(ctx context.Context, id int64) error

	UpsertPushDeviceToken(ctx context.Context, tok *models.PushDeviceToken) error
	DeletePushDeviceToken(ctx context.Context, uid string, tokenType int, token string) error
	ListPushDeviceTokens(ctx context.Context, uid string) ([]models.PushDeviceToken, error)

	// v4.4 (Round 8): Self-healing telemetry, watchdog probe runs & Mini-App WSS relay metering
	UpsertTelemetryIssue(ctx context.Context, issue *models.TelemetryIssue) (*models.TelemetryIssue, bool, error)
	ListTelemetryIssues(ctx context.Context, status, platform, severity string, limit int) ([]models.TelemetryIssue, error)
	UpdateTelemetryIssueStatus(ctx context.Context, id int64, status string) (*models.TelemetryIssue, error)
	CreateWatchdogRun(ctx context.Context, run *models.WatchdogRun) (*models.WatchdogRun, error)
	ListWatchdogRuns(ctx context.Context, limit int) ([]models.WatchdogRun, error)
	AddMiniAppRelayBytes(ctx context.Context, id int64, monthKey string, delta int64) (int64, error)

	// v4.5 (Round 9): Persistent login/session security, physical key deletion, group bans, 777000 notification log & media backfill
	ConfirmSession(ctx context.Context, uid, sessionID string) error
	GetSessionByID(ctx context.Context, sessionID string) (*models.UserSession, error)
	HasBoundMTProtoAuthKey(ctx context.Context, uid string) (bool, error)
	DeleteMTProtoKeysByPermID(ctx context.Context, permAuthKeyID int64, ownerUID string) error
	DeleteMTProtoKeysByUser(ctx context.Context, userUID string) error
	DeleteOtherMTProtoKeysByUser(ctx context.Context, userUID string, keepPermAuthKeyID int64) error
	AddGroupBan(ctx context.Context, groupID, uid string) error
	RemoveGroupBan(ctx context.Context, groupID, uid string) error
	IsGroupBanned(ctx context.Context, groupID, uid string) bool
	CreateAdminNotificationTask(ctx context.Context, task *models.AdminNotificationTask) error
	ListAdminNotificationTasks(ctx context.Context, limit int) ([]models.AdminNotificationTask, error)
	PurgeLegacy777000WatchdogMessages(ctx context.Context) ([]models.AuditMessage, error)
	HardDeleteAuditMessage(ctx context.Context, messageID string) (*models.AuditMessage, error)
	ListMediaFilesForBackfill(ctx context.Context, limit int) ([]models.MediaFile, error)
	UpdateMediaFileMetadata(ctx context.Context, mf *models.MediaFile) error

	// v4.6 (Round 10): Persistent PTS state/log, monotonic tg_msg_id cursor history, forum topic history/deletion,
	// video avatar metadata, 24x7 Auto-Inspector findings & safe repair jobs.
	GetMTProtoPtsState(ctx context.Context, scopeKey string) (int64, error)
	AdvanceMTProtoPts(ctx context.Context, scopeKey string, delta int, baseline int64, entry *models.MTProtoPtsLogEntry) (int64, error)
	ListMTProtoPtsLog(ctx context.Context, scopeKey string, afterPts int64, limit int) ([]models.MTProtoPtsLogEntry, error)
	PruneMTProtoPtsLog(ctx context.Context, keepPerScope int, maxAge time.Duration) (int, error)

	ListChannelMessagesByTGID(ctx context.Context, q models.TGHistoryQuery) ([]models.AuditMessage, int, error)
	ListChannelMessagesByTopicKeyset(ctx context.Context, channelID string, channelType uint8, topicID string, aliases []string, includeUntagged bool, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error)
	ListChannelMessagesByTopicKeysetForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, topicID string, aliases []string, includeUntagged bool, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error)
	DeleteForumTopicHistory(ctx context.Context, groupID, topicID string, aliases []string) ([]models.AuditMessage, error)
	CountMissingMTProtoMsgIDs(ctx context.Context) (int, error)
	ReindexMissingMTProtoMsgIDs(ctx context.Context) (int, error)

	UpdateGroupAvatarVideo(ctx context.Context, groupID, avatarURL, videoFileID string, videoStartTS float64, videoEmojiMarkup string) (*models.Group, error)

	UpsertInspectorFinding(ctx context.Context, f *models.InspectorFinding) (*models.InspectorFinding, bool, error)
	ListInspectorFindings(ctx context.Context, status, probeKey, severity string, limit int) ([]models.InspectorFinding, error)
	GetInspectorFinding(ctx context.Context, id int64) (*models.InspectorFinding, error)
	ResolveInspectorFindingsByProbe(ctx context.Context, probeKey string, keepFingerprints []string, newStatus string) (int, error)
	UpdateInspectorFindingStatus(ctx context.Context, id int64, status string) (*models.InspectorFinding, error)

	CreateRepairJob(ctx context.Context, job *models.RepairJob) (*models.RepairJob, error)
	FinishRepairJob(ctx context.Context, id int64, status, previewJSON, resultJSON, errText string) (*models.RepairJob, error)
	ListRepairJobs(ctx context.Context, limit int) ([]models.RepairJob, error)

	GetSessionConsistencyStats(ctx context.Context, staleAge time.Duration) (models.SessionConsistencyStats, error)
	PruneStaleUnconfirmedAndGhostSessions(ctx context.Context, staleAge time.Duration, dryRun bool) (staleUnconfirmed int, ghostMT int, err error)
	GetDBHealthMetrics(ctx context.Context) (models.DBHealthMetrics, error)
	RunSafeDBMaintenance(ctx context.Context, retentionDays int, dryRun bool) (prunedWatchdog int, prunedPtsLog int, analyzed bool, err error)
	ListRecentMediaFiles(ctx context.Context, limit int) ([]models.MediaFile, error)

	// v4.6.2 (Round 11): Per-user hidden messages & clear watermarks, PTS floor, SQL search calendar/positions, media refcount & probe cleanup.
	HideMessageForUser(ctx context.Context, userUID, channelID, messageID string) error
	ListHiddenMessageIDs(ctx context.Context, userUID, channelID string) (map[string]struct{}, error)
	SetUserChannelClearWatermark(ctx context.Context, userUID, channelID string, clearedBefore time.Time) error
	GetUserChannelClearWatermark(ctx context.Context, userUID, channelID string) (*time.Time, error)
	ListChannelMessagesKeysetForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error)
	ListChannelMessagesForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, limit int) ([]models.AuditMessage, error)
	ListChannelMessagesAfterTGIDForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, afterTGID int, limit int) ([]models.AuditMessage, error)
	DeleteMTProtoMsgID(ctx context.Context, messageID string) error
	CountMediaStorageKeyRefs(ctx context.Context, storageKey, excludeFileID string) (int, error)
	GetMTProtoPtsLogFloor(ctx context.Context, scopeKey string) (minPts int64, count int, err error)
	SearchChannelMessagesByFilter(ctx context.Context, q models.TGChannelSearchQuery) ([]models.AuditMessage, int, error)

	// v4.6.3 (Round 12): OSS media sync tracking, per-user media access check, atomic scheduled message claiming,
	// batched WebPush lookup, targeted MTProto file ID existence check, and persistent poll_id mappings.
	MarkMediaOSSSynced(ctx context.Context, fileID string, synced bool) error
	ListOSSSyncedMediaFilesOlderThan(ctx context.Context, cutoff time.Time, limit int) ([]models.MediaFile, error)
	CanUserAccessMediaFile(ctx context.Context, uid, fileID string) (bool, error)
	HasMTProtoFileID(ctx context.Context, fileID string) (bool, error)
	ListWebPushSubscriptionsByUsers(ctx context.Context, uids []string) (map[string][]models.WebPushSubscription, error)
	ClaimDueScheduledMessages(ctx context.Context, limit int) ([]models.ScheduledMessage, error)
	PersistMTProtoPollID(ctx context.Context, pollID string, tgPollID int64) error
	ListMTProtoPollIDMappings(ctx context.Context) (map[string]int64, error)

	// v4.6.4 (Round 13): OSS retry sweeper, OSS status counts, and clearing marked_unread on read.
	ListUnsyncedMediaFiles(ctx context.Context, limit int) ([]models.MediaFile, error)
	GetMediaOSSStats(ctx context.Context) (models.MediaOSSStats, error)
	ClearChannelMarkedUnread(ctx context.Context, userUID, channelID string, channelType uint8) error

	// v4.6.5 (Round 14): Local media eviction flag (anti-disk-full LRU) & owner-leave automatic succession/dissolution.
	MarkMediaLocalEvicted(ctx context.Context, fileID string, evicted bool) error
	LeaveGroupWithSuccession(ctx context.Context, groupID, uid string) (newOwnerUID string, dissolved bool, err error)

	// v4.6.6 (Round 15): Direct numeric ID & strict username lookup, official one-way contact queries,
	// DM history reply check, and batched iOS APNs alert token lookup.
	GetUserByID(ctx context.Context, id int64) (*models.User, error)
	GetUserByUsername(ctx context.Context, username string) (*models.User, error)
	HasContact(ctx context.Context, ownerUID, peerUID string) bool
	IsMutualContact(ctx context.Context, uidA, uidB string) bool
	HasConversationHistory(ctx context.Context, uidA, uidB string) bool
	ListPushDeviceTokensByUsers(ctx context.Context, uids []string) (map[string][]models.PushDeviceToken, error)

	// v4.6.7 (Round 16): Stories full parity, quotas, 30-day archive cleanup, OSS storage_key lookup,
	// unbounded group pagination, and paginated/enriched admin audit queries.
	GetMediaFileByStorageKey(ctx context.Context, storageKey string) (*models.MediaFile, error)
	CountUserStoriesSince(ctx context.Context, userUID string, since time.Time) (int, error)
	UpdateStory(ctx context.Context, st *models.UserStory) (*models.UserStory, error)
	ListAllStoriesAdmin(ctx context.Context, query, status string, limit, offset int) ([]models.UserStory, int, error)
	DeleteExpiredNonPinnedStories(ctx context.Context, cutoff time.Time, limit int) ([]models.UserStory, error)
	ListUsersWithActiveStories(ctx context.Context, viewerUID string, targetUIDs []string) (map[string]models.UserStory, error)
	ListReadPeerStories(ctx context.Context, viewerUID string) (map[string]string, error)
	ListAllGroupsPaginated(ctx context.Context, limit, offset int) ([]models.Group, error)
	ListRecalledMessagesPaginated(ctx context.Context, query, channelID string, limit, offset int) ([]models.AuditMessage, int, error)
	ListAdminAuditLogsPaginated(ctx context.Context, query, action string, limit, offset int) ([]models.AdminAuditLog, int, error)

	// v4.6.8 (Round 17): Sticker pack lookup, single channel pref lookup, protected-source media check,
	// and unified user_story_preferences (close friends, story blocklist, hidden story owners).
	GetStickerPackByID(ctx context.Context, packID string) (*models.StickerPack, error)
	GetChannelPref(ctx context.Context, userUID, channelID string, channelType uint8) (models.ChannelPref, bool, error)
	IsMediaFileProtectedForUser(ctx context.Context, uid, fileID string) (bool, error)
	GetUserStoryPreferences(ctx context.Context, uid string) (models.UserStoryPreferences, error)
	SetUserStoryCloseFriends(ctx context.Context, uid string, friendUIDs []string) (models.UserStoryPreferences, error)
	SetUserStoryBlocklist(ctx context.Context, uid string, blockedUIDs []string) (models.UserStoryPreferences, error)
	SetUserStoryPeerHidden(ctx context.Context, uid, ownerUID string, hidden bool) (models.UserStoryPreferences, error)

	// v4.6.10 (Round 19): Paginated admin message search, push token stats, and total unread badge counter.
	SearchAllMessagesPaginated(ctx context.Context, query, fromUID, channelID string, limit, offset int) ([]models.AuditMessage, int, error)
	CountPushDeviceTokensByType(ctx context.Context) (map[int]int, error)
	CountUserTotalUnread(ctx context.Context, uid string) (int, error)

	// v4.6.15 (Round 24): Pinned stories separation, group-level history_ttl_sec, fast group video avatar lookup,
	// unsynced media refcount, viewer-scoped by-date lookup, safe housekeeping, and telemetry/inspector finding sync.
	ListPinnedUserStories(ctx context.Context, targetUID, viewerUID string) ([]models.UserStory, error)
	UpdateGroupHistoryTTL(ctx context.Context, groupID string, ttlSec int) error
	FindGroupVideoAvatarByStaticFileID(ctx context.Context, staticFileID string) (string, error)
	CountUnsyncedMediaStorageKeyRefs(ctx context.Context, storageKey, excludeFileID string) (int, error)
	FindFirstMessageAfterDateForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, after time.Time) (*models.AuditMessage, error)
	RunSafeHousekeepingBatch(ctx context.Context, now time.Time, batchLimit int) (models.HousekeepingResult, error)
	UpdateInspectorFindingStatusByFingerprint(ctx context.Context, fingerprint, status string) (bool, error)
	UpdateTelemetryIssueStatusByFingerprint(ctx context.Context, fingerprint, status string) (bool, error)

	// v4.6.16 (Round 25): Anti-recall-safe soft history clear, bounded history clear,
	// cursor-paginated OSS retry, direct story viewer lookup, and owner succession preview.
	SoftRecallChannelHistory(ctx context.Context, channelID string, channelType uint8, actorUID string, maxCreatedAt *time.Time) ([]string, error)
	ClearChannelHistoryBefore(ctx context.Context, channelID string, channelType uint8, maxCreatedAt *time.Time) ([]string, error)
	ListUnsyncedMediaFilesAfter(ctx context.Context, afterCreatedAt time.Time, afterFileID string, limit int) ([]models.MediaFile, error)
	GetStoryViewer(ctx context.Context, storyID, viewerUID string) (*models.StoryViewer, bool, error)
	PredictGroupSuccessor(ctx context.Context, groupID, ownerUID string) (string, error)

	// v4.6.18 (Round 27): Persistent group calls, independent session TTL, Mini App CloudStorage,
	// burned view-once ttl_read media, saved dialog pins, story pin-to-top, scheduled message edit,
	// and batched message reactions lookup.
	SaveGroupCallMeta(ctx context.Context, call *models.GroupCall) error
	GetGroupCallByIntID(ctx context.Context, intID int64) (*models.GroupCall, error)
	ListActiveGroupCalls(ctx context.Context) ([]*models.GroupCall, error)
	UpdateGroupCallTitle(ctx context.Context, callID, title string) error
	UpdateGroupCallJoinMuted(ctx context.Context, callID string, joinMuted bool) error
	UpsertGroupCallParticipantMeta(ctx context.Context, p *models.GroupCallParticipant) error

	GetSessionTTL(ctx context.Context, uid string) (int, error)
	SetSessionTTL(ctx context.Context, uid string, days int) error

	MiniAppCloudStorageSet(ctx context.Context, uid string, appID int64, key, value string) error
	MiniAppCloudStorageGet(ctx context.Context, uid string, appID int64, keys []string) (map[string]string, error)
	MiniAppCloudStorageDelete(ctx context.Context, uid string, appID int64, keys []string) error
	MiniAppCloudStorageKeys(ctx context.Context, uid string, appID int64) ([]string, error)

	MarkTTLMediaBurned(ctx context.Context, fileID, messageID string) error
	IsTTLMediaBurned(ctx context.Context, fileID string) (bool, error)

	SetSavedDialogPinned(ctx context.Context, uid, peerKey string, pinned bool) error
	ListPinnedSavedDialogs(ctx context.Context, uid string) ([]string, error)

	SetStoryPinnedToTop(ctx context.Context, uid, storyID string, pinned bool) error
	ListPinnedToTopStoryIDs(ctx context.Context, uid string) ([]string, error)

	GetScheduledMessage(ctx context.Context, id string) (*models.ScheduledMessage, error)
	UpdateScheduledMessage(ctx context.Context, id, senderUID, newPayloadJSON string, newSendAt *time.Time) (*models.ScheduledMessage, error)

	GetReactionsForMessages(ctx context.Context, messageIDs []string) (map[string]map[string][]string, error)

	// v4.6.19 (Round 28): Atomic single scheduled message claim & anonymous download protection check.
	ClaimScheduledMessageByID(ctx context.Context, ownerUID, schedID string) (*models.ScheduledMessage, error)
	IsMediaFileProtectedAny(ctx context.Context, fileID string) (bool, error)

	// v4.6.21 (Round 29): Welcome messages, member tags, real 2FA SRP + 7-day pending owner transfer,
	// super polls + real voted_at, repeat/silent scheduled, bulk delete participant reactions,
	// group call comments, and private AI tones + daily quota.
	ListGroupWelcomeMessages(ctx context.Context, groupID string) ([]models.GroupWelcomeMessage, error)
	UpsertGroupWelcomeMessage(ctx context.Context, msg *models.GroupWelcomeMessage) error
	DeleteGroupWelcomeMessage(ctx context.Context, groupID string, msgSeq int) error
	DeleteAllGroupWelcomeMessages(ctx context.Context, groupID string) error

	SetGroupAllowMemberEditRank(ctx context.Context, groupID string, allow bool) (*models.Group, error)
	SetGroupMemberRank(ctx context.Context, groupID, uid, rank string) error

	GetUser2FAPassword(ctx context.Context, userUID string) (*models.User2FAPassword, error)
	UpsertUser2FAPassword(ctx context.Context, pw *models.User2FAPassword) error
	DeleteUser2FAPassword(ctx context.Context, userUID string) error

	SetGroupPendingCreator(ctx context.Context, groupID, pendingUID string, pendingAt *time.Time) error
	ListDuePendingCreatorGroups(ctx context.Context, cutoff time.Time, limit int) ([]models.Group, error)
	ClearGroupPendingCreator(ctx context.Context, groupID string) error

	AddPollOption(ctx context.Context, pollID string, opt models.PollOption, maxOptions int) (*models.Poll, error)
	DeletePollOption(ctx context.Context, pollID string, optionIndex int) (*models.Poll, error)
	ListPollVotes(ctx context.Context, pollID string, optionIndex *int) ([]models.PollVoteRecord, error)

	CountActiveRepeatingScheduledMessages(ctx context.Context, ownerUID string) (int, error)
	UpdateScheduledMessageOptions(ctx context.Context, id, senderUID, newPayloadJSON string, newSendAt *time.Time, repeatPeriodSec *int, silent *bool) (*models.ScheduledMessage, error)
	RemoveUserChannelReactions(ctx context.Context, channelID string, channelType uint8, targetUID string) ([]string, error)

	CreateGroupCallMessage(ctx context.Context, msg *models.GroupCallMessage) error
	ListGroupCallMessages(ctx context.Context, callID string, limit int) ([]models.GroupCallMessage, error)
	DeleteGroupCallMessages(ctx context.Context, callID string, ids []int) ([]int, error)
	GetGroupCallMessageByID(ctx context.Context, callID string, id int) (*models.GroupCallMessage, error)

	CreateAIComposeTone(ctx context.Context, tone *models.AIComposeTone) error
	UpdateAIComposeTone(ctx context.Context, tone *models.AIComposeTone) (*models.AIComposeTone, error)
	DeleteAIComposeTone(ctx context.Context, ownerUID string, id int64) error
	GetAIComposeToneByID(ctx context.Context, id int64) (*models.AIComposeTone, error)
	GetAIComposeToneBySlug(ctx context.Context, slug string) (*models.AIComposeTone, error)
	ListAIComposeTones(ctx context.Context, ownerUID string) ([]models.AIComposeTone, error)
	IncrementAIComposeToneInstalls(ctx context.Context, id int64, delta int) error
	GetAIUsageDaily(ctx context.Context, userUID, dayKey string) (int, error)
	IncrementAIUsageDaily(ctx context.Context, userUID, dayKey string, limit int) (int, bool, error)
	SetAIChatStyle(ctx context.Context, userUID, peerKey, styleJSON string) error
	GetAIChatStyle(ctx context.Context, userUID, peerKey string) (string, error)

	// v4.6.22 (Round 30): Per-user AI tone saves, bulk AI chat styles, group shared theme,
	// chatlist invite edits, deterministic future creator lookup, and left groups history.
	SaveAIComposeToneForUser(ctx context.Context, userUID string, toneID int64, save bool) (changed bool, err error)
	ListSavedAIComposeTones(ctx context.Context, userUID string) ([]models.AIComposeTone, error)
	ListUserAIChatStyles(ctx context.Context, userUID string) (map[string]string, error)
	SetGroupTheme(ctx context.Context, groupID, emoticon string) error
	UpdateChatlistInvite(ctx context.Context, ownerUID, slug, title string, groupIDs []string) (*models.ChatlistInvite, error)
	GetFutureGroupCreator(ctx context.Context, groupID string) (string, error)
	ListLeftGroupsForUser(ctx context.Context, userUID string, offset, limit int) ([]models.Group, error)
}

func DefaultSettings() models.SystemSettings {
	defaultScreenshotNotify := true
	defaultDirectOSSUpload := true
	defaultAIFallback := true
	return models.SystemSettings{
		RegistrationMode:            models.RegModeInviteOnly,
		AntiRecallPolicy:            models.PolicyAllUsers,
		AntiRecallMode:              models.AntiRecallModeHideMemberRevoke,
		BroadcastPolicy:             models.PolicyAllUsers,
		AdminBypassFlags:            true,
		InviteGreetingTemplate:      models.DefaultInviteGreetingTemplate,
		Features:                    models.DefaultFeatureFlags(),
		GroupMessageRetentionDays:   3,
		PrivateMessageRetentionDays: 30,
		VoiceCallPolicy:             models.VoiceCallPolicyAdminToMember,
		StoryDailyLimit:             models.DefaultStoryDailyLimit,
		StoryMaxVideoSec:            models.DefaultStoryMaxVideoSec,
		StoryArchiveRetentionDays:   models.DefaultStoryArchiveRetentionDays,
		StoryDefaultNoForwards:      true,
		EnableScreenshotNotify:      &defaultScreenshotNotify,
		DirectOSSUploadEnabled:      &defaultDirectOSSUpload,
		AIFallbackToTranslate:       &defaultAIFallback,
		AIDailyLimit:                models.DefaultAIDailyLimit,
		AIRPMLimit:                  models.DefaultAIRPMLimit,
	}
}

func isSixDigitCode(code string) bool {
	if len(code) != 6 {
		return false
	}
	for i := 0; i < 6; i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

func generateSixDigitCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return fmt.Sprintf("%06d", 100000+(time.Now().UnixNano()%900000))
	}
	return fmt.Sprintf("%06d", 100000+n.Int64())
}
