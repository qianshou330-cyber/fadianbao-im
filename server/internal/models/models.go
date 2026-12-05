package models

import "time"

const (
	RoleSuperAdmin = "super_admin"
	RoleAdmin      = "admin"
	RoleMember     = "member"

	RegModeInviteOnly = "invite_only"
	RegModeOpen       = "open"
	RegModeAdminOnly  = "admin_only"

	PolicyAllUsers   = "all_users"
	PolicyAdminsOnly = "admins_only"

	ChannelTypePerson = 1
	ChannelTypeGroup  = 2

	MsgTypeText   = 1
	MsgTypeImage  = 2
	MsgTypeFile   = 3
	MsgTypeVoice  = 4
	MsgTypeEdit   = 101
	MsgTypeRecall = 102
	MsgTypeRead   = 103
)

func IsAdminRole(role string) bool {
	return role == RoleSuperAdmin || role == RoleAdmin
}

type User struct {
	ID           int64     `json:"id"`
	UID          string    `json:"uid"`
	Username     string    `json:"username"`
	Phone        string    `json:"phone"`
	Nickname     string    `json:"nickname"`
	AvatarURL    string    `json:"avatar_url"`
	PasswordHash string    `json:"-"`
	Role         string    `json:"role"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
}

type InviteCode struct {
	Code      string     `json:"code"`
	CreatedBy string     `json:"created_by"`
	MaxUses   int        `json:"max_uses"`
	UsedCount int        `json:"used_count"`
	Enabled   bool       `json:"enabled"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type SystemSettings struct {
	RegistrationMode string `json:"registration_mode"`
	AntiRecallPolicy string `json:"anti_recall_policy"`
	BroadcastPolicy  string `json:"broadcast_policy"`
}

type Contact struct {
	UID       string `json:"uid"`
	Username  string `json:"username"`
	Nickname  string `json:"nickname"`
	AvatarURL string `json:"avatar_url"`
	Role      string `json:"role"`
	Remark    string `json:"remark"`
}

type Group struct {
	GroupID      string    `json:"group_id"`
	Name         string    `json:"name"`
	AvatarURL    string    `json:"avatar_url"`
	OwnerUID     string    `json:"owner_uid"`
	Announcement string    `json:"announcement"`
	MemberUIDs   []string  `json:"member_uids"`
	CreatedAt    time.Time `json:"created_at"`
}

type AuditMessage struct {
	MessageID       string     `json:"message_id"`
	ChannelID       string     `json:"channel_id"`
	ChannelType     uint8      `json:"channel_type"`
	FromUID         string     `json:"from_uid"`
	MsgType         int        `json:"msg_type"`
	PayloadJSON     string     `json:"payload_json"`
	IsEdited        bool       `json:"is_edited"`
	EditHistoryJSON string     `json:"edit_history_json"`
	IsRecalled      bool       `json:"is_recalled"`
	RecalledBy      string     `json:"recalled_by,omitempty"`
	RecalledAt      *time.Time `json:"recalled_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

type FolderItem struct {
	ChannelID   string `json:"channel_id"`
	ChannelType uint8  `json:"channel_type"`
}

type Folder struct {
	ID        string       `json:"id"`
	OwnerUID  string       `json:"owner_uid"`
	Name      string       `json:"name"`
	ColorHex  string       `json:"color_hex"`
	IconName  string       `json:"icon_name"`
	SortOrder int          `json:"sort_order"`
	Items     []FolderItem `json:"items"`
	CreatedAt time.Time    `json:"created_at"`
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
	FileID      string    `json:"file_id"`
	UploaderUID string    `json:"uploader_uid"`
	Kind        string    `json:"kind"`
	FileName    string    `json:"file_name"`
	MimeType    string    `json:"mime_type"`
	SizeBytes   int64     `json:"size_bytes"`
	SHA256      string    `json:"sha256"`
	StorageKey  string    `json:"-"`
	DurationMS  int       `json:"duration_ms"`
	URL         string    `json:"url"`
	CreatedAt   time.Time `json:"created_at"`
}

type AppRelease struct {
	ID          int64     `json:"id"`
	Platform    string    `json:"platform"`
	VersionName string    `json:"version_name"`
	VersionCode int       `json:"version_code"`
	DownloadURL string    `json:"download_url"`
	SHA256      string    `json:"sha256"`
	Changelog   string    `json:"changelog"`
	ForceUpdate bool      `json:"force_update"`
	PublishedAt time.Time `json:"published_at"`
}
