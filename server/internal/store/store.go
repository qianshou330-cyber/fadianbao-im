package store

import (
	"context"
	"errors"

	"fadianbao/server/internal/models"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
)

type Store interface {
	Close()
	InitSchema(ctx context.Context) error

	// Users & Auth
	CreateUser(ctx context.Context, u *models.User) error
	GetUserByUsernameOrPhone(ctx context.Context, login string) (*models.User, error)
	GetUserByUID(ctx context.Context, uid string) (*models.User, error)
	ListUsers(ctx context.Context, query string, limit int) ([]models.User, error)

	// Invite Codes
	CreateInviteCode(ctx context.Context, inv *models.InviteCode) error
	ListInviteCodes(ctx context.Context) ([]models.InviteCode, error)
	ConsumeInviteCode(ctx context.Context, code string) error

	// Settings
	GetSettings(ctx context.Context) (models.SystemSettings, error)
	UpdateSettings(ctx context.Context, s models.SystemSettings) error

	// Contacts & Groups
	AddFriend(ctx context.Context, userUID, peerUID, remark string) error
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
}

func DefaultSettings() models.SystemSettings {
	return models.SystemSettings{
		RegistrationMode: models.RegModeInviteOnly,
		AntiRecallPolicy: models.PolicyAllUsers,
		BroadcastPolicy:  models.PolicyAllUsers,
	}
}
