package models

import (
	"strings"
	"time"
)

const (
	VoiceCallPolicyAdminToMember = "admin_to_member"
	VoiceCallPolicyDisabled      = "disabled"
	VoiceCallPolicyAllUsers      = "all_users"
)

// NormalizeVoiceCallPolicy coerces arbitrary input to a valid voice call policy.
// Empty/unknown values default to VoiceCallPolicyAdminToMember.
func NormalizeVoiceCallPolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case VoiceCallPolicyDisabled, "off", "none":
		return VoiceCallPolicyDisabled
	case VoiceCallPolicyAllUsers, "all", "everyone":
		return VoiceCallPolicyAllUsers
	case VoiceCallPolicyAdminToMember, "admins_only", "admin_only":
		return VoiceCallPolicyAdminToMember
	default:
		return VoiceCallPolicyAdminToMember
	}
}

// EffectiveVoiceCallPolicy resolves the active voice call policy from SystemSettings.
func EffectiveVoiceCallPolicy(s SystemSettings) string {
	if strings.TrimSpace(s.VoiceCallPolicy) != "" {
		return NormalizeVoiceCallPolicy(s.VoiceCallPolicy)
	}
	if strings.TrimSpace(s.Features.VoiceCallPolicy) != "" {
		return NormalizeVoiceCallPolicy(s.Features.VoiceCallPolicy)
	}
	if s.Features.AllowVoiceCall {
		return VoiceCallPolicyAllUsers
	}
	return VoiceCallPolicyAdminToMember
}

// CanInitiateVoiceCall reports whether a user with the given role may initiate a 1v1 voice call.
// Note: when voice_call_policy == "disabled", even admins cannot initiate calls.
func CanInitiateVoiceCall(s SystemSettings, role string) bool {
	switch EffectiveVoiceCallPolicy(s) {
	case VoiceCallPolicyAllUsers:
		return true
	case VoiceCallPolicyAdminToMember:
		return IsAdminRole(role)
	default:
		return false
	}
}

// CanReceiveAdminVoiceCall reports whether members should accept incoming voice calls from admins.
func CanReceiveAdminVoiceCall(s SystemSettings) bool {
	return EffectiveVoiceCallPolicy(s) != VoiceCallPolicyDisabled
}

// AdminNotificationTask records an official 777000 notification campaign sent from the Admin Console.
type AdminNotificationTask struct {
	ID                   string    `json:"id"`
	AdminUID             string    `json:"admin_uid"`
	AdminUsername        string    `json:"admin_username"`
	TargetMode           string    `json:"target_mode"` // all | keyword | uids
	Keyword              string    `json:"keyword"`
	RemarkOnly           bool      `json:"remark_only"`
	DeliveryMode         string    `json:"delivery_mode"` // service_777000
	Title                string    `json:"title"`
	Body                 string    `json:"body"`
	ShowBanner           bool      `json:"show_banner"`
	MatchedCount         int       `json:"matched_count"`
	SentCount            int       `json:"sent_count"`
	FailedCount          int       `json:"failed_count"`
	RecipientPreviewJSON string    `json:"recipient_preview_json"`
	CreatedAt            time.Time `json:"created_at"`
}
