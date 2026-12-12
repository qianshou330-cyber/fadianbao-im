package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/jackc/pgx/v5"
)

func severityRank(sev string) int {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case "P0":
		return 0
	case "P1":
		return 1
	default:
		return 2
	}
}

func normalizeTelemetrySeverity(sev string) string {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case "P0":
		return "P0"
	case "P1":
		return "P1"
	default:
		return "P2"
	}
}

func normalizeTelemetryStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "resolved":
		return "resolved"
	case "ignored":
		return "ignored"
	default:
		return "open"
	}
}

func cloneTelemetryIssue(src *models.TelemetryIssue) models.TelemetryIssue {
	if src == nil {
		return models.TelemetryIssue{}
	}
	cp := *src
	if src.ResolvedAt != nil {
		t := *src.ResolvedAt
		cp.ResolvedAt = &t
	}
	return cp
}

func cloneWatchdogRun(src *models.WatchdogRun) models.WatchdogRun {
	if src == nil {
		return models.WatchdogRun{Checks: []models.WatchdogCheck{}}
	}
	cp := *src
	if len(src.Checks) > 0 {
		cp.Checks = append([]models.WatchdogCheck(nil), src.Checks...)
	} else {
		cp.Checks = []models.WatchdogCheck{}
	}
	return cp
}

func encodeWatchdogChecks(checks []models.WatchdogCheck) string {
	if len(checks) == 0 {
		return "[]"
	}
	b, err := json.Marshal(checks)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func decodeWatchdogChecks(raw string) []models.WatchdogCheck {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return []models.WatchdogCheck{}
	}
	var out []models.WatchdogCheck
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []models.WatchdogCheck{}
	}
	return out
}

// ============================================================================
// MemoryStore v4.4 Implementations
// ============================================================================

func (m *MemoryStore) UpsertTelemetryIssue(_ context.Context, issue *models.TelemetryIssue) (*models.TelemetryIssue, bool, error) {
	if issue == nil || strings.TrimSpace(issue.Fingerprint) == "" {
		return nil, false, errors.New("telemetry issue fingerprint required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.telemetryIssues == nil {
		m.telemetryIssues = make(map[int64]*models.TelemetryIssue)
	}
	if m.telemetryByFingerprint == nil {
		m.telemetryByFingerprint = make(map[string]int64)
	}
	if m.nextTelemetryIssueID <= 0 {
		m.nextTelemetryIssueID = 1
	}

	now := time.Now().UTC()
	fp := strings.TrimSpace(issue.Fingerprint)
	sev := normalizeTelemetrySeverity(issue.Severity)

	if id, exists := m.telemetryByFingerprint[fp]; exists {
		if cur, ok := m.telemetryIssues[id]; ok && cur != nil {
			cur.Occurrences++
			cur.LastSeenAt = now
			cur.UpdatedAt = now
			if strings.TrimSpace(issue.AppVersion) != "" {
				cur.AppVersion = strings.TrimSpace(issue.AppVersion)
			}
			if strings.TrimSpace(issue.StackSample) != "" {
				cur.StackSample = issue.StackSample
			}
			if strings.TrimSpace(issue.RouteHint) != "" {
				cur.RouteHint = issue.RouteHint
			}
			if strings.TrimSpace(issue.SuggestedFix) != "" {
				cur.SuggestedFix = issue.SuggestedFix
			}
			if severityRank(sev) < severityRank(cur.Severity) {
				cur.Severity = sev
			}
			// Re-open if a previously resolved issue recurs in production.
			if cur.Status == "resolved" {
				cur.Status = "open"
				cur.ResolvedAt = nil
			}
			out := cloneTelemetryIssue(cur)
			return &out, false, nil
		}
	}

	cp := cloneTelemetryIssue(issue)
	cp.ID = m.nextTelemetryIssueID
	m.nextTelemetryIssueID++
	cp.Fingerprint = fp
	cp.Severity = sev
	cp.Status = "open"
	cp.Occurrences = 1
	cp.FirstSeenAt = now
	cp.LastSeenAt = now
	cp.UpdatedAt = now
	cp.ResolvedAt = nil

	stored := cloneTelemetryIssue(&cp)
	m.telemetryIssues[cp.ID] = &stored
	m.telemetryByFingerprint[fp] = cp.ID
	out := cloneTelemetryIssue(&stored)
	return &out, true, nil
}

func (m *MemoryStore) ListTelemetryIssues(_ context.Context, status, platform, severity string, limit int) ([]models.TelemetryIssue, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	wantStatus := strings.ToLower(strings.TrimSpace(status))
	if wantStatus == "all" {
		wantStatus = ""
	}
	wantPlatform := strings.ToLower(strings.TrimSpace(platform))
	wantSev := strings.ToUpper(strings.TrimSpace(severity))
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	out := make([]models.TelemetryIssue, 0, len(m.telemetryIssues))
	for _, it := range m.telemetryIssues {
		if it == nil {
			continue
		}
		if wantStatus != "" && strings.ToLower(it.Status) != wantStatus {
			continue
		}
		if wantPlatform != "" && strings.ToLower(it.Platform) != wantPlatform {
			continue
		}
		if wantSev != "" && strings.ToUpper(it.Severity) != wantSev {
			continue
		}
		out = append(out, cloneTelemetryIssue(it))
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := severityRank(out[i].Severity), severityRank(out[j].Severity)
		if ri != rj {
			return ri < rj
		}
		if !out[i].LastSeenAt.Equal(out[j].LastSeenAt) {
			return out[i].LastSeenAt.After(out[j].LastSeenAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) UpdateTelemetryIssueStatus(_ context.Context, id int64, status string) (*models.TelemetryIssue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.telemetryIssues[id]
	if !ok || cur == nil {
		return nil, ErrNotFound
	}
	norm := normalizeTelemetryStatus(status)
	now := time.Now().UTC()
	cur.Status = norm
	cur.UpdatedAt = now
	if norm == "resolved" {
		cur.ResolvedAt = &now
	} else {
		cur.ResolvedAt = nil
	}
	out := cloneTelemetryIssue(cur)
	return &out, nil
}

func (m *MemoryStore) CreateWatchdogRun(_ context.Context, run *models.WatchdogRun) (*models.WatchdogRun, error) {
	if run == nil {
		return nil, errors.New("watchdog run required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.nextWatchdogRunID <= 0 {
		m.nextWatchdogRunID = 1
	}
	cp := cloneWatchdogRun(run)
	cp.ID = m.nextWatchdogRunID
	m.nextWatchdogRunID++
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	stored := cloneWatchdogRun(&cp)
	m.watchdogRuns = append(m.watchdogRuns, &stored)
	// Cap in-memory history cleanly to prevent unbounded growth in single-container mode.
	if len(m.watchdogRuns) > 2000 {
		m.watchdogRuns = m.watchdogRuns[len(m.watchdogRuns)-2000:]
	}
	out := cloneWatchdogRun(&stored)
	return &out, nil
}

func (m *MemoryStore) ListWatchdogRuns(_ context.Context, limit int) ([]models.WatchdogRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 {
		limit = 48
	}
	if limit > 1000 {
		limit = 1000
	}
	n := len(m.watchdogRuns)
	out := make([]models.WatchdogRun, 0, min(limit, n))
	for i := n - 1; i >= 0 && len(out) < limit; i-- {
		if m.watchdogRuns[i] != nil {
			out = append(out, cloneWatchdogRun(m.watchdogRuns[i]))
		}
	}
	return out, nil
}

func (m *MemoryStore) AddMiniAppRelayBytes(_ context.Context, id int64, monthKey string, delta int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	app, ok := m.miniApps[id]
	if !ok || app == nil {
		return 0, ErrNotFound
	}
	mk := strings.TrimSpace(monthKey)
	if mk == "" {
		mk = time.Now().UTC().Format("2006-01")
	}
	if delta < 0 {
		delta = 0
	}
	if app.UsedBytesMonthKey != mk {
		app.UsedBytesMonthKey = mk
		app.UsedBytesMonth = delta
	} else {
		app.UsedBytesMonth += delta
	}
	app.UpdatedAt = time.Now().UTC()
	return app.UsedBytesMonth, nil
}

// ============================================================================
// PostgresStore v4.4 Implementations
// ============================================================================

func (s *PostgresStore) UpsertTelemetryIssue(ctx context.Context, issue *models.TelemetryIssue) (*models.TelemetryIssue, bool, error) {
	if issue == nil || strings.TrimSpace(issue.Fingerprint) == "" {
		return nil, false, errors.New("telemetry issue fingerprint required")
	}
	fp := strings.TrimSpace(issue.Fingerprint)
	sev := normalizeTelemetrySeverity(issue.Severity)

	var out models.TelemetryIssue
	var isNew bool
	err := s.pool.QueryRow(ctx, `
		INSERT INTO telemetry_issues (
			fingerprint, platform, app_version, category, severity, message,
			stack_sample, route_hint, occurrences, first_seen_at, last_seen_at,
			status, suggested_fix, hot_updatable, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1, NOW(), NOW(), 'open', $9, $10, NOW())
		ON CONFLICT (fingerprint) DO UPDATE SET
			occurrences = telemetry_issues.occurrences + 1,
			last_seen_at = NOW(),
			updated_at = NOW(),
			app_version = CASE WHEN EXCLUDED.app_version <> '' THEN EXCLUDED.app_version ELSE telemetry_issues.app_version END,
			stack_sample = CASE WHEN EXCLUDED.stack_sample <> '' THEN EXCLUDED.stack_sample ELSE telemetry_issues.stack_sample END,
			route_hint = CASE WHEN EXCLUDED.route_hint <> '' THEN EXCLUDED.route_hint ELSE telemetry_issues.route_hint END,
			suggested_fix = CASE WHEN EXCLUDED.suggested_fix <> '' THEN EXCLUDED.suggested_fix ELSE telemetry_issues.suggested_fix END,
			severity = CASE
				WHEN EXCLUDED.severity = 'P0' OR telemetry_issues.severity = 'P0' THEN 'P0'
				WHEN EXCLUDED.severity = 'P1' OR telemetry_issues.severity = 'P1' THEN 'P1'
				ELSE 'P2'
			END,
			status = CASE WHEN telemetry_issues.status = 'resolved' THEN 'open' ELSE telemetry_issues.status END,
			resolved_at = CASE WHEN telemetry_issues.status = 'resolved' THEN NULL ELSE telemetry_issues.resolved_at END
		RETURNING id, fingerprint, platform, app_version, category, severity, message,
		          stack_sample, route_hint, occurrences, first_seen_at, last_seen_at,
		          status, suggested_fix, hot_updatable, resolved_at, updated_at,
		          (xmax = 0) AS is_new
	`, fp, strings.TrimSpace(issue.Platform), strings.TrimSpace(issue.AppVersion),
		strings.TrimSpace(issue.Category), sev, issue.Message,
		issue.StackSample, issue.RouteHint, issue.SuggestedFix, issue.HotUpdatable,
	).Scan(
		&out.ID, &out.Fingerprint, &out.Platform, &out.AppVersion, &out.Category, &out.Severity, &out.Message,
		&out.StackSample, &out.RouteHint, &out.Occurrences, &out.FirstSeenAt, &out.LastSeenAt,
		&out.Status, &out.SuggestedFix, &out.HotUpdatable, &out.ResolvedAt, &out.UpdatedAt,
		&isNew,
	)
	if err != nil {
		return nil, false, err
	}
	return &out, isNew, nil
}

func (s *PostgresStore) ListTelemetryIssues(ctx context.Context, status, platform, severity string, limit int) ([]models.TelemetryIssue, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	conds := make([]string, 0, 3)
	args := make([]any, 0, 4)

	st := strings.ToLower(strings.TrimSpace(status))
	if st != "" && st != "all" {
		args = append(args, st)
		conds = append(conds, fmt.Sprintf("LOWER(status) = $%d", len(args)))
	}
	if pl := strings.ToLower(strings.TrimSpace(platform)); pl != "" {
		args = append(args, pl)
		conds = append(conds, fmt.Sprintf("LOWER(platform) = $%d", len(args)))
	}
	if sev := strings.ToUpper(strings.TrimSpace(severity)); sev != "" {
		args = append(args, sev)
		conds = append(conds, fmt.Sprintf("UPPER(severity) = $%d", len(args)))
	}

	q := `
		SELECT id, fingerprint, platform, app_version, category, severity, message,
		       stack_sample, route_hint, occurrences, first_seen_at, last_seen_at,
		       status, suggested_fix, hot_updatable, resolved_at, updated_at
		FROM telemetry_issues`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	q += fmt.Sprintf(`
		ORDER BY CASE UPPER(severity) WHEN 'P0' THEN 0 WHEN 'P1' THEN 1 ELSE 2 END ASC,
		         last_seen_at DESC, id DESC
		LIMIT $%d`, len(args))

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]models.TelemetryIssue, 0)
	for rows.Next() {
		var it models.TelemetryIssue
		if err := rows.Scan(
			&it.ID, &it.Fingerprint, &it.Platform, &it.AppVersion, &it.Category, &it.Severity, &it.Message,
			&it.StackSample, &it.RouteHint, &it.Occurrences, &it.FirstSeenAt, &it.LastSeenAt,
			&it.Status, &it.SuggestedFix, &it.HotUpdatable, &it.ResolvedAt, &it.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *PostgresStore) UpdateTelemetryIssueStatus(ctx context.Context, id int64, status string) (*models.TelemetryIssue, error) {
	norm := normalizeTelemetryStatus(status)
	var out models.TelemetryIssue
	err := s.pool.QueryRow(ctx, `
		UPDATE telemetry_issues
		SET status = $2,
		    resolved_at = CASE WHEN $2 = 'resolved' THEN NOW() ELSE NULL END,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING id, fingerprint, platform, app_version, category, severity, message,
		          stack_sample, route_hint, occurrences, first_seen_at, last_seen_at,
		          status, suggested_fix, hot_updatable, resolved_at, updated_at
	`, id, norm).Scan(
		&out.ID, &out.Fingerprint, &out.Platform, &out.AppVersion, &out.Category, &out.Severity, &out.Message,
		&out.StackSample, &out.RouteHint, &out.Occurrences, &out.FirstSeenAt, &out.LastSeenAt,
		&out.Status, &out.SuggestedFix, &out.HotUpdatable, &out.ResolvedAt, &out.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &out, err
}

func (s *PostgresStore) CreateWatchdogRun(ctx context.Context, run *models.WatchdogRun) (*models.WatchdogRun, error) {
	if run == nil {
		return nil, errors.New("watchdog run required")
	}
	checksJSON := encodeWatchdogChecks(run.Checks)
	var out models.WatchdogRun
	var rawChecks string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO watchdog_runs (probe_type, status, latency_ms, checks_json, summary, created_at)
		VALUES ($1, $2, $3, $4, $5, COALESCE($6, NOW()))
		RETURNING id, probe_type, status, latency_ms, checks_json, summary, created_at
	`, strings.TrimSpace(run.ProbeType), strings.TrimSpace(run.Status), run.LatencyMS, checksJSON, run.Summary, nullableTime(run.CreatedAt)).Scan(
		&out.ID, &out.ProbeType, &out.Status, &out.LatencyMS, &rawChecks, &out.Summary, &out.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	out.Checks = decodeWatchdogChecks(rawChecks)
	return &out, nil
}

func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (s *PostgresStore) ListWatchdogRuns(ctx context.Context, limit int) ([]models.WatchdogRun, error) {
	if limit <= 0 {
		limit = 48
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, probe_type, status, latency_ms, COALESCE(checks_json, '[]'), COALESCE(summary, ''), created_at
		FROM watchdog_runs
		ORDER BY created_at DESC, id DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]models.WatchdogRun, 0)
	for rows.Next() {
		var r models.WatchdogRun
		var rawChecks string
		if err := rows.Scan(&r.ID, &r.ProbeType, &r.Status, &r.LatencyMS, &rawChecks, &r.Summary, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Checks = decodeWatchdogChecks(rawChecks)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *PostgresStore) AddMiniAppRelayBytes(ctx context.Context, id int64, monthKey string, delta int64) (int64, error) {
	mk := strings.TrimSpace(monthKey)
	if mk == "" {
		mk = time.Now().UTC().Format("2006-01")
	}
	if delta < 0 {
		delta = 0
	}
	var total int64
	err := s.pool.QueryRow(ctx, `
		UPDATE mini_apps
		SET used_bytes_month = CASE
		        WHEN used_bytes_month_key = $2 THEN used_bytes_month + $3
		        ELSE $3
		    END,
		    used_bytes_month_key = $2,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING used_bytes_month
	`, id, mk, delta).Scan(&total)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return total, err
}
