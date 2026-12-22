package models

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// v4.1 (Round 5): admin CRM, phone privacy and one-time username lock.

const (
	// PrivacyKeyPhoneNumber is the privacy_settings_json key controlling phone visibility.
	PrivacyKeyPhoneNumber = "phoneNumber"
	// PrivacyKeyLastSeen is the privacy_settings_json key controlling last-seen/online visibility.
	PrivacyKeyLastSeen = "lastSeen"
	// PrivacyKeyProfilePhoto is the privacy_settings_json key controlling profile photo visibility.
	PrivacyKeyProfilePhoto = "profilePhoto"
	// PrivacyKeyChatInvite is the privacy_settings_json key controlling who may invite a user to groups/channels.
	PrivacyKeyChatInvite = "chatInvite"
	// PrivacyKeyPhoneCall is the privacy_settings_json key controlling who may call a user.
	PrivacyKeyPhoneCall = "phoneCall"

	ContactRemarkMaxRunes = 128
	ContactNoteMaxRunes   = 256
)

// IsValidUsername validates the canonical username regex ^[a-zA-Z][a-zA-Z0-9_]{4,31}$.
// Leading ASCII letter and minimum length 5 prevent numeric usernames from impersonating phone numbers.
func IsValidUsername(s string) bool {
	if len(s) < 5 || len(s) > 32 {
		return false
	}
	first := s[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// TruncateRunes truncates s to at most maxRunes Unicode code points without splitting multi-byte UTF-8 sequences.
func TruncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// FormatMuteRemaining returns the user-facing Simplified Chinese mute message.
func FormatMuteRemaining(mutedUntil *time.Time, now time.Time) string {
	if mutedUntil == nil || !mutedUntil.After(now) {
		return ""
	}
	if mutedUntil.Year() >= 9999 {
		return "您已被永久禁言"
	}
	d := mutedUntil.Sub(now)
	totalMins := int((d + time.Minute - 1) / time.Minute)
	if totalMins < 1 {
		totalMins = 1
	}
	hours := totalMins / 60
	mins := totalMins % 60
	return fmt.Sprintf("您已被禁言，剩余 %d 小时 %d 分钟", hours, mins)
}

// CanViewUserPhone is the single decision function for phone-number visibility.
//
//   - admins / super_admins and the user themself always see the phone;
//   - everyone else follows the target's `phoneNumber` privacy rule:
//     everybody / contacts (requires isContact) / nobody, then the explicit
//     block list denies and the allow list grants.
//
// A nil rule (never configured) behaves as "everybody" which matches what
// account.getPrivacy reports for an unset key.
func CanViewUserPhone(viewer, target *User, isContact bool, rule *PrivacyRule) bool {
	if target == nil {
		return false
	}
	if viewer != nil {
		if viewer.UID == target.UID || IsAdminRole(viewer.Role) {
			return true
		}
	}
	if strings.TrimSpace(target.Phone) == "" {
		return false
	}
	viewerUID := ""
	if viewer != nil {
		viewerUID = viewer.UID
	}
	if rule == nil {
		return true
	}
	if viewerUID != "" {
		for _, uid := range rule.BlockUserIDs {
			if uid == viewerUID {
				return false
			}
		}
		for _, uid := range rule.AllowUserIDs {
			if uid == viewerUID {
				return true
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(rule.Visibility)) {
	case "nobody":
		return false
	case "contacts":
		return isContact
	default:
		return true
	}
}

// CanViewUserLastSeen enforces last-seen/online presence privacy.
// Admins and self always bypass; regular viewers follow target's lastSeen rule
// (falling back to target.OnlinePrivacy when no explicit PrivacyRule is stored).
func CanViewUserLastSeen(viewer, target *User, isContact bool, rule *PrivacyRule) bool {
	if target == nil {
		return false
	}
	if viewer != nil {
		if viewer.UID == target.UID || IsAdminRole(viewer.Role) {
			return true
		}
	}
	viewerUID := ""
	if viewer != nil {
		viewerUID = viewer.UID
	}
	if rule != nil {
		if viewerUID != "" {
			for _, uid := range rule.BlockUserIDs {
				if uid == viewerUID {
					return false
				}
			}
			for _, uid := range rule.AllowUserIDs {
				if uid == viewerUID {
					return true
				}
			}
		}
		switch strings.ToLower(strings.TrimSpace(rule.Visibility)) {
		case "nobody":
			return false
		case "contacts":
			return isContact
		default:
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(target.OnlinePrivacy)) {
	case "nobody":
		return false
	case "contacts":
		return isContact
	default:
		return true
	}
}

// CanViewUserProfilePhoto enforces profile photo / avatar history privacy.
// Admins and self always bypass; regular viewers follow target's profilePhoto rule.
func CanViewUserProfilePhoto(viewer, target *User, isContact bool, rule *PrivacyRule) bool {
	if target == nil {
		return false
	}
	if viewer != nil {
		if viewer.UID == target.UID || IsAdminRole(viewer.Role) {
			return true
		}
	}
	if rule == nil {
		return true
	}
	viewerUID := ""
	if viewer != nil {
		viewerUID = viewer.UID
	}
	if viewerUID != "" {
		for _, uid := range rule.BlockUserIDs {
			if uid == viewerUID {
				return false
			}
		}
		for _, uid := range rule.AllowUserIDs {
			if uid == viewerUID {
				return true
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(rule.Visibility)) {
	case "nobody":
		return false
	case "contacts":
		return isContact
	default:
		return true
	}
}

// CanInviteUserToGroup enforces chatInvite privacy for group/channel invitations.
// Admins and self always bypass; system users and inactive/frozen accounts can never be invited;
// regular actors follow target's chatInvite rule (block list > allow list > visibility).
func CanInviteUserToGroup(actor, target *User, isContact bool, rule *PrivacyRule) bool {
	if target == nil {
		return false
	}
	if IsSystemUser(target.UID, target.Role) {
		return false
	}
	if target.Status != "" && target.Status != "active" {
		return false
	}
	if target.IsFrozen() {
		return false
	}
	if actor != nil {
		if actor.UID == target.UID || IsAdminRole(actor.Role) {
			return true
		}
	}
	if rule == nil {
		return true
	}
	actorUID := ""
	if actor != nil {
		actorUID = actor.UID
	}
	if actorUID != "" {
		for _, uid := range rule.BlockUserIDs {
			if uid == actorUID {
				return false
			}
		}
		for _, uid := range rule.AllowUserIDs {
			if uid == actorUID {
				return true
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(rule.Visibility)) {
	case "nobody":
		return false
	case "contacts":
		return isContact
	default:
		return true
	}
}

// StaffRemark is a remark/note written by an admin (or optionally a member)
// about a user, aggregated in the admin CRM.
type StaffRemark struct {
	AuthorUID      string    `json:"author_uid"`
	AuthorUsername string    `json:"author_username"`
	AuthorNickname string    `json:"author_nickname"`
	AuthorRole     string    `json:"author_role"`
	Remark         string    `json:"remark"`
	Note           string    `json:"note"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// AdminUserCRMRow is the admin CRM projection of a user.
type AdminUserCRMRow struct {
	ID                 int64         `json:"id"`
	UID                string        `json:"uid"`
	Username           string        `json:"username"`
	Phone              string        `json:"phone"`
	Nickname           string        `json:"nickname"`
	AvatarURL          string        `json:"avatar_url"`
	Bio                string        `json:"bio"`
	Role               string        `json:"role"`
	Status             string        `json:"status"`
	DisabledReason     string        `json:"disabled_reason,omitempty"`
	OnlinePrivacy      string        `json:"online_privacy"`
	PersonalInviteCode string        `json:"personal_invite_code,omitempty"`
	UsernameLocked     bool          `json:"username_locked"`
	UsernameChangedAt  *time.Time    `json:"username_changed_at"`
	MutedUntil         *time.Time    `json:"muted_until"`
	MutedReason        string        `json:"muted_reason"`
	AdminRemark        string        `json:"admin_remark"`
	InvitedByCode      string        `json:"invited_by_code"`
	InvitedByUID       string        `json:"invited_by_uid"`
	CreatedAt          time.Time     `json:"created_at"`
	LastSeenAt         *time.Time    `json:"last_seen_at"`
	Online             bool          `json:"online"`
	StaffRemarks       []StaffRemark `json:"staff_remarks"`
}

// NewAdminUserCRMRow projects a user into a CRM row (staff remarks empty).
func NewAdminUserCRMRow(u *User) AdminUserCRMRow {
	return AdminUserCRMRow{
		ID: u.ID, UID: u.UID, Username: u.Username, Phone: u.Phone, Nickname: u.Nickname,
		AvatarURL: u.AvatarURL, Bio: u.Bio, Role: u.Role, Status: u.Status,
		DisabledReason: u.DisabledReason, OnlinePrivacy: u.OnlinePrivacy,
		PersonalInviteCode: u.PersonalInviteCode, UsernameLocked: u.UsernameLocked,
		UsernameChangedAt: u.UsernameChangedAt, MutedUntil: u.MutedUntil, MutedReason: u.MutedReason,
		AdminRemark: u.AdminRemark, InvitedByCode: u.InvitedByCode, InvitedByUID: u.InvitedByUID,
		CreatedAt: u.CreatedAt, LastSeenAt: u.LastSeenAt, StaffRemarks: []StaffRemark{},
	}
}

// AdminUserCRMFilter drives CRM search, export and filter-mode batch actions.
type AdminUserCRMFilter struct {
	Q                    string   `json:"q"`
	Role                 string   `json:"role"`
	Status               string   `json:"status"` // active | frozen | disabled | muted
	RemarkOnly           bool     `json:"remark_only"`
	IncludeMemberRemarks bool     `json:"include_member_remarks"`
	UIDs                 []string `json:"-"`
	// Limit <= 0 means "no limit" (export / batch).
	Limit  int `json:"-"`
	Offset int `json:"-"`
}

// Keywords splits Q into whitespace-separated, non-empty keywords.
func (f AdminUserCRMFilter) Keywords() []string {
	return strings.Fields(f.Q)
}

// AdminUserExtraPatch carries the v4.1 admin-editable user fields. Nil = unchanged.
type AdminUserExtraPatch struct {
	Username       *string
	UsernameLocked *bool
	Phone          *string
	AdminRemark    *string
	// SetMutedUntil=true applies MutedUntil (nil clears the mute).
	SetMutedUntil bool
	MutedUntil    *time.Time
	MutedReason   *string
	Status        *string
}

// ClearedChannel describes messages removed from one conversation by an
// admin "clear history" action.
type ClearedChannel struct {
	ChannelID   string   `json:"channel_id"`
	ChannelType uint8    `json:"channel_type"`
	MessageIDs  []string `json:"message_ids"`
	ClearAll    bool     `json:"clear_all"`
	// Participants are the UIDs who should be told to drop the messages.
	Participants []string `json:"participants"`
}

// ArchivedAuditMessage records a cleared message preserved for compliance audit.
type ArchivedAuditMessage struct {
	AuditMessage
	ClearedBy     string    `json:"cleared_by"`
	ClearedReason string    `json:"cleared_reason"`
	ArchivedAt    time.Time `json:"archived_at"`
}
