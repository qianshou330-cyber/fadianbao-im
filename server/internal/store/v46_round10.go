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

func buildTopicFilterSet(topicID string, aliases []string) []string {
	seen := make(map[string]struct{}, len(aliases)+1)
	out := make([]string, 0, len(aliases)+1)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	add(topicID)
	for _, a := range aliases {
		add(a)
	}
	return out
}

func matchesTopicFilter(msgTopicID string, filterSet []string, includeUntagged bool) bool {
	if len(filterSet) == 0 && !includeUntagged {
		return true
	}
	mt := strings.TrimSpace(msgTopicID)
	if mt == "" {
		return includeUntagged
	}
	for _, f := range filterSet {
		if mt == f {
			return true
		}
	}
	return false
}

// ============================================================================
// MemoryStore v4.6 (Round 10) Implementations
// ============================================================================

func (m *MemoryStore) GetMTProtoPtsState(_ context.Context, scopeKey string) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ptsState[scopeKey], nil
}

func (m *MemoryStore) AdvanceMTProtoPts(_ context.Context, scopeKey string, delta int, baseline int64, entry *models.MTProtoPtsLogEntry) (int64, error) {
	if delta < 0 {
		delta = 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.ptsState[scopeKey]
	if baseline > cur {
		cur = baseline
	}
	next := cur + int64(delta)
	m.ptsState[scopeKey] = next
	if entry != nil {
		m.nextPtsLogID++
		cp := *entry
		cp.ID = m.nextPtsLogID
		cp.ScopeKey = scopeKey
		cp.Pts = next
		if cp.PtsCount <= 0 {
			if delta > 0 {
				cp.PtsCount = delta
			} else {
				cp.PtsCount = 1
			}
		}
		if strings.TrimSpace(cp.PayloadJSON) == "" {
			cp.PayloadJSON = "{}"
		}
		if cp.CreatedAt.IsZero() {
			cp.CreatedAt = time.Now().UTC()
		}
		m.ptsLog[scopeKey] = append(m.ptsLog[scopeKey], cp)
		if len(m.ptsLog[scopeKey]) > 4000 {
			m.ptsLog[scopeKey] = m.ptsLog[scopeKey][len(m.ptsLog[scopeKey])-2000:]
		}
	}
	return next, nil
}

func (m *MemoryStore) ListMTProtoPtsLog(_ context.Context, scopeKey string, afterPts int64, limit int) ([]models.MTProtoPtsLogEntry, error) {
	if limit <= 0 {
		limit = 200
	} else if limit > 2000 {
		limit = 2000
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	entries := m.ptsLog[scopeKey]
	out := make([]models.MTProtoPtsLogEntry, 0)
	for _, e := range entries {
		if e.Pts > afterPts {
			out = append(out, e)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *MemoryStore) PruneMTProtoPtsLog(_ context.Context, keepPerScope int, maxAge time.Duration) (int, error) {
	if keepPerScope <= 0 {
		keepPerScope = 2000
	}
	cutoff := time.Time{}
	if maxAge > 0 {
		cutoff = time.Now().UTC().Add(-maxAge)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	removed := 0
	for sk, list := range m.ptsLog {
		kept := make([]models.MTProtoPtsLogEntry, 0, len(list))
		for _, e := range list {
			if !cutoff.IsZero() && e.CreatedAt.Before(cutoff) {
				removed++
				continue
			}
			kept = append(kept, e)
		}
		if len(kept) > keepPerScope {
			removed += len(kept) - keepPerScope
			kept = kept[len(kept)-keepPerScope:]
		}
		m.ptsLog[sk] = kept
	}
	return removed, nil
}

func (m *MemoryStore) ListChannelMessagesByTGID(_ context.Context, q models.TGHistoryQuery) ([]models.AuditMessage, int, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 40
	} else if limit > 200 {
		limit = 200
	}
	addOffset := q.AddOffset
	if addOffset < -200 {
		addOffset = -200
	} else if addOffset > 1000 {
		addOffset = 1000
	}
	filterSet := buildTopicFilterSet(q.TopicID, q.TopicAliases)
	hasTopicFilter := len(filterSet) > 0 || q.IncludeUntagged

	m.mu.RLock()
	defer m.mu.RUnlock()

	bucket := m.msgsByChannel[memChannelKey(q.ChannelID, q.ChannelType)]
	eligible := make([]models.AuditMessage, 0, len(bucket))
	for _, msg := range bucket {
		if q.ExcludeRecalled && msg.IsRecalled {
			continue
		}
		if msg.ExpiresAt != nil && !msg.ExpiresAt.IsZero() && !msg.ExpiresAt.After(time.Now().UTC()) {
			continue
		}
		if hasTopicFilter && !matchesTopicFilter(msg.TopicID, filterSet, q.IncludeUntagged) {
			continue
		}
		if q.ViewerUID != "" && m.isHiddenForViewerLocked(q.ViewerUID, q.ChannelID, msg) {
			continue
		}
		cp := *msg
		if cp.TGMsgID == 0 {
			cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
		}
		eligible = append(eligible, cp)
	}
	totalCount := len(eligible)
	if totalCount == 0 {
		return []models.AuditMessage{}, 0, nil
	}

	// Sort descending by monotonic TGMsgID (newest first)
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].TGMsgID != eligible[j].TGMsgID {
			return eligible[i].TGMsgID > eligible[j].TGMsgID
		}
		if !eligible[i].CreatedAt.Equal(eligible[j].CreatedAt) {
			return eligible[i].CreatedAt.After(eligible[j].CreatedAt)
		}
		return eligible[i].MessageID > eligible[j].MessageID
	})

	// Apply MinID/MaxID bounds
	filtered := make([]models.AuditMessage, 0, len(eligible))
	for _, item := range eligible {
		if q.MinID > 0 && item.TGMsgID <= q.MinID {
			continue
		}
		if q.MaxID > 0 && item.TGMsgID >= q.MaxID {
			continue
		}
		filtered = append(filtered, item)
	}
	if len(filtered) == 0 {
		return []models.AuditMessage{}, totalCount, nil
	}

	anchorIdx := 0
	if q.OffsetID > 0 {
		anchorIdx = len(filtered)
		for i, it := range filtered {
			if it.TGMsgID < q.OffsetID {
				anchorIdx = i
				break
			}
		}
	} else if q.OffsetDate > 0 {
		anchorTS := time.Unix(int64(q.OffsetDate), 0)
		anchorIdx = len(filtered)
		for i, it := range filtered {
			if it.CreatedAt.Before(anchorTS) {
				anchorIdx = i
				break
			}
		}
	}

	rawStart := anchorIdx + addOffset
	rawEnd := rawStart + limit
	if rawStart < 0 {
		rawStart = 0
	}
	if rawEnd < 0 {
		rawEnd = 0
	}
	if rawStart > len(filtered) {
		rawStart = len(filtered)
	}
	if rawEnd > len(filtered) {
		rawEnd = len(filtered)
	}
	if rawStart > rawEnd {
		rawStart = rawEnd
	}

	out := make([]models.AuditMessage, rawEnd-rawStart)
	copy(out, filtered[rawStart:rawEnd])
	return out, totalCount, nil
}

func (m *MemoryStore) ListChannelMessagesByTopicKeyset(ctx context.Context, channelID string, channelType uint8, topicID string, aliases []string, includeUntagged bool, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error) {
	return m.ListChannelMessagesByTopicKeysetForViewer(ctx, "", channelID, channelType, topicID, aliases, includeUntagged, beforeTS, afterTS, limit)
}

func (m *MemoryStore) ListChannelMessagesByTopicKeysetForViewer(_ context.Context, viewerUID, channelID string, channelType uint8, topicID string, aliases []string, includeUntagged bool, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	filterSet := buildTopicFilterSet(topicID, aliases)
	m.mu.RLock()
	defer m.mu.RUnlock()

	bucket := m.msgsByChannel[memChannelKey(channelID, channelType)]
	matched := make([]models.AuditMessage, 0, len(bucket))
	for _, msg := range bucket {
		if !matchesTopicFilter(msg.TopicID, filterSet, includeUntagged) {
			continue
		}
		if beforeTS != nil && !msg.CreatedAt.Before(*beforeTS) {
			continue
		}
		if afterTS != nil && !msg.CreatedAt.After(*afterTS) {
			continue
		}
		if viewerUID != "" && m.isHiddenForViewerLocked(viewerUID, channelID, msg) {
			continue
		}
		cp := *msg
		if cp.TGMsgID == 0 {
			cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
		}
		matched = append(matched, cp)
	}
	if len(matched) <= limit {
		return matched, nil
	}
	if afterTS != nil {
		return matched[:limit], nil
	}
	return matched[len(matched)-limit:], nil
}

func (m *MemoryStore) DeleteForumTopicHistory(_ context.Context, groupID, topicID string, aliases []string) ([]models.AuditMessage, error) {
	filterSet := buildTopicFilterSet(topicID, aliases)
	if len(filterSet) == 0 {
		return []models.AuditMessage{}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ck := memChannelKey(groupID, models.ChannelTypeGroup)
	bucket := m.msgsByChannel[ck]
	kept := make([]*models.AuditMessage, 0, len(bucket))
	deleted := make([]models.AuditMessage, 0)
	for _, msg := range bucket {
		if matchesTopicFilter(msg.TopicID, filterSet, false) {
			cp := *msg
			if cp.TGMsgID == 0 {
				cp.TGMsgID = m.mtprotoMsgGoToTG[cp.MessageID]
			}
			deleted = append(deleted, cp)
			delete(m.messages, msg.MessageID)
			// Keep mtprotoMsgGoToTG / mtprotoMsgTGToGo tombstone so tg_msg_id remains monotonic!
			continue
		}
		kept = append(kept, msg)
	}
	m.msgsByChannel[ck] = kept
	return deleted, nil
}

func (m *MemoryStore) CountMissingMTProtoMsgIDs(_ context.Context) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	missing := 0
	for msgID := range m.messages {
		if m.mtprotoMsgGoToTG[msgID] == 0 {
			missing++
		}
	}
	for storyID := range m.stories {
		if m.mtprotoMsgGoToTG[storyID] == 0 {
			missing++
		}
	}
	return missing, nil
}

func (m *MemoryStore) ReindexMissingMTProtoMsgIDs(_ context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	type reindexItem struct {
		id        string
		createdAt time.Time
		msg       *models.AuditMessage
		story     *models.UserStory
	}
	missing := make([]reindexItem, 0)
	for _, msg := range m.messages {
		if m.mtprotoMsgGoToTG[msg.MessageID] == 0 {
			missing = append(missing, reindexItem{id: msg.MessageID, createdAt: msg.CreatedAt, msg: msg})
		}
	}
	for _, st := range m.stories {
		if st != nil && m.mtprotoMsgGoToTG[st.StoryID] == 0 {
			missing = append(missing, reindexItem{id: st.StoryID, createdAt: st.CreatedAt, story: st})
		}
	}
	sort.Slice(missing, func(i, j int) bool {
		if !missing[i].createdAt.Equal(missing[j].createdAt) {
			return missing[i].createdAt.Before(missing[j].createdAt)
		}
		return missing[i].id < missing[j].id
	})
	for _, it := range missing {
		m.mtprotoNextMsgID++
		id := m.mtprotoNextMsgID
		m.mtprotoMsgGoToTG[it.id] = id
		m.mtprotoMsgTGToGo[id] = it.id
		if it.msg != nil {
			it.msg.TGMsgID = id
		}
		if it.story != nil {
			it.story.StoryIntID = id
		}
	}
	return len(missing), nil
}

func (m *MemoryStore) UpdateGroupAvatarVideo(_ context.Context, groupID, avatarURL, videoFileID string, videoStartTS float64, videoEmojiMarkup string) (*models.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	g.AvatarURL = avatarURL
	g.VideoFileID = videoFileID
	g.VideoStartTS = videoStartTS
	g.VideoEmojiMarkup = videoEmojiMarkup
	cp := *g
	cp.MemberCount = len(g.MemberUIDs)
	if len(g.MemberUIDs) > 200 {
		cp.MemberUIDs = nil
	}
	return &cp, nil
}

func (m *MemoryStore) UpsertInspectorFinding(_ context.Context, f *models.InspectorFinding) (*models.InspectorFinding, bool, error) {
	if f == nil || strings.TrimSpace(f.Fingerprint) == "" {
		return nil, false, errors.New("finding fingerprint required")
	}
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	if existingID, ok := m.inspectorByFingerprint[f.Fingerprint]; ok {
		ex := m.inspectorFindings[existingID]
		if ex != nil {
			ex.OccurrenceCount++
			ex.LastSeenAt = now
			if f.Severity != "" {
				ex.Severity = f.Severity
			}
			if f.Category != "" {
				ex.Category = f.Category
			}
			if f.Title != "" {
				ex.Title = f.Title
			}
			if f.Summary != "" {
				ex.Summary = f.Summary
			}
			if f.RootCause != "" {
				ex.RootCause = f.RootCause
			}
			if f.AffectedPlatforms != "" {
				ex.AffectedPlatforms = f.AffectedPlatforms
			}
			ex.RepairAction = f.RepairAction
			if f.SampleJSON != "" {
				ex.SampleJSON = f.SampleJSON
			}
			if ex.Status != "ignored" {
				ex.Status = "open"
				ex.ResolvedAt = nil
			}
			cp := *ex
			return &cp, false, nil
		}
	}
	m.nextInspectorFindingID++
	cp := *f
	cp.ID = m.nextInspectorFindingID
	if cp.Status == "" {
		cp.Status = "open"
	}
	if cp.OccurrenceCount <= 0 {
		cp.OccurrenceCount = 1
	}
	if strings.TrimSpace(cp.SampleJSON) == "" {
		cp.SampleJSON = "{}"
	}
	cp.FirstSeenAt = now
	cp.LastSeenAt = now
	cp.ResolvedAt = nil
	m.inspectorFindings[cp.ID] = &cp
	m.inspectorByFingerprint[cp.Fingerprint] = cp.ID
	ret := cp
	return &ret, true, nil
}

func (m *MemoryStore) ListInspectorFindings(_ context.Context, status, probeKey, severity string, limit int) ([]models.InspectorFinding, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.InspectorFinding, 0, len(m.inspectorFindings))
	for _, f := range m.inspectorFindings {
		if status != "" && status != "all" && f.Status != status {
			continue
		}
		if probeKey != "" && f.ProbeKey != probeKey {
			continue
		}
		if severity != "" && !strings.EqualFold(f.Severity, severity) {
			continue
		}
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool {
		si, sj := inspectorSeverityRank(out[i].Severity), inspectorSeverityRank(out[j].Severity)
		if si != sj {
			return si < sj
		}
		return out[i].LastSeenAt.After(out[j].LastSeenAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func inspectorSeverityRank(sev string) int {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case "P0", "CRITICAL":
		return 0
	case "P1", "ERROR", "HIGH":
		return 1
	default:
		return 2
	}
}

func (m *MemoryStore) GetInspectorFinding(_ context.Context, id int64) (*models.InspectorFinding, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	f, ok := m.inspectorFindings[id]
	if !ok || f == nil {
		return nil, ErrNotFound
	}
	cp := *f
	return &cp, nil
}

func (m *MemoryStore) ResolveInspectorFindingsByProbe(_ context.Context, probeKey string, keepFingerprints []string, newStatus string) (int, error) {
	if newStatus == "" {
		newStatus = "verified_fixed"
	}
	keep := make(map[string]struct{}, len(keepFingerprints))
	for _, fp := range keepFingerprints {
		keep[fp] = struct{}{}
	}
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	resolved := 0
	for _, f := range m.inspectorFindings {
		if f.ProbeKey != probeKey || f.Status != "open" {
			continue
		}
		if _, ok := keep[f.Fingerprint]; ok {
			continue
		}
		f.Status = newStatus
		t := now
		f.ResolvedAt = &t
		resolved++
	}
	return resolved, nil
}

func (m *MemoryStore) UpdateInspectorFindingStatus(_ context.Context, id int64, status string) (*models.InspectorFinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.inspectorFindings[id]
	if !ok || f == nil {
		return nil, ErrNotFound
	}
	f.Status = status
	if status == "resolved" || status == "verified_fixed" || status == "ignored" {
		t := time.Now().UTC()
		f.ResolvedAt = &t
	} else {
		f.ResolvedAt = nil
	}
	cp := *f
	return &cp, nil
}

func (m *MemoryStore) CreateRepairJob(_ context.Context, job *models.RepairJob) (*models.RepairJob, error) {
	if job == nil {
		return nil, errors.New("job required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextRepairJobID++
	cp := *job
	cp.ID = m.nextRepairJobID
	if cp.Status == "" {
		cp.Status = "running"
	}
	if cp.TriggeredBy == "" {
		cp.TriggeredBy = "admin"
	}
	if strings.TrimSpace(cp.PreviewJSON) == "" {
		cp.PreviewJSON = "{}"
	}
	if strings.TrimSpace(cp.ResultJSON) == "" {
		cp.ResultJSON = "{}"
	}
	if cp.StartedAt.IsZero() {
		cp.StartedAt = time.Now().UTC()
	}
	m.repairJobs = append(m.repairJobs, &cp)
	if len(m.repairJobs) > 1000 {
		m.repairJobs = m.repairJobs[len(m.repairJobs)-500:]
	}
	ret := cp
	return &ret, nil
}

func (m *MemoryStore) FinishRepairJob(_ context.Context, id int64, status, previewJSON, resultJSON, errText string) (*models.RepairJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.repairJobs {
		if j.ID == id {
			j.Status = status
			if strings.TrimSpace(previewJSON) != "" {
				j.PreviewJSON = previewJSON
			}
			if strings.TrimSpace(resultJSON) != "" {
				j.ResultJSON = resultJSON
			}
			j.ErrorText = errText
			t := time.Now().UTC()
			j.FinishedAt = &t
			cp := *j
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemoryStore) ListRepairJobs(_ context.Context, limit int) ([]models.RepairJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := len(m.repairJobs)
	if n == 0 {
		return []models.RepairJob{}, nil
	}
	out := make([]models.RepairJob, 0, min(limit, n))
	for i := n - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, *m.repairJobs[i])
	}
	return out, nil
}

func (m *MemoryStore) GetSessionConsistencyStats(_ context.Context, staleAge time.Duration) (models.SessionConsistencyStats, error) {
	if staleAge <= 0 {
		staleAge = 24 * time.Hour
	}
	cutoff := time.Now().UTC().Add(-staleAge)
	m.mu.RLock()
	defer m.mu.RUnlock()

	var stats models.SessionConsistencyStats
	validPerms := make(map[int64]struct{})
	for _, k := range m.mtprotoAuthKeys {
		if k.PermAuthKeyID != 0 {
			validPerms[k.PermAuthKeyID] = struct{}{}
		} else {
			validPerms[k.AuthKeyID] = struct{}{}
		}
		if k.UserUID != "" {
			if _, exists := m.users[k.UserUID]; !exists {
				stats.OrphanAuthKeys++
			}
		}
	}
	for _, s := range m.sessions {
		if s.RevokedAt != nil {
			continue
		}
		if s.ConfirmedAt != nil {
			stats.ConfirmedSessions++
			continue
		}
		if s.Unconfirmed && s.LastActiveAt.Before(cutoff) {
			stats.StaleUnconfirmedSessions++
		}
		if strings.HasPrefix(s.SessionID, "mt_") {
			// Check whether its backing MTProto auth key still exists
			if permID, ok := parseMTSessionPermID(s.SessionID); ok {
				if _, exists := validPerms[permID]; !exists {
					stats.GhostMTSessions++
				}
			}
		}
	}
	return stats, nil
}

func parseMTSessionPermID(sid string) (int64, bool) {
	if !strings.HasPrefix(sid, "mt_") {
		return 0, false
	}
	hexPart := strings.TrimPrefix(sid, "mt_")
	if hexPart == "" {
		return 0, false
	}
	var u uint64
	if _, err := fmt.Sscanf(hexPart, "%x", &u); err != nil {
		return 0, false
	}
	return int64(u), true
}

func (m *MemoryStore) PruneStaleUnconfirmedAndGhostSessions(_ context.Context, staleAge time.Duration, dryRun bool) (int, int, error) {
	if staleAge <= 0 {
		staleAge = 24 * time.Hour
	}
	cutoff := time.Now().UTC().Add(-staleAge)
	m.mu.Lock()
	defer m.mu.Unlock()

	validPerms := make(map[int64]struct{})
	for _, k := range m.mtprotoAuthKeys {
		if k.PermAuthKeyID != 0 {
			validPerms[k.PermAuthKeyID] = struct{}{}
		} else {
			validPerms[k.AuthKeyID] = struct{}{}
		}
	}
	staleUnconfirmed := 0
	ghostMT := 0
	toDelete := make([]string, 0)
	for sid, s := range m.sessions {
		if s.RevokedAt != nil {
			continue
		}
		// NEVER touch confirmed sessions!
		if s.ConfirmedAt != nil {
			continue
		}
		if s.Unconfirmed && s.LastActiveAt.Before(cutoff) {
			staleUnconfirmed++
			toDelete = append(toDelete, sid)
			continue
		}
		if strings.HasPrefix(sid, "mt_") {
			if permID, ok := parseMTSessionPermID(sid); ok {
				if _, exists := validPerms[permID]; !exists {
					ghostMT++
					toDelete = append(toDelete, sid)
				}
			}
		}
	}
	if !dryRun {
		for _, sid := range toDelete {
			delete(m.sessions, sid)
		}
	}
	return staleUnconfirmed, ghostMT, nil
}

func (m *MemoryStore) GetDBHealthMetrics(_ context.Context) (models.DBHealthMetrics, error) {
	cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour)
	m.mu.RLock()
	defer m.mu.RUnlock()
	oldWD := 0
	for _, r := range m.watchdogRuns {
		if r.CreatedAt.Before(cutoff) {
			oldWD++
		}
	}
	oldPts := 0
	for _, list := range m.ptsLog {
		for _, e := range list {
			if e.CreatedAt.Before(cutoff) {
				oldPts++
			}
		}
	}
	return models.DBHealthMetrics{
		Engine:          "memory",
		OpenConns:       1,
		MaxConns:        1,
		IdleConns:       0,
		OldWatchdogRuns: oldWD,
		OldPtsLogRows:   oldPts,
	}, nil
}

func (m *MemoryStore) RunSafeDBMaintenance(_ context.Context, retentionDays int, dryRun bool) (int, int, bool, error) {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	cutoff := time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	m.mu.Lock()
	defer m.mu.Unlock()

	oldWD := 0
	keptWD := make([]*models.WatchdogRun, 0, len(m.watchdogRuns))
	for _, r := range m.watchdogRuns {
		if r.CreatedAt.Before(cutoff) {
			oldWD++
			continue
		}
		keptWD = append(keptWD, r)
	}
	if !dryRun {
		m.watchdogRuns = keptWD
	}

	oldPts := 0
	for sk, list := range m.ptsLog {
		kept := make([]models.MTProtoPtsLogEntry, 0, len(list))
		for _, e := range list {
			if e.CreatedAt.Before(cutoff) {
				oldPts++
				continue
			}
			kept = append(kept, e)
		}
		if len(kept) > 2000 {
			oldPts += len(kept) - 2000
			kept = kept[len(kept)-2000:]
		}
		if !dryRun {
			m.ptsLog[sk] = kept
		}
	}
	return oldWD, oldPts, !dryRun, nil
}

func (m *MemoryStore) ListRecentMediaFiles(_ context.Context, limit int) ([]models.MediaFile, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]models.MediaFile, 0, len(m.mediaFiles))
	for _, mf := range m.mediaFiles {
		out = append(out, *mf)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ============================================================================
// PostgresStore v4.6 (Round 10) Implementations
// ============================================================================

func (s *PostgresStore) GetMTProtoPtsState(ctx context.Context, scopeKey string) (int64, error) {
	var pts int64
	err := s.pool.QueryRow(ctx, `SELECT pts FROM mtproto_pts_state WHERE scope_key = $1`, scopeKey).Scan(&pts)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return pts, err
}

func (s *PostgresStore) AdvanceMTProtoPts(ctx context.Context, scopeKey string, delta int, baseline int64, entry *models.MTProtoPtsLogEntry) (int64, error) {
	if delta < 0 {
		delta = 0
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var next int64
	err = tx.QueryRow(ctx, `
		INSERT INTO mtproto_pts_state (scope_key, pts, updated_at)
		VALUES ($1, GREATEST($2::bigint, 0) + $3::bigint, NOW())
		ON CONFLICT (scope_key) DO UPDATE
		SET pts = GREATEST(mtproto_pts_state.pts, $2::bigint) + $3::bigint,
		    updated_at = NOW()
		RETURNING pts
	`, scopeKey, baseline, delta).Scan(&next)
	if err != nil {
		return 0, err
	}

	if entry != nil {
		ptsCount := entry.PtsCount
		if ptsCount <= 0 {
			if delta > 0 {
				ptsCount = delta
			} else {
				ptsCount = 1
			}
		}
		payload := strings.TrimSpace(entry.PayloadJSON)
		if payload == "" {
			payload = "{}"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO mtproto_pts_log (scope_key, pts, pts_count, kind, channel_id, channel_type, message_id, tg_msg_id, payload_json)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb)
		`, scopeKey, next, ptsCount, entry.Kind, entry.ChannelID, int(entry.ChannelType), entry.MessageID, entry.TGMsgID, payload); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return next, nil
}

func (s *PostgresStore) ListMTProtoPtsLog(ctx context.Context, scopeKey string, afterPts int64, limit int) ([]models.MTProtoPtsLogEntry, error) {
	if limit <= 0 {
		limit = 200
	} else if limit > 2000 {
		limit = 2000
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, scope_key, pts, pts_count, kind, channel_id, channel_type, message_id, tg_msg_id, payload_json::text, created_at
		FROM mtproto_pts_log
		WHERE scope_key = $1 AND pts > $2
		ORDER BY pts ASC, id ASC
		LIMIT $3
	`, scopeKey, afterPts, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.MTProtoPtsLogEntry, 0)
	for rows.Next() {
		var e models.MTProtoPtsLogEntry
		var chType int
		if err := rows.Scan(&e.ID, &e.ScopeKey, &e.Pts, &e.PtsCount, &e.Kind, &e.ChannelID, &chType, &e.MessageID, &e.TGMsgID, &e.PayloadJSON, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.ChannelType = uint8(chType)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *PostgresStore) PruneMTProtoPtsLog(ctx context.Context, keepPerScope int, maxAge time.Duration) (int, error) {
	if keepPerScope <= 0 {
		keepPerScope = 2000
	}
	removed := 0
	if maxAge > 0 {
		cutoff := time.Now().UTC().Add(-maxAge)
		tag, err := s.pool.Exec(ctx, `DELETE FROM mtproto_pts_log WHERE created_at < $1`, cutoff)
		if err != nil {
			return 0, err
		}
		removed += int(tag.RowsAffected())
	}
	tag, err := s.pool.Exec(ctx, `
		WITH ranked AS (
			SELECT id, ROW_NUMBER() OVER (PARTITION BY scope_key ORDER BY pts DESC, id DESC) AS rn
			FROM mtproto_pts_log
		)
		DELETE FROM mtproto_pts_log WHERE id IN (SELECT id FROM ranked WHERE rn > $1)
	`, keepPerScope)
	if err != nil {
		return removed, err
	}
	removed += int(tag.RowsAffected())
	return removed, nil
}

func (s *PostgresStore) ListChannelMessagesByTGID(ctx context.Context, q models.TGHistoryQuery) ([]models.AuditMessage, int, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 40
	} else if limit > 200 {
		limit = 200
	}
	addOffset := q.AddOffset
	if addOffset < -200 {
		addOffset = -200
	} else if addOffset > 1000 {
		addOffset = 1000
	}

	filterSet := buildTopicFilterSet(q.TopicID, q.TopicAliases)
	hasTopicFilter := len(filterSet) > 0 || q.IncludeUntagged

	buildBaseWhere := func(startIdx int) (string, []any, int) {
		conds := []string{fmt.Sprintf("m.channel_id = $%d", startIdx), fmt.Sprintf("m.channel_type = $%d", startIdx+1)}
		args := []any{q.ChannelID, int(q.ChannelType)}
		idx := startIdx + 2
		conds = append(conds, "(m.expires_at IS NULL OR m.expires_at > NOW())")
		if q.ExcludeRecalled {
			conds = append(conds, "m.is_recalled = FALSE")
		}
		if q.ViewerUID != "" {
			vParam := fmt.Sprintf("$%d", idx)
			conds = append(conds,
				fmt.Sprintf("NOT EXISTS (SELECT 1 FROM user_hidden_messages uh WHERE uh.user_uid = %s AND uh.channel_id = $%d AND uh.message_id = m.message_id)", vParam, startIdx),
				sqlClearWatermarkOrScreenshot(fmt.Sprintf("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = %s AND cw.channel_id = $%d), to_timestamp(0))", vParam, startIdx), vParam),
				sqlPreHistoryVisibleCond(vParam),
			)
			args = append(args, q.ViewerUID)
			idx++
		}
		if hasTopicFilter {
			if len(filterSet) > 0 && q.IncludeUntagged {
				conds = append(conds, fmt.Sprintf("(m.topic_id = '' OR m.topic_id = ANY($%d))", idx))
				args = append(args, filterSet)
				idx++
			} else if len(filterSet) > 0 {
				conds = append(conds, fmt.Sprintf("m.topic_id = ANY($%d)", idx))
				args = append(args, filterSet)
				idx++
			} else if q.IncludeUntagged {
				conds = append(conds, "m.topic_id = ''")
			}
		}
		return strings.Join(conds, " AND "), args, idx
	}

	baseWhere, baseArgs, nextIdx := buildBaseWhere(1)
	var totalCount int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM message_audit_logs m
		JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		WHERE `+baseWhere, baseArgs...).Scan(&totalCount); err != nil {
		return nil, 0, err
	}
	if totalCount == 0 {
		return []models.AuditMessage{}, 0, nil
	}

	// Append MinID / MaxID predicates
	where := baseWhere
	args := append([]any(nil), baseArgs...)
	idx := nextIdx
	if q.MinID > 0 {
		where += fmt.Sprintf(" AND mi.tg_msg_id > $%d", idx)
		args = append(args, q.MinID)
		idx++
	}
	if q.MaxID > 0 {
		where += fmt.Sprintf(" AND mi.tg_msg_id < $%d", idx)
		args = append(args, q.MaxID)
		idx++
	}

	selectCols := `
		SELECT m.message_id, m.channel_id, m.channel_type, m.topic_id, m.from_uid, m.msg_type, m.payload_json,
		       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
		       m.views_count, m.comment_count, m.link_preview_json, m.created_at, mi.tg_msg_id
		FROM message_audit_logs m
		JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
	`
	scanRows := func(rows pgx.Rows) ([]models.AuditMessage, error) {
		defer rows.Close()
		out := make([]models.AuditMessage, 0)
		for rows.Next() {
			var m models.AuditMessage
			if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
				&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
				&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.CreatedAt, &m.TGMsgID); err != nil {
				return nil, err
			}
			out = append(out, m)
		}
		return out, rows.Err()
	}

	// Negative AddOffset around an anchor (OffsetID or OffsetDate): exact two-sided indexed query
	if addOffset < 0 && (q.OffsetID > 0 || q.OffsetDate > 0) {
		negCount := -addOffset
		var newerCond, olderCond string
		var anchorArg any
		if q.OffsetID > 0 {
			newerCond = fmt.Sprintf(" AND mi.tg_msg_id >= $%d", idx)
			olderCond = fmt.Sprintf(" AND mi.tg_msg_id < $%d", idx)
			anchorArg = q.OffsetID
		} else {
			anchorTS := time.Unix(int64(q.OffsetDate), 0)
			newerCond = fmt.Sprintf(" AND m.created_at >= $%d", idx)
			olderCond = fmt.Sprintf(" AND m.created_at < $%d", idx)
			anchorArg = anchorTS
		}

		// 1. Fetch up to negCount messages >= anchor (closest to anchor: ORDER BY tg_msg_id ASC), then reverse to DESC
		newerArgs := append(append([]any(nil), args...), anchorArg, negCount)
		rows, err := s.pool.Query(ctx, selectCols+" WHERE "+where+newerCond+fmt.Sprintf(" ORDER BY mi.tg_msg_id ASC LIMIT $%d", idx+1), newerArgs...)
		if err != nil {
			return nil, 0, err
		}
		newerAsc, err := scanRows(rows)
		if err != nil {
			return nil, 0, err
		}
		// Reverse to DESC
		for i, j := 0, len(newerAsc)-1; i < j; i, j = i+1, j-1 {
			newerAsc[i], newerAsc[j] = newerAsc[j], newerAsc[i]
		}
		newerDesc := newerAsc

		// 2. Fetch older messages (< anchor) if limit + addOffset > 0
		needOlder := limit + addOffset
		var olderDesc []models.AuditMessage
		if needOlder > 0 {
			olderArgs := append(append([]any(nil), args...), anchorArg, needOlder)
			rows2, err := s.pool.Query(ctx, selectCols+" WHERE "+where+olderCond+fmt.Sprintf(" ORDER BY mi.tg_msg_id DESC LIMIT $%d", idx+1), olderArgs...)
			if err != nil {
				return nil, 0, err
			}
			olderDesc, err = scanRows(rows2)
			if err != nil {
				return nil, 0, err
			}
		}

		combined := append(newerDesc, olderDesc...)
		rawEnd := len(newerDesc) + addOffset + limit
		if rawEnd < 0 {
			rawEnd = 0
		}
		if rawEnd > len(combined) {
			rawEnd = len(combined)
		}
		return combined[:rawEnd], totalCount, nil
	}

	// Standard forward/backward query (AddOffset >= 0, or no anchor)
	posOffset := addOffset
	if posOffset < 0 {
		// Anchor is index 0, so rawStart = addOffset < 0 -> clamped to 0, rawEnd = limit + addOffset
		limit = limit + addOffset
		posOffset = 0
		if limit <= 0 {
			return []models.AuditMessage{}, totalCount, nil
		}
	}
	if q.OffsetID > 0 {
		where += fmt.Sprintf(" AND mi.tg_msg_id < $%d", idx)
		args = append(args, q.OffsetID)
		idx++
	} else if q.OffsetDate > 0 {
		where += fmt.Sprintf(" AND m.created_at < $%d", idx)
		args = append(args, time.Unix(int64(q.OffsetDate), 0))
		idx++
	}
	args = append(args, limit, posOffset)
	rows, err := s.pool.Query(ctx, selectCols+" WHERE "+where+fmt.Sprintf(" ORDER BY mi.tg_msg_id DESC LIMIT $%d OFFSET $%d", idx, idx+1), args...)
	if err != nil {
		return nil, 0, err
	}
	out, err := scanRows(rows)
	if err != nil {
		return nil, 0, err
	}
	return out, totalCount, nil
}

func (s *PostgresStore) ListChannelMessagesByTopicKeyset(ctx context.Context, channelID string, channelType uint8, topicID string, aliases []string, includeUntagged bool, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error) {
	return s.ListChannelMessagesByTopicKeysetForViewer(ctx, "", channelID, channelType, topicID, aliases, includeUntagged, beforeTS, afterTS, limit)
}

func (s *PostgresStore) ListChannelMessagesByTopicKeysetForViewer(ctx context.Context, viewerUID, channelID string, channelType uint8, topicID string, aliases []string, includeUntagged bool, beforeTS, afterTS *time.Time, limit int) ([]models.AuditMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	filterSet := buildTopicFilterSet(topicID, aliases)
	conds := []string{
		"m.channel_id = $1",
		"m.channel_type = $2",
		"(m.expires_at IS NULL OR m.expires_at > NOW())",
	}
	args := []any{channelID, int(channelType)}
	idx := 3
	if viewerUID != "" {
		vParam := fmt.Sprintf("$%d", idx)
		conds = append(conds,
			fmt.Sprintf("NOT EXISTS (SELECT 1 FROM user_hidden_messages uh WHERE uh.user_uid = %s AND uh.channel_id = $1 AND uh.message_id = m.message_id)", vParam),
			sqlClearWatermarkOrScreenshot(fmt.Sprintf("m.created_at > COALESCE((SELECT cw.cleared_before FROM user_channel_clear_watermarks cw WHERE cw.user_uid = %s AND cw.channel_id = $1), to_timestamp(0))", vParam), vParam),
			sqlPreHistoryVisibleCond(vParam),
		)
		args = append(args, viewerUID)
		idx++
	}
	if len(filterSet) > 0 && includeUntagged {
		conds = append(conds, fmt.Sprintf("(m.topic_id = '' OR m.topic_id = ANY($%d))", idx))
		args = append(args, filterSet)
		idx++
	} else if len(filterSet) > 0 {
		conds = append(conds, fmt.Sprintf("m.topic_id = ANY($%d)", idx))
		args = append(args, filterSet)
		idx++
	} else if includeUntagged {
		conds = append(conds, "m.topic_id = ''")
	}

	var (
		query string
	)
	if beforeTS != nil {
		conds = append(conds, fmt.Sprintf("m.created_at < $%d", idx))
		args = append(args, *beforeTS)
		idx++
		args = append(args, limit)
		query = fmt.Sprintf(`
			SELECT sub.message_id, sub.channel_id, sub.channel_type, sub.topic_id, sub.from_uid, sub.msg_type, sub.payload_json,
			       sub.is_edited, sub.edit_history_json, sub.is_recalled, sub.recalled_by, sub.recalled_at, sub.expires_at,
			       sub.views_count, sub.comment_count, sub.link_preview_json, sub.created_at, COALESCE(mi.tg_msg_id, 0)
			FROM (
				SELECT m.message_id, m.channel_id, m.channel_type, m.topic_id, m.from_uid, m.msg_type, m.payload_json,
				       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
				       m.views_count, m.comment_count, m.link_preview_json, m.created_at
				FROM message_audit_logs m
				WHERE %s
				ORDER BY m.created_at DESC, m.message_id DESC
				LIMIT $%d
			) sub
			LEFT JOIN mtproto_msg_ids mi ON mi.message_id = sub.message_id
			ORDER BY sub.created_at ASC, sub.message_id ASC
		`, strings.Join(conds, " AND "), idx)
	} else if afterTS != nil {
		conds = append(conds, fmt.Sprintf("m.created_at > $%d", idx))
		args = append(args, *afterTS)
		idx++
		args = append(args, limit)
		query = fmt.Sprintf(`
			SELECT m.message_id, m.channel_id, m.channel_type, m.topic_id, m.from_uid, m.msg_type, m.payload_json,
			       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
			       m.views_count, m.comment_count, m.link_preview_json, m.created_at, COALESCE(mi.tg_msg_id, 0)
			FROM message_audit_logs m
			LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
			WHERE %s
			ORDER BY m.created_at ASC, m.message_id ASC
			LIMIT $%d
		`, strings.Join(conds, " AND "), idx)
	} else {
		args = append(args, limit)
		query = fmt.Sprintf(`
			SELECT sub.message_id, sub.channel_id, sub.channel_type, sub.topic_id, sub.from_uid, sub.msg_type, sub.payload_json,
			       sub.is_edited, sub.edit_history_json, sub.is_recalled, sub.recalled_by, sub.recalled_at, sub.expires_at,
			       sub.views_count, sub.comment_count, sub.link_preview_json, sub.created_at, COALESCE(mi.tg_msg_id, 0)
			FROM (
				SELECT m.message_id, m.channel_id, m.channel_type, m.topic_id, m.from_uid, m.msg_type, m.payload_json,
				       m.is_edited, m.edit_history_json, m.is_recalled, m.recalled_by, m.recalled_at, m.expires_at,
				       m.views_count, m.comment_count, m.link_preview_json, m.created_at
				FROM message_audit_logs m
				WHERE %s
				ORDER BY m.created_at DESC, m.message_id DESC
				LIMIT $%d
			) sub
			LEFT JOIN mtproto_msg_ids mi ON mi.message_id = sub.message_id
			ORDER BY sub.created_at ASC, sub.message_id ASC
		`, strings.Join(conds, " AND "), idx)
	}

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0, limit)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.CreatedAt, &m.TGMsgID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) DeleteForumTopicHistory(ctx context.Context, groupID, topicID string, aliases []string) ([]models.AuditMessage, error) {
	filterSet := buildTopicFilterSet(topicID, aliases)
	if len(filterSet) == 0 {
		return []models.AuditMessage{}, nil
	}
	// Delete messages from message_audit_logs while intentionally preserving mtproto_msg_ids tombstones
	rows, err := s.pool.Query(ctx, `
		WITH deleted AS (
			DELETE FROM message_audit_logs
			WHERE channel_id = $1 AND channel_type = $2 AND topic_id = ANY($3)
			RETURNING message_id, channel_id, channel_type, topic_id, from_uid, msg_type, payload_json,
			          is_edited, edit_history_json, is_recalled, recalled_by, recalled_at, expires_at,
			          views_count, comment_count, link_preview_json, created_at
		)
		SELECT d.message_id, d.channel_id, d.channel_type, d.topic_id, d.from_uid, d.msg_type, d.payload_json,
		       d.is_edited, d.edit_history_json, d.is_recalled, d.recalled_by, d.recalled_at, d.expires_at,
		       d.views_count, d.comment_count, d.link_preview_json, d.created_at, COALESCE(mi.tg_msg_id, 0)
		FROM deleted d
		LEFT JOIN mtproto_msg_ids mi ON mi.message_id = d.message_id
	`, groupID, int(models.ChannelTypeGroup), filterSet)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.AuditMessage, 0)
	for rows.Next() {
		var m models.AuditMessage
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.ChannelType, &m.TopicID, &m.FromUID, &m.MsgType, &m.PayloadJSON,
			&m.IsEdited, &m.EditHistoryJSON, &m.IsRecalled, &m.RecalledBy, &m.RecalledAt, &m.ExpiresAt,
			&m.ViewsCount, &m.CommentCount, &m.LinkPreviewJSON, &m.CreatedAt, &m.TGMsgID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *PostgresStore) CountMissingMTProtoMsgIDs(ctx context.Context) (int, error) {
	var msgCnt, storyCnt int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM message_audit_logs m
		LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		WHERE mi.message_id IS NULL
	`).Scan(&msgCnt); err != nil {
		return 0, err
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM user_stories st
		LEFT JOIN mtproto_msg_ids mi ON mi.message_id = st.story_id
		WHERE mi.message_id IS NULL
	`).Scan(&storyCnt); err != nil {
		return msgCnt, err
	}
	return msgCnt + storyCnt, nil
}

func (s *PostgresStore) ReindexMissingMTProtoMsgIDs(ctx context.Context) (int, error) {
	tagMsg, err := s.pool.Exec(ctx, `
		INSERT INTO mtproto_msg_ids (message_id)
		SELECT m.message_id
		FROM message_audit_logs m
		LEFT JOIN mtproto_msg_ids mi ON mi.message_id = m.message_id
		WHERE mi.message_id IS NULL
		ORDER BY m.created_at ASC, m.message_id ASC
		ON CONFLICT (message_id) DO NOTHING
	`)
	if err != nil {
		return 0, err
	}
	tagStory, err := s.pool.Exec(ctx, `
		INSERT INTO mtproto_msg_ids (message_id)
		SELECT st.story_id
		FROM user_stories st
		LEFT JOIN mtproto_msg_ids mi ON mi.message_id = st.story_id
		WHERE mi.message_id IS NULL
		ORDER BY st.created_at ASC, st.story_id ASC
		ON CONFLICT (message_id) DO NOTHING
	`)
	if err != nil {
		return int(tagMsg.RowsAffected()), err
	}
	return int(tagMsg.RowsAffected() + tagStory.RowsAffected()), nil
}

func (s *PostgresStore) UpdateGroupAvatarVideo(ctx context.Context, groupID, avatarURL, videoFileID string, videoStartTS float64, videoEmojiMarkup string) (*models.Group, error) {
	var markupArg any
	if strings.TrimSpace(videoEmojiMarkup) != "" {
		markupArg = videoEmojiMarkup
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE groups
		SET avatar_url = $2,
		    video_file_id = $3,
		    video_start_ts = $4,
		    video_emoji_markup = $5::jsonb
		WHERE group_id = $1
	`, groupID, avatarURL, videoFileID, videoStartTS, markupArg)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.GetGroup(ctx, groupID)
}

func (s *PostgresStore) UpsertInspectorFinding(ctx context.Context, f *models.InspectorFinding) (*models.InspectorFinding, bool, error) {
	if f == nil || strings.TrimSpace(f.Fingerprint) == "" {
		return nil, false, errors.New("finding fingerprint required")
	}
	sample := strings.TrimSpace(f.SampleJSON)
	if sample == "" || !json.Valid([]byte(sample)) {
		sample = "{}"
	}
	var out models.InspectorFinding
	var isInserted bool
	err := s.pool.QueryRow(ctx, `
		INSERT INTO inspector_findings (
			fingerprint, probe_key, severity, category, title, summary,
			root_cause, affected_platforms, repair_action, status, occurrence_count, sample_json
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'open', 1, $10::jsonb)
		ON CONFLICT (fingerprint) DO UPDATE SET
			severity = EXCLUDED.severity,
			category = EXCLUDED.category,
			title = EXCLUDED.title,
			summary = EXCLUDED.summary,
			root_cause = CASE WHEN EXCLUDED.root_cause <> '' THEN EXCLUDED.root_cause ELSE inspector_findings.root_cause END,
			affected_platforms = CASE WHEN EXCLUDED.affected_platforms <> '' THEN EXCLUDED.affected_platforms ELSE inspector_findings.affected_platforms END,
			repair_action = EXCLUDED.repair_action,
			sample_json = EXCLUDED.sample_json,
			occurrence_count = inspector_findings.occurrence_count + 1,
			last_seen_at = NOW(),
			status = CASE WHEN inspector_findings.status = 'ignored' THEN 'ignored' ELSE 'open' END,
			resolved_at = CASE WHEN inspector_findings.status = 'ignored' THEN inspector_findings.resolved_at ELSE NULL END
		RETURNING id, fingerprint, probe_key, severity, category, title, summary,
		          root_cause, affected_platforms, repair_action, status, occurrence_count,
		          sample_json::text, first_seen_at, last_seen_at, resolved_at, (xmax = 0)
	`, f.Fingerprint, f.ProbeKey, f.Severity, f.Category, f.Title, f.Summary,
		f.RootCause, f.AffectedPlatforms, f.RepairAction, sample).Scan(
		&out.ID, &out.Fingerprint, &out.ProbeKey, &out.Severity, &out.Category, &out.Title, &out.Summary,
		&out.RootCause, &out.AffectedPlatforms, &out.RepairAction, &out.Status, &out.OccurrenceCount,
		&out.SampleJSON, &out.FirstSeenAt, &out.LastSeenAt, &out.ResolvedAt, &isInserted,
	)
	if err != nil {
		return nil, false, err
	}
	return &out, isInserted, nil
}

func (s *PostgresStore) ListInspectorFindings(ctx context.Context, status, probeKey, severity string, limit int) ([]models.InspectorFinding, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	conds := []string{"1=1"}
	args := []any{}
	idx := 1
	if status != "" && status != "all" {
		conds = append(conds, fmt.Sprintf("status = $%d", idx))
		args = append(args, status)
		idx++
	}
	if probeKey != "" {
		conds = append(conds, fmt.Sprintf("probe_key = $%d", idx))
		args = append(args, probeKey)
		idx++
	}
	if severity != "" {
		conds = append(conds, fmt.Sprintf("UPPER(severity) = UPPER($%d)", idx))
		args = append(args, severity)
		idx++
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT id, fingerprint, probe_key, severity, category, title, summary,
		       root_cause, affected_platforms, repair_action, status, occurrence_count,
		       sample_json::text, first_seen_at, last_seen_at, resolved_at
		FROM inspector_findings
		WHERE %s
		ORDER BY
			CASE UPPER(severity) WHEN 'P0' THEN 0 WHEN 'P1' THEN 1 ELSE 2 END ASC,
			last_seen_at DESC
		LIMIT $%d
	`, strings.Join(conds, " AND "), idx), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.InspectorFinding, 0)
	for rows.Next() {
		var f models.InspectorFinding
		if err := rows.Scan(&f.ID, &f.Fingerprint, &f.ProbeKey, &f.Severity, &f.Category, &f.Title, &f.Summary,
			&f.RootCause, &f.AffectedPlatforms, &f.RepairAction, &f.Status, &f.OccurrenceCount,
			&f.SampleJSON, &f.FirstSeenAt, &f.LastSeenAt, &f.ResolvedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetInspectorFinding(ctx context.Context, id int64) (*models.InspectorFinding, error) {
	var f models.InspectorFinding
	err := s.pool.QueryRow(ctx, `
		SELECT id, fingerprint, probe_key, severity, category, title, summary,
		       root_cause, affected_platforms, repair_action, status, occurrence_count,
		       sample_json::text, first_seen_at, last_seen_at, resolved_at
		FROM inspector_findings WHERE id = $1
	`, id).Scan(&f.ID, &f.Fingerprint, &f.ProbeKey, &f.Severity, &f.Category, &f.Title, &f.Summary,
		&f.RootCause, &f.AffectedPlatforms, &f.RepairAction, &f.Status, &f.OccurrenceCount,
		&f.SampleJSON, &f.FirstSeenAt, &f.LastSeenAt, &f.ResolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &f, err
}

func (s *PostgresStore) ResolveInspectorFindingsByProbe(ctx context.Context, probeKey string, keepFingerprints []string, newStatus string) (int, error) {
	if newStatus == "" {
		newStatus = "verified_fixed"
	}
	var (
		tag interface{ RowsAffected() int64 }
		err error
	)
	if len(keepFingerprints) == 0 {
		tag, err = s.pool.Exec(ctx, `
			UPDATE inspector_findings
			SET status = $2, resolved_at = NOW()
			WHERE probe_key = $1 AND status = 'open'
		`, probeKey, newStatus)
	} else {
		tag, err = s.pool.Exec(ctx, `
			UPDATE inspector_findings
			SET status = $2, resolved_at = NOW()
			WHERE probe_key = $1 AND status = 'open' AND NOT (fingerprint = ANY($3))
		`, probeKey, newStatus, keepFingerprints)
	}
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (s *PostgresStore) UpdateInspectorFindingStatus(ctx context.Context, id int64, status string) (*models.InspectorFinding, error) {
	var f models.InspectorFinding
	err := s.pool.QueryRow(ctx, `
		UPDATE inspector_findings
		SET status = $2,
		    resolved_at = CASE WHEN $2 IN ('resolved','verified_fixed','ignored') THEN NOW() ELSE NULL END
		WHERE id = $1
		RETURNING id, fingerprint, probe_key, severity, category, title, summary,
		          root_cause, affected_platforms, repair_action, status, occurrence_count,
		          sample_json::text, first_seen_at, last_seen_at, resolved_at
	`, id, status).Scan(&f.ID, &f.Fingerprint, &f.ProbeKey, &f.Severity, &f.Category, &f.Title, &f.Summary,
		&f.RootCause, &f.AffectedPlatforms, &f.RepairAction, &f.Status, &f.OccurrenceCount,
		&f.SampleJSON, &f.FirstSeenAt, &f.LastSeenAt, &f.ResolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &f, err
}

func (s *PostgresStore) CreateRepairJob(ctx context.Context, job *models.RepairJob) (*models.RepairJob, error) {
	if job == nil {
		return nil, errors.New("job required")
	}
	status := job.Status
	if status == "" {
		status = "running"
	}
	triggeredBy := job.TriggeredBy
	if triggeredBy == "" {
		triggeredBy = "admin"
	}
	preview := strings.TrimSpace(job.PreviewJSON)
	if preview == "" || !json.Valid([]byte(preview)) {
		preview = "{}"
	}
	result := strings.TrimSpace(job.ResultJSON)
	if result == "" || !json.Valid([]byte(result)) {
		result = "{}"
	}
	var out models.RepairJob
	err := s.pool.QueryRow(ctx, `
		INSERT INTO repair_jobs (action_key, dry_run, triggered_by, status, finding_ids, preview_json, result_json, error_text)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8)
		RETURNING id, action_key, dry_run, triggered_by, status, finding_ids, preview_json::text, result_json::text, error_text, started_at, finished_at
	`, job.ActionKey, job.DryRun, triggeredBy, status, job.FindingIDs, preview, result, job.ErrorText).Scan(
		&out.ID, &out.ActionKey, &out.DryRun, &out.TriggeredBy, &out.Status, &out.FindingIDs,
		&out.PreviewJSON, &out.ResultJSON, &out.ErrorText, &out.StartedAt, &out.FinishedAt,
	)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PostgresStore) FinishRepairJob(ctx context.Context, id int64, status, previewJSON, resultJSON, errText string) (*models.RepairJob, error) {
	preview := strings.TrimSpace(previewJSON)
	if preview == "" || !json.Valid([]byte(preview)) {
		preview = "{}"
	}
	result := strings.TrimSpace(resultJSON)
	if result == "" || !json.Valid([]byte(result)) {
		result = "{}"
	}
	var out models.RepairJob
	err := s.pool.QueryRow(ctx, `
		UPDATE repair_jobs
		SET status = $2,
		    preview_json = $3::jsonb,
		    result_json = $4::jsonb,
		    error_text = $5,
		    finished_at = NOW()
		WHERE id = $1
		RETURNING id, action_key, dry_run, triggered_by, status, finding_ids, preview_json::text, result_json::text, error_text, started_at, finished_at
	`, id, status, preview, result, errText).Scan(
		&out.ID, &out.ActionKey, &out.DryRun, &out.TriggeredBy, &out.Status, &out.FindingIDs,
		&out.PreviewJSON, &out.ResultJSON, &out.ErrorText, &out.StartedAt, &out.FinishedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &out, err
}

func (s *PostgresStore) ListRepairJobs(ctx context.Context, limit int) ([]models.RepairJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, action_key, dry_run, triggered_by, status, finding_ids, preview_json::text, result_json::text, error_text, started_at, finished_at
		FROM repair_jobs
		ORDER BY started_at DESC, id DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.RepairJob, 0)
	for rows.Next() {
		var j models.RepairJob
		if err := rows.Scan(&j.ID, &j.ActionKey, &j.DryRun, &j.TriggeredBy, &j.Status, &j.FindingIDs,
			&j.PreviewJSON, &j.ResultJSON, &j.ErrorText, &j.StartedAt, &j.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetSessionConsistencyStats(ctx context.Context, staleAge time.Duration) (models.SessionConsistencyStats, error) {
	if staleAge <= 0 {
		staleAge = 24 * time.Hour
	}
	cutoff := time.Now().UTC().Add(-staleAge)
	var stats models.SessionConsistencyStats
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM user_sessions WHERE revoked_at IS NULL AND confirmed_at IS NOT NULL`).Scan(&stats.ConfirmedSessions)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM user_sessions WHERE revoked_at IS NULL AND confirmed_at IS NULL AND unconfirmed = TRUE AND last_active_at < $1`, cutoff).Scan(&stats.StaleUnconfirmedSessions)
	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM mtproto_auth_keys k
		LEFT JOIN users u ON u.uid = k.user_uid
		WHERE k.user_uid <> '' AND u.uid IS NULL
	`).Scan(&stats.OrphanAuthKeys)

	// Detect ghost mt_ sessions whose backing auth key no longer exists (excluding revoked & confirmed sessions)
	rows, err := s.pool.Query(ctx, `SELECT session_id FROM user_sessions WHERE revoked_at IS NULL AND confirmed_at IS NULL AND session_id LIKE 'mt_%'`)
	if err == nil {
		sessionIDs := make([]string, 0)
		for rows.Next() {
			var sid string
			if rows.Scan(&sid) == nil {
				sessionIDs = append(sessionIDs, sid)
			}
		}
		rows.Close()
		if len(sessionIDs) > 0 {
			validPerms := make(map[int64]struct{})
			kRows, kErr := s.pool.Query(ctx, `SELECT auth_key_id, perm_auth_key_id FROM mtproto_auth_keys`)
			if kErr == nil {
				for kRows.Next() {
					var ak, pk int64
					if kRows.Scan(&ak, &pk) == nil {
						if pk != 0 {
							validPerms[pk] = struct{}{}
						} else {
							validPerms[ak] = struct{}{}
						}
					}
				}
				kRows.Close()
			}
			for _, sid := range sessionIDs {
				if permID, ok := parseMTSessionPermID(sid); ok {
					if _, exists := validPerms[permID]; !exists {
						stats.GhostMTSessions++
					}
				}
			}
		}
	}
	return stats, nil
}

func (s *PostgresStore) PruneStaleUnconfirmedAndGhostSessions(ctx context.Context, staleAge time.Duration, dryRun bool) (int, int, error) {
	if staleAge <= 0 {
		staleAge = 24 * time.Hour
	}
	cutoff := time.Now().UTC().Add(-staleAge)
	var staleCount int
	if dryRun {
		if err := s.pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM user_sessions
			WHERE revoked_at IS NULL AND confirmed_at IS NULL AND unconfirmed = TRUE AND last_active_at < $1
		`, cutoff).Scan(&staleCount); err != nil {
			return 0, 0, err
		}
	} else {
		tag, err := s.pool.Exec(ctx, `
			DELETE FROM user_sessions
			WHERE revoked_at IS NULL AND confirmed_at IS NULL AND unconfirmed = TRUE AND last_active_at < $1
		`, cutoff)
		if err != nil {
			return 0, 0, err
		}
		staleCount = int(tag.RowsAffected())
	}

	// Ghost mt_ sessions (strictly active/unrevoked & confirmed_at IS NULL)
	validPerms := make(map[int64]struct{})
	kRows, err := s.pool.Query(ctx, `SELECT auth_key_id, perm_auth_key_id FROM mtproto_auth_keys`)
	if err != nil {
		return staleCount, 0, err
	}
	for kRows.Next() {
		var ak, pk int64
		if kRows.Scan(&ak, &pk) == nil {
			if pk != 0 {
				validPerms[pk] = struct{}{}
			} else {
				validPerms[ak] = struct{}{}
			}
		}
	}
	kRows.Close()

	sRows, err := s.pool.Query(ctx, `SELECT session_id FROM user_sessions WHERE revoked_at IS NULL AND confirmed_at IS NULL AND session_id LIKE 'mt_%'`)
	if err != nil {
		return staleCount, 0, err
	}
	ghostIDs := make([]string, 0)
	for sRows.Next() {
		var sid string
		if sRows.Scan(&sid) == nil {
			if permID, ok := parseMTSessionPermID(sid); ok {
				if _, exists := validPerms[permID]; !exists {
					ghostIDs = append(ghostIDs, sid)
				}
			}
		}
	}
	sRows.Close()

	if !dryRun && len(ghostIDs) > 0 {
		_, err := s.pool.Exec(ctx, `DELETE FROM user_sessions WHERE revoked_at IS NULL AND confirmed_at IS NULL AND session_id = ANY($1)`, ghostIDs)
		if err != nil {
			return staleCount, 0, err
		}
	}
	return staleCount, len(ghostIDs), nil
}

func (s *PostgresStore) GetDBHealthMetrics(ctx context.Context) (models.DBHealthMetrics, error) {
	st := s.pool.Stat()
	metrics := models.DBHealthMetrics{
		Engine:    "postgres",
		OpenConns: int(st.TotalConns()),
		MaxConns:  int(st.MaxConns()),
		IdleConns: int(st.IdleConns()),
	}
	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM pg_stat_activity
		WHERE datname = current_database()
		  AND state = 'active'
		  AND NOW() - query_start > INTERVAL '5 seconds'
		  AND pid <> pg_backend_pid()
	`).Scan(&metrics.SlowQueryCount)

	var tbl string
	var ratio float64
	if err := s.pool.QueryRow(ctx, `
		SELECT relname,
		       CASE WHEN (n_live_tup + n_dead_tup) > 1000
		            THEN n_dead_tup::float8 / (n_live_tup + n_dead_tup)::float8
		            ELSE 0 END AS dead_ratio
		FROM pg_stat_user_tables
		ORDER BY dead_ratio DESC
		LIMIT 1
	`).Scan(&tbl, &ratio); err == nil {
		metrics.DeadTuplesTable = tbl
		metrics.MaxDeadTupleRatio = ratio
	}

	cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM watchdog_runs WHERE created_at < $1`, cutoff).Scan(&metrics.OldWatchdogRuns)
	_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM mtproto_pts_log WHERE created_at < $1`, cutoff).Scan(&metrics.OldPtsLogRows)
	return metrics, nil
}

func (s *PostgresStore) RunSafeDBMaintenance(ctx context.Context, retentionDays int, dryRun bool) (int, int, bool, error) {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	cutoff := time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	var prunedWD, prunedPts int
	if dryRun {
		_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM watchdog_runs WHERE created_at < $1`, cutoff).Scan(&prunedWD)
		_ = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM mtproto_pts_log WHERE created_at < $1`, cutoff).Scan(&prunedPts)
		return prunedWD, prunedPts, false, nil
	}
	if tag, err := s.pool.Exec(ctx, `DELETE FROM watchdog_runs WHERE created_at < $1`, cutoff); err == nil {
		prunedWD = int(tag.RowsAffected())
	}
	prunedPts, _ = s.PruneMTProtoPtsLog(ctx, 2000, time.Duration(retentionDays)*24*time.Hour)
	// Lock-free statistics refresh (never VACUUM FULL!)
	_, err := s.pool.Exec(ctx, `ANALYZE message_audit_logs, mtproto_msg_ids, mtproto_pts_log, user_sessions, media_files, inspector_findings`)
	return prunedWD, prunedPts, err == nil, err
}

func (s *PostgresStore) ListRecentMediaFiles(ctx context.Context, limit int) ([]models.MediaFile, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT file_id, uploader_uid, kind, file_name, mime_type, size_bytes, COALESCE(sha256, ''), storage_key,
		       COALESCE(transcoded_key, ''), COALESCE(thumb_key, ''), COALESCE(preview_key, ''), COALESCE(poster_key, ''),
		       COALESCE(thumb_size_bytes, 0), COALESCE(preview_size_bytes, 0), COALESCE(poster_size_bytes, 0),
		       COALESCE(oss_synced, FALSE), COALESCE(thumb_data_uri, ''),
		       width, height, duration_ms, COALESCE(faststart_ready, FALSE), created_at
		FROM media_files
		ORDER BY created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.MediaFile, 0, limit)
	for rows.Next() {
		var mf models.MediaFile
		if err := rows.Scan(
			&mf.FileID, &mf.UploaderUID, &mf.Kind, &mf.FileName, &mf.MimeType, &mf.SizeBytes, &mf.SHA256, &mf.StorageKey,
			&mf.TranscodedKey, &mf.ThumbKey, &mf.PreviewKey, &mf.PosterKey,
			&mf.ThumbSizeBytes, &mf.PreviewSizeBytes, &mf.PosterSizeBytes,
			&mf.OSSSynced, &mf.ThumbDataURI,
			&mf.Width, &mf.Height, &mf.DurationMS, &mf.FastStartReady, &mf.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, mf)
	}
	return out, rows.Err()
}
