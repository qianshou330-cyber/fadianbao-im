package mtproto

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
)

// IDMapper maintains deterministic, collision-free bidirectional mappings between
// FaDianBao string IDs (u_xxx, g_xxx, uuid) and MTProto 64-bit/32-bit integer IDs.
type IDMapper struct {
	mu     sync.RWMutex
	secret []byte
	st     store.Store

	uidToTG       map[string]int64
	tgToUID       map[int64]string
	userMissCache map[int64]time.Time // P1-6: bounded 30s negative cache per tgUserID
	userSF        int64Singleflight

	gidToTG        map[string]int64
	tgToGID        map[int64]string
	groupMissCache map[int64]time.Time // P1-6: bounded 30s negative cache per tgChannelID
	groupSF        int64Singleflight

	msgGoToTG    map[string]int    // goMsgID -> positive monotonic int32 msg ID
	msgTGToGo    map[int]string    // int32 msg ID -> goMsgID
	msgMissCache map[int]time.Time // P1-1: bounded 30s negative cache for missing tgMsgIDs
	nextMsgID    int

	fileGoToTG map[string]int64
	fileTGToGo map[int64]string

	pollGoToTG map[string]int64
	pollTGToGo map[int64]string

	// P0-D8: singleflight + 30s cooldown on full-table refreshes (prevents users.getUsers DB scan amplification)
	userSyncGate  idMapRefreshGate
	groupSyncGate idMapRefreshGate
	pollSyncGate  idMapRefreshGate
}

const (
	idMapRefreshCooldown = 30 * time.Second
	msgMissCacheTTL      = 30 * time.Second
	msgMissCacheMax      = 20000
	idMissCacheTTL       = 30 * time.Second
	idMissCacheMax       = 20000
)

type int64FlightCall struct {
	done chan struct{}
	val  string
}

type int64Singleflight struct {
	mu    sync.Mutex
	calls map[int64]*int64FlightCall
}

func (sf *int64Singleflight) do(key int64, fn func() string) string {
	sf.mu.Lock()
	if sf.calls == nil {
		sf.calls = make(map[int64]*int64FlightCall)
	}
	if c, ok := sf.calls[key]; ok {
		sf.mu.Unlock()
		<-c.done
		return c.val
	}
	c := &int64FlightCall{done: make(chan struct{})}
	sf.calls[key] = c
	sf.mu.Unlock()

	defer func() {
		close(c.done)
		sf.mu.Lock()
		delete(sf.calls, key)
		sf.mu.Unlock()
	}()
	c.val = fn()
	return c.val
}

type idMapRefreshGate struct {
	mu          sync.Mutex
	inFlight    chan struct{}
	lastRefresh time.Time
}

// run executes fn at most once concurrently (singleflight) and skips if a refresh completed within idMapRefreshCooldown.
func (g *idMapRefreshGate) run(fn func()) {
	g.mu.Lock()
	if !g.lastRefresh.IsZero() && time.Since(g.lastRefresh) < idMapRefreshCooldown {
		g.mu.Unlock()
		return
	}
	if ch := g.inFlight; ch != nil {
		g.mu.Unlock()
		<-ch
		return
	}
	ch := make(chan struct{})
	g.inFlight = ch
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		g.lastRefresh = time.Now()
		g.inFlight = nil
		close(ch)
		g.mu.Unlock()
	}()
	fn()
}

func (g *idMapRefreshGate) reset() {
	g.mu.Lock()
	g.lastRefresh = time.Time{}
	g.mu.Unlock()
}

func NewIDMapper(secret string) *IDMapper {
	if secret == "" {
		secret = "fadianbao-mtproto-access-hash"
	}
	return &IDMapper{
		secret:         []byte(secret),
		uidToTG:        make(map[string]int64),
		tgToUID:        make(map[int64]string),
		userMissCache:  make(map[int64]time.Time),
		gidToTG:        make(map[string]int64),
		tgToGID:        make(map[int64]string),
		groupMissCache: make(map[int64]time.Time),
		msgGoToTG:      make(map[string]int),
		msgTGToGo:      make(map[int]string),
		msgMissCache:   make(map[int]time.Time),
		nextMsgID:      1000,
		fileGoToTG:     make(map[string]int64),
		fileTGToGo:     make(map[int64]string),
		pollGoToTG:     make(map[string]int64),
		pollTGToGo:     make(map[int64]string),
	}
}

func fnvPositive64(prefix, s string, minVal, span uint64) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(prefix))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(s))
	return int64(minVal + (h.Sum64() % span))
}

func (m *IDMapper) AccessHash(kind string, id int64) int64 {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(id))
	sum := sha256.New()
	_, _ = sum.Write(m.secret)
	_, _ = sum.Write([]byte(kind))
	_, _ = sum.Write(b[:])
	out := sum.Sum(nil)
	return int64(binary.LittleEndian.Uint64(out[:8]))
}

func (m *IDMapper) recordIDMissLocked(cache *map[int64]time.Time, key int64, now time.Time) {
	if *cache == nil {
		*cache = make(map[int64]time.Time)
	}
	if len(*cache) >= idMissCacheMax {
		for k, ts := range *cache {
			if now.Sub(ts) >= idMissCacheTTL {
				delete(*cache, k)
			}
		}
		if len(*cache) >= idMissCacheMax {
			*cache = make(map[int64]time.Time)
		}
	}
	(*cache)[key] = now
}

func (m *IDMapper) RegisterUser(u *models.User) int64 {
	if u == nil || u.UID == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if models.IsSystemUser(u.UID, u.Role) {
		m.uidToTG[u.UID] = models.SystemServiceTGID
		m.tgToUID[models.SystemServiceTGID] = u.UID
		delete(m.userMissCache, models.SystemServiceTGID)
		return models.SystemServiceTGID
	}
	if existing, ok := m.uidToTG[u.UID]; ok {
		delete(m.userMissCache, existing)
		return existing
	}
	var id int64
	if u.ID > 0 {
		id = 100000 + u.ID
	} else {
		id = models.DeterministicUserTGIDFallback(u.UID)
	}
	for {
		if id == models.SystemServiceTGID {
			id++
			continue
		}
		if cur, taken := m.tgToUID[id]; !taken || cur == u.UID {
			break
		}
		id++
	}
	m.uidToTG[u.UID] = id
	m.tgToUID[id] = u.UID
	delete(m.userMissCache, id)
	return id
}

func (m *IDMapper) UserID(ctx context.Context, st store.Store, uid string) int64 {
	if uid == "" {
		return 0
	}
	if models.IsSystemUser(uid, "") {
		m.mu.Lock()
		m.uidToTG[uid] = models.SystemServiceTGID
		m.tgToUID[models.SystemServiceTGID] = uid
		delete(m.userMissCache, models.SystemServiceTGID)
		m.mu.Unlock()
		return models.SystemServiceTGID
	}
	m.mu.RLock()
	if id, ok := m.uidToTG[uid]; ok {
		m.mu.RUnlock()
		return id
	}
	m.mu.RUnlock()

	if st != nil {
		if u, err := st.GetUserByUID(ctx, uid); err == nil && u != nil {
			return m.RegisterUser(u)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.uidToTG[uid]; ok {
		return id
	}
	id := models.DeterministicUserTGIDFallback(uid)
	for {
		if id == models.SystemServiceTGID {
			id++
			continue
		}
		if cur, taken := m.tgToUID[id]; !taken || cur == uid {
			break
		}
		id++
	}
	m.uidToTG[uid] = id
	m.tgToUID[id] = uid
	delete(m.userMissCache, id)
	return id
}

func (m *IDMapper) ResolveUserUID(ctx context.Context, st store.Store, tgID int64) string {
	if tgID == models.SystemServiceTGID {
		return models.SystemServiceUID
	}
	if tgID <= 0 {
		return ""
	}
	now := time.Now()
	m.mu.RLock()
	if uid, ok := m.tgToUID[tgID]; ok {
		m.mu.RUnlock()
		return uid
	}
	if missAt, missed := m.userMissCache[tgID]; missed && now.Sub(missAt) < idMissCacheTTL {
		m.mu.RUnlock()
		return ""
	}
	m.mu.RUnlock()
	if st == nil {
		return ""
	}
	// P1-6: Per-key singleflight + direct O(1) GetUserByID(tgID-100000) lookup eliminates the 20,000-user cap
	// and 30s full-table refresh cooldown window that caused PEER_ID_INVALID / UserEmpty for newly registered users.
	return m.userSF.do(tgID, func() string {
		m.mu.RLock()
		if uid, ok := m.tgToUID[tgID]; ok {
			m.mu.RUnlock()
			return uid
		}
		if missAt, missed := m.userMissCache[tgID]; missed && time.Since(missAt) < idMissCacheTTL {
			m.mu.RUnlock()
			return ""
		}
		m.mu.RUnlock()

		if tgID > 100000 {
			lookupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			u, err := st.GetUserByID(lookupCtx, tgID-100000)
			cancel()
			if err == nil && u != nil {
				m.RegisterUser(u)
				return u.UID
			}
		}
		// Fallback for FNV-derived user IDs (users without numeric DB ID) via bounded singleflight gate.
		if tgID >= 10_000_000 {
			m.userSyncGate.run(func() {
				syncCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if users, err := st.ListAllUsersForSync(syncCtx, 20000); err == nil {
					for i := range users {
						m.RegisterUser(&users[i])
					}
				}
			})
			m.mu.RLock()
			if uid, ok := m.tgToUID[tgID]; ok {
				m.mu.RUnlock()
				return uid
			}
			m.mu.RUnlock()
		}
		m.mu.Lock()
		m.recordIDMissLocked(&m.userMissCache, tgID, time.Now())
		m.mu.Unlock()
		return ""
	})
}

func (m *IDMapper) RegisterGroup(g *models.Group) int64 {
	if g == nil || g.GroupID == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.gidToTG[g.GroupID]; ok {
		delete(m.groupMissCache, existing)
		return existing
	}
	id := models.DeterministicGroupTGID(g.GroupID)
	for {
		if cur, taken := m.tgToGID[id]; !taken || cur == g.GroupID {
			break
		}
		id++
	}
	m.gidToTG[g.GroupID] = id
	m.tgToGID[id] = g.GroupID
	delete(m.groupMissCache, id)
	return id
}

func (m *IDMapper) GroupID(ctx context.Context, st store.Store, groupID string) int64 {
	if groupID == "" {
		return 0
	}
	m.mu.RLock()
	if id, ok := m.gidToTG[groupID]; ok {
		m.mu.RUnlock()
		return id
	}
	m.mu.RUnlock()

	if st != nil {
		if g, err := st.GetGroup(ctx, groupID); err == nil && g != nil {
			return m.RegisterGroup(g)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.gidToTG[groupID]; ok {
		return id
	}
	id := models.DeterministicGroupTGID(groupID)
	for {
		if cur, taken := m.tgToGID[id]; !taken || cur == groupID {
			break
		}
		id++
	}
	m.gidToTG[groupID] = id
	m.tgToGID[id] = groupID
	delete(m.groupMissCache, id)
	return id
}

func (m *IDMapper) ResolveGroupID(ctx context.Context, st store.Store, tgChannelID int64) string {
	if tgChannelID <= 0 {
		return ""
	}
	now := time.Now()
	m.mu.RLock()
	if gid, ok := m.tgToGID[tgChannelID]; ok {
		m.mu.RUnlock()
		return gid
	}
	if missAt, missed := m.groupMissCache[tgChannelID]; missed && now.Sub(missAt) < idMissCacheTTL {
		m.mu.RUnlock()
		return ""
	}
	m.mu.RUnlock()
	if st == nil {
		return ""
	}
	return m.groupSF.do(tgChannelID, func() string {
		m.mu.RLock()
		if gid, ok := m.tgToGID[tgChannelID]; ok {
			m.mu.RUnlock()
			return gid
		}
		if missAt, missed := m.groupMissCache[tgChannelID]; missed && time.Since(missAt) < idMissCacheTTL {
			m.mu.RUnlock()
			return ""
		}
		m.mu.RUnlock()

		m.groupSyncGate.run(func() {
			syncCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			const pageSize = 2000
			for offset := 0; ; offset += pageSize {
				groups, err := st.ListAllGroupsPaginated(syncCtx, pageSize, offset)
				if err != nil {
					break
				}
				for i := range groups {
					m.RegisterGroup(&groups[i])
				}
				if len(groups) < pageSize {
					break
				}
			}
		})
		m.mu.RLock()
		if gid, ok := m.tgToGID[tgChannelID]; ok {
			m.mu.RUnlock()
			return gid
		}
		m.mu.RUnlock()

		m.mu.Lock()
		m.recordIDMissLocked(&m.groupMissCache, tgChannelID, time.Now())
		m.mu.Unlock()
		return ""
	})
}

func (m *IDMapper) MsgID(goMsgID string) int {
	if goMsgID == "" {
		return 0
	}
	m.mu.RLock()
	if id, ok := m.msgGoToTG[goMsgID]; ok {
		m.mu.RUnlock()
		return id
	}
	st := m.st
	m.mu.RUnlock()

	if st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		dbID, err := st.GetOrCreateMTProtoMsgID(ctx, goMsgID)
		cancel()
		if err == nil && dbID > 0 {
			m.mu.Lock()
			m.msgGoToTG[goMsgID] = dbID
			m.msgTGToGo[dbID] = goMsgID
			delete(m.msgMissCache, dbID)
			if dbID > m.nextMsgID {
				m.nextMsgID = dbID
			}
			m.trimMsgCacheLocked()
			m.mu.Unlock()
			return dbID
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.msgGoToTG[goMsgID]; ok {
		return id
	}
	m.nextMsgID++
	id := m.nextMsgID
	m.msgGoToTG[goMsgID] = id
	m.msgTGToGo[id] = goMsgID
	delete(m.msgMissCache, id)
	m.trimMsgCacheLocked()
	return id
}

// LookupMsgID returns the existing MTProto message ID for goMsgID WITHOUT allocating a new ID.
// Returns 0 if goMsgID has no assigned MTProto message ID.
func (m *IDMapper) LookupMsgID(goMsgID string) int {
	if goMsgID == "" {
		return 0
	}
	m.mu.RLock()
	if id, ok := m.msgGoToTG[goMsgID]; ok {
		m.mu.RUnlock()
		return id
	}
	st := m.st
	m.mu.RUnlock()

	if st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		dbID, err := st.LookupMTProtoMsgID(ctx, goMsgID)
		cancel()
		if err == nil && dbID > 0 {
			m.mu.Lock()
			m.msgGoToTG[goMsgID] = dbID
			m.msgTGToGo[dbID] = goMsgID
			delete(m.msgMissCache, dbID)
			if dbID > m.nextMsgID {
				m.nextMsgID = dbID
			}
			m.trimMsgCacheLocked()
			m.mu.Unlock()
			return dbID
		}
	}
	return 0
}

func (m *IDMapper) ResolveGoMsgID(tgMsgID int) string {
	if tgMsgID <= 0 {
		return ""
	}
	now := time.Now()
	m.mu.RLock()
	if id, ok := m.msgTGToGo[tgMsgID]; ok {
		m.mu.RUnlock()
		return id
	}
	if missAt, missed := m.msgMissCache[tgMsgID]; missed && now.Sub(missAt) < msgMissCacheTTL {
		m.mu.RUnlock()
		return ""
	}
	st := m.st
	m.mu.RUnlock()

	if st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		goID, err := st.ResolveMTProtoMsgID(ctx, tgMsgID)
		cancel()
		if err == nil && goID != "" {
			m.mu.Lock()
			m.msgGoToTG[goID] = tgMsgID
			m.msgTGToGo[tgMsgID] = goID
			delete(m.msgMissCache, tgMsgID)
			if tgMsgID > m.nextMsgID {
				m.nextMsgID = tgMsgID
			}
			m.trimMsgCacheLocked()
			m.mu.Unlock()
			return goID
		}
		if err == nil || errors.Is(err, store.ErrNotFound) {
			m.mu.Lock()
			if m.msgMissCache == nil {
				m.msgMissCache = make(map[int]time.Time)
			}
			if len(m.msgMissCache) >= msgMissCacheMax {
				for k, ts := range m.msgMissCache {
					if now.Sub(ts) >= msgMissCacheTTL {
						delete(m.msgMissCache, k)
					}
				}
				if len(m.msgMissCache) >= msgMissCacheMax {
					m.msgMissCache = make(map[int]time.Time)
				}
			}
			m.msgMissCache[tgMsgID] = now
			m.mu.Unlock()
		}
	}
	return ""
}

// ClearMsgMissCache evicts all negative msg-ID lookup entries so freshly created stories/messages
// are immediately resolvable by numeric ID without waiting for the 30s negative cache TTL (SRV-05).
func (m *IDMapper) ClearMsgMissCache() {
	m.mu.Lock()
	if len(m.msgMissCache) > 0 {
		clear(m.msgMissCache)
	}
	m.mu.Unlock()
}

// DeterministicFileID returns the canonical MTProto 64-bit file/document ID for a Go media file_id.
func DeterministicFileID(goFileID string) int64 {
	if goFileID == "" {
		return 0
	}
	return fnvPositive64("file", goFileID, 2_000_000_000, 900_000_000_000)
}

func (m *IDMapper) FileID(goFileID string) int64 {
	if goFileID == "" {
		return 0
	}
	m.mu.RLock()
	if id, ok := m.fileGoToTG[goFileID]; ok {
		m.mu.RUnlock()
		return id
	}
	st := m.st
	m.mu.RUnlock()

	m.mu.Lock()
	if id, ok := m.fileGoToTG[goFileID]; ok {
		m.mu.Unlock()
		return id
	}
	id := DeterministicFileID(goFileID)
	for {
		if cur, taken := m.fileTGToGo[id]; !taken || cur == goFileID {
			break
		}
		id++
	}
	m.fileGoToTG[goFileID] = id
	m.fileTGToGo[id] = goFileID
	m.trimFileCacheLocked()
	m.mu.Unlock()

	if st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = st.UpsertMTProtoFileID(ctx, id, goFileID)
		cancel()
	}
	return id
}

// FileIDNotEqual returns a persistent MTProto document/file ID for goFileID that is
// strictly different from avoidID (the client's uploaded InputFile.ID). This prevents
// tdesktop documentConvert from leaving uploadingData non-nil ("828 / 828 KB" stuck X spinner).
func (m *IDMapper) FileIDNotEqual(goFileID string, avoidID int64) int64 {
	if goFileID == "" {
		return 0
	}
	id := m.FileID(goFileID)
	if avoidID == 0 || id != avoidID {
		return id
	}
	m.mu.Lock()
	alt := id ^ 0x5A5A5A5A
	if alt <= 0 {
		alt = id + 1_000_003
	}
	for {
		if alt != avoidID && alt > 0 {
			if cur, taken := m.fileTGToGo[alt]; !taken || cur == goFileID {
				break
			}
		}
		alt++
	}
	m.fileGoToTG[goFileID] = alt
	m.fileTGToGo[alt] = goFileID
	m.trimFileCacheLocked()
	st := m.st
	m.mu.Unlock()

	if st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = st.UpsertMTProtoFileID(ctx, alt, goFileID)
		cancel()
	}
	return alt
}

func (m *IDMapper) ResolveGoFileID(tgFileID int64) string {
	if tgFileID == 0 {
		return ""
	}
	m.mu.RLock()
	if fid, ok := m.fileTGToGo[tgFileID]; ok {
		m.mu.RUnlock()
		return fid
	}
	st := m.st
	m.mu.RUnlock()

	if st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		fid, err := st.ResolveMTProtoFileID(ctx, tgFileID)
		cancel()
		if err == nil && fid != "" {
			m.mu.Lock()
			m.fileGoToTG[fid] = tgFileID
			m.fileTGToGo[tgFileID] = fid
			m.trimFileCacheLocked()
			m.mu.Unlock()
			return fid
		}
	}
	return ""
}

const maxIDMapperCacheEntries = 200000

func (m *IDMapper) trimMsgCacheLocked() {
	if m.st == nil || len(m.msgGoToTG) <= maxIDMapperCacheEntries {
		return
	}
	drop := len(m.msgGoToTG) / 4
	for goID, tgID := range m.msgGoToTG {
		delete(m.msgGoToTG, goID)
		delete(m.msgTGToGo, tgID)
		drop--
		if drop <= 0 {
			break
		}
	}
}

func (m *IDMapper) trimFileCacheLocked() {
	if m.st == nil || len(m.fileGoToTG) <= maxIDMapperCacheEntries {
		return
	}
	drop := len(m.fileGoToTG) / 4
	for goFID, tgFID := range m.fileGoToTG {
		delete(m.fileGoToTG, goFID)
		delete(m.fileTGToGo, tgFID)
		drop--
		if drop <= 0 {
			break
		}
	}
}

func (m *IDMapper) PollID(goPollID string) int64 {
	if goPollID == "" {
		return 0
	}
	m.mu.Lock()
	if id, ok := m.pollGoToTG[goPollID]; ok {
		m.mu.Unlock()
		return id
	}
	id := fnvPositive64("poll", goPollID, 3_000_000_000, 900_000_000_000)
	for {
		if cur, taken := m.pollTGToGo[id]; !taken || cur == goPollID {
			break
		}
		id++
	}
	m.pollGoToTG[goPollID] = id
	m.pollTGToGo[id] = goPollID
	st := m.st
	m.mu.Unlock()

	if st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = st.PersistMTProtoPollID(ctx, goPollID, id)
		cancel()
	}
	return id
}

func (m *IDMapper) ResolveGoPollID(tgPollID int64) string {
	if tgPollID == 0 {
		return ""
	}
	m.mu.RLock()
	if pid, ok := m.pollTGToGo[tgPollID]; ok {
		m.mu.RUnlock()
		return pid
	}
	st := m.st
	m.mu.RUnlock()

	if st != nil {
		m.pollSyncGate.run(func() {
			syncCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			polls, err := st.ListMTProtoPollIDMappings(syncCtx)
			cancel()
			if err == nil && len(polls) > 0 {
				m.mu.Lock()
				for gp, tp := range polls {
					m.pollGoToTG[gp] = tp
					m.pollTGToGo[tp] = gp
				}
				m.mu.Unlock()
			}
		})
		m.mu.RLock()
		found := m.pollTGToGo[tgPollID]
		m.mu.RUnlock()
		return found
	}
	return ""
}

func (m *IDMapper) SeedFromStore(ctx context.Context, st store.Store) {
	if st == nil {
		return
	}
	m.mu.Lock()
	m.st = st
	m.mu.Unlock()

	if users, err := st.ListAllUsersForSync(ctx, 20000); err == nil {
		for i := range users {
			m.RegisterUser(&users[i])
		}
	}
	const groupPageSize = 2000
	for offset := 0; ; offset += groupPageSize {
		groups, err := st.ListAllGroupsPaginated(ctx, groupPageSize, offset)
		if err != nil {
			break
		}
		for i := range groups {
			m.RegisterGroup(&groups[i])
		}
		if len(groups) < groupPageSize {
			break
		}
	}
	if msgMap, fileMap, mediaFileIDs, err := st.ListMTProtoIDMappings(ctx); err == nil {
		m.mu.Lock()
		for goID, tgID := range msgMap {
			m.msgGoToTG[goID] = tgID
			m.msgTGToGo[tgID] = goID
			if tgID > m.nextMsgID {
				m.nextMsgID = tgID
			}
		}
		for goFID, tgFID := range fileMap {
			m.fileGoToTG[goFID] = tgFID
			m.fileTGToGo[tgFID] = goFID
		}
		m.trimMsgCacheLocked()
		m.trimFileCacheLocked()
		m.mu.Unlock()
		// Backfill any existing media_files rows so pre-v4.0.1 photos/avatars are immediately resolvable after restart
		for _, fid := range mediaFileIDs {
			m.FileID(fid)
		}
	}
	if pollMap, err := st.ListMTProtoPollIDMappings(ctx); err == nil && len(pollMap) > 0 {
		m.mu.Lock()
		for goPID, tgPID := range pollMap {
			m.pollGoToTG[goPID] = tgPID
			m.pollTGToGo[tgPID] = goPID
		}
		m.mu.Unlock()
	}
}

// auditChannelKey matches internal/api's canonical DM/Group channel key format.
func auditChannelKey(fromUID, targetID string, channelType uint8) string {
	if channelType == models.ChannelTypeGroup {
		return targetID
	}
	a, b := fromUID, targetID
	if a > b {
		a, b = b, a
	}
	return "p:" + a + ":" + b
}

func peerUIDFromAuditKey(myUID, channelKey string) string {
	if !strings.HasPrefix(channelKey, "p:") {
		return ""
	}
	parts := strings.Split(channelKey, ":")
	if len(parts) != 3 {
		return ""
	}
	if parts[1] == myUID {
		return parts[2]
	}
	return parts[1]
}
