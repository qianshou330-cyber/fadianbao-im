package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	miniAppCloudStorageMaxKeyLen   = 128
	miniAppCloudStorageMaxValBytes = 4096
	miniAppCloudStorageMaxKeys     = 1024
)

var cloudStorageKeyRegex = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func validateCloudStorageKey(key string) error {
	if len(key) == 0 || len(key) > miniAppCloudStorageMaxKeyLen || !cloudStorageKeyRegex.MatchString(key) {
		return ErrInvalidCloudStorageKey
	}
	return nil
}

func miniAppCloudStorageBucketKey(uid string, appID int64) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(uid), appID)
}

// normalizeSavedReactionKey canonicalizes legacy "custom:<id>" keys into "ce:<id>"
// so reactions and saved reaction tags always share a single canonical key.
func normalizeSavedReactionKey(emoji string) string {
	e := strings.TrimSpace(emoji)
	if strings.HasPrefix(e, "custom:") {
		id := strings.TrimSpace(strings.TrimPrefix(e, "custom:"))
		if id != "" {
			return "ce:" + id
		}
	}
	return e
}

func normalizeSessionTTLDays(days int) int {
	if days <= 0 {
		return 365
	}
	if days < 7 {
		return 7
	}
	if days > 730 {
		return 730
	}
	return days
}

// =========================================================================
// MemoryStore v4.6.18 (Round 27) Implementations
// =========================================================================

func (m *MemoryStore) SaveGroupCallMeta(_ context.Context, call *models.GroupCall) error {
	if call == nil {
		return errors.New("group call is nil")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	callID := strings.TrimSpace(call.CallID)
	if callID == "" {
		callID = "gc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		call.CallID = callID
	}
	ver := call.Version
	if ver <= 0 {
		ver = 1
	}
	if existing, ok := m.groupCalls[callID]; ok && existing != nil {
		if call.IntID != 0 {
			existing.IntID = call.IntID
		}
		if call.GroupID != "" {
			existing.GroupID = call.GroupID
		}
		if call.CreatorUID != "" {
			existing.CreatorUID = call.CreatorUID
		}
		existing.Title = call.Title
		existing.JoinMuted = call.JoinMuted
		existing.Version = ver
		existing.IsActive = call.IsActive
		existing.IsVideo = call.IsVideo
		if !call.IsActive {
			if call.EndedAt != nil {
				t := *call.EndedAt
				existing.EndedAt = &t
			} else if existing.EndedAt == nil {
				now := time.Now().UTC()
				existing.EndedAt = &now
			}
		} else {
			existing.EndedAt = nil
		}
		return nil
	}

	if strings.TrimSpace(call.GroupID) == "" {
		return ErrNotFound
	}
	cp := *call
	cp.CallID = callID
	cp.Version = ver
	cp.Participants = nil
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	call.CreatedAt = cp.CreatedAt
	if cp.IsActive {
		cp.EndedAt = nil
	} else if cp.EndedAt != nil {
		t := *cp.EndedAt
		cp.EndedAt = &t
	} else {
		now := time.Now().UTC()
		cp.EndedAt = &now
	}
	m.groupCalls[callID] = &cp
	if m.groupCallMembers[callID] == nil {
		m.groupCallMembers[callID] = make(map[string]models.GroupCallParticipant)
	}
	return nil
}

func (m *MemoryStore) GetGroupCallByIntID(_ context.Context, intID int64) (*models.GroupCall, error) {
	if intID == 0 {
		return nil, ErrNotFound
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	var best *models.GroupCall
	for _, gc := range m.groupCalls {
		if gc == nil || gc.IntID != intID {
			continue
		}
		if best == nil ||
			(gc.IsActive && !best.IsActive) ||
			(gc.IsActive == best.IsActive && gc.CreatedAt.After(best.CreatedAt)) {
			best = gc
		}
	}
	if best == nil {
		return nil, ErrNotFound
	}
	return m.hydrateGroupCallLocked(best), nil
}

func (m *MemoryStore) ListActiveGroupCalls(_ context.Context) ([]*models.GroupCall, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]*models.GroupCall, 0)
	for _, gc := range m.groupCalls {
		if gc != nil && gc.IsActive {
			out = append(out, m.hydrateGroupCallLocked(gc))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].CallID < out[j].CallID
	})
	return out, nil
}

func (m *MemoryStore) UpdateGroupCallTitle(_ context.Context, callID, title string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	gc, ok := m.groupCalls[callID]
	if !ok || gc == nil {
		return ErrNotFound
	}
	gc.Title = title
	if gc.Version < 1 {
		gc.Version = 1
	}
	gc.Version++
	return nil
}

func (m *MemoryStore) UpdateGroupCallJoinMuted(_ context.Context, callID string, joinMuted bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	gc, ok := m.groupCalls[callID]
	if !ok || gc == nil {
		return ErrNotFound
	}
	gc.JoinMuted = joinMuted
	if gc.Version < 1 {
		gc.Version = 1
	}
	gc.Version++
	return nil
}

func (m *MemoryStore) UpsertGroupCallParticipantMeta(_ context.Context, p *models.GroupCallParticipant) error {
	if p == nil || strings.TrimSpace(p.CallID) == "" || strings.TrimSpace(p.UID) == "" {
		return errors.New("call_id and uid are required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.groupCalls[p.CallID]; !ok {
		return ErrNotFound
	}
	if m.groupCallMembers[p.CallID] == nil {
		m.groupCallMembers[p.CallID] = make(map[string]models.GroupCallParticipant)
	}
	cp := *p
	if cp.Volume <= 0 {
		cp.Volume = 10000
	}
	if cp.JoinedAt.IsZero() {
		if existing, exists := m.groupCallMembers[p.CallID][p.UID]; exists && !existing.JoinedAt.IsZero() {
			cp.JoinedAt = existing.JoinedAt
		} else {
			cp.JoinedAt = time.Now().UTC()
		}
	}
	m.groupCallMembers[p.CallID][p.UID] = cp
	return nil
}

func (m *MemoryStore) GetSessionTTL(_ context.Context, uid string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.users[uid]
	if !ok || u == nil {
		return 365, ErrNotFound
	}
	if u.SessionTTLDays <= 0 {
		return 365, nil
	}
	return u.SessionTTLDays, nil
}

func (m *MemoryStore) SetSessionTTL(_ context.Context, uid string, days int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[uid]
	if !ok || u == nil {
		return ErrNotFound
	}
	u.SessionTTLDays = normalizeSessionTTLDays(days)
	return nil
}

func (m *MemoryStore) MiniAppCloudStorageSet(_ context.Context, uid string, appID int64, key, value string) error {
	uid = strings.TrimSpace(uid)
	if uid == "" || appID <= 0 {
		return errors.New("uid and positive appID are required")
	}
	if err := validateCloudStorageKey(key); err != nil {
		return err
	}
	if len(value) > miniAppCloudStorageMaxValBytes {
		return ErrCloudStorageValueTooLarge
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.miniAppCloudStorage == nil {
		m.miniAppCloudStorage = make(map[string]map[string]string)
	}
	bk := miniAppCloudStorageBucketKey(uid, appID)
	bucket := m.miniAppCloudStorage[bk]
	if bucket == nil {
		bucket = make(map[string]string)
		m.miniAppCloudStorage[bk] = bucket
	}
	if _, exists := bucket[key]; !exists && len(bucket) >= miniAppCloudStorageMaxKeys {
		return ErrCloudStorageQuotaExceeded
	}
	bucket[key] = value
	return nil
}

func (m *MemoryStore) MiniAppCloudStorageGet(_ context.Context, uid string, appID int64, keys []string) (map[string]string, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" || appID <= 0 {
		return nil, errors.New("uid and positive appID are required")
	}
	for _, k := range keys {
		if err := validateCloudStorageKey(k); err != nil {
			return nil, err
		}
	}
	out := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket := m.miniAppCloudStorage[miniAppCloudStorageBucketKey(uid, appID)]
	if len(bucket) == 0 {
		return out, nil
	}
	for _, k := range keys {
		if v, ok := bucket[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

func (m *MemoryStore) MiniAppCloudStorageDelete(_ context.Context, uid string, appID int64, keys []string) error {
	uid = strings.TrimSpace(uid)
	if uid == "" || appID <= 0 {
		return errors.New("uid and positive appID are required")
	}
	for _, k := range keys {
		if err := validateCloudStorageKey(k); err != nil {
			return err
		}
	}
	if len(keys) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	bucket := m.miniAppCloudStorage[miniAppCloudStorageBucketKey(uid, appID)]
	if len(bucket) == 0 {
		return nil
	}
	for _, k := range keys {
		delete(bucket, k)
	}
	return nil
}

func (m *MemoryStore) MiniAppCloudStorageKeys(_ context.Context, uid string, appID int64) ([]string, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" || appID <= 0 {
		return nil, errors.New("uid and positive appID are required")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	bucket := m.miniAppCloudStorage[miniAppCloudStorageBucketKey(uid, appID)]
	out := make([]string, 0, len(bucket))
	for k := range bucket {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

func (m *MemoryStore) MarkTTLMediaBurned(_ context.Context, fileID, messageID string) error {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.burnedTTLMedia == nil {
		m.burnedTTLMedia = make(map[string]string)
	}
	m.burnedTTLMedia[fileID] = strings.TrimSpace(messageID)
	return nil
}

func (m *MemoryStore) IsTTLMediaBurned(_ context.Context, fileID string) (bool, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, burned := m.burnedTTLMedia[fileID]
	return burned, nil
}

func (m *MemoryStore) SetSavedDialogPinned(_ context.Context, uid, peerKey string, pinned bool) error {
	uid = strings.TrimSpace(uid)
	peerKey = strings.TrimSpace(peerKey)
	if uid == "" || peerKey == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.savedDialogPins == nil {
		m.savedDialogPins = make(map[string]map[string]time.Time)
	}
	if pinned {
		if m.savedDialogPins[uid] == nil {
			m.savedDialogPins[uid] = make(map[string]time.Time)
		}
		m.savedDialogPins[uid][peerKey] = time.Now().UTC()
	} else if m.savedDialogPins[uid] != nil {
		delete(m.savedDialogPins[uid], peerKey)
	}
	return nil
}

func (m *MemoryStore) ListPinnedSavedDialogs(_ context.Context, uid string) ([]string, error) {
	uid = strings.TrimSpace(uid)
	m.mu.RLock()
	defer m.mu.RUnlock()
	pins := m.savedDialogPins[uid]
	if len(pins) == 0 {
		return []string{}, nil
	}
	type pinRow struct {
		key string
		at  time.Time
	}
	rows := make([]pinRow, 0, len(pins))
	for k, ts := range pins {
		rows = append(rows, pinRow{key: k, at: ts})
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].at.Equal(rows[j].at) {
			return rows[i].at.After(rows[j].at)
		}
		return rows[i].key < rows[j].key
	})
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.key
	}
	return out, nil
}

func (m *MemoryStore) SetStoryPinnedToTop(_ context.Context, uid, storyID string, pinned bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.stories[storyID]
	if !ok || st == nil || (uid != "" && st.UserUID != uid) {
		return ErrNotFound
	}
	st.IsPinnedToTop = pinned
	return nil
}

func (m *MemoryStore) ListPinnedToTopStoryIDs(_ context.Context, uid string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	type item struct {
		id string
		at time.Time
	}
	items := make([]item, 0)
	for _, st := range m.stories {
		if st != nil && st.UserUID == uid && st.IsPinnedToTop {
			items = append(items, item{id: st.StoryID, at: st.CreatedAt})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].at.Equal(items[j].at) {
			return items[i].at.After(items[j].at)
		}
		return items[i].id < items[j].id
	})
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.id
	}
	return out, nil
}

func (m *MemoryStore) GetScheduledMessage(_ context.Context, id string) (*models.ScheduledMessage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sm, ok := m.scheduled[id]
	if !ok || sm == nil {
		return nil, ErrNotFound
	}
	cp := *sm
	if sm.SentAt != nil {
		t := *sm.SentAt
		cp.SentAt = &t
	}
	return &cp, nil
}

func (m *MemoryStore) UpdateScheduledMessage(_ context.Context, id, senderUID, newPayloadJSON string, newSendAt *time.Time) (*models.ScheduledMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sm, ok := m.scheduled[id]
	if !ok || sm == nil || sm.OwnerUID != senderUID || sm.Status != "pending" {
		return nil, ErrNotFound
	}
	if newPayloadJSON != "" {
		sm.PayloadJSON = newPayloadJSON
	}
	if newSendAt != nil && !newSendAt.IsZero() {
		sm.SendAt = *newSendAt
	}
	cp := *sm
	if sm.SentAt != nil {
		t := *sm.SentAt
		cp.SentAt = &t
	}
	return &cp, nil
}

func (m *MemoryStore) GetReactionsForMessages(_ context.Context, messageIDs []string) (map[string]map[string][]string, error) {
	out := make(map[string]map[string][]string)
	if len(messageIDs) == 0 {
		return out, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	seenIDs := make(map[string]struct{}, len(messageIDs))
	for _, rawID := range messageIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, dup := seenIDs[id]; dup {
			continue
		}
		seenIDs[id] = struct{}{}
		byEmoji := m.reactions[id]
		if len(byEmoji) == 0 {
			continue
		}
		msgMap := make(map[string][]string, len(byEmoji))
		for emoji, uids := range byEmoji {
			if len(uids) == 0 {
				continue
			}
			uniq := make(map[string]struct{}, len(uids))
			clean := make([]string, 0, len(uids))
			for _, u := range uids {
				if u == "" {
					continue
				}
				if _, ok := uniq[u]; !ok {
					uniq[u] = struct{}{}
					clean = append(clean, u)
				}
			}
			if len(clean) > 0 {
				sort.Strings(clean)
				msgMap[emoji] = clean
			}
		}
		if len(msgMap) > 0 {
			out[id] = msgMap
		}
	}
	return out, nil
}

// =========================================================================
// PostgresStore v4.6.18 (Round 27) Implementations
// =========================================================================

func (s *PostgresStore) SaveGroupCallMeta(ctx context.Context, call *models.GroupCall) error {
	if call == nil {
		return errors.New("group call is nil")
	}
	callID := strings.TrimSpace(call.CallID)
	if callID == "" {
		callID = "gc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		call.CallID = callID
	}
	ver := call.Version
	if ver <= 0 {
		ver = 1
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE group_calls
		SET int_id = CASE WHEN $2::bigint <> 0 THEN $2::bigint ELSE int_id END,
		    title = $3,
		    join_muted = $4,
		    version = GREATEST($5, 1),
		    is_active = $6,
		    is_video = $7,
		    ended_at = CASE WHEN $6 THEN NULL ELSE COALESCE($8, ended_at, NOW()) END
		WHERE call_id = $1
	`, callID, call.IntID, call.Title, call.JoinMuted, ver, call.IsActive, call.IsVideo, call.EndedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	if strings.TrimSpace(call.GroupID) == "" {
		return ErrNotFound
	}
	var endedAt *time.Time
	if !call.IsActive {
		if call.EndedAt != nil {
			t := *call.EndedAt
			endedAt = &t
		} else {
			now := time.Now().UTC()
			endedAt = &now
		}
	}
	return s.pool.QueryRow(ctx, `
		INSERT INTO group_calls (call_id, group_id, creator_uid, title, is_active, is_video, int_id, join_muted, version, ended_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (call_id) DO UPDATE SET
			int_id = CASE WHEN EXCLUDED.int_id <> 0 THEN EXCLUDED.int_id ELSE group_calls.int_id END,
			title = EXCLUDED.title,
			join_muted = EXCLUDED.join_muted,
			version = GREATEST(EXCLUDED.version, 1),
			is_active = EXCLUDED.is_active,
			is_video = EXCLUDED.is_video,
			ended_at = CASE WHEN EXCLUDED.is_active THEN NULL ELSE COALESCE(EXCLUDED.ended_at, group_calls.ended_at, NOW()) END
		RETURNING created_at
	`, callID, call.GroupID, call.CreatorUID, call.Title, call.IsActive, call.IsVideo, call.IntID, call.JoinMuted, ver, endedAt).
		Scan(&call.CreatedAt)
}

func (s *PostgresStore) GetGroupCallByIntID(ctx context.Context, intID int64) (*models.GroupCall, error) {
	if intID == 0 {
		return nil, ErrNotFound
	}
	var gc models.GroupCall
	err := s.pool.QueryRow(ctx, `
		SELECT call_id, COALESCE(int_id,0), group_id, creator_uid, title, is_active, is_video,
		       COALESCE(join_muted,FALSE), COALESCE(version,1), created_at, ended_at
		FROM group_calls
		WHERE int_id = $1
		ORDER BY is_active DESC, created_at DESC
		LIMIT 1
	`, intID).Scan(&gc.CallID, &gc.IntID, &gc.GroupID, &gc.CreatorUID, &gc.Title, &gc.IsActive, &gc.IsVideo,
		&gc.JoinMuted, &gc.Version, &gc.CreatedAt, &gc.EndedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.hydrateGroupCallPG(ctx, &gc)
}

func (s *PostgresStore) ListActiveGroupCalls(ctx context.Context) ([]*models.GroupCall, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT call_id, COALESCE(int_id,0), group_id, creator_uid, title, is_active, is_video,
		       COALESCE(join_muted,FALSE), COALESCE(version,1), created_at, ended_at
		FROM group_calls
		WHERE is_active = TRUE
		ORDER BY created_at DESC, call_id ASC
	`)
	if err != nil {
		return nil, err
	}
	calls := make([]*models.GroupCall, 0)
	for rows.Next() {
		var gc models.GroupCall
		if err := rows.Scan(&gc.CallID, &gc.IntID, &gc.GroupID, &gc.CreatorUID, &gc.Title, &gc.IsActive, &gc.IsVideo,
			&gc.JoinMuted, &gc.Version, &gc.CreatedAt, &gc.EndedAt); err != nil {
			rows.Close()
			return nil, err
		}
		calls = append(calls, &gc)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for i, gc := range calls {
		hydrated, err := s.hydrateGroupCallPG(ctx, gc)
		if err != nil {
			return nil, err
		}
		calls[i] = hydrated
	}
	return calls, nil
}

func (s *PostgresStore) UpdateGroupCallTitle(ctx context.Context, callID, title string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE group_calls
		SET title = $2, version = GREATEST(version, 1) + 1
		WHERE call_id = $1
	`, callID, title)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) UpdateGroupCallJoinMuted(ctx context.Context, callID string, joinMuted bool) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE group_calls
		SET join_muted = $2, version = GREATEST(version, 1) + 1
		WHERE call_id = $1
	`, callID, joinMuted)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) UpsertGroupCallParticipantMeta(ctx context.Context, p *models.GroupCallParticipant) error {
	if p == nil || strings.TrimSpace(p.CallID) == "" || strings.TrimSpace(p.UID) == "" {
		return errors.New("call_id and uid are required")
	}
	vol := p.Volume
	if vol <= 0 {
		vol = 10000
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO group_call_participants (
			call_id, user_uid, is_muted, is_hand_raised, is_presenting, is_video_on,
			source, video_ssrcs_json, presentation_source, video_paused, presentation_paused,
			can_self_unmute, raise_hand_rating, volume
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (call_id, user_uid) DO UPDATE SET
			is_muted = EXCLUDED.is_muted,
			is_hand_raised = EXCLUDED.is_hand_raised,
			is_presenting = EXCLUDED.is_presenting,
			is_video_on = EXCLUDED.is_video_on,
			source = EXCLUDED.source,
			video_ssrcs_json = EXCLUDED.video_ssrcs_json,
			presentation_source = EXCLUDED.presentation_source,
			video_paused = EXCLUDED.video_paused,
			presentation_paused = EXCLUDED.presentation_paused,
			can_self_unmute = EXCLUDED.can_self_unmute,
			raise_hand_rating = EXCLUDED.raise_hand_rating,
			volume = EXCLUDED.volume
	`, p.CallID, p.UID, p.IsMuted, p.IsHandRaised, p.IsPresenting, p.IsVideoOn,
		p.Source, p.VideoSSRCsJSON, p.PresentationSource, p.VideoPaused, p.PresentationPaused,
		p.CanSelfUnmute, p.RaiseHandRating, vol)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return ErrNotFound
		}
		return err
	}
	return nil
}

func (s *PostgresStore) GetSessionTTL(ctx context.Context, uid string) (int, error) {
	var days int
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(session_ttl_days, 365) FROM users WHERE uid = $1`, uid).Scan(&days)
	if errors.Is(err, pgx.ErrNoRows) {
		return 365, ErrNotFound
	}
	if days <= 0 {
		days = 365
	}
	return days, err
}

func (s *PostgresStore) SetSessionTTL(ctx context.Context, uid string, days int) error {
	days = normalizeSessionTTLDays(days)
	tag, err := s.pool.Exec(ctx, `UPDATE users SET session_ttl_days = $2 WHERE uid = $1`, uid, days)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) MiniAppCloudStorageSet(ctx context.Context, uid string, appID int64, key, value string) error {
	uid = strings.TrimSpace(uid)
	if uid == "" || appID <= 0 {
		return errors.New("uid and positive appID are required")
	}
	if err := validateCloudStorageKey(key); err != nil {
		return err
	}
	if len(value) > miniAppCloudStorageMaxValBytes {
		return ErrCloudStorageValueTooLarge
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", miniAppCloudStorageBucketKey(uid, appID)); err != nil {
		return err
	}

	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM mini_app_cloud_storage
			WHERE user_uid = $1 AND app_id = $2 AND storage_key = $3
		)
	`, uid, appID, key).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		var count int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM mini_app_cloud_storage
			WHERE user_uid = $1 AND app_id = $2
		`, uid, appID).Scan(&count); err != nil {
			return err
		}
		if count >= miniAppCloudStorageMaxKeys {
			return ErrCloudStorageQuotaExceeded
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO mini_app_cloud_storage (user_uid, app_id, storage_key, storage_value, updated_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (user_uid, app_id, storage_key)
		DO UPDATE SET storage_value = EXCLUDED.storage_value, updated_at = NOW()
	`, uid, appID, key, value); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) MiniAppCloudStorageGet(ctx context.Context, uid string, appID int64, keys []string) (map[string]string, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" || appID <= 0 {
		return nil, errors.New("uid and positive appID are required")
	}
	for _, k := range keys {
		if err := validateCloudStorageKey(k); err != nil {
			return nil, err
		}
	}
	out := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT storage_key, storage_value
		FROM mini_app_cloud_storage
		WHERE user_uid = $1 AND app_id = $2 AND storage_key = ANY($3)
	`, uid, appID, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (s *PostgresStore) MiniAppCloudStorageDelete(ctx context.Context, uid string, appID int64, keys []string) error {
	uid = strings.TrimSpace(uid)
	if uid == "" || appID <= 0 {
		return errors.New("uid and positive appID are required")
	}
	for _, k := range keys {
		if err := validateCloudStorageKey(k); err != nil {
			return err
		}
	}
	if len(keys) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM mini_app_cloud_storage
		WHERE user_uid = $1 AND app_id = $2 AND storage_key = ANY($3)
	`, uid, appID, keys)
	return err
}

func (s *PostgresStore) MiniAppCloudStorageKeys(ctx context.Context, uid string, appID int64) ([]string, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" || appID <= 0 {
		return nil, errors.New("uid and positive appID are required")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT storage_key
		FROM mini_app_cloud_storage
		WHERE user_uid = $1 AND app_id = $2
		ORDER BY storage_key ASC
	`, uid, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *PostgresStore) MarkTTLMediaBurned(ctx context.Context, fileID, messageID string) error {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO burned_ttl_media (file_id, message_id, burned_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (file_id) DO UPDATE SET message_id = EXCLUDED.message_id, burned_at = NOW()
	`, fileID, strings.TrimSpace(messageID))
	return err
}

func (s *PostgresStore) IsTTLMediaBurned(ctx context.Context, fileID string) (bool, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return false, nil
	}
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM burned_ttl_media WHERE file_id = $1)`, fileID).Scan(&exists)
	return exists, err
}

func (s *PostgresStore) SetSavedDialogPinned(ctx context.Context, uid, peerKey string, pinned bool) error {
	uid = strings.TrimSpace(uid)
	peerKey = strings.TrimSpace(peerKey)
	if uid == "" || peerKey == "" {
		return nil
	}
	if pinned {
		_, err := s.pool.Exec(ctx, `
			INSERT INTO saved_dialog_pins (user_uid, peer_key, pinned_at)
			VALUES ($1, $2, NOW())
			ON CONFLICT (user_uid, peer_key) DO UPDATE SET pinned_at = NOW()
		`, uid, peerKey)
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM saved_dialog_pins WHERE user_uid = $1 AND peer_key = $2`, uid, peerKey)
	return err
}

func (s *PostgresStore) ListPinnedSavedDialogs(ctx context.Context, uid string) ([]string, error) {
	uid = strings.TrimSpace(uid)
	rows, err := s.pool.Query(ctx, `
		SELECT peer_key
		FROM saved_dialog_pins
		WHERE user_uid = $1
		ORDER BY pinned_at DESC, peer_key ASC
	`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var pk string
		if err := rows.Scan(&pk); err != nil {
			return nil, err
		}
		out = append(out, pk)
	}
	return out, rows.Err()
}

func (s *PostgresStore) SetStoryPinnedToTop(ctx context.Context, uid, storyID string, pinned bool) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE user_stories
		SET is_pinned_to_top = $3
		WHERE story_id = $1 AND ($2 = '' OR user_uid = $2)
	`, storyID, uid, pinned)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	s.invalidateActiveStoryOwnersCache()
	return nil
}

func (s *PostgresStore) ListPinnedToTopStoryIDs(ctx context.Context, uid string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT story_id
		FROM user_stories
		WHERE user_uid = $1 AND is_pinned_to_top = TRUE
		ORDER BY created_at DESC, story_id ASC
	`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *PostgresStore) GetScheduledMessage(ctx context.Context, id string) (*models.ScheduledMessage, error) {
	var sm models.ScheduledMessage
	err := s.pool.QueryRow(ctx, `
		SELECT id, owner_uid, channel_id, channel_type, payload_json, send_at, COALESCE(repeat_period_sec, 0), COALESCE(silent, FALSE), status, error_message, created_at, sent_at
		FROM scheduled_messages
		WHERE id = $1
	`, id).Scan(&sm.ID, &sm.OwnerUID, &sm.ChannelID, &sm.ChannelType, &sm.PayloadJSON, &sm.SendAt, &sm.RepeatPeriodSec, &sm.Silent, &sm.Status, &sm.ErrorMessage, &sm.CreatedAt, &sm.SentAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sm, nil
}

func (s *PostgresStore) UpdateScheduledMessage(ctx context.Context, id, senderUID, newPayloadJSON string, newSendAt *time.Time) (*models.ScheduledMessage, error) {
	var sendAtArg *time.Time
	if newSendAt != nil && !newSendAt.IsZero() {
		t := *newSendAt
		sendAtArg = &t
	}
	var sm models.ScheduledMessage
	err := s.pool.QueryRow(ctx, `
		UPDATE scheduled_messages
		SET payload_json = CASE WHEN $3 <> '' THEN $3 ELSE payload_json END,
		    send_at = COALESCE($4, send_at)
		WHERE id = $1 AND owner_uid = $2 AND status = 'pending'
		RETURNING id, owner_uid, channel_id, channel_type, payload_json, send_at, COALESCE(repeat_period_sec, 0), COALESCE(silent, FALSE), status, error_message, created_at, sent_at
	`, id, senderUID, newPayloadJSON, sendAtArg).Scan(
		&sm.ID, &sm.OwnerUID, &sm.ChannelID, &sm.ChannelType, &sm.PayloadJSON, &sm.SendAt, &sm.RepeatPeriodSec, &sm.Silent, &sm.Status, &sm.ErrorMessage, &sm.CreatedAt, &sm.SentAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sm, nil
}

func (s *PostgresStore) GetReactionsForMessages(ctx context.Context, messageIDs []string) (map[string]map[string][]string, error) {
	out := make(map[string]map[string][]string)
	if len(messageIDs) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(messageIDs))
	uniqIDs := make([]string, 0, len(messageIDs))
	for _, rawID := range messageIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqIDs = append(uniqIDs, id)
	}
	if len(uniqIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT message_id, emoji, user_uid
		FROM message_reactions
		WHERE message_id = ANY($1)
		ORDER BY message_id ASC, emoji ASC, user_uid ASC
	`, uniqIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var msgID, emoji, uid string
		if err := rows.Scan(&msgID, &emoji, &uid); err != nil {
			return nil, err
		}
		if msgID == "" || emoji == "" || uid == "" {
			continue
		}
		if out[msgID] == nil {
			out[msgID] = make(map[string][]string)
		}
		list := out[msgID][emoji]
		if len(list) == 0 || list[len(list)-1] != uid {
			out[msgID][emoji] = append(list, uid)
		}
	}
	return out, rows.Err()
}
