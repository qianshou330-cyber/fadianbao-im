package models

import (
	"encoding/json"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	RoleSuperAdmin = "super_admin"
	RoleAdmin      = "admin"
	RoleMember     = "member"
	RoleSystem     = "system"

	SystemServiceUID        = "sys_777000"
	SystemServiceUsername   = "fadianbao_service"
	SystemServiceNickname   = "发电报"
	SystemServiceTGID int64 = 777000

	RegModeInviteOnly   = "invite_only"
	RegModeOpen         = "open"
	RegModeAdminOnly    = "admin_only"
	RegModeSMSOpen      = "sms_open"
	RegModeSMSAndInvite = "sms_and_invite"

	PolicyAllUsers   = "all_users"
	PolicyAdminsOnly = "admins_only"
	PolicyDisabled   = "disabled"

	ChannelTypePerson = 1
	ChannelTypeGroup  = 2

	GroupKindGroup   = "group"
	GroupKindChannel = "channel"
	GroupKindForum   = "forum"

	MsgTypeText          = 1
	MsgTypeImage         = 2
	MsgTypeFile          = 3
	MsgTypeVoice         = 4
	MsgTypePoll          = 5
	MsgTypeMergedForward = 6
	MsgTypeSticker       = 7
	MsgTypeAlbum         = 8
	MsgTypeVideoNote     = 9
	MsgTypeCall          = 10
	MsgTypeTodoList      = 11
	MsgTypeDice          = 12
	MsgTypeService       = 13
	MsgTypeEdit          = 101
	MsgTypeRecall        = 102
	MsgTypeRead          = 103
	MsgTypePin           = 104
	MsgTypeReaction      = 105
	MsgTypePollVote      = 106
	MsgTypeTodoUpdate    = 107
)

func IsAdminRole(role string) bool {
	return role == RoleSuperAdmin || role == RoleAdmin
}

func IsSystemUser(uid, role string) bool {
	return uid == SystemServiceUID || role == RoleSystem
}

// IsGlobalNonBypassFlag reports whether flagKey applies globally to ALL users including admins
// (never bypassed by admin_bypass_flags). Call, voice-transcription, and custom-proxy toggles apply globally to everyone.
func IsGlobalNonBypassFlag(flagKey string) bool {
	switch flagKey {
	case "allow_voice_call", "allow_video_call", "allow_group_call", "allow_voice_transcription", "allow_custom_proxy", "allow_ai_tools":
		return true
	default:
		return false
	}
}

type User struct {
	ID                   int64      `json:"id"`
	FdbID                int64      `json:"fdb_id,omitempty"`
	UID                  string     `json:"uid"`
	Username             string     `json:"username"`
	Phone                string     `json:"phone"`
	Nickname             string     `json:"nickname"`
	AvatarURL            string     `json:"avatar_url"`
	AvatarPhotoID        string     `json:"avatar_photo_id,omitempty"`
	AvatarVideoURL       string     `json:"avatar_video_url,omitempty"`
	VideoFileID          string     `json:"video_file_id,omitempty"`
	VideoStartTS         float64    `json:"video_start_ts,omitempty"`
	HasVideoAvatar       bool       `json:"has_video_avatar,omitempty"`
	Bio                  string     `json:"bio"`
	Birthday             string     `json:"birthday,omitempty"`
	PasswordHash         string     `json:"-"`
	Role                 string     `json:"role"`
	Status               string     `json:"status,omitempty"` // active | disabled | frozen
	DisabledReason       string     `json:"disabled_reason,omitempty"`
	OnlinePrivacy        string     `json:"online_privacy"` // everyone | contacts | nobody
	AccountTTLDays       int        `json:"account_ttl_days,omitempty"`
	SessionTTLDays       int        `json:"session_ttl_days,omitempty"`
	DefaultHistoryTTLSec int        `json:"default_history_ttl_sec,omitempty"`
	DefaultReaction      string     `json:"default_reaction,omitempty"`
	LastSeenAt           *time.Time `json:"last_seen_at,omitempty"`
	InvitedByUID         string     `json:"invited_by_uid,omitempty"`
	InvitedByCode        string     `json:"invited_by_code,omitempty"`
	PersonalInviteCode   string     `json:"personal_invite_code,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	// v4.1: one-time username change lock, mute and admin CRM remark.
	UsernameLocked    bool       `json:"username_locked"`
	UsernameChangedAt *time.Time `json:"username_changed_at,omitempty"`
	MutedUntil        *time.Time `json:"muted_until"`
	MutedReason       string     `json:"-"`
	AdminRemark       string     `json:"-"`
	// v4.6.6: viewer-scoped contact relationship flags (populated on REST user/search responses).
	IsContact       bool `json:"is_contact,omitempty"`
	IsMutualContact bool `json:"is_mutual_contact,omitempty"`
}

// UserStatusFrozen marks an account frozen by an admin: login refused, all
// sessions revoked, data preserved.
const UserStatusFrozen = "frozen"

// PermanentMuteUntil is the sentinel used for "永久禁言".
var PermanentMuteUntil = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// IsMuted reports whether the user is currently muted.
func (u *User) IsMuted(now time.Time) bool {
	return u != nil && u.MutedUntil != nil && u.MutedUntil.After(now)
}

// IsPermanentlyMuted reports whether the mute is the permanent sentinel.
func (u *User) IsPermanentlyMuted() bool {
	return u != nil && u.MutedUntil != nil && u.MutedUntil.Year() >= 9999
}

// IsFrozen reports whether the account is frozen.
func (u *User) IsFrozen() bool {
	return u != nil && u.Status == UserStatusFrozen
}

type UserSession struct {
	SessionID     string     `json:"session_id"`
	UID           string     `json:"uid"`
	DeviceName    string     `json:"device_name"`
	Platform      string     `json:"platform"`
	SystemVersion string     `json:"system_version,omitempty"`
	AppVersion    string     `json:"app_version,omitempty"`
	IPAddr        string     `json:"ip_addr"`
	UserAgent     string     `json:"user_agent"`
	PermAuthKeyID int64      `json:"perm_auth_key_id,omitempty"`
	IsAuxiliary   bool       `json:"is_auxiliary,omitempty"`
	Unconfirmed   bool       `json:"unconfirmed"`
	ConfirmedAt   *time.Time `json:"confirmed_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	LastActiveAt  time.Time  `json:"last_active_at"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
}

// IsAuxiliarySession reports whether a session row represents a cross-DC media-only
// auxiliary connection that must be excluded from user-facing active device lists (R25-SRV-08).
func IsAuxiliarySession(s UserSession) bool {
	if s.IsAuxiliary {
		return true
	}
	if strings.HasPrefix(s.SessionID, "mt_dc_") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(s.Platform), "MTProto-Aux")
}

// IsHistoricalAuxiliarySession identifies legacy pre-v4.6.16 cross-DC imported media rows
// created with generic ("FaDianBao Client", "MTProto") metadata so idle copies (>1h) can be cleaned up.
func IsHistoricalAuxiliarySession(s UserSession) bool {
	if IsAuxiliarySession(s) {
		return true
	}
	return strings.TrimSpace(s.DeviceName) == "FaDianBao Client" && strings.TrimSpace(s.Platform) == "MTProto"
}

const DefaultInviteGreetingTemplate = "用户{nickname}通过你的邀请码{code}成功注册，现在可以开始聊天了"

type InviteCode struct {
	Code          string     `json:"code"`
	CreatedBy     string     `json:"created_by"`
	OwnerUsername string     `json:"owner_username,omitempty"`
	OwnerNickname string     `json:"owner_nickname,omitempty"`
	MaxUses       int        `json:"max_uses"`
	UsedCount     int        `json:"used_count"`
	Enabled       bool       `json:"enabled"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

type FeatureFlags struct {
	// Media & Input (7)
	AllowSendImage         bool `json:"allow_send_image"`
	AllowSendOriginalImage bool `json:"allow_send_original_image"`
	AllowSendFile          bool `json:"allow_send_file"`
	AllowSendVoice         bool `json:"allow_send_voice"`
	AllowSendVideo         bool `json:"allow_send_video"`
	AllowStickersAndGIF    bool `json:"allow_stickers_and_gif"`
	AllowLinkPreview       bool `json:"allow_link_preview"`

	// Calls & Presence (7)
	AllowVoiceCall       bool `json:"allow_voice_call"`
	AllowVideoCall       bool `json:"allow_video_call"`
	AllowScreenShare     bool `json:"allow_screen_share"`
	AllowTypingIndicator bool `json:"allow_typing_indicator"`
	AllowOnlinePresence  bool `json:"allow_online_presence"`
	AllowReadReceipts    bool `json:"allow_read_receipts"`
	AllowReactions       bool `json:"allow_reactions"`

	// Social & Groups (5)
	AllowAddContact    bool `json:"allow_add_contact"`
	AllowCreateGroup   bool `json:"allow_create_group"`
	AllowCreateChannel bool `json:"allow_create_channel"`
	AllowCreatePoll    bool `json:"allow_create_poll"`
	AllowForumTopics   bool `json:"allow_forum_topics"`

	// Security & Permissions (7)
	AllowMessageEdit     bool `json:"allow_message_edit"`
	AllowMessageRecall   bool `json:"allow_message_recall"`
	AllowForwardMessages bool `json:"allow_forward_messages"`
	AllowAutoDelete      bool `json:"allow_auto_delete"`
	AllowUserRegister    bool `json:"allow_user_register"`
	GlobalProtectContent bool `json:"global_protect_content"`
	AllowMultiAccount    bool `json:"allow_multi_account"`

	// v3.3.0: Official Parity & Governance (5)
	AllowGIFSearch         bool `json:"allow_gif_search"`
	AllowMessageTranslate  bool `json:"allow_message_translate"`
	AllowUserReports       bool `json:"allow_user_reports"`
	AllowGroupJoinRequests bool `json:"allow_group_join_requests"`
	AllowMultiInvites      bool `json:"allow_multi_invites"`

	// v3.4.0: Flagship Collaboration & Social Modules (6)
	AllowGroupCall     bool `json:"allow_group_call"`
	AllowStories       bool `json:"allow_stories"`
	AllowTodoLists     bool `json:"allow_todo_lists"`
	AllowQuickReplies  bool `json:"allow_quick_replies"`
	AllowSharedFolders bool `json:"allow_shared_folders"`
	AllowChannelStats  bool `json:"allow_channel_stats"`

	// v4.0.2: Enterprise Operations & Anti-Poaching Full Controls (11 -> Total 48)
	AllowStrangerDM        bool   `json:"allow_stranger_dm"`
	AllowChangeProfile     bool   `json:"allow_change_profile"`
	AllowChangeAvatar      bool   `json:"allow_change_avatar"`
	AllowChangeUsername    bool   `json:"allow_change_username"`
	AllowViewGroupMembers  bool   `json:"allow_view_group_members"`
	AllowGroupInviteLink   bool   `json:"allow_group_invite_link"`
	AllowPinMessages       bool   `json:"allow_pin_messages"`
	AllowClearHistory      bool   `json:"allow_clear_history"`
	AllowSavedMessages     bool   `json:"allow_saved_messages"`
	AllowGlobalSearch      bool   `json:"allow_global_search"`
	AllowMediaDownload     bool   `json:"allow_media_download"`
	EnableScreenshotNotify bool   `json:"enable_screenshot_notify"`
	// v4.6.17 (Round 26): Full 59-Flag Enterprise Matrix (+10 -> Total 59)
	AllowVoiceTranscription bool   `json:"allow_voice_transcription"`
	AllowMiniApps           bool   `json:"allow_mini_apps"`
	AllowMessageEffects     bool   `json:"allow_message_effects"`
	AllowScheduledMessages  bool   `json:"allow_scheduled_messages"`
	AllowVideoAvatar        bool   `json:"allow_video_avatar"`
	AllowVideoNotes         bool   `json:"allow_video_notes"`
	AllowDiceGames          bool   `json:"allow_dice_games"`
	AllowChatFolders        bool   `json:"allow_chat_folders"`
	AllowChatThemes         bool   `json:"allow_chat_themes"`
	AllowQRLogin            bool   `json:"allow_qr_login"`
	// v4.6.18 (Round 27): Full 64-Flag Enterprise Matrix (+5 -> Total 64 boolean + 2 policies = 66 keys)
	AllowLocationShare   bool `json:"allow_location_share"`
	AllowContactShare    bool `json:"allow_contact_share"`
	AllowCustomProxy     bool `json:"allow_custom_proxy"`
	AllowCloudDrafts     bool `json:"allow_cloud_drafts"`
	AllowChannelComments bool `json:"allow_channel_comments"`
	// v4.6.21 (Round 29): Full 70-Flag Enterprise Matrix (+6 -> Total 70 boolean + 2 policies = 72 keys)
	AllowWelcomeMessages   bool   `json:"allow_welcome_messages"`
	AllowMemberTags        bool   `json:"allow_member_tags"`
	AllowPollExtensions    bool   `json:"allow_poll_extensions"`
	AllowRepeatScheduled   bool   `json:"allow_repeat_scheduled"`
	AllowGroupCallComments bool   `json:"allow_group_call_comments"`
	AllowAITools           bool   `json:"allow_ai_tools"`
	VoiceCallPolicy        string `json:"voice_call_policy,omitempty"`
	AntiRecallMode         string `json:"anti_recall_mode,omitempty"`
}

func DefaultFeatureFlags() FeatureFlags {
	return FeatureFlags{
		AllowSendImage:          true,
		AllowSendOriginalImage:  true,
		AllowSendFile:           true,
		AllowSendVoice:          true,
		AllowSendVideo:          true,
		AllowStickersAndGIF:     true,
		AllowLinkPreview:        true,
		AllowVoiceCall:          false,
		AllowVideoCall:          false,
		AllowScreenShare:        true,
		AllowTypingIndicator:    true,
		AllowOnlinePresence:     true,
		AllowReadReceipts:       true,
		AllowReactions:          true,
		AllowAddContact:         true,
		AllowCreateGroup:        true,
		AllowCreateChannel:      true,
		AllowCreatePoll:         true,
		AllowForumTopics:        true,
		AllowMessageEdit:        true,
		AllowMessageRecall:      true,
		AllowForwardMessages:    true,
		AllowAutoDelete:         true,
		AllowUserRegister:       true,
		GlobalProtectContent:    false,
		AllowMultiAccount:       true,
		AllowGIFSearch:          true,
		AllowMessageTranslate:   true,
		AllowUserReports:        true,
		AllowGroupJoinRequests:  true,
		AllowMultiInvites:       true,
		AllowGroupCall:          false,
		AllowStories:            true,
		AllowTodoLists:          true,
		AllowQuickReplies:       true,
		AllowSharedFolders:      true,
		AllowChannelStats:       true,
		AllowStrangerDM:         true,
		AllowChangeProfile:      true,
		AllowChangeAvatar:       true,
		AllowChangeUsername:     true,
		AllowViewGroupMembers:   true,
		AllowGroupInviteLink:    true,
		AllowPinMessages:        true,
		AllowClearHistory:       true,
		AllowSavedMessages:      true,
		AllowGlobalSearch:       true,
		AllowMediaDownload:      true,
		EnableScreenshotNotify:  true,
		AllowVoiceTranscription: false,
		AllowMiniApps:           true,
		AllowMessageEffects:     true,
		AllowScheduledMessages:  true,
		AllowVideoAvatar:        true,
		AllowVideoNotes:         true,
		AllowDiceGames:          true,
		AllowChatFolders:        true,
		AllowChatThemes:         true,
		AllowQRLogin:            true,
		AllowLocationShare:      false,
		AllowContactShare:       false,
		AllowCustomProxy:        false,
		AllowCloudDrafts:        true,
		AllowChannelComments:    true,
		AllowWelcomeMessages:    true,
		AllowMemberTags:         true,
		AllowPollExtensions:     true,
		AllowRepeatScheduled:    true,
		AllowGroupCallComments:  true,
		AllowAITools:            false,
		VoiceCallPolicy:         VoiceCallPolicyAdminToMember,
		AntiRecallMode:          AntiRecallModeHideMemberRevoke,
	}
}

// UnmarshalFeatureFlagsWithDefaults unmarshals stored features_json on top of DefaultFeatureFlags()
// so legacy 59-key production JSON retains all 59 persisted flags untouched while missing new keys
// safely inherit their v4.6.18 defaults (zero production override).
func UnmarshalFeatureFlagsWithDefaults(raw []byte) (FeatureFlags, error) {
	f := DefaultFeatureFlags()
	if len(strings.TrimSpace(string(raw))) == 0 {
		return f, nil
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return f, err
	}
	return f, nil
}

// EffectiveFeatureFlagsForRole computes the role-resolved 64-flag view matching MTProto help.getAppConfig,
// REST /api/v1/config/public, /api/v1/features, and WS config.updated.
// Global non-bypass flags (voice/video/group calls, voice transcription, custom proxy), registration,
// and screenshot notify are NEVER blindly overridden by admin_bypass_flags.
func EffectiveFeatureFlagsForRole(s SystemSettings, role string) FeatureFlags {
	f := s.Features
	isAdmin := IsAdminRole(role)
	bypass := isAdmin && s.AdminBypassFlags
	flagBool := func(v bool) bool {
		if bypass {
			return true
		}
		return v
	}
	f.AllowSendImage = flagBool(f.AllowSendImage)
	f.AllowSendOriginalImage = flagBool(f.AllowSendOriginalImage)
	f.AllowSendFile = flagBool(f.AllowSendFile)
	f.AllowSendVoice = flagBool(f.AllowSendVoice)
	f.AllowSendVideo = flagBool(f.AllowSendVideo)
	f.AllowStickersAndGIF = flagBool(f.AllowStickersAndGIF)
	f.AllowLinkPreview = flagBool(f.AllowLinkPreview)
	f.AllowVoiceCall = CanInitiateVoiceCall(s, role)
	// AllowVideoCall, AllowGroupCall, AllowVoiceTranscription are global non-bypass flags.
	f.AllowScreenShare = flagBool(f.AllowScreenShare)
	f.AllowTypingIndicator = flagBool(f.AllowTypingIndicator)
	f.AllowOnlinePresence = flagBool(f.AllowOnlinePresence)
	f.AllowReadReceipts = flagBool(f.AllowReadReceipts)
	f.AllowReactions = flagBool(f.AllowReactions)
	f.AllowAddContact = flagBool(f.AllowAddContact)
	f.AllowCreateGroup = flagBool(f.AllowCreateGroup)
	f.AllowCreateChannel = flagBool(f.AllowCreateChannel)
	f.AllowCreatePoll = flagBool(f.AllowCreatePoll)
	f.AllowForumTopics = flagBool(f.AllowForumTopics)
	f.AllowMessageEdit = flagBool(f.AllowMessageEdit)
	f.AllowMessageRecall = flagBool(f.AllowMessageRecall)
	f.AllowForwardMessages = flagBool(f.AllowForwardMessages)
	f.AllowAutoDelete = flagBool(f.AllowAutoDelete)
	// AllowUserRegister is site-wide policy, not bypassed.
	f.GlobalProtectContent = !bypass && f.GlobalProtectContent
	f.AllowMultiAccount = flagBool(f.AllowMultiAccount)
	f.AllowGIFSearch = flagBool(f.AllowGIFSearch)
	f.AllowMessageTranslate = flagBool(f.AllowMessageTranslate)
	f.AllowUserReports = flagBool(f.AllowUserReports)
	f.AllowGroupJoinRequests = flagBool(f.AllowGroupJoinRequests)
	f.AllowMultiInvites = flagBool(f.AllowMultiInvites)
	f.AllowStories = flagBool(f.AllowStories)
	f.AllowTodoLists = flagBool(f.AllowTodoLists)
	f.AllowQuickReplies = flagBool(f.AllowQuickReplies)
	f.AllowSharedFolders = flagBool(f.AllowSharedFolders)
	f.AllowChannelStats = flagBool(f.AllowChannelStats)
	f.AllowStrangerDM = flagBool(f.AllowStrangerDM)
	f.AllowChangeProfile = flagBool(f.AllowChangeProfile)
	f.AllowChangeAvatar = flagBool(f.AllowChangeAvatar)
	f.AllowChangeUsername = flagBool(f.AllowChangeUsername)
	f.AllowViewGroupMembers = flagBool(f.AllowViewGroupMembers)
	f.AllowGroupInviteLink = flagBool(f.AllowGroupInviteLink)
	f.AllowPinMessages = flagBool(f.AllowPinMessages)
	f.AllowClearHistory = flagBool(f.AllowClearHistory)
	f.AllowSavedMessages = flagBool(f.AllowSavedMessages)
	f.AllowGlobalSearch = flagBool(f.AllowGlobalSearch)
	f.AllowMediaDownload = flagBool(f.AllowMediaDownload)
	f.EnableScreenshotNotify = EffectiveEnableScreenshotNotify(s)
	f.AllowMiniApps = flagBool(f.AllowMiniApps)
	f.AllowMessageEffects = flagBool(f.AllowMessageEffects)
	f.AllowScheduledMessages = flagBool(f.AllowScheduledMessages)
	f.AllowVideoAvatar = flagBool(f.AllowVideoAvatar)
	f.AllowVideoNotes = flagBool(f.AllowVideoNotes)
	f.AllowDiceGames = flagBool(f.AllowDiceGames)
	f.AllowChatFolders = flagBool(f.AllowChatFolders)
	f.AllowChatThemes = flagBool(f.AllowChatThemes)
	f.AllowQRLogin = flagBool(f.AllowQRLogin)
	f.AllowLocationShare = flagBool(f.AllowLocationShare)
	f.AllowContactShare = flagBool(f.AllowContactShare)
	// AllowCustomProxy is a global non-bypass flag (never overridden by admin_bypass_flags).
	f.AllowCloudDrafts = flagBool(f.AllowCloudDrafts)
	f.AllowChannelComments = flagBool(f.AllowChannelComments)
	f.AllowWelcomeMessages = flagBool(f.AllowWelcomeMessages)
	f.AllowMemberTags = flagBool(f.AllowMemberTags)
	f.AllowPollExtensions = flagBool(f.AllowPollExtensions)
	f.AllowRepeatScheduled = flagBool(f.AllowRepeatScheduled)
	f.AllowGroupCallComments = flagBool(f.AllowGroupCallComments)
	// AllowAITools is a global non-bypass flag (never overridden by admin_bypass_flags).
	f.VoiceCallPolicy = EffectiveVoiceCallPolicy(s)
	f.AntiRecallMode = EffectiveAntiRecallMode(s)
	return f
}

func (f FeatureFlags) IsEnabled(key string) bool {
	switch key {
	case "allow_send_image":
		return f.AllowSendImage
	case "allow_send_original_image":
		return f.AllowSendOriginalImage
	case "allow_send_file":
		return f.AllowSendFile
	case "allow_send_voice":
		return f.AllowSendVoice
	case "allow_send_video":
		return f.AllowSendVideo
	case "allow_stickers_and_gif":
		return f.AllowStickersAndGIF
	case "allow_link_preview":
		return f.AllowLinkPreview
	case "allow_voice_call":
		return f.AllowVoiceCall
	case "allow_video_call":
		return f.AllowVideoCall
	case "allow_screen_share":
		return f.AllowScreenShare
	case "allow_typing_indicator":
		return f.AllowTypingIndicator
	case "allow_online_presence":
		return f.AllowOnlinePresence
	case "allow_read_receipts":
		return f.AllowReadReceipts
	case "allow_reactions":
		return f.AllowReactions
	case "allow_add_contact":
		return f.AllowAddContact
	case "allow_create_group":
		return f.AllowCreateGroup
	case "allow_create_channel":
		return f.AllowCreateChannel
	case "allow_create_poll":
		return f.AllowCreatePoll
	case "allow_forum_topics":
		return f.AllowForumTopics
	case "allow_message_edit":
		return f.AllowMessageEdit
	case "allow_message_recall":
		return f.AllowMessageRecall
	case "allow_forward_messages":
		return f.AllowForwardMessages
	case "allow_auto_delete":
		return f.AllowAutoDelete
	case "allow_user_register":
		return f.AllowUserRegister
	case "global_protect_content":
		return f.GlobalProtectContent
	case "allow_multi_account":
		return f.AllowMultiAccount
	case "allow_gif_search":
		return f.AllowGIFSearch
	case "allow_message_translate":
		return f.AllowMessageTranslate
	case "allow_user_reports":
		return f.AllowUserReports
	case "allow_group_join_requests":
		return f.AllowGroupJoinRequests
	case "allow_multi_invites":
		return f.AllowMultiInvites
	case "allow_group_call":
		return f.AllowGroupCall
	case "allow_stories":
		return f.AllowStories
	case "allow_todo_lists":
		return f.AllowTodoLists
	case "allow_quick_replies":
		return f.AllowQuickReplies
	case "allow_shared_folders":
		return f.AllowSharedFolders
	case "allow_channel_stats":
		return f.AllowChannelStats
	case "allow_stranger_dm":
		return f.AllowStrangerDM
	case "allow_change_profile":
		return f.AllowChangeProfile
	case "allow_change_avatar":
		return f.AllowChangeAvatar
	case "allow_change_username":
		return f.AllowChangeUsername
	case "allow_view_group_members":
		return f.AllowViewGroupMembers
	case "allow_group_invite_link":
		return f.AllowGroupInviteLink
	case "allow_pin_messages":
		return f.AllowPinMessages
	case "allow_clear_history":
		return f.AllowClearHistory
	case "allow_saved_messages":
		return f.AllowSavedMessages
	case "allow_global_search":
		return f.AllowGlobalSearch
	case "allow_media_download":
		return f.AllowMediaDownload
	case "enable_screenshot_notify":
		return f.EnableScreenshotNotify
	case "allow_voice_transcription":
		return f.AllowVoiceTranscription
	case "allow_mini_apps":
		return f.AllowMiniApps
	case "allow_message_effects":
		return f.AllowMessageEffects
	case "allow_scheduled_messages":
		return f.AllowScheduledMessages
	case "allow_video_avatar":
		return f.AllowVideoAvatar
	case "allow_video_notes":
		return f.AllowVideoNotes
	case "allow_dice_games":
		return f.AllowDiceGames
	case "allow_chat_folders":
		return f.AllowChatFolders
	case "allow_chat_themes":
		return f.AllowChatThemes
	case "allow_qr_login":
		return f.AllowQRLogin
	case "allow_location_share":
		return f.AllowLocationShare
	case "allow_contact_share":
		return f.AllowContactShare
	case "allow_custom_proxy":
		return f.AllowCustomProxy
	case "allow_cloud_drafts":
		return f.AllowCloudDrafts
	case "allow_channel_comments":
		return f.AllowChannelComments
	case "allow_welcome_messages":
		return f.AllowWelcomeMessages
	case "allow_member_tags":
		return f.AllowMemberTags
	case "allow_poll_extensions":
		return f.AllowPollExtensions
	case "allow_repeat_scheduled":
		return f.AllowRepeatScheduled
	case "allow_group_call_comments":
		return f.AllowGroupCallComments
	case "allow_ai_tools":
		return f.AllowAITools
	default:
		return true
	}
}

type SystemSettings struct {
	RegistrationMode            string       `json:"registration_mode"`
	AntiRecallPolicy            string       `json:"anti_recall_policy"`
	BroadcastPolicy             string       `json:"broadcast_policy"`
	AdminBypassFlags            bool         `json:"admin_bypass_flags"`
	InviteGreetingTemplate      string       `json:"invite_greeting_template,omitempty"`
	Features                    FeatureFlags `json:"features"`
	TranslateAPIURL             string       `json:"translate_api_url,omitempty"`
	TranslateAPIKey             string       `json:"translate_api_key,omitempty"`
	TranslateModel              string       `json:"translate_model,omitempty"`
	GroupMessageRetentionDays   int          `json:"group_message_retention_days"`
	PrivateMessageRetentionDays int          `json:"private_message_retention_days"`
	SMSEnabled                  bool         `json:"sms_enabled"`
	SMSGatewayURL               string       `json:"sms_gateway_url,omitempty"`
	SMSStatusURL                string       `json:"sms_status_url,omitempty"`
	SMSCallURL                  string       `json:"sms_call_url,omitempty"`
	SMSUserID                   string       `json:"sms_userid,omitempty"`
	SMSAccount                  string       `json:"sms_account,omitempty"`
	SMSPassword                 string       `json:"sms_password,omitempty"`
	SMSPasswordConfigured       bool         `json:"sms_password_configured,omitempty"`
	SMSTemplate                 string       `json:"sms_template,omitempty"`
	SMSExtNo                    string       `json:"sms_extno,omitempty"`
	LoginLogoTgsURL             string       `json:"login_logo_tgs_url"`
	VoiceCallPolicy             string       `json:"voice_call_policy"`
	AntiRecallMode              string       `json:"anti_recall_mode"`
	MediaCDNURLs                []string     `json:"media_cdn_urls,omitempty"`
	MediaCDNDirectOSSEnabled    bool         `json:"media_cdn_direct_oss_enabled"`
	StoryDailyLimit             int          `json:"story_daily_limit"`
	StoryMaxVideoSec            int          `json:"story_max_video_sec"`
	StoryArchiveRetentionDays   int          `json:"story_archive_retention_days"`
	StoryDefaultNoForwards      bool         `json:"story_default_noforwards"`
	EnableScreenshotNotify      *bool        `json:"enable_screenshot_notify"`
	DirectOSSUploadEnabled      *bool        `json:"direct_oss_upload_enabled,omitempty"`
	OSSUploadEndpoint           string       `json:"oss_upload_endpoint,omitempty"`
	AIAPIURL                    string       `json:"ai_api_url,omitempty"`
	AIAPIKey                    string       `json:"ai_api_key,omitempty"`
	AIAPIKeyConfigured          bool         `json:"ai_api_key_configured,omitempty"`
	AIModel                     string       `json:"ai_model,omitempty"`
	AIFallbackToTranslate       *bool        `json:"ai_fallback_to_translate,omitempty"`
	AIDailyLimit                int          `json:"ai_daily_limit,omitempty"`
	AIRPMLimit                  int          `json:"ai_rpm_limit,omitempty"`
}

func EffectiveDirectOSSUploadEnabled(s SystemSettings) bool {
	if s.DirectOSSUploadEnabled == nil {
		return true
	}
	return *s.DirectOSSUploadEnabled
}

const (
	DefaultStoryDailyLimit           = 5
	MinStoryDailyLimit               = 1
	MaxStoryDailyLimit               = 50
	DefaultStoryMaxVideoSec          = 30
	MinStoryMaxVideoSec              = 5
	MaxStoryMaxVideoSec              = 120
	DefaultStoryArchiveRetentionDays = 30
	MinStoryArchiveRetentionDays     = 1
	MaxStoryArchiveRetentionDays     = 365
	MaxStoryCaptionRunes             = 2048
)

func ClampStoryDailyLimit(v int) int {
	if v <= 0 {
		return DefaultStoryDailyLimit
	}
	if v < MinStoryDailyLimit {
		return MinStoryDailyLimit
	}
	if v > MaxStoryDailyLimit {
		return MaxStoryDailyLimit
	}
	return v
}

func ClampStoryMaxVideoSec(v int) int {
	if v <= 0 {
		return DefaultStoryMaxVideoSec
	}
	if v < MinStoryMaxVideoSec {
		return MinStoryMaxVideoSec
	}
	if v > MaxStoryMaxVideoSec {
		return MaxStoryMaxVideoSec
	}
	return v
}

func ClampStoryArchiveRetentionDays(v int) int {
	if v <= 0 {
		return DefaultStoryArchiveRetentionDays
	}
	if v < MinStoryArchiveRetentionDays {
		return MinStoryArchiveRetentionDays
	}
	if v > MaxStoryArchiveRetentionDays {
		return MaxStoryArchiveRetentionDays
	}
	return v
}

func EffectiveStoryDailyLimit(s SystemSettings) int {
	return ClampStoryDailyLimit(s.StoryDailyLimit)
}

func EffectiveStoryMaxVideoSec(s SystemSettings) int {
	return ClampStoryMaxVideoSec(s.StoryMaxVideoSec)
}

func EffectiveStoryArchiveRetentionDays(s SystemSettings) int {
	return ClampStoryArchiveRetentionDays(s.StoryArchiveRetentionDays)
}

func EffectiveEnableScreenshotNotify(s SystemSettings) bool {
	if s.EnableScreenshotNotify != nil {
		return *s.EnableScreenshotNotify
	}
	return true
}

// IsScreenshotTakenServiceMessage reports whether msg is a 1v1 screenshot_taken service alert
// that regular members are forbidden from deleting or revoking (R17-D3 anti-tampering rule).
func IsScreenshotTakenServiceMessage(msg *AuditMessage) bool {
	if msg == nil || msg.MsgType != MsgTypeService {
		return false
	}
	var p struct {
		ServiceAction string `json:"service_action"`
	}
	if err := json.Unmarshal([]byte(msg.PayloadJSON), &p); err != nil {
		return false
	}
	return strings.TrimSpace(p.ServiceAction) == "screenshot_taken"
}

// UserStoryPreferences stores per-user story close friends, story blocklist, and hidden story owners
// shared uniformly across Web REST and MTProto clients.
type UserStoryPreferences struct {
	UID             string    `json:"uid"`
	CloseFriendUIDs []string  `json:"close_friend_uids"`
	BlocklistUIDs   []string  `json:"blocklist_uids"`
	HiddenOwnerUIDs []string  `json:"hidden_owner_uids"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type Contact struct {
	FdbID           int64      `json:"fdb_id,omitempty"`
	UID             string     `json:"uid"`
	Username        string     `json:"username"`
	Phone           string     `json:"phone,omitempty"`
	Nickname        string     `json:"nickname"`
	AvatarURL       string     `json:"avatar_url"`
	AvatarVideoURL  string     `json:"avatar_video_url,omitempty"`
	VideoFileID     string     `json:"video_file_id,omitempty"`
	VideoStartTS    float64    `json:"video_start_ts,omitempty"`
	HasVideoAvatar  bool       `json:"has_video_avatar,omitempty"`
	Bio             string     `json:"bio"`
	Role            string     `json:"role"`
	Remark          string     `json:"remark"`
	Note            string     `json:"note,omitempty"`
	Online          bool       `json:"online"`
	IsMutualContact bool       `json:"is_mutual_contact,omitempty"`
	LastSeenAt      *time.Time `json:"last_seen_at,omitempty"`
}

type Group struct {
	GroupID                 string            `json:"group_id"`
	Name                    string            `json:"name"`
	Kind                    string            `json:"kind"` // group | channel | forum
	Description             string            `json:"description"`
	AvatarURL               string            `json:"avatar_url"`
	AvatarVideoURL          string            `json:"avatar_video_url,omitempty"`
	VideoFileID             string            `json:"video_file_id,omitempty"`
	VideoStartTS            float64           `json:"video_start_ts,omitempty"`
	HasVideoAvatar          bool              `json:"has_video_avatar,omitempty"`
	VideoEmojiMarkup        string            `json:"video_emoji_markup,omitempty"`
	OwnerUID                string            `json:"owner_uid"`
	Announcement            string            `json:"announcement"`
	InviteSlug              string            `json:"invite_slug"`
	PublicUsername          string            `json:"public_username,omitempty"`
	SlowModeSec             int               `json:"slow_mode_sec"`
	HistoryTTLSec           int               `json:"history_ttl_sec,omitempty"`
	IsMutedAll              bool              `json:"is_muted_all"`
	ProtectContent          bool              `json:"protect_content"`
	ParticipantsHidden      bool              `json:"participants_hidden"`
	SignaturesEnabled       bool              `json:"signatures_enabled"`
	JoinRequestRequired     bool              `json:"join_request_required"`
	PreHistoryHidden        bool              `json:"pre_history_hidden"`
	EnabledReactionsJSON    string            `json:"enabled_reactions_json,omitempty"`
	LinkedDiscussionGroupID string            `json:"linked_discussion_group_id,omitempty"`
	JoinToSend              bool              `json:"join_to_send"`
	ViewForumAsMessages     bool              `json:"view_forum_as_messages"`
	DefaultBannedRightsJSON string            `json:"default_banned_rights_json,omitempty"`
	AllowMemberEditRank     bool              `json:"allow_member_edit_rank"`
	PendingCreatorUID       string            `json:"pending_creator_uid,omitempty"`
	PendingCreatorAt        *time.Time        `json:"pending_creator_at,omitempty"`
	ThemeEmoticon           string            `json:"theme_emoticon,omitempty"`
	MyIsMuted               bool              `json:"my_is_muted,omitempty"`
	MyBannedRights          string            `json:"my_banned_rights,omitempty"`
	MyRole                  string            `json:"my_role,omitempty"`
	MyAdminRights           map[string]bool   `json:"my_admin_rights,omitempty"`
	MemberCount             int               `json:"member_count"`
	MemberUIDs              []string          `json:"member_uids,omitempty"`
	BannedUIDs              []string          `json:"banned_uids,omitempty"`
	MemberTitles            map[string]string `json:"member_titles,omitempty"`
	CreatedAt               time.Time         `json:"created_at"`
}

// IsActiveOwner reports whether uid is the active (non-departed) owner of g.
// During the 7-day owner-leave grace period (PendingCreatorUID != ""), the departing
// owner retains OwnerUID as a reference for rejoin cancellation and day-7 settlement,
// but does NOT hold active owner privileges unless they rejoin.
func (g *Group) IsActiveOwner(uid string) bool {
	return g != nil && uid != "" && g.OwnerUID == uid && g.PendingCreatorUID == ""
}

type GroupMemberInfo struct {
	UID              string          `json:"uid"`
	Username         string          `json:"username"`
	Phone            string          `json:"phone,omitempty"`
	Nickname         string          `json:"nickname"`
	AvatarURL        string          `json:"avatar_url"`
	Bio              string          `json:"bio"`
	Role             string          `json:"role"` // owner | admin | member
	PromotedBy       string          `json:"promoted_by,omitempty"`
	AdminRights      map[string]bool `json:"admin_rights,omitempty"`
	CustomTitle      string          `json:"custom_title,omitempty"`
	CustomRank       string          `json:"custom_rank,omitempty"`
	IsMuted          bool            `json:"is_muted"`
	BannedRightsJSON string          `json:"banned_rights_json,omitempty"`
	BannedUntil      *time.Time      `json:"banned_until,omitempty"`
	Online           bool            `json:"online"`
	LastSeenAt       *time.Time      `json:"last_seen_at,omitempty"`
	JoinedAt         time.Time       `json:"joined_at"`
}

type UserDraft struct {
	UserUID        string    `json:"user_uid"`
	ChannelID      string    `json:"channel_id"`
	ChannelType    uint8     `json:"channel_type"`
	Text           string    `json:"text"`
	ReplyToMsgID   string    `json:"reply_to_msg_id,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type MessageSeenBy struct {
	UID       string    `json:"uid"`
	Username  string    `json:"username"`
	Nickname  string    `json:"nickname"`
	AvatarURL string    `json:"avatar_url"`
	ReadAt    time.Time `json:"read_at"`
}

type DialogSummary struct {
	ChannelID           string        `json:"channel_id"`
	ChannelType         uint8         `json:"channel_type"`
	PeerUser            *Contact      `json:"peer_user,omitempty"`
	Group               *Group        `json:"group,omitempty"`
	LastMessage         *AuditMessage `json:"last_message,omitempty"`
	LastMessageAt       time.Time     `json:"last_message_at"`
	UnreadCount         int           `json:"unread_count"`
	LastReadOutboxMsgID   string        `json:"last_read_outbox_msg_id,omitempty"`
	LastReadOutboxTGMsgID int           `json:"last_read_outbox_tg_msg_id,omitempty"`
	LastReadOutboxMsgAt   *time.Time    `json:"last_read_outbox_msg_at,omitempty"`
	LastReadInboxMsgID    string        `json:"last_read_inbox_msg_id,omitempty"`
	LastReadInboxTGMsgID  int           `json:"last_read_inbox_tg_msg_id,omitempty"`
	LastReadInboxMsgAt    *time.Time    `json:"last_read_inbox_msg_at,omitempty"`
	IsPinned            bool          `json:"is_pinned"`
	IsArchived          bool          `json:"is_archived"`
	IsMuted              bool          `json:"is_muted"`
	MuteUntil            *time.Time    `json:"mute_until,omitempty"`
	UnreadMentionsCount  int           `json:"unread_mentions_count,omitempty"`
	UnreadReactionsCount int           `json:"unread_reactions_count,omitempty"`
	MarkedUnread         bool          `json:"marked_unread"`
	ProtectContent       bool          `json:"protect_content"`
	DraftText            string         `json:"draft_text,omitempty"`
	DraftReplyTo         string         `json:"draft_reply_to,omitempty"`
	DraftUpdatedAt       *time.Time     `json:"draft_updated_at,omitempty"`
	AIStyle              map[string]any `json:"ai_style,omitempty"`
}

type ChannelReadState struct {
	ChannelKey    string    `json:"channel_key"`
	ChannelType   uint8     `json:"channel_type"`
	UserUID       string    `json:"user_uid"`
	LastReadMsgID string    `json:"last_read_msg_id"`
	LastReadMsgTS time.Time `json:"last_read_msg_ts"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type ForumTopic struct {
	TopicID       string    `json:"topic_id"`
	GroupID       string    `json:"group_id"`
	Title         string    `json:"title"`
	IconEmoji     string    `json:"icon_emoji"`
	IconColor     string    `json:"icon_color"`
	CreatorUID    string    `json:"creator_uid"`
	IsPinned      bool      `json:"is_pinned"`
	IsClosed      bool      `json:"is_closed"`
	MessageCount  int       `json:"message_count"`
	LastMessageAt time.Time `json:"last_message_at"`
	CreatedAt     time.Time `json:"created_at"`
}

type AuditMessage struct {
	MessageID          string     `json:"message_id"`
	ChannelID          string     `json:"channel_id"`
	ChannelType        uint8      `json:"channel_type"`
	ChannelName        string     `json:"channel_name,omitempty"`
	TopicID            string     `json:"topic_id,omitempty"`
	FromUID            string     `json:"from_uid"`
	FromNickname       string     `json:"from_nickname,omitempty"`
	FromUsername       string     `json:"from_username,omitempty"`
	MsgType            int        `json:"msg_type"`
	PayloadJSON        string     `json:"payload_json"`
	IsEdited           bool       `json:"is_edited"`
	EditHistoryJSON    string     `json:"edit_history_json"`
	IsRecalled         bool       `json:"is_recalled"`
	RecalledBy         string     `json:"recalled_by,omitempty"`
	RecalledByNickname string     `json:"recalled_by_nickname,omitempty"`
	RecalledByUsername string     `json:"recalled_by_username,omitempty"`
	RecalledAt         *time.Time `json:"recalled_at,omitempty"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	ViewsCount         int        `json:"views_count"`
	CommentCount       int        `json:"comment_count"`
	LinkPreviewJSON    string              `json:"link_preview_json,omitempty"`
	Reactions          map[string][]string `json:"reactions,omitempty"`
	TGMsgID            int                 `json:"tg_msg_id,omitempty"`
	CreatedAt          time.Time           `json:"created_at"`
}

type ChannelComment struct {
	CommentID   string    `json:"comment_id"`
	ChannelID   string    `json:"channel_id"`
	PostMsgID   string    `json:"post_msg_id"`
	FromUID     string    `json:"from_uid"`
	FromName    string    `json:"from_name"`
	Text        string    `json:"text"`
	CreatedAt   time.Time `json:"created_at"`
}

type FolderItem struct {
	ChannelID   string `json:"channel_id"`
	ChannelType uint8  `json:"channel_type"`
}

type Folder struct {
	ID          string       `json:"id"`
	OwnerUID    string       `json:"owner_uid"`
	Name        string       `json:"name"`
	ColorHex    string       `json:"color_hex"`
	IconName    string       `json:"icon_name"`
	SortOrder   int          `json:"sort_order"`
	FilterJSON  string       `json:"filter_json,omitempty"`
	FiltersJSON string       `json:"filters_json,omitempty"`
	Items       []FolderItem `json:"items"`
	CreatedAt   time.Time    `json:"created_at"`
}

// MessageEffect describes one of the 6 builtin TGS message effects shared across MTProto & Web A REST.
type MessageEffect struct {
	ID                string `json:"id"`
	IDInt64           int64  `json:"-"`
	Emoticon          string `json:"emoticon"`
	DocID             int64  `json:"doc_id"`
	StickerID         int64  `json:"sticker_id"`
	EffectStickerID   int64  `json:"effect_sticker_id"`
	EffectAnimationID int64  `json:"effect_animation_id"`
	IsPremium         bool   `json:"is_premium"`
}

// BuiltinMessageEffects returns the canonical 6 builtin TGS message effects shared by MTProto & Web A.
func BuiltinMessageEffects() []MessageEffect {
	return []MessageEffect{
		{ID: "5104841245755180586", IDInt64: 5104841245755180586, Emoticon: "❤️", DocID: 900104, StickerID: 900104, EffectStickerID: 900104, EffectAnimationID: 900104, IsPremium: false},
		{ID: "5104841245755180587", IDInt64: 5104841245755180587, Emoticon: "🎉", DocID: 900316, StickerID: 900316, EffectStickerID: 900316, EffectAnimationID: 900316, IsPremium: false},
		{ID: "5104841245755180588", IDInt64: 5104841245755180588, Emoticon: "🔥", DocID: 900314, StickerID: 900314, EffectStickerID: 900314, EffectAnimationID: 900314, IsPremium: false},
		{ID: "5104841245755180589", IDInt64: 5104841245755180589, Emoticon: "👍", DocID: 900611, StickerID: 900611, EffectStickerID: 900611, EffectAnimationID: 900611, IsPremium: false},
		{ID: "5104841245755180590", IDInt64: 5104841245755180590, Emoticon: "⭐", DocID: 900313, StickerID: 900313, EffectStickerID: 900313, EffectAnimationID: 900313, IsPremium: false},
		{ID: "5104841245755180591", IDInt64: 5104841245755180591, Emoticon: "💎", DocID: 900106, StickerID: 900106, EffectStickerID: 900106, EffectAnimationID: 900106, IsPremium: false},
	}
}

// BuiltinMessageEffectsIfEnabled returns the 6 builtin effects when enabled, or an empty non-nil slice when disabled.
func BuiltinMessageEffectsIfEnabled(enabled bool) []MessageEffect {
	if !enabled {
		return []MessageEffect{}
	}
	return BuiltinMessageEffects()
}

type QuickReply struct {
	ID        string    `json:"id"`
	OwnerUID  string    `json:"owner_uid"`
	Category  string    `json:"category"`
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

type BroadcastTask struct {
	ID           string            `json:"id"`
	OwnerUID     string            `json:"owner_uid"`
	Title        string            `json:"title"`
	TemplateText string            `json:"template_text"`
	MediaFileID  string            `json:"media_file_id"`
	MediaType    int               `json:"media_type"`
	ThrottleMS   int               `json:"throttle_ms"`
	Status       string            `json:"status"`
	TotalCount   int               `json:"total_count"`
	SentCount    int               `json:"sent_count"`
	FailedCount  int               `json:"failed_count"`
	Targets      []BroadcastTarget `json:"targets,omitempty"`
	CreatedAt    time.Time         `json:"created_at"`
	CompletedAt  *time.Time        `json:"completed_at,omitempty"`
}

type BroadcastTarget struct {
	ID           int64      `json:"id"`
	TaskID       string     `json:"task_id"`
	ChannelID    string     `json:"channel_id"`
	ChannelType  uint8      `json:"channel_type"`
	TargetName   string     `json:"target_name"`
	RenderedText string     `json:"rendered_text"`
	Status       string     `json:"status"`
	ErrorMessage string     `json:"error_message,omitempty"`
	SentAt       *time.Time `json:"sent_at,omitempty"`
}

type MediaFile struct {
	FileID         string    `json:"file_id"`
	UploaderUID    string    `json:"uploader_uid"`
	Kind           string    `json:"kind"`
	FileName       string    `json:"file_name"`
	MimeType       string    `json:"mime_type"`
	SizeBytes      int64     `json:"size_bytes"`
	SHA256         string    `json:"sha256"`
	StorageKey     string    `json:"-"`
	TranscodedKey  string    `json:"-"`
	ThumbKey         string    `json:"-"`
	PreviewKey       string    `json:"-"`
	PosterKey        string    `json:"-"`
	ThumbSizeBytes   int64     `json:"thumb_size_bytes,omitempty"`
	PreviewSizeBytes int64     `json:"preview_size_bytes,omitempty"`
	PosterSizeBytes  int64     `json:"poster_size_bytes,omitempty"`
	OSSSynced        bool      `json:"oss_synced,omitempty"`
	LocalEvicted     bool      `json:"local_evicted,omitempty"`
	ThumbDataURI   string    `json:"thumb_data_uri,omitempty"`
	Width          int       `json:"width,omitempty"`
	Height         int       `json:"height,omitempty"`
	FastStartReady bool      `json:"faststart_ready,omitempty"`
	DurationMS     int       `json:"duration_ms"`
	URL            string    `json:"url"`
	PreviewURL     string    `json:"preview_url,omitempty"`
	DisplayURL     string    `json:"display_url,omitempty"`
	PosterURL      string    `json:"poster_url,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

type AppRelease struct {
	ID          int64     `json:"id"`
	Platform    string    `json:"platform"`
	VersionName string    `json:"version_name"`
	VersionCode int       `json:"version_code"`
	DownloadURL string    `json:"download_url"`
	FallbackURL string    `json:"fallback_url,omitempty"`
	SHA256      string    `json:"sha256"`
	Changelog   string    `json:"changelog"`
	ForceUpdate bool      `json:"force_update"`
	PublishedAt time.Time `json:"published_at"`
}

type PinnedMessage struct {
	ChannelID   string        `json:"channel_id"`
	ChannelType uint8         `json:"channel_type"`
	MessageID   string        `json:"message_id"`
	TGMsgID     int           `json:"tg_msg_id,omitempty"`
	PreviewText string        `json:"preview_text"`
	PinnedBy    string        `json:"pinned_by"`
	PinnedAt    time.Time     `json:"pinned_at"`
	Message     *AuditMessage `json:"message,omitempty"`
}

type PollOption struct {
	Index        int        `json:"index"`
	Text         string     `json:"text"`
	EntitiesJSON string     `json:"entities_json,omitempty"`
	VoterUIDs    []string   `json:"voter_uids"`
	VoteCount    int        `json:"vote_count"`
	IsChosen     bool       `json:"is_chosen,omitempty"`
	AddedBy      string     `json:"added_by,omitempty"`
	AddedAt      *time.Time `json:"added_at,omitempty"`
	MediaJSON    string     `json:"media_json,omitempty"`
	LinkURL      string     `json:"link_url,omitempty"`
}

type Poll struct {
	PollID                string           `json:"poll_id"`
	MessageID             string           `json:"message_id"`
	ChannelID             string           `json:"channel_id"`
	ChannelType           uint8            `json:"channel_type"`
	CreatorUID            string           `json:"creator_uid"`
	Question              string           `json:"question"`
	Description           string           `json:"description,omitempty"`
	AllowMultiple         bool             `json:"allow_multiple"`
	IsAnonymous           bool             `json:"is_anonymous"`
	IsClosed              bool             `json:"is_closed"`
	IsQuiz                bool             `json:"is_quiz,omitempty"`
	OpenAnswers           bool             `json:"open_answers,omitempty"`
	ShuffleAnswers        bool             `json:"shuffle_answers,omitempty"`
	RevotingDisabled      bool             `json:"revoting_disabled,omitempty"`
	HideResultsUntilClose bool             `json:"hide_results_until_close,omitempty"`
	OptionMetaJSON        string           `json:"option_meta_json,omitempty"`
	CorrectOption         int              `json:"correct_option,omitempty"`
	CorrectAnswers        []int            `json:"correct_answers,omitempty"`
	Solution              string           `json:"solution,omitempty"`
	ClosePeriod           int              `json:"close_period,omitempty"`
	CloseDate             *time.Time       `json:"close_date,omitempty"`
	Options               []PollOption     `json:"options"`
	TotalVoters           int              `json:"total_voters"`
	MyVotes               []int            `json:"my_votes,omitempty"`
	UserVotes             map[string][]int `json:"-"`
	VoteRecords           []PollVoteRecord `json:"-"`
	CreatedAt             time.Time        `json:"created_at"`
}

type ScheduledMessage struct {
	ID              string     `json:"id"`
	OwnerUID        string     `json:"owner_uid"`
	ChannelID       string     `json:"channel_id"`
	ChannelType     uint8      `json:"channel_type"`
	PayloadJSON     string     `json:"payload_json"`
	SendAt          time.Time  `json:"send_at"`
	RepeatPeriodSec int        `json:"repeat_period_sec,omitempty"`
	Silent          bool       `json:"silent,omitempty"`
	Status          string     `json:"status"`
	ErrorMessage    string     `json:"error_message,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	SentAt          *time.Time `json:"sent_at,omitempty"`
}

type ChannelPref struct {
	UserUID          string     `json:"user_uid"`
	ChannelID        string     `json:"channel_id"`
	ChannelType      uint8      `json:"channel_type"`
	IsMuted          bool       `json:"is_muted"`
	MuteUntil        *time.Time `json:"mute_until,omitempty"`
	IsArchived       bool       `json:"is_archived"`
	IsPinned         bool       `json:"is_pinned"`
	MarkedUnread     bool       `json:"marked_unread"`
	AutoDeleteTTLSec int        `json:"auto_delete_ttl_sec"`
	ProtectContent   bool       `json:"protect_content"`
	ThemeEmoticon    string     `json:"theme_emoticon,omitempty"`
	HistoryTTLSec    int        `json:"history_ttl_sec,omitempty"`
}

type StickerItem struct {
	ID       string `json:"id"`
	Emoji    string `json:"emoji"`
	Format   string `json:"format"` // tgs | lottie_json | webp | png | webm | gif
	MediaURL string `json:"media_url"`
	FileName string `json:"file_name,omitempty"`
}

type StickerPack struct {
	PackID        string        `json:"pack_id"`
	OwnerUID      string        `json:"owner_uid"`
	Title         string        `json:"title"`
	ShortName     string        `json:"short_name,omitempty"`
	IsPublic      bool          `json:"is_public"`
	IsCustomEmoji bool          `json:"is_custom_emoji,omitempty"`
	Items         []StickerItem `json:"items"`
	CreatedAt     time.Time     `json:"created_at"`
}

type LinkPreview struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
	SiteName    string `json:"site_name"`
	ImageURL    string `json:"image_url,omitempty"`
}

type AdminAuditLog struct {
	ID             int64     `json:"id"`
	AdminUID       string    `json:"admin_uid"`
	AdminUsername  string    `json:"admin_username"`
	ActorNickname  string    `json:"actor_nickname,omitempty"`
	ActorUsername  string    `json:"actor_username,omitempty"`
	Action         string    `json:"action"`
	TargetType     string    `json:"target_type"`
	TargetID       string    `json:"target_id"`
	TargetNickname string    `json:"target_nickname,omitempty"`
	TargetUsername string    `json:"target_username,omitempty"`
	TargetName     string    `json:"target_name,omitempty"`
	Detail         string    `json:"detail"`
	IPAddr         string    `json:"ip_addr"`
	CreatedAt      time.Time `json:"created_at"`
}

type DailyMetric struct {
	Date     string `json:"date"`
	Messages int    `json:"messages"`
	Users    int    `json:"users"`
}

type DashboardStats struct {
	TotalUsers       int           `json:"total_users"`
	ActiveUsers      int           `json:"active_users"`
	OnlineUsers      int           `json:"online_users"`
	OnlineSessions   int           `json:"online_sessions"`
	TotalGroups      int           `json:"total_groups"`
	TotalChannels    int           `json:"total_channels"`
	TotalMessages    int           `json:"total_messages"`
	TodayMessages    int           `json:"today_messages"`
	RecalledRetained int           `json:"recalled_retained"`
	TotalMediaBytes  int64         `json:"total_media_bytes"`
	StickerPacks     int           `json:"sticker_packs"`
	PendingReports   int           `json:"pending_reports"`
	EngineMode       string        `json:"engine_mode"` // builtin_ws | wukongim_cluster
	DailyTrend       []DailyMetric `json:"daily_trend"`
}

// --- v3.3.0 Official Parity & Moderation Models ---

type GroupJoinRequest struct {
	ID         int64      `json:"id"`
	GroupID    string     `json:"group_id"`
	UserUID    string     `json:"user_uid"`
	Username   string     `json:"username,omitempty"`
	Nickname   string     `json:"nickname,omitempty"`
	AvatarURL  string     `json:"avatar_url,omitempty"`
	InviteSlug string     `json:"invite_slug,omitempty"`
	Bio        string     `json:"bio,omitempty"`
	Status     string     `json:"status"` // pending | approved | rejected
	ReviewedBy string     `json:"reviewed_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ReviewedAt *time.Time `json:"reviewed_at,omitempty"`
}

type GroupInvite struct {
	Slug          string     `json:"slug"`
	GroupID       string     `json:"group_id"`
	CreatorUID    string     `json:"creator_uid"`
	Title         string     `json:"title,omitempty"`
	UsageLimit    int        `json:"usage_limit"`
	UsageCount    int        `json:"usage_count"`
	RequestNeeded bool       `json:"request_needed"`
	IsRevoked     bool       `json:"is_revoked"`
	IsPermanent   bool       `json:"is_permanent"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

type GroupInviteUse struct {
	Slug      string    `json:"slug"`
	GroupID   string    `json:"group_id"`
	UserUID   string    `json:"user_uid"`
	Username  string    `json:"username,omitempty"`
	Nickname  string    `json:"nickname,omitempty"`
	AvatarURL string    `json:"avatar_url,omitempty"`
	JoinedAt  time.Time `json:"joined_at"`
}

type SavedGIF struct {
	UserUID   string    `json:"user_uid,omitempty"`
	GifID     string    `json:"gif_id"`
	Title     string    `json:"title"`
	Tags      string    `json:"tags,omitempty"`
	URL       string    `json:"url"`
	ThumbURL  string    `json:"thumb_url,omitempty"`
	MimeType  string    `json:"mime_type"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	SizeBytes int64     `json:"size_bytes"`
	SavedAt   time.Time `json:"saved_at"`
}

type UserSticker struct {
	UserUID   string    `json:"user_uid,omitempty"`
	StickerID string    `json:"sticker_id"`
	Kind      string    `json:"kind"` // recent | fave
	SetID     string    `json:"set_id,omitempty"`
	Emoji     string    `json:"emoji,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

type UserProfilePhoto struct {
	PhotoID          string    `json:"photo_id"`
	UserUID          string    `json:"user_uid"`
	URL              string    `json:"url"`
	VideoFileID      string    `json:"video_file_id,omitempty"`
	VideoURL         string    `json:"video_url,omitempty"`
	VideoStartTS     float64   `json:"video_start_ts,omitempty"`
	VideoEmojiMarkup string    `json:"video_emoji_markup,omitempty"`
	IsPrimary        bool      `json:"is_primary"`
	CreatedAt        time.Time `json:"created_at"`
}

type ModerationReport struct {
	ReportID       string     `json:"report_id"`
	ReporterUID    string     `json:"reporter_uid"`
	ReporterName   string     `json:"reporter_name,omitempty"`
	TargetUID      string     `json:"target_uid,omitempty"`
	TargetName     string     `json:"target_name,omitempty"`
	ChannelID      string     `json:"channel_id,omitempty"`
	ChannelType    uint8      `json:"channel_type"`
	MessageID      string     `json:"message_id,omitempty"`
	Reason         string     `json:"reason"`
	Comment        string     `json:"comment,omitempty"`
	MessageSnippet string     `json:"message_snippet,omitempty"`
	Status         string     `json:"status"` // pending | resolved | dismissed
	Resolution     string     `json:"resolution,omitempty"`
	ResolvedBy     string     `json:"resolved_by,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ReviewedAt     *time.Time `json:"resolved_at,omitempty"`
}

type TopPeer struct {
	User  Contact `json:"user"`
	Score int     `json:"score"`
}

// --- v3.4.0 Full Official Parity (P0 + P1) Models ---

type PrivacyRule struct {
	Visibility   string   `json:"visibility"` // everybody | contacts | nobody
	AllowUserIDs []string `json:"allow_user_ids,omitempty"`
	BlockUserIDs []string `json:"block_user_ids,omitempty"`
	AllowChatIDs []string `json:"allow_chat_ids,omitempty"`
	BlockChatIDs []string `json:"block_chat_ids,omitempty"`
}

type GlobalPrivacySettings struct {
	ShouldArchiveAndMuteNewNonContact bool `json:"should_archive_and_mute_new_non_contact"`
	ShouldHideReadMarks               bool `json:"should_hide_read_marks"`
}

type NotificationScopeSetting struct {
	ShowPreviews bool `json:"show_previews"`
	Silent       bool `json:"silent"`
	MuteUntil    int  `json:"mute_until"`
}

type NotificationSettings struct {
	Private  NotificationScopeSetting `json:"private"`
	Group    NotificationScopeSetting `json:"group"`
	Channels NotificationScopeSetting `json:"channels"`
}

type UserWallpaper struct {
	ID        string    `json:"id"`
	UserUID   string    `json:"user_uid"`
	Slug      string    `json:"slug"`
	URL       string    `json:"url"`
	IsDark    bool      `json:"is_dark"`
	CreatedAt time.Time `json:"created_at"`
}

type SavedReactionTag struct {
	Emoji string `json:"emoji"`
	Title string `json:"title,omitempty"`
	Count int    `json:"count"`
}

type SavedDialogSummary struct {
	PeerID        string       `json:"peer_id"`
	PeerType      uint8        `json:"peer_type"`
	LastMessage   AuditMessage `json:"last_message"`
	MessageCount  int          `json:"message_count"`
	IsPinned      bool         `json:"is_pinned"`
}

type ReactionPeerDetail struct {
	UID       string    `json:"uid"`
	Username  string    `json:"username"`
	Nickname  string    `json:"nickname"`
	AvatarURL string    `json:"avatar_url"`
	Emoji     string    `json:"emoji"`
	ReactedAt time.Time `json:"reacted_at"`
}

type TodoItem struct {
	ItemID      int        `json:"item_id"`
	Title       string     `json:"title"`
	CompletedBy string     `json:"completed_by,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	SortOrder   int        `json:"sort_order"`
}

type TodoList struct {
	MessageID         string     `json:"message_id"`
	ChannelID         string     `json:"channel_id"`
	ChannelType       uint8      `json:"channel_type"`
	CreatorUID        string     `json:"creator_uid"`
	Title             string     `json:"title"`
	OthersCanAppend   bool       `json:"others_can_append"`
	OthersCanComplete bool       `json:"others_can_complete"`
	Items             []TodoItem `json:"items"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

type ChatlistInvite struct {
	Slug      string    `json:"slug"`
	OwnerUID  string    `json:"owner_uid"`
	FolderID  string    `json:"folder_id,omitempty"`
	Title     string    `json:"title"`
	GroupIDs  []string  `json:"group_ids"`
	Groups    []Group   `json:"groups,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type UserStory struct {
	StoryID        string     `json:"story_id"`
	StoryIntID     int        `json:"story_int_id,omitempty"`
	UserUID        string     `json:"user_uid"`
	Username       string     `json:"username,omitempty"`
	Nickname       string     `json:"nickname,omitempty"`
	AvatarURL      string     `json:"avatar_url,omitempty"`
	MediaURL       string     `json:"media_url"`
	MediaFileID    string     `json:"media_file_id,omitempty"`
	MediaType      string     `json:"media_type"` // photo | video
	ThumbURL       string     `json:"thumb_url,omitempty"`
	ThumbFileID    string     `json:"thumb_file_id,omitempty"`
	PosterURL      string     `json:"poster_url,omitempty"`
	DurationMS     int        `json:"duration_ms,omitempty"`
	Width          int        `json:"width,omitempty"`
	Height         int        `json:"height,omitempty"`
	NoForwards     bool       `json:"noforwards"`
	Caption        string     `json:"caption,omitempty"`
	EntitiesJSON   string     `json:"entities_json,omitempty"`
	Privacy        string     `json:"privacy"` // everybody | contacts | close_friends | selected
	AllowUserIDs   []string   `json:"allow_user_ids,omitempty"`
	BlockUserIDs   []string   `json:"block_user_ids,omitempty"`
	IsPinned       bool       `json:"is_pinned"`
	IsPinnedToTop  bool       `json:"is_pinned_to_top,omitempty"`
	IsEdited       bool       `json:"is_edited,omitempty"`
	EditedAt       *time.Time `json:"edited_at,omitempty"`
	ViewsCount     int        `json:"views_count"`
	ReactionsCount int        `json:"reactions_count"`
	ViewedByMe     bool       `json:"viewed_by_me,omitempty"`
	MyReaction     string     `json:"my_reaction,omitempty"`
	IsExpired      bool       `json:"is_expired"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
}

type StoryViewer struct {
	UID       string    `json:"uid"`
	Username  string    `json:"username"`
	Nickname  string    `json:"nickname"`
	AvatarURL string    `json:"avatar_url"`
	Reaction  string    `json:"reaction,omitempty"`
	ViewedAt  time.Time `json:"viewed_at"`
}

type GroupCall struct {
	CallID           string                 `json:"call_id"`
	IntID            int64                  `json:"int_id,omitempty"`
	GroupID          string                 `json:"group_id"`
	CreatorUID       string                 `json:"creator_uid"`
	Title            string                 `json:"title"`
	IsActive         bool                   `json:"is_active"`
	IsVideo          bool                   `json:"is_video"`
	JoinMuted        bool                   `json:"join_muted"`
	Version          int                    `json:"version,omitempty"`
	ParticipantCount int                    `json:"participant_count"`
	Participants     []GroupCallParticipant `json:"participants,omitempty"`
	CreatedAt        time.Time              `json:"created_at"`
	EndedAt          *time.Time             `json:"ended_at,omitempty"`
}

type GroupCallParticipant struct {
	CallID             string    `json:"call_id"`
	UID                string    `json:"uid"`
	Username           string    `json:"username,omitempty"`
	Nickname           string    `json:"nickname,omitempty"`
	AvatarURL          string    `json:"avatar_url,omitempty"`
	IsMuted            bool      `json:"is_muted"`
	IsHandRaised       bool      `json:"is_hand_raised"`
	IsPresenting       bool      `json:"is_presenting"`
	IsVideoOn          bool      `json:"is_video_on"`
	Source             int       `json:"source,omitempty"`
	VideoSSRCsJSON     string    `json:"video_ssrcs_json,omitempty"`
	PresentationSource int       `json:"presentation_source,omitempty"`
	VideoPaused        bool      `json:"video_paused"`
	PresentationPaused bool      `json:"presentation_paused"`
	CanSelfUnmute      bool      `json:"can_self_unmute"`
	RaiseHandRating    int64     `json:"raise_hand_rating,omitempty"`
	Volume             int       `json:"volume,omitempty"`
	JoinedAt           time.Time `json:"joined_at"`
}

type ChannelStatsPoint struct {
	Date     string `json:"date"`
	Messages int    `json:"messages"`
	Views    int    `json:"views"`
	Senders  int    `json:"senders"`
}

type ChannelStatistics struct {
	GroupID          string              `json:"group_id"`
	MemberCount      int                 `json:"member_count"`
	TotalMessages    int                 `json:"total_messages"`
	TotalViews       int                 `json:"total_views"`
	ActiveSenders7d  int                 `json:"active_senders_7d"`
	MessagesPerDay   []ChannelStatsPoint `json:"messages_per_day"`
	HourlyActivity   []int               `json:"hourly_activity"`
	TopPosters       []TopPeer           `json:"top_posters,omitempty"`
}

type WebPushSubscription struct {
	Endpoint   string    `json:"endpoint"`
	UserUID    string    `json:"user_uid"`
	P256DH     string    `json:"p256dh"`
	AuthSecret string    `json:"auth_secret"`
	UserAgent  string    `json:"user_agent,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type MessageSearchFilter struct {
	UserUID     string
	ChannelKey  string
	ChannelType uint8
	Query       string
	MediaFilter string // "" | media | photo | video | document | link | audio | voice | round | round_video | gif | polls
	FromUID     string
	MinDate     *time.Time
	MaxDate     *time.Time
	BeforeID    string
	AnchorID    string
	Direction   string // "" | "before" | "after" | "around"
	Limit       int
	AllowedKeys map[string]struct{} // when global search (ChannelKey == ""), restrict to channels user can access
}

// MTProtoAuthKey persists negotiated 2048-bit MTProto 2.0 session keys across server restarts.
type MTProtoAuthKey struct {
	AuthKeyID     int64     `json:"auth_key_id"`
	AuthKey       []byte    `json:"auth_key"`
	PermAuthKeyID int64     `json:"perm_auth_key_id"`
	IsTemp        bool      `json:"is_temp"`
	UserUID       string    `json:"user_uid"`
	Layer         int        `json:"layer"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// ChannelAdminLog records group/channel administrative actions served via channels.getAdminLog.
type ChannelAdminLog struct {
	ID             int64     `json:"id"`
	GroupID        string    `json:"group_id"`
	ActorUID       string    `json:"actor_uid"`
	ActorNickname  string    `json:"actor_nickname,omitempty"`
	ActorUsername  string    `json:"actor_username,omitempty"`
	Action         string    `json:"action"` // delete_message | edit_message | kick | ban | pin | unpin | change_title | change_about | change_photo | toggle_forum | edit_admin
	TargetUID      string    `json:"target_uid,omitempty"`
	TargetNickname string    `json:"target_nickname,omitempty"`
	TargetUsername string    `json:"target_username,omitempty"`
	MessageID      string    `json:"message_id,omitempty"`
	PrevValue      string    `json:"prev_value,omitempty"`
	NewValue       string    `json:"new_value,omitempty"`
	PayloadJSON    string    `json:"payload_json,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// MiniAppPkgVersion records an immutable uploaded static bundle version for a hosted Mini App.
type MiniAppPkgVersion struct {
	Version    int       `json:"version"`
	URL        string    `json:"url"`
	SHA256     string    `json:"sha256"`
	FileCount  int       `json:"file_count"`
	SizeBytes  int64     `json:"size_bytes"`
	Note       string    `json:"note,omitempty"`
	UploadedBy string    `json:"uploaded_by,omitempty"`
	UploadedAt time.Time `json:"uploaded_at"`
	Storage    string    `json:"storage,omitempty"` // oss | local
}

// MiniApp represents an official Mini App entry rendered in Web/Desktop/Mobile side & attach menus.
type MiniApp struct {
	ID                int64               `json:"id"`
	Slug              string              `json:"slug"`
	Title             string              `json:"title"`
	ShortName         string              `json:"short_name"`
	BotUsername       string              `json:"bot_username"`
	URL               string              `json:"url"`
	IconEmoji         string              `json:"icon_emoji"`
	IconSVG           string              `json:"icon_svg"`
	Description       string              `json:"description"`
	Enabled           bool                `json:"enabled"`
	ShowInSideMenu    bool                `json:"show_in_side_menu"`
	ShowInAttachMenu  bool                `json:"show_in_attach_menu"`
	OpenMode          string              `json:"open_mode"`  // inline_webview | fullscreen_webview | external_browser
	Visibility        string              `json:"visibility"` // all | admin_only
	SortOrder         int                 `json:"sort_order"`
	UseCompatProxy    bool                `json:"use_compat_proxy"`
	AllowInsecureSSL  bool                `json:"allow_insecure_ssl"`
	PinnedSSLSHA256   string              `json:"pinned_ssl_sha256"`
	BotID             int64               `json:"bot_id"`
	HostingMode       string              `json:"hosting_mode"`        // external_url | oss_static
	RouteMode         string              `json:"route_mode"`          // enterprise_first | cdn_first | proxy_only
	FallbackURL       string              `json:"fallback_url"`
	CurrentPkgVersion int                 `json:"current_pkg_version"`
	PkgHistory        []MiniAppPkgVersion `json:"pkg_history"`
	WSRelayEnabled    bool                `json:"ws_relay_enabled"`
	WSUpstreamURL     string              `json:"ws_upstream_url"`
	WSRelayURL        string              `json:"ws_relay_url,omitempty"`
	WSMaxConns        int                 `json:"ws_max_conns"`
	WSActiveConns     int                 `json:"ws_active_conns"`
	MonthlyQuotaGB    int                 `json:"monthly_quota_gb"`
	UsedBytesMonth    int64               `json:"used_bytes_month"`
	UsedBytesMonthKey string              `json:"used_bytes_month_key"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
}

// PushDeviceToken persists APNs / FCM / WebPush / HMS device tokens registered via MTProto account.registerDevice.
type PushDeviceToken struct {
	ID            int64     `json:"id"`
	UID           string    `json:"uid"`
	TokenType     int       `json:"token_type"`
	Token         string    `json:"token"`
	AppSandbox    bool      `json:"app_sandbox"`
	Secret        []byte    `json:"-"`
	DeviceModel   string    `json:"device_model"`
	SystemVersion string    `json:"system_version"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// IsPureASCII reports whether every byte in s is an ASCII code point (< 0x80).
func IsPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// FoldJSONKeyASCII folds a JSON object key using Unicode SimpleFold equivalence classes
// so it matches Go's encoding/json struct-tag folding (equalFoldRight / strings.EqualFold) 1:1
// across all 1,114,112 Unicode code points (including U+017F 'ſ' -> 's' and U+212A 'K' -> 'k').
func FoldJSONKeyASCII(k string) string {
	if k == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(k))
	for _, r := range k {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte(byte(r + ('a' - 'A')))
			continue
		}
		if r < 0x80 {
			b.WriteByte(byte(r))
			continue
		}
		asciiLower := rune(0)
		minRune := r
		for cur := unicode.SimpleFold(r); cur != r; cur = unicode.SimpleFold(cur) {
			if cur < minRune {
				minRune = cur
			}
			if cur >= 'a' && cur <= 'z' {
				asciiLower = cur
			} else if cur >= 'A' && cur <= 'Z' && asciiLower == 0 {
				asciiLower = cur + ('a' - 'A')
			}
		}
		if asciiLower != 0 {
			b.WriteRune(asciiLower)
		} else if lower := unicode.ToLower(minRune); lower >= 0x80 {
			b.WriteRune(lower)
		} else {
			b.WriteRune(minRune)
		}
	}
	return b.String()
}

func hexDigitValModels(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func lenientPercentDecodeModels(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if hi, ok1 := hexDigitValModels(s[i+1]); ok1 {
				if lo, ok2 := hexDigitValModels(s[i+2]); ok2 {
					b.WriteByte((hi << 4) | lo)
					i += 2
					continue
				}
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// DetectLocalMediaURLMarkers detects /api/v1/media/ and /oss-media/ markers across raw,
// path-only unescaped (1st & 2nd pass, immune to ?x=%ZZ / #%ZZ query/fragment poisoning),
// leniently percent-decoded (catching encoded markers inside poisoned queries/paths),
// full unescaped, and url.Parse Path/RawPath/EscapedPath forms.
func DetectLocalMediaURLMarkers(raw string) (hasMediaMarker, hasOSSMarker, malformedPathEscape bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false, false, false
	}
	check := func(cand string) {
		if cand == "" {
			return
		}
		low := strings.ToLower(cand)
		if strings.Contains(low, "/api/v1/media/") {
			hasMediaMarker = true
		}
		if strings.Contains(low, "/oss-media/") {
			hasOSSMarker = true
		}
	}

	rawLower := strings.ToLower(s)
	check(rawLower)

	pathOnly := s
	if cut := strings.IndexAny(pathOnly, "?#"); cut >= 0 {
		pathOnly = pathOnly[:cut]
	}
	if p1, err1 := url.PathUnescape(pathOnly); err1 != nil {
		malformedPathEscape = true
	} else {
		check(p1)
		if p2, err2 := url.PathUnescape(p1); err2 == nil {
			check(p2)
		}
	}

	if fullUnesc, err := url.PathUnescape(s); err == nil {
		check(fullUnesc)
		if fullUnesc2, err2 := url.PathUnescape(fullUnesc); err2 == nil {
			check(fullUnesc2)
		}
	}

	if strings.ContainsRune(s, '%') {
		l1 := lenientPercentDecodeModels(s)
		check(l1)
		if strings.ContainsRune(l1, '%') {
			check(lenientPercentDecodeModels(l1))
		}
	}

	if parsed, err := url.Parse(s); err == nil && parsed != nil {
		check(parsed.Path)
		check(parsed.RawPath)
		check(parsed.EscapedPath())
	}

	if malformedPathEscape {
		if strings.Contains(rawLower, "/api/v1/") || strings.Contains(rawLower, "%") {
			hasMediaMarker = true
		}
		if strings.Contains(rawLower, "oss") {
			hasOSSMarker = true
		}
	}
	return hasMediaMarker, hasOSSMarker, malformedPathEscape
}

