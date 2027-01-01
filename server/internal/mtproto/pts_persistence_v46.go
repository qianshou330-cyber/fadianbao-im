package mtproto

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fadianbao/server/internal/models"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
)

const (
	// destroy_auth_key#d1435160 and destroy_auth_key_ok#f660e1d4 (MTProto core service constructors)
	destroyAuthKeyRequestTypeID uint32 = 0xd1435160
	destroyAuthKeyOkTypeID      uint32 = 0xf660e1d4

	ptsBridgeShardCount = 32
	ptsBridgeQueueDepth = 512
	randomIDCacheTTL    = 5 * time.Minute
	randomIDCacheMax    = 20000
	ptsLogKeepPerScope  = 2000
	ptsLogMaxAge        = 30 * 24 * time.Hour
)

type destroyAuthKeyOk struct{}

func (destroyAuthKeyOk) Encode(b *bin.Buffer) error {
	b.PutID(destroyAuthKeyOkTypeID)
	return nil
}

type ptsLogDeletePayload struct {
	TGIDs []int `json:"tg_ids,omitempty"`
}

type ptsLogReadPayload struct {
	PeerUID string `json:"peer_uid,omitempty"`
	MaxID   int    `json:"max_id,omitempty"`
}

type ptsLogPinPayload struct {
	Pinned  bool   `json:"pinned"`
	PeerUID string `json:"peer_uid,omitempty"`
	TGIDs   []int  `json:"tg_ids,omitempty"`
}

// --- Session message-state tracker for mt.MsgsStateReq (#da69fb52) ---

func (s *liveSession) setMsgState(msgID int64, state byte) {
	if s == nil || msgID == 0 {
		return
	}
	s.mu.Lock()
	if s.msgStates == nil {
		s.msgStates = make(map[int64]byte, 64)
	}
	if len(s.msgStates) >= 1024 {
		// Evict oldest half via simple map clear of lowest IDs
		ids := make([]int64, 0, len(s.msgStates))
		for k := range s.msgStates {
			ids = append(ids, k)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, k := range ids[:len(ids)/2] {
			delete(s.msgStates, k)
		}
	}
	s.msgStates[msgID] = state
	s.mu.Unlock()
}

func (s *liveSession) getMsgState(msgID int64) byte {
	if s == nil || msgID == 0 {
		return 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.msgStates[msgID]; ok {
		return st
	}
	return 1 // 1 = nothing is known about message
}

func (g *Gateway) handleMsgsStateReq(r *reqCtx) error {
	var req mt.MsgsStateReq
	if err := req.Decode(r.buf); err != nil {
		return err
	}
	info := make([]byte, len(req.MsgIDs))
	for i, mid := range req.MsgIDs {
		info[i] = r.session.getMsgState(mid)
	}
	return g.sendEncryptedOnConn(r.ctx, r.session, r.reqConn, proto.MessageServerResponse, false, &mt.MsgsStateInfo{
		ReqMsgID: r.msgID,
		Info:     info,
	})
}

func (g *Gateway) handleDestroyAuthKey(r *reqCtx) error {
	if _, err := r.buf.ID(); err != nil {
		return err
	}
	authKeyID := r.session.AuthKeyID64
	permID := g.permKeyForAuthKey(authKeyID)
	uid := r.session.getUserUID()
	_, _, _, _, _, _, dbSid := r.session.getClientMeta()
	if dbSid == "" && permID != 0 {
		dbSid = mtSessionIDForPermKey(permID)
	}

	// Send destroy_auth_key_ok BEFORE purging in-memory key so response encrypts cleanly.
	err := g.sendResult(r, destroyAuthKeyOk{})

	if uid != "" && dbSid != "" {
		_ = g.store.RevokeSession(r.ctx, uid, dbSid)
		g.InvalidateAuthCacheForSession(dbSid)
	} else if uid != "" {
		g.InvalidateAuthCacheForUser(uid)
	}
	if g.store != nil {
		if permID != 0 && uid != "" {
			_ = g.store.DeleteMTProtoKeysByPermID(r.ctx, permID, uid)
		}
		if authKeyID != 0 {
			_ = g.store.DeleteMTProtoAuthKey(r.ctx, authKeyID)
		}
	}
	g.bindSessionUser(r.ctx, r.session, "")
	g.mu.Lock()
	g.deleteAuthKeyLocked(authKeyID)
	if permID != 0 {
		if siblings := g.permAuthKeys[permID]; siblings != nil {
			sibList := make([]int64, 0, len(siblings))
			for k := range siblings {
				sibList = append(sibList, k)
			}
			for _, k := range sibList {
				g.deleteAuthKeyLocked(k)
			}
		}
		g.deleteAuthKeyLocked(permID)
	}
	g.mu.Unlock()
	if permID != 0 || dbSid != "" {
		g.markRevoked(permID, dbSid)
	}
	return err
}

type randIDCacheEntry struct {
	rawTL     []byte
	expiresAt time.Time
}

type randIDFlight struct {
	done  chan struct{}
	rawTL []byte
	err   error
}

func cloneUpdatesFromTL(raw []byte) (tg.UpdatesClass, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var b bin.Buffer
	b.Buf = append([]byte(nil), raw...)
	return tg.DecodeUpdates(&b)
}

func encodeUpdatesToTL(upd tg.UpdatesClass) ([]byte, error) {
	if upd == nil {
		return nil, nil
	}
	var b bin.Buffer
	if err := upd.Encode(&b); err != nil {
		return nil, err
	}
	return append([]byte(nil), b.Buf...), nil
}

// --- 5-minute (uid, random_id) idempotency cache + in-flight singleflight ---

// doWithRandomID deduplicates both concurrent in-flight and recent (5-minute) sends
// sharing the same (uid, randomID), guaranteeing at-most-once persistence and returning
// an isolated tg.UpdatesClass copy per caller (eliminating concurrent gotd SetFlags data races).
func (g *Gateway) doWithRandomID(ctx context.Context, uid string, randomID int64, fn func() (tg.UpdatesClass, error)) (tg.UpdatesClass, error) {
	if uid == "" || randomID == 0 {
		return fn()
	}
	key := fmt.Sprintf("%s:%d", uid, randomID)
	for {
		now := time.Now()
		g.randIDMu.Lock()
		if ent, ok := g.randIDCache[key]; ok {
			if !now.After(ent.expiresAt) {
				raw := ent.rawTL
				g.randIDMu.Unlock()
				if cloned, err := cloneUpdatesFromTL(raw); err == nil && cloned != nil {
					return cloned, nil
				}
			} else {
				delete(g.randIDCache, key)
			}
		}
		if fl, ok := g.randIDInFlight[key]; ok {
			g.randIDMu.Unlock()
			select {
			case <-fl.done:
				if fl.err == nil && len(fl.rawTL) > 0 {
					if cloned, err := cloneUpdatesFromTL(fl.rawTL); err == nil && cloned != nil {
						return cloned, nil
					}
				}
				// Leader failed or panicked: retry acquisition cleanly.
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if g.randIDInFlight == nil {
			g.randIDInFlight = make(map[string]*randIDFlight, 64)
		}
		fl := &randIDFlight{done: make(chan struct{})}
		g.randIDInFlight[key] = fl
		g.randIDMu.Unlock()

		var upd tg.UpdatesClass
		var err error
		finished := false
		func() {
			defer func() {
				if !finished {
					g.randIDMu.Lock()
					delete(g.randIDInFlight, key)
					close(fl.done)
					g.randIDMu.Unlock()
				}
			}()
			upd, err = fn()
			var rawTL []byte
			if err == nil && upd != nil {
				rawTL, _ = encodeUpdatesToTL(upd)
			}
			fl.rawTL = rawTL
			fl.err = err
			g.randIDMu.Lock()
			delete(g.randIDInFlight, key)
			if err == nil && len(rawTL) > 0 {
				if g.randIDCache == nil {
					g.randIDCache = make(map[string]randIDCacheEntry, 1024)
				}
				if len(g.randIDCache) >= randomIDCacheMax {
					for k, v := range g.randIDCache {
						if now.After(v.expiresAt) {
							delete(g.randIDCache, k)
						}
					}
					if len(g.randIDCache) >= randomIDCacheMax {
						g.randIDCache = make(map[string]randIDCacheEntry, 1024)
					}
				}
				g.randIDCache[key] = randIDCacheEntry{
					rawTL:     rawTL,
					expiresAt: time.Now().Add(randomIDCacheTTL),
				}
			}
			close(fl.done)
			finished = true
			g.randIDMu.Unlock()
		}()
		return upd, err
	}
}

func (g *Gateway) getCachedRandomIDResult(uid string, randomID int64) (tg.UpdatesClass, bool) {
	if uid == "" || randomID == 0 {
		return nil, false
	}
	key := fmt.Sprintf("%s:%d", uid, randomID)
	now := time.Now()
	g.randIDMu.Lock()
	ent, ok := g.randIDCache[key]
	if !ok || now.After(ent.expiresAt) {
		if ok {
			delete(g.randIDCache, key)
		}
		g.randIDMu.Unlock()
		return nil, false
	}
	raw := ent.rawTL
	g.randIDMu.Unlock()
	cloned, err := cloneUpdatesFromTL(raw)
	if err != nil || cloned == nil {
		return nil, false
	}
	return cloned, true
}

func (g *Gateway) putCachedRandomIDResult(uid string, randomID int64, upd tg.UpdatesClass) {
	if uid == "" || randomID == 0 || upd == nil {
		return
	}
	raw, err := encodeUpdatesToTL(upd)
	if err != nil || len(raw) == 0 {
		return
	}
	key := fmt.Sprintf("%s:%d", uid, randomID)
	now := time.Now()
	g.randIDMu.Lock()
	defer g.randIDMu.Unlock()
	if g.randIDCache == nil {
		g.randIDCache = make(map[string]randIDCacheEntry, 1024)
	}
	if len(g.randIDCache) >= randomIDCacheMax {
		for k, v := range g.randIDCache {
			if now.After(v.expiresAt) {
				delete(g.randIDCache, k)
			}
		}
		if len(g.randIDCache) >= randomIDCacheMax {
			g.randIDCache = make(map[string]randIDCacheEntry, 1024)
		}
	}
	g.randIDCache[key] = randIDCacheEntry{
		rawTL:     raw,
		expiresAt: now.Add(randomIDCacheTTL),
	}
}

// --- Per-channel serialized MTProto bridge workers ---

func (g *Gateway) startBridgeWorkers() {
	for i := 0; i < ptsBridgeShardCount; i++ {
		ch := make(chan func(), ptsBridgeQueueDepth)
		g.bridgeShards[i] = ch
		g.bridgeWG.Add(1)
		go func(q chan func()) {
			defer g.bridgeWG.Done()
			for fn := range q {
				if fn != nil {
					fn()
				}
			}
		}(ch)
	}
}

// Close gracefully closes all bridge worker shards and waits for in-flight bridge tasks to drain (R25-SRV-17).
func (g *Gateway) Close() {
	if g == nil {
		return
	}
	g.bridgeCloseOnce.Do(func() {
		g.bridgeMu.Lock()
		g.bridgeClosed.Store(true)
		for i := 0; i < ptsBridgeShardCount; i++ {
			if g.bridgeShards[i] != nil {
				close(g.bridgeShards[i])
				g.bridgeShards[i] = nil
			}
		}
		g.bridgeMu.Unlock()
		g.bridgeWG.Wait()
	})
}

func (g *Gateway) enqueueBridgeTask(channelKey string, fn func()) {
	if fn == nil || g.bridgeClosed.Load() {
		return
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(channelKey))
	idx := h.Sum32() % ptsBridgeShardCount

	g.bridgeMu.RLock()
	if g.bridgeClosed.Load() {
		g.bridgeMu.RUnlock()
		return
	}
	shard := g.bridgeShards[idx]
	if shard == nil {
		g.bridgeMu.RUnlock()
		fn()
		return
	}
	select {
	case shard <- fn:
		g.bridgeMu.RUnlock()
		return
	default:
		g.bridgeMu.RUnlock()
		// Under extreme saturation, run inline rather than dropping updates
		fn()
	}
}

// --- Persistent PTS state & log helpers (never regresses across restarts) ---

func userPtsScope(uid string) string    { return "u:" + uid }
func userQtsScope(uid string) string    { return "qts:" + uid }
func channelPtsScope(gid string) string { return "c:" + gid }

func (g *Gateway) seedScopePts(scopeKey string) int64 {
	if g.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		persisted, err := g.store.GetMTProtoPtsState(ctx, scopeKey)
		cancel()
		if err == nil && persisted > 0 {
			return persisted
		}
	}
	if strings.HasPrefix(scopeKey, "qts:") {
		return 0
	}
	return defaultInitialPts
}

func (g *Gateway) maybePrunePtsLogAsync() {
	if g.store == nil {
		return
	}
	if g.ptsWrites.Add(1)%500 != 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = g.store.PruneMTProtoPtsLog(ctx, ptsLogKeepPerScope, ptsLogMaxAge)
	}()
}

func (g *Gateway) advanceScopePts(ctx context.Context, scopeKey string, counter *atomic.Int64, delta int, entry *models.MTProtoPtsLogEntry) int {
	if delta < 0 {
		delta = 0
	}
	cur := counter.Load()
	if g.store != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		next, err := g.store.AdvanceMTProtoPts(pctx, scopeKey, delta, cur, entry)
		cancel()
		if err == nil && next > 0 {
			for {
				old := counter.Load()
				if next <= old || counter.CompareAndSwap(old, next) {
					break
				}
			}
			if entry != nil {
				g.maybePrunePtsLogAsync()
			}
			return int(next)
		}
	}
	return int(counter.Add(int64(delta)))
}

func (g *Gateway) advanceUserPtsLogged(ctx context.Context, uid string, delta int, entry *models.MTProtoPtsLogEntry) int {
	if delta <= 0 {
		delta = 1
	}
	c := g.getUserPtsCounter(uid)
	return g.advanceScopePts(ctx, userPtsScope(uid), c, delta, entry)
}

type qtsLogPollVotePayload struct {
	PollID   int64    `json:"poll_id"`
	VoterUID string   `json:"voter_uid"`
	Options  [][]byte `json:"options,omitempty"`
}

func (g *Gateway) advanceUserQtsLogged(ctx context.Context, uid string, delta int, entry *models.MTProtoPtsLogEntry) int {
	if delta <= 0 {
		delta = 1
	}
	c := g.getUserQtsCounter(uid)
	return g.advanceScopePts(ctx, userQtsScope(uid), c, delta, entry)
}

func (g *Gateway) logUserQtsPollVote(ctx context.Context, creatorUID string, pollID int64, voterUID string, options [][]byte) int {
	raw, _ := json.Marshal(qtsLogPollVotePayload{
		PollID:   pollID,
		VoterUID: voterUID,
		Options:  options,
	})
	return g.advanceUserQtsLogged(ctx, creatorUID, 1, &models.MTProtoPtsLogEntry{
		Kind:        "poll_vote",
		ChannelID:   voterUID,
		ChannelType: models.ChannelTypePerson,
		PtsCount:    1,
		PayloadJSON: string(raw),
	})
}

func (g *Gateway) advanceChannelPtsLogged(ctx context.Context, gid string, delta int, entry *models.MTProtoPtsLogEntry) int {
	if delta <= 0 {
		delta = 1
	}
	c := g.getChannelPtsCounter(gid)
	return g.advanceScopePts(ctx, channelPtsScope(gid), c, delta, entry)
}

func (g *Gateway) logUserPtsMessage(ctx context.Context, uid, kind string, audit *models.AuditMessage) int {
	var entry *models.MTProtoPtsLogEntry
	if audit != nil {
		tgID := audit.TGMsgID
		if tgID == 0 && audit.MessageID != "" {
			tgID = g.idMap.MsgID(audit.MessageID)
		}
		entry = &models.MTProtoPtsLogEntry{
			Kind:        kind,
			ChannelID:   audit.ChannelID,
			ChannelType: audit.ChannelType,
			MessageID:   audit.MessageID,
			TGMsgID:     int64(tgID),
			PtsCount:    1,
		}
	}
	return g.advanceUserPtsLogged(ctx, uid, 1, entry)
}

func (g *Gateway) logChannelPtsMessage(ctx context.Context, gid, kind string, audit *models.AuditMessage) int {
	var entry *models.MTProtoPtsLogEntry
	if audit != nil {
		tgID := audit.TGMsgID
		if tgID == 0 && audit.MessageID != "" {
			tgID = g.idMap.MsgID(audit.MessageID)
		}
		entry = &models.MTProtoPtsLogEntry{
			Kind:        kind,
			ChannelID:   gid,
			ChannelType: models.ChannelTypeGroup,
			MessageID:   audit.MessageID,
			TGMsgID:     int64(tgID),
			PtsCount:    1,
		}
	}
	return g.advanceChannelPtsLogged(ctx, gid, 1, entry)
}

func (g *Gateway) logUserPtsDelete(ctx context.Context, uid string, tgIDs []int, delta int) int {
	if delta <= 0 {
		delta = maxInt(len(tgIDs), 1)
	}
	raw, _ := json.Marshal(ptsLogDeletePayload{TGIDs: tgIDs})
	return g.advanceUserPtsLogged(ctx, uid, delta, &models.MTProtoPtsLogEntry{
		Kind:        "delete_messages",
		ChannelType: models.ChannelTypePerson,
		PtsCount:    delta,
		PayloadJSON: string(raw),
	})
}

func (g *Gateway) logChannelPtsDelete(ctx context.Context, gid string, tgIDs []int, delta int) int {
	if delta <= 0 {
		delta = maxInt(len(tgIDs), 1)
	}
	raw, _ := json.Marshal(ptsLogDeletePayload{TGIDs: tgIDs})
	return g.advanceChannelPtsLogged(ctx, gid, delta, &models.MTProtoPtsLogEntry{
		Kind:        "delete_messages",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		PtsCount:    delta,
		PayloadJSON: string(raw),
	})
}

func (g *Gateway) logUserPtsRead(ctx context.Context, uid, kind, peerUID string, maxID int) int {
	raw, _ := json.Marshal(ptsLogReadPayload{PeerUID: peerUID, MaxID: maxID})
	return g.advanceUserPtsLogged(ctx, uid, 1, &models.MTProtoPtsLogEntry{
		Kind:        kind,
		ChannelID:   peerUID,
		ChannelType: models.ChannelTypePerson,
		TGMsgID:     int64(maxID),
		PtsCount:    1,
		PayloadJSON: string(raw),
	})
}

func (g *Gateway) logUserPtsPin(ctx context.Context, uid, peerUID string, tgIDs []int, pinned bool) int {
	raw, _ := json.Marshal(ptsLogPinPayload{Pinned: pinned, PeerUID: peerUID, TGIDs: tgIDs})
	return g.advanceUserPtsLogged(ctx, uid, 1, &models.MTProtoPtsLogEntry{
		Kind:        "pinned_messages",
		ChannelID:   peerUID,
		ChannelType: models.ChannelTypePerson,
		PtsCount:    1,
		PayloadJSON: string(raw),
	})
}

type ptsLogNoForwardsPayload struct {
	ActorUID  string `json:"actor_uid,omitempty"`
	PeerUID   string `json:"peer_uid,omitempty"`
	SvcMsgID  int    `json:"svc_msg_id,omitempty"`
	PrevValue bool   `json:"prev_value"`
	Enabled   bool   `json:"enabled"`
}

func (g *Gateway) logUserPtsNoForwards(ctx context.Context, uid, actorUID, peerUID string, svcMsgID int, prevValue, enabled bool) int {
	raw, _ := json.Marshal(ptsLogNoForwardsPayload{
		ActorUID:  actorUID,
		PeerUID:   peerUID,
		SvcMsgID:  svcMsgID,
		PrevValue: prevValue,
		Enabled:   enabled,
	})
	return g.advanceUserPtsLogged(ctx, uid, 1, &models.MTProtoPtsLogEntry{
		Kind:        "noforwards_toggle",
		ChannelID:   peerUID,
		ChannelType: models.ChannelTypePerson,
		TGMsgID:     int64(svcMsgID),
		PtsCount:    1,
		PayloadJSON: string(raw),
	})
}

func (g *Gateway) logChannelPtsPin(ctx context.Context, gid string, tgIDs []int, pinned bool) int {
	raw, _ := json.Marshal(ptsLogPinPayload{Pinned: pinned, TGIDs: tgIDs})
	return g.advanceChannelPtsLogged(ctx, gid, 1, &models.MTProtoPtsLogEntry{
		Kind:        "pinned_messages",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		PtsCount:    1,
		PayloadJSON: string(raw),
	})
}

func (g *Gateway) logChannelPtsRead(ctx context.Context, gid, readerUID string, maxID int) int {
	raw, _ := json.Marshal(ptsLogReadPayload{PeerUID: readerUID, MaxID: maxID})
	return g.advanceChannelPtsLogged(ctx, gid, 1, &models.MTProtoPtsLogEntry{
		Kind:        "read_inbox",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		TGMsgID:     int64(maxID),
		PtsCount:    1,
		PayloadJSON: string(raw),
	})
}

func (g *Gateway) computeStillUnreadCount(ctx context.Context, viewerUID, channelKey string, channelType uint8, maxID int) int {
	if g.store == nil || viewerUID == "" || channelKey == "" {
		return 0
	}
	settings, _ := g.store.GetSettings(ctx)
	excludeRecalled := !g.shouldRetainRecalledForViewer(ctx, settings, viewerUID)
	msgs, _, err := g.store.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
		ChannelID:       channelKey,
		ChannelType:     channelType,
		MinID:           maxID,
		Limit:           100,
		ViewerUID:       viewerUID,
		ExcludeRecalled: excludeRecalled,
	})
	if err != nil || len(msgs) == 0 {
		return 0
	}
	unread := 0
	for i := range msgs {
		if msgs[i].FromUID != viewerUID {
			unread++
		}
	}
	return unread
}

func (g *Gateway) populateDialogUnreadMentions(ctx context.Context, me *models.User, dlg *tg.Dialog, channelKey string, channelType uint8, isSaved bool) {
	if g.store == nil || me == nil || dlg == nil || isSaved || channelKey == "" || me.Username == "" {
		return
	}
	mentions, err := g.store.ListUnreadMentions(ctx, me.UID, me.Username, channelKey, channelType, 100)
	if err == nil && len(mentions) > 0 {
		dlg.UnreadMentionsCount = len(mentions)
	}
}

func (g *Gateway) isAuditHiddenForViewer(
	ctx context.Context,
	viewerUID string,
	audit *models.AuditMessage,
	hiddenCache map[string]map[string]struct{},
	clearCache map[string]*time.Time,
) bool {
	if g.store == nil || viewerUID == "" || audit == nil || audit.ChannelID == "" {
		return false
	}
	if audit.ExpiresAt != nil && !audit.ExpiresAt.IsZero() && !audit.ExpiresAt.After(time.Now().UTC()) {
		return true
	}
	hiddenSet, ok := hiddenCache[audit.ChannelID]
	if !ok {
		var err error
		hiddenSet, err = g.store.ListHiddenMessageIDs(ctx, viewerUID, audit.ChannelID)
		if err != nil || hiddenSet == nil {
			hiddenSet = map[string]struct{}{}
		}
		hiddenCache[audit.ChannelID] = hiddenSet
	}
	if _, hidden := hiddenSet[audit.MessageID]; hidden {
		return true
	}
	clearedBefore, cOk := clearCache[audit.ChannelID]
	if !cOk {
		cw, err := g.store.GetUserChannelClearWatermark(ctx, viewerUID, audit.ChannelID)
		if err == nil {
			clearedBefore = cw
		}
		clearCache[audit.ChannelID] = clearedBefore
	}
	if clearedBefore != nil && !audit.CreatedAt.After(*clearedBefore) {
		return true
	}
	if audit.ChannelType == models.ChannelTypeGroup && audit.FromUID != viewerUID {
		if grp, gErr := g.store.GetGroup(ctx, audit.ChannelID); gErr == nil && grp != nil && grp.PreHistoryHidden && !grp.IsActiveOwner(viewerUID) {
			isSysAdmin := false
			if u, uErr := g.store.GetUserByUID(ctx, viewerUID); uErr == nil && u != nil && models.IsAdminRole(u.Role) {
				isSysAdmin = true
			}
			if !isSysAdmin {
				mi, mErr := g.store.GetGroupMemberInfo(ctx, audit.ChannelID, viewerUID)
				if mErr != nil || mi == nil {
					// Round 25 (R25-SRV-06): Non-members MUST NOT view or forward pre_history_hidden group messages!
					return true
				}
				if mi.Role != "owner" && mi.Role != "admin" {
					if !mi.JoinedAt.IsZero() && audit.CreatedAt.Before(mi.JoinedAt) {
						return true
					}
				}
			}
		}
	}
	return false
}

func (g *Gateway) loadChannelDialogSummary(ctx context.Context, me *models.User, gid string) models.DialogSummary {
	var summary models.DialogSummary
	allowDrafts := g.isFeatureAllowed(ctx, me, "allow_cloud_drafts")
	found := false
	for _, archived := range []bool{false, true} {
		if list, _, err := g.store.ListDialogs(ctx, me.UID, archived, "", 500); err == nil {
			for _, d := range list {
				if d.ChannelType == models.ChannelTypeGroup && d.ChannelID == gid {
					summary = d
					found = true
					break
				}
			}
		}
		if found {
			break
		}
	}
	if !found {
		summary.ChannelID = gid
		summary.ChannelType = models.ChannelTypeGroup
		pref := g.loadChannelPref(ctx, me.UID, gid, models.ChannelTypeGroup)
		summary.IsPinned = pref.IsPinned
		summary.IsArchived = pref.IsArchived
		summary.IsMuted = pref.IsMuted
		summary.MarkedUnread = pref.MarkedUnread
		if allowDrafts {
			if drafts, err := g.store.ListDrafts(ctx, me.UID); err == nil {
				for _, dr := range drafts {
					if dr.ChannelType == models.ChannelTypeGroup && dr.ChannelID == gid {
						summary.DraftText = dr.Text
						summary.DraftReplyTo = dr.ReplyToMsgID
						break
					}
				}
			}
		}
	}
	if summary.LastReadInboxMsgID == "" || summary.LastReadOutboxMsgID == "" {
		if readStates, rErr := g.store.GetChannelReadStates(ctx, gid, models.ChannelTypeGroup); rErr == nil {
			var bestOutAt time.Time
			for uid, rs := range readStates {
				if uid == me.UID {
					if summary.LastReadInboxMsgID == "" && rs.LastReadMsgID != "" {
						summary.LastReadInboxMsgID = rs.LastReadMsgID
					}
				} else if rs.LastReadMsgID != "" && (bestOutAt.IsZero() || rs.LastReadMsgTS.After(bestOutAt)) {
					bestOutAt = rs.LastReadMsgTS
					if summary.LastReadOutboxMsgID == "" {
						summary.LastReadOutboxMsgID = rs.LastReadMsgID
					}
				}
			}
		}
	}
	if !found {
		readInID := 0
		if summary.LastReadInboxMsgID != "" {
			readInID = g.idMap.LookupMsgID(summary.LastReadInboxMsgID)
		}
		summary.UnreadCount = g.computeStillUnreadCount(ctx, me.UID, gid, models.ChannelTypeGroup, readInID)
	}
	if !allowDrafts {
		summary.DraftText = ""
		summary.DraftReplyTo = ""
	}
	return summary
}

// --- Exact updates.getDifference & updates.getChannelDifference replay ---

func (g *Gateway) appendQtsUpdates(ctx context.Context, me *models.User, reqQts, curQts int, otherUpds *[]tg.UpdateClass, userMap map[int64]*tg.User) {
	if g.store == nil || reqQts >= curQts {
		return
	}
	entries, err := g.store.ListMTProtoPtsLog(ctx, userQtsScope(me.UID), int64(reqQts), 100)
	if err != nil || len(entries) == 0 {
		return
	}
	for _, e := range entries {
		switch e.Kind {
		case "poll_vote":
			var pv qtsLogPollVotePayload
			if json.Unmarshal([]byte(e.PayloadJSON), &pv) == nil && pv.PollID != 0 && pv.VoterUID != "" {
				voterTGID := g.idMap.UserID(ctx, g.store, pv.VoterUID)
				*otherUpds = append(*otherUpds, &tg.UpdateMessagePollVote{
					PollID:  pv.PollID,
					Peer:    &tg.PeerUser{UserID: voterTGID},
					Options: pv.Options,
					Qts:     int(e.Pts),
				})
				if u, uErr := g.store.GetUserByUID(ctx, pv.VoterUID); uErr == nil && u != nil {
					tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
					userMap[tu.ID] = tu
				}
			}
		}
	}
}

func (g *Gateway) handleGetDifferenceV46(ctx context.Context, me *models.User, req *tg.UpdatesGetDifferenceRequest) tg.UpdatesDifferenceClass {
	curPts := g.currentUserPts(me.UID)
	now := int(time.Now().Unix())
	qts := g.currentUserQts(me.UID)

	if req.Pts >= curPts && req.Qts >= qts {
		return &tg.UpdatesDifferenceEmpty{Date: now, Seq: 0}
	}

	if req.Pts >= curPts && req.Qts < qts {
		userMap := map[int64]*tg.User{}
		meTG := g.mapUser(ctx, me, me.UID, true)
		userMap[meTG.ID] = meTG
		var otherUpds []tg.UpdateClass
		g.appendQtsUpdates(ctx, me, req.Qts, qts, &otherUpds, userMap)
		return &tg.UpdatesDifference{
			OtherUpdates: otherUpds,
			Users:        mapValuesUsers(userMap),
			State: tg.UpdatesState{
				Pts:  curPts,
				Qts:  qts,
				Date: now,
				Seq:  0,
			},
		}
	}

	if req.PtsTotalLimit > 0 && req.Pts > 0 && (curPts-req.Pts) > req.PtsTotalLimit {
		return &tg.UpdatesDifferenceTooLong{Pts: curPts}
	}

	const pageLimit = 100
	scopeKey := userPtsScope(me.UID)
	entries, err := g.store.ListMTProtoPtsLog(ctx, scopeKey, int64(req.Pts), pageLimit+1)
	minPts, logCount, floorErr := g.store.GetMTProtoPtsLogFloor(ctx, scopeKey)
	hasMore := false
	if err == nil && len(entries) > pageLimit {
		hasMore = true
		entries = entries[:pageLimit]
	}

	// P0-2 / Round 25 (R25-SRV-13): Always detect pruned-floor gaps (both age-pruned and capacity-pruned)
	// whenever logCount > 0 so offline clients never silently skip pruned messages.
	if len(entries) > 0 && floorErr == nil && logCount > 0 {
		firstCount := int64(maxInt(entries[0].PtsCount, 1))
		if minPts > defaultInitialPts+firstCount && int64(req.Pts) < minPts-firstCount {
			return &tg.UpdatesDifferenceTooLong{Pts: curPts}
		}
	}
	if len(entries) == 0 {
		if req.Pts <= 0 || logCount > 0 || (curPts-req.Pts) > 2000 {
			return &tg.UpdatesDifferenceTooLong{Pts: curPts}
		}
		// If no pts_log entries exist yet but DM history exists (pre-v4.6), force a clean resync instead of mixing namespaces.
		if sums, _, sErr := g.store.ListDialogs(ctx, me.UID, false, "", 20); sErr == nil {
			for _, d := range sums {
				if d.ChannelType == models.ChannelTypePerson && d.LastMessage != nil {
					return &tg.UpdatesDifferenceTooLong{Pts: curPts}
				}
			}
		}
		userMap := map[int64]*tg.User{}
		var otherUpds []tg.UpdateClass
		g.appendQtsUpdates(ctx, me, req.Qts, qts, &otherUpds, userMap)
		return &tg.UpdatesDifference{
			OtherUpdates: otherUpds,
			Users:        mapValuesUsers(userMap),
			State: tg.UpdatesState{
				Pts:  curPts,
				Qts:  qts,
				Date: now,
				Seq:  0,
			},
		}
	}

	settings, _ := g.store.GetSettings(ctx)
	retainRecalled := g.shouldRetainRecalledForViewer(ctx, settings, me.UID)
	hiddenCache := make(map[string]map[string]struct{}, 8)
	clearCache := make(map[string]*time.Time, 8)

	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG

	var newMsgs []tg.MessageClass
	var otherUpds []tg.UpdateClass
	lastReplayedPts := req.Pts

	for _, e := range entries {
		if int(e.Pts) > lastReplayedPts {
			lastReplayedPts = int(e.Pts)
		}
		ptsCount := e.PtsCount
		if ptsCount <= 0 {
			ptsCount = 1
		}
		switch e.Kind {
		case "new_message":
			if e.MessageID != "" {
				if audit, err := g.store.GetAuditMessage(ctx, e.MessageID); err == nil && audit != nil {
					if audit.IsRecalled && !retainRecalled {
						continue
					}
					if g.isAuditHiddenForViewer(ctx, me.UID, audit, hiddenCache, clearCache) {
						continue
					}
					m, us, cs := g.mapAuditMessageClass(ctx, audit, me.UID)
					newMsgs = append(newMsgs, m)
					collectUsersAndChats(userMap, chatMap, us, cs)
					g.ensureMessageClassPeersPopulated(ctx, me.UID, m, userMap, chatMap)
				}
			}
		case "edit_message":
			if e.MessageID != "" {
				if audit, err := g.store.GetAuditMessage(ctx, e.MessageID); err == nil && audit != nil {
					if g.isAuditHiddenForViewer(ctx, me.UID, audit, hiddenCache, clearCache) {
						continue
					}
					if audit.IsRecalled && !retainRecalled {
						tgID := audit.TGMsgID
						if tgID <= 0 {
							tgID = g.idMap.LookupMsgID(audit.MessageID)
						}
						if tgID > 0 {
							otherUpds = append(otherUpds, &tg.UpdateDeleteMessages{
								Messages: []int{tgID},
								Pts:      int(e.Pts),
								PtsCount: ptsCount,
							})
						}
						continue
					}
					m, us, cs := g.mapAuditMessageClass(ctx, audit, me.UID)
					otherUpds = append(otherUpds, &tg.UpdateEditMessage{
						Message:  m,
						Pts:      int(e.Pts),
						PtsCount: ptsCount,
					})
					collectUsersAndChats(userMap, chatMap, us, cs)
					g.ensureMessageClassPeersPopulated(ctx, me.UID, m, userMap, chatMap)
				}
			}
		case "delete_messages":
			var dp ptsLogDeletePayload
			_ = json.Unmarshal([]byte(e.PayloadJSON), &dp)
			if len(dp.TGIDs) > 0 {
				otherUpds = append(otherUpds, &tg.UpdateDeleteMessages{
					Messages: dp.TGIDs,
					Pts:      int(e.Pts),
					PtsCount: ptsCount,
				})
			}
		case "read_inbox":
			var rp ptsLogReadPayload
			_ = json.Unmarshal([]byte(e.PayloadJSON), &rp)
			peerUID := rp.PeerUID
			if peerUID == "" {
				peerUID = e.ChannelID
			}
			if peerUID != "" {
				peerTGID := g.idMap.UserID(ctx, g.store, peerUID)
				dmKey := auditChannelKey(me.UID, peerUID, models.ChannelTypePerson)
				stillUnread := g.computeStillUnreadCount(ctx, me.UID, dmKey, models.ChannelTypePerson, rp.MaxID)
				otherUpds = append(otherUpds, &tg.UpdateReadHistoryInbox{
					Peer:             &tg.PeerUser{UserID: peerTGID},
					MaxID:            rp.MaxID,
					StillUnreadCount: stillUnread,
					Pts:              int(e.Pts),
					PtsCount:         ptsCount,
				})
				if u, err := g.store.GetUserByUID(ctx, peerUID); err == nil && u != nil {
					tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
					userMap[tu.ID] = tu
				}
			}
		case "read_outbox":
			var rp ptsLogReadPayload
			_ = json.Unmarshal([]byte(e.PayloadJSON), &rp)
			peerUID := rp.PeerUID
			if peerUID == "" {
				peerUID = e.ChannelID
			}
			if peerUID != "" {
				peerTGID := g.idMap.UserID(ctx, g.store, peerUID)
				otherUpds = append(otherUpds, &tg.UpdateReadHistoryOutbox{
					Peer:     &tg.PeerUser{UserID: peerTGID},
					MaxID:    rp.MaxID,
					Pts:      int(e.Pts),
					PtsCount: ptsCount,
				})
				if u, err := g.store.GetUserByUID(ctx, peerUID); err == nil && u != nil {
					tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
					userMap[tu.ID] = tu
				}
			}
		case "pinned_messages":
			var pp ptsLogPinPayload
			_ = json.Unmarshal([]byte(e.PayloadJSON), &pp)
			peerUID := pp.PeerUID
			if peerUID == "" {
				peerUID = e.ChannelID
			}
			if peerUID != "" {
				peerTGID := g.idMap.UserID(ctx, g.store, peerUID)
				otherUpds = append(otherUpds, &tg.UpdatePinnedMessages{
					Pinned:   pp.Pinned,
					Peer:     &tg.PeerUser{UserID: peerTGID},
					Messages: pp.TGIDs,
					Pts:      int(e.Pts),
					PtsCount: ptsCount,
				})
			}
		case "read_contents":
			var dp ptsLogDeletePayload
			_ = json.Unmarshal([]byte(e.PayloadJSON), &dp)
			if len(dp.TGIDs) > 0 {
				otherUpds = append(otherUpds, &tg.UpdateReadMessagesContents{
					Messages: dp.TGIDs,
					Pts:      int(e.Pts),
					PtsCount: ptsCount,
				})
			}
		case "noforwards_toggle":
			var np ptsLogNoForwardsPayload
			_ = json.Unmarshal([]byte(e.PayloadJSON), &np)
			if np.ActorUID != "" && np.PeerUID != "" {
				svcID := np.SvcMsgID
				if svcID <= 0 {
					svcID = int(e.TGMsgID)
				}
				if upds := g.build1v1NoForwardsUpdates(ctx, me.UID, np.ActorUID, np.PeerUID, svcID, int(e.Pts), np.PrevValue, np.Enabled); upds != nil {
					for _, u := range upds.Updates {
						if nm, ok := u.(*tg.UpdateNewMessage); ok && nm.Message != nil {
							newMsgs = append(newMsgs, nm.Message)
						} else {
							otherUpds = append(otherUpds, u)
						}
					}
					collectUsersAndChats(userMap, chatMap, upds.Users, upds.Chats)
				}
			}
		}
	}

	if hasMore && lastReplayedPts < curPts {
		return &tg.UpdatesDifferenceSlice{
			NewMessages:  newMsgs,
			OtherUpdates: otherUpds,
			Chats:        mapValuesChats(chatMap),
			Users:        mapValuesUsers(userMap),
			IntermediateState: tg.UpdatesState{
				Pts:  lastReplayedPts,
				Qts:  req.Qts,
				Date: now,
				Seq:  0,
			},
		}
	}

	g.appendQtsUpdates(ctx, me, req.Qts, qts, &otherUpds, userMap)
	return &tg.UpdatesDifference{
		NewMessages:  newMsgs,
		OtherUpdates: otherUpds,
		Chats:        mapValuesChats(chatMap),
		Users:        mapValuesUsers(userMap),
		State: tg.UpdatesState{
			Pts:  curPts,
			Qts:  qts,
			Date: now,
			Seq:  0,
		},
	}
}

func msgInRanges(id int, ranges []tg.MessageRange) bool {
	if len(ranges) == 0 {
		return true
	}
	for _, r := range ranges {
		if id >= r.MinID && id <= r.MaxID {
			return true
		}
	}
	return false
}

func (g *Gateway) handleGetChannelDifferenceV46(ctx context.Context, me *models.User, ch *tg.InputChannel, gid string, req *tg.UpdatesGetChannelDifferenceRequest) tg.UpdatesChannelDifferenceClass {
	pts := g.currentChannelPts(gid)
	limit := req.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var ranges []tg.MessageRange
	if flt, ok := req.Filter.(*tg.ChannelMessagesFilter); ok && flt != nil {
		ranges = flt.Ranges
	}

	if req.Pts >= pts && req.Pts > 0 {
		return &tg.UpdatesChannelDifferenceEmpty{
			Final: true,
			Pts:   pts,
		}
	}

	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	if grp, err := g.store.GetGroup(ctx, gid); err == nil && grp != nil {
		tgCh := g.mapChannel(ctx, grp, me.UID)
		chatMap[tgCh.ID] = tgCh
	}

	settings, _ := g.store.GetSettings(ctx)
	retainRecalled := g.shouldRetainRecalledForViewer(ctx, settings, me.UID)
	hiddenCache := make(map[string]map[string]struct{}, 1)
	clearCache := make(map[string]*time.Time, 1)

	// Try exact pts_log replay first; Round 25 (R25-SRV-13): check pruned-floor gap whenever logCount > 0 (both age-pruned and capacity-pruned).
	scopeKey := channelPtsScope(gid)
	entries, err := g.store.ListMTProtoPtsLog(ctx, scopeKey, int64(req.Pts), limit+1)
	minPts, logCount, floorErr := g.store.GetMTProtoPtsLogFloor(ctx, scopeKey)
	hasLogGap := false
	if err == nil && len(entries) > 0 && floorErr == nil && logCount > 0 {
		firstCount := int64(maxInt(entries[0].PtsCount, 1))
		if minPts > defaultInitialPts+firstCount && int64(req.Pts) < minPts-firstCount {
			hasLogGap = true
		}
	}

	if err == nil && len(entries) > 0 && req.Pts > 0 && !hasLogGap && (pts-req.Pts) <= 2000 {
		hasMore := false
		if len(entries) > limit {
			hasMore = true
			entries = entries[:limit]
		}
		var newMsgs []tg.MessageClass
		var otherUpds []tg.UpdateClass
		lastPts := req.Pts
		for _, e := range entries {
			if int(e.Pts) > lastPts {
				lastPts = int(e.Pts)
			}
			ptsCount := e.PtsCount
			if ptsCount <= 0 {
				ptsCount = 1
			}
			switch e.Kind {
			case "new_message", "topic_create":
				if e.MessageID != "" {
					if audit, err := g.store.GetAuditMessage(ctx, e.MessageID); err == nil && audit != nil {
						if audit.IsRecalled && !retainRecalled {
							continue
						}
						if g.isAuditHiddenForViewer(ctx, me.UID, audit, hiddenCache, clearCache) {
							continue
						}
						m, us, cs := g.mapAuditMessageClass(ctx, audit, me.UID)
						mID, _ := msgClassIDAndDate(m)
						if msgInRanges(mID, ranges) {
							newMsgs = append(newMsgs, m)
							collectUsersAndChats(userMap, chatMap, us, cs)
							g.ensureMessageClassPeersPopulated(ctx, me.UID, m, userMap, chatMap)
						}
					}
				} else if e.Kind == "topic_create" && e.TGMsgID > 0 {
					var tp struct {
						TopicID     string `json:"topic_id"`
						Title       string `json:"title"`
						IconColor   int    `json:"icon_color"`
						IconEmojiID int64  `json:"icon_emoji_id"`
						CreatorUID  string `json:"creator_uid"`
					}
					_ = json.Unmarshal([]byte(e.PayloadJSON), &tp)
					if tp.Title == "" {
						tp.Title = "General"
					}
					if tp.IconColor == 0 {
						tp.IconColor = 0x6FB9F0
					}
					act := &tg.MessageActionTopicCreate{
						Title:     tp.Title,
						IconColor: tp.IconColor,
					}
					if tp.IconEmojiID > 0 {
						act.SetIconEmojiID(tp.IconEmojiID)
					}
					svc := &tg.MessageService{
						ID:     int(e.TGMsgID),
						PeerID: &tg.PeerChannel{ChannelID: ch.ChannelID},
						Date:   int(e.CreatedAt.Unix()),
						Action: act,
					}
					if tp.CreatorUID != "" {
						svc.Out = tp.CreatorUID == me.UID
						svc.SetFromID(&tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, tp.CreatorUID)})
						if u, uErr := g.store.GetUserByUID(ctx, tp.CreatorUID); uErr == nil && u != nil {
							tu := g.mapUser(ctx, u, me.UID, u.UID == me.UID)
							userMap[tu.ID] = tu
						}
					}
					if msgInRanges(svc.ID, ranges) {
						newMsgs = append(newMsgs, svc)
					}
				}
			case "edit_message":
				if e.MessageID != "" {
					if audit, err := g.store.GetAuditMessage(ctx, e.MessageID); err == nil && audit != nil {
						if g.isAuditHiddenForViewer(ctx, me.UID, audit, hiddenCache, clearCache) {
							continue
						}
						if audit.IsRecalled && !retainRecalled {
							tgID := audit.TGMsgID
							if tgID <= 0 {
								tgID = g.idMap.LookupMsgID(audit.MessageID)
							}
							if tgID > 0 && msgInRanges(tgID, ranges) {
								otherUpds = append(otherUpds, &tg.UpdateDeleteChannelMessages{
									ChannelID: ch.ChannelID,
									Messages:  []int{tgID},
									Pts:       int(e.Pts),
									PtsCount:  ptsCount,
								})
							}
							continue
						}
						m, us, cs := g.mapAuditMessageClass(ctx, audit, me.UID)
						mID, _ := msgClassIDAndDate(m)
						if msgInRanges(mID, ranges) {
							otherUpds = append(otherUpds, &tg.UpdateEditChannelMessage{
								Message:  m,
								Pts:      int(e.Pts),
								PtsCount: ptsCount,
							})
							collectUsersAndChats(userMap, chatMap, us, cs)
							g.ensureMessageClassPeersPopulated(ctx, me.UID, m, userMap, chatMap)
						}
					}
				}
			case "delete_messages":
				var dp ptsLogDeletePayload
				_ = json.Unmarshal([]byte(e.PayloadJSON), &dp)
				var matched []int
				for _, tid := range dp.TGIDs {
					if msgInRanges(tid, ranges) {
						matched = append(matched, tid)
					}
				}
				if len(matched) > 0 {
					otherUpds = append(otherUpds, &tg.UpdateDeleteChannelMessages{
						ChannelID: ch.ChannelID,
						Messages:  matched,
						Pts:       int(e.Pts),
						PtsCount:  ptsCount,
					})
				}
			case "pinned_messages":
				var pp ptsLogPinPayload
				_ = json.Unmarshal([]byte(e.PayloadJSON), &pp)
				otherUpds = append(otherUpds, &tg.UpdatePinnedChannelMessages{
					Pinned:    pp.Pinned,
					ChannelID: ch.ChannelID,
					Messages:  pp.TGIDs,
					Pts:       int(e.Pts),
					PtsCount:  ptsCount,
				})
			case "read_inbox":
				var rp ptsLogReadPayload
				_ = json.Unmarshal([]byte(e.PayloadJSON), &rp)
				if rp.PeerUID == me.UID && rp.MaxID > 0 {
					stillUnread := g.computeStillUnreadCount(ctx, me.UID, gid, models.ChannelTypeGroup, rp.MaxID)
					otherUpds = append(otherUpds, &tg.UpdateReadChannelInbox{
						ChannelID:        ch.ChannelID,
						MaxID:            rp.MaxID,
						StillUnreadCount: stillUnread,
						Pts:              int(e.Pts),
					})
				}
			}
		}
		// P0-2: When paginated (Final: false), ALWAYS set Pts to the last emitted log entry's pts
		// so the client's follow-up request advances cleanly instead of skipping remaining pages!
		outPts := pts
		if hasMore {
			outPts = lastPts
		}
		return &tg.UpdatesChannelDifference{
			Final:        !hasMore,
			Pts:          outPts,
			NewMessages:  newMsgs,
			OtherUpdates: otherUpds,
			Chats:        mapValuesChats(chatMap),
			Users:        mapValuesUsers(userMap),
		}
	}

	// P0-2: NEVER pass req.Pts into ListChannelMessagesAfterTGID!
	// For initial sync (req.Pts == 0), huge gap (>2000), empty pts_log, or pruned floor gap,
	// return a SPEC-COMPLIANT UpdatesChannelDifferenceTooLong with real dialog unread/mute/pin via buildTGDialog!
	recent, _, _ := g.store.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
		ChannelID:       gid,
		ChannelType:     models.ChannelTypeGroup,
		Limit:           min(limit, 50),
		ViewerUID:       me.UID,
		ExcludeRecalled: !retainRecalled,
	})
	var topMsgs []tg.MessageClass
	topMsgID := 0
	for i := range recent {
		if recent[i].IsRecalled && !retainRecalled {
			continue
		}
		m, us, cs := g.mapAuditMessageClass(ctx, &recent[i], me.UID)
		mID, _ := msgClassIDAndDate(m)
		if topMsgID == 0 && mID > topMsgID {
			topMsgID = mID
		}
		if !msgInRanges(mID, ranges) {
			continue
		}
		topMsgs = append(topMsgs, m)
		collectUsersAndChats(userMap, chatMap, us, cs)
		g.ensureMessageClassPeersPopulated(ctx, me.UID, m, userMap, chatMap)
	}
	summary := g.loadChannelDialogSummary(ctx, me, gid)
	dlg := g.buildTGDialog(&tg.PeerChannel{ChannelID: ch.ChannelID}, topMsgID, summary, true, gid, false)
	g.populateDialogUnreadMentions(ctx, me, dlg, gid, models.ChannelTypeGroup, false)
	dlg.SetPts(pts)
	dlg.SetFlags()
	return &tg.UpdatesChannelDifferenceTooLong{
		Final:    true,
		Dialog:   dlg,
		Messages: topMsgs,
		Chats:    mapValuesChats(chatMap),
		Users:    mapValuesUsers(userMap),
	}
}

// unused import guard
var _ sync.Locker
