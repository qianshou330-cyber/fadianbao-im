package models

import "time"

// TelemetryIssue records a deduplicated client/server error issue for self-healing diagnostics.
type TelemetryIssue struct {
	ID           int64      `json:"id"`
	Fingerprint  string     `json:"fingerprint"`
	Platform     string     `json:"platform"`
	AppVersion   string     `json:"app_version"`
	Category     string     `json:"category"`
	Severity     string     `json:"severity"` // P0 | P1 | P2
	Message      string     `json:"message"`
	StackSample  string     `json:"stack_sample"`
	RouteHint    string     `json:"route_hint"`
	Occurrences  int64      `json:"occurrences"`
	FirstSeenAt  time.Time  `json:"first_seen_at"`
	LastSeenAt   time.Time  `json:"last_seen_at"`
	Status       string     `json:"status"` // open | resolved | ignored
	SuggestedFix string     `json:"suggested_fix"`
	HotUpdatable bool       `json:"hot_updatable"`
	ResolvedAt   *time.Time `json:"resolved_at,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// WatchdogCheck is a single probe assertion result within a WatchdogRun.
type WatchdogCheck struct {
	Name      string `json:"name"`
	OK        bool   `json:"ok"`
	LatencyMS int    `json:"latency_ms,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// WatchdogRun records an automated synthetic health probe execution (protocol_5m / playwright_30m).
type WatchdogRun struct {
	ID        int64           `json:"id"`
	ProbeType string          `json:"probe_type"` // protocol_5m | playwright_30m
	Status    string          `json:"status"`     // ok | degraded | fail
	LatencyMS int             `json:"latency_ms"`
	Checks    []WatchdogCheck `json:"checks"`
	Summary   string          `json:"summary"`
	CreatedAt time.Time       `json:"created_at"`
}
