package models

import (
	"strings"
	"time"
)

// Anti-Recall modes (Round 10 / v4.6):
//   - hide_member_revoke (default): regular members cannot revoke for both sides in DMs (local delete only)
//     and cannot delete/recall in groups; admins & group managers retain full delete/revoke capabilities.
//   - keep_with_notice: members can trigger recall, server retains original content and shows anti-recall notice
//     according to AntiRecallPolicy (all_users / admins_only).
//   - allow_normal: standard Telegram-style delete/revoke for everyone.
const (
	AntiRecallModeHideMemberRevoke = "hide_member_revoke"
	AntiRecallModeKeepWithNotice   = "keep_with_notice"
	AntiRecallModeAllowNormal      = "allow_normal"
)

// NormalizeAntiRecallMode coerces arbitrary input to a valid anti-recall mode.
func NormalizeAntiRecallMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AntiRecallModeKeepWithNotice, "keep", "notice", "retain", "keep_notice":
		return AntiRecallModeKeepWithNotice
	case AntiRecallModeAllowNormal, "normal", "disabled", "off", "allow":
		return AntiRecallModeAllowNormal
	case AntiRecallModeHideMemberRevoke, "hide", "hide_revoke", "block_member_revoke":
		return AntiRecallModeHideMemberRevoke
	default:
		return AntiRecallModeHideMemberRevoke
	}
}

// EffectiveAntiRecallMode resolves the active anti-recall mode from SystemSettings.
func EffectiveAntiRecallMode(s SystemSettings) string {
	if strings.TrimSpace(s.AntiRecallMode) != "" {
		return NormalizeAntiRecallMode(s.AntiRecallMode)
	}
	if strings.TrimSpace(s.Features.AntiRecallMode) != "" {
		return NormalizeAntiRecallMode(s.Features.AntiRecallMode)
	}
	if strings.EqualFold(strings.TrimSpace(s.AntiRecallPolicy), PolicyDisabled) {
		return AntiRecallModeAllowNormal
	}
	return AntiRecallModeHideMemberRevoke
}

// MTProtoPtsLogEntry records a single logical PTS-consuming event for exact getDifference
// and getChannelDifference replay across reconnects and server restarts.
type MTProtoPtsLogEntry struct {
	ID          int64     `json:"id"`
	ScopeKey    string    `json:"scope_key"` // "u:<uid>" or "c:<groupID>"
	Pts         int64     `json:"pts"`
	PtsCount    int       `json:"pts_count"`
	Kind        string    `json:"kind"` // new_message | edit_message | delete_messages | read_inbox | read_outbox | pinned_messages | read_contents
	ChannelID   string    `json:"channel_id"`
	ChannelType uint8     `json:"channel_type"`
	MessageID   string    `json:"message_id"`
	TGMsgID     int64     `json:"tg_msg_id"`
	PayloadJSON string    `json:"payload_json"`
	CreatedAt   time.Time `json:"created_at"`
}

// TGHistoryQuery describes a monotonic tg_msg_id cursor query for messages.getHistory / messages.getReplies.
type TGHistoryQuery struct {
	ChannelID       string
	ChannelType     uint8
	ViewerUID       string   // optional viewer UID for per-user hidden messages & clear watermarks
	TopicID         string   // optional canonical topic ID
	TopicAliases    []string // optional aliases (e.g. t_xxx / top_xxx)
	IncludeUntagged bool     // true for General topic (topic_id == "" included)
	OffsetID        int
	OffsetDate      int
	AddOffset       int
	Limit           int
	MaxID           int
	MinID           int
	ExcludeRecalled bool
}

// MediaOSSStats reports total/synced/unsynced media_files counts for Admin OSS status API.
type MediaOSSStats struct {
	TotalMedia    int64 `json:"total_media"`
	SyncedMedia   int64 `json:"synced_media"`
	UnsyncedMedia int64 `json:"unsynced_media"`
}

// TGChannelSearchQuery describes a SQL-backed search query for messages.getSearchResultsCalendar
// and messages.getSearchResultsPositions, including pinned_messages/channel_pins joins.
type TGChannelSearchQuery struct {
	ChannelID       string
	ChannelType     uint8
	ViewerUID       string
	FilterKind      string // empty | photos | video | photo_video | document | url | gif | voice | round_voice | round_video | music | pinned
	ExcludeRecalled bool
	OffsetID        int
	OffsetDate      int
	Limit           int
}

// InspectorFinding stores a deduplicated defect discovered by the 24x7 Auto-Inspector
// or ingested from client telemetry.
type InspectorFinding struct {
	ID                int64      `json:"id"`
	Fingerprint       string     `json:"fingerprint"`
	ProbeKey          string     `json:"probe_key"`
	Severity          string     `json:"severity"` // P0 | P1 | P2
	Category          string     `json:"category"`
	Title             string     `json:"title"`
	Summary           string     `json:"summary"`
	RootCause         string     `json:"root_cause"`
	AffectedPlatforms string     `json:"affected_platforms"`
	RepairAction      string     `json:"repair_action"` // empty => code/architecture defect (export ticket only)
	Status            string     `json:"status"`        // open | verified_fixed | resolved | ignored
	OccurrenceCount   int        `json:"occurrence_count"`
	SampleJSON        string     `json:"sample_json"`
	FirstSeenAt       time.Time  `json:"first_seen_at"`
	LastSeenAt        time.Time  `json:"last_seen_at"`
	ResolvedAt        *time.Time `json:"resolved_at,omitempty"`
}

// InspectorSummary provides high-level counts for the Admin Console global banner & dashboard.
type InspectorSummary struct {
	Status              string     `json:"status"` // healthy | degraded | critical
	OpenTotal           int        `json:"open_total"`
	OpenP0              int        `json:"open_p0"`
	OpenP1              int        `json:"open_p1"`
	OpenP2              int        `json:"open_p2"`
	AutoRepairableCount int        `json:"auto_repairable_count"`
	CodeDefectCount     int        `json:"code_defect_count"`
	LastScanAt          *time.Time `json:"last_scan_at,omitempty"`
	ProbesTotal         int        `json:"probes_total"`
	ProbesHealthy       int        `json:"probes_healthy"`
	ProbesFailing       int        `json:"probes_failing"`
}

// RepairJob records a dry-run or live execution of a whitelisted safe deep-repair action.
type RepairJob struct {
	ID          int64      `json:"id"`
	ActionKey   string     `json:"action_key"`
	DryRun      bool       `json:"dry_run"`
	TriggeredBy string     `json:"triggered_by"`
	Status      string     `json:"status"` // pending | running | succeeded | failed
	FindingIDs  string     `json:"finding_ids"`
	PreviewJSON string     `json:"preview_json"`
	ResultJSON  string     `json:"result_json"`
	ErrorText   string     `json:"error_text,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
}

// DBHealthMetrics captures live PostgreSQL (or in-memory) health metrics for Probe #9.
type DBHealthMetrics struct {
	Engine            string  `json:"engine"` // postgres | memory
	OpenConns         int     `json:"open_conns"`
	MaxConns          int     `json:"max_conns"`
	IdleConns         int     `json:"idle_conns"`
	SlowQueryCount    int     `json:"slow_query_count"`
	MaxDeadTupleRatio float64 `json:"max_dead_tuple_ratio"`
	DeadTuplesTable   string  `json:"dead_tuples_table,omitempty"`
	OldWatchdogRuns   int     `json:"old_watchdog_runs"`
	OldPtsLogRows     int     `json:"old_pts_log_rows"`
}

// SessionConsistencyStats summarizes session & MTProto auth-key health for Probe #7.
type SessionConsistencyStats struct {
	StaleUnconfirmedSessions int `json:"stale_unconfirmed_sessions"`
	GhostMTSessions          int `json:"ghost_mt_sessions"`
	OrphanAuthKeys           int `json:"orphan_auth_keys"`
	ConfirmedSessions        int `json:"confirmed_sessions"`
}

// HousekeepingResult reports counts pruned by one bounded safe housekeeping pass (Round 24 / SRV-21).
// Housekeeping ONLY touches expired temp auth keys, revoked/inactive (>30d) user sessions, and old (>14d) watchdog runs.
type HousekeepingResult struct {
	PrunedTempAuthKeys int `json:"pruned_temp_auth_keys"`
	PrunedUserSessions int `json:"pruned_user_sessions"`
	PrunedWatchdogRuns int `json:"pruned_watchdog_runs"`
}

