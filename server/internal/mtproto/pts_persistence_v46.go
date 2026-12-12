package mtproto

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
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

type randIDCacheEntry struct {
	updates   tg.UpdatesClass
	expiresAt time.Time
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
	}
	g.bindSessionUser(r.ctx, r.session, "")

	if g.store != nil {
		if authKeyID != 0 {
			_ = g.store.DeleteMTProtoAuthKey(r.ctx, authKeyID)
		}
		if permID != 0 {
			_ = g.store.DeleteMTProtoKeysByPermID(r.ctx, permID)
		}
	}
	g.mu.Lock()
	delete(g.authKeys, authKeyID)
	if permID != 0 {
		delete(g.authKeys, permID)
		for k, ent := range g.authKeys {
			if ent != nil && ent.PermAuthKeyID == permID {
				delete(g.authKeys, k)
			}
		}
	}
	g.mu.Unlock()
	if permID != 0 || dbSid != "" {
		g.markRevoked(permID, dbSid)
	}
	return err
}

// --- 5-minute (uid, random_id) idempotency cache ---

func (g *Gateway) getCachedRandomIDResult(uid string, randomID int64) (tg.UpdatesClass, bool) {
	if uid == "" || randomID == 0 {
		return nil, false
	}
	key := fmt.Sprintf("%s:%d", uid, randomID)
	now := time.Now()
	g.randIDMu.Lock()
	defer g.randIDMu.Unlock()
	ent, ok := g.randIDCache[key]
	if !ok || now.After(ent.expiresAt) {
		if ok {
			delete(g.randIDCache, key)
		}
		return nil, false
	}
	return ent.updates, true
}

func (g *Gateway) putCachedRandomIDResult(uid string, randomID int64, upd tg.UpdatesClass) {
	if uid == "" || randomID == 0 || upd == nil {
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
		updates:   upd,
		expiresAt: now.Add(randomIDCacheTTL),
	}
}

// --- Per-channel serialized MTProto bridge workers ---

func (g *Gateway) startBridgeWorkers() {
	for i := 0; i < ptsBridgeShardCount; i++ {
		ch := make(chan func(), ptsBridgeQueueDepth)
		g.bridgeShards[i] = ch
		go func(q chan func()) {
			for fn := range q {
				if fn != nil {
					fn()
				}
			}
		}(ch)
	}
}

func (g *Gateway) enqueueBridgeTask(channelKey string, fn func()) {
	if fn == nil {
		return
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(channelKey))
	shard := g.bridgeShards[h.Sum32()%ptsBridgeShardCount]
	if shard == nil {
		fn()
		return
	}
	select {
	case shard <- fn:
	default:
		// Under extreme saturation, run inline rather than dropping updates
		fn()
	}
}

// --- Persistent PTS state & log helpers (never regresses across restarts) ---

func userPtsScope(uid string) string    { return "u:" + uid }
func channelPtsScope(gid string) string { return "c:" + gid }

func (g *Gateway) seedScopePts(scopeKey string) int64 {
	base := g.ptsBaseline()
	if g.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		persisted, err := g.store.GetMTProtoPtsState(ctx, scopeKey)
		cancel()
		if err == nil && persisted > base {
			base = persisted
		}
	}
	return base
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

// --- Exact updates.getDifference & updates.getChannelDifference replay ---

func (g *Gateway) handleGetDifferenceV46(ctx context.Context, me *models.User, req *tg.UpdatesGetDifferenceRequest) tg.UpdatesDifferenceClass {
	curPts := g.currentUserPts(me.UID)
	now := int(time.Now().Unix())
	qts := int(g.qtsCounter.Load())

	if req.Pts >= curPts {
		return &tg.UpdatesDifferenceEmpty{Date: now, Seq: 0}
	}

	// Round 10 P0-A3: ONLY return UpdatesDifferenceTooLong when the client explicitly passed
	// req.PtsTotalLimit > 0 AND the gap exceeds that limit! Never ambush clients with TooLong.
	if req.PtsTotalLimit > 0 && req.Pts > 0 && (curPts-req.Pts) > req.PtsTotalLimit {
		return &tg.UpdatesDifferenceTooLong{Pts: curPts}
	}

	const pageLimit = 100
	entries, err := g.store.ListMTProtoPtsLog(ctx, userPtsScope(me.UID), int64(req.Pts), pageLimit+1)
	hasMore := false
	if err == nil && len(entries) > pageLimit {
		hasMore = true
		entries = entries[:pageLimit]
	}

	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{}
	meTG := g.mapUser(ctx, me, me.UID, true)
	userMap[meTG.ID] = meTG

	var newMsgs []tg.MessageClass
	var otherUpds []tg.UpdateClass
	lastReplayedPts := req.Pts

	if len(entries) > 0 {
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
						m, us, cs := g.mapAuditMessage(ctx, audit, me.UID)
						newMsgs = append(newMsgs, m)
						collectUsersAndChats(userMap, chatMap, us, cs)
						g.ensureMessagePeersPopulated(ctx, me.UID, m, userMap, chatMap)
					}
				}
			case "edit_message":
				if e.MessageID != "" {
					if audit, err := g.store.GetAuditMessage(ctx, e.MessageID); err == nil && audit != nil {
						m, us, cs := g.mapAuditMessage(ctx, audit, me.UID)
						otherUpds = append(otherUpds, &tg.UpdateEditMessage{
							Message:  m,
							Pts:      int(e.Pts),
							PtsCount: ptsCount,
						})
						collectUsersAndChats(userMap, chatMap, us, cs)
						g.ensureMessagePeersPopulated(ctx, me.UID, m, userMap, chatMap)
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
					otherUpds = append(otherUpds, &tg.UpdateReadHistoryInbox{
						Peer:             &tg.PeerUser{UserID: peerTGID},
						MaxID:            rp.MaxID,
						StillUnreadCount: 0,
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
			}
		}
	} else if req.Pts > 0 {
		// Pre-v4.6 fallback when mtproto_pts_log has no entries for an older pts gap
		sums, _, _ := g.store.ListDialogs(ctx, me.UID, false, "", 50)
		for _, d := range sums {
			if d.ChannelType != models.ChannelTypePerson {
				continue
			}
			chKey := auditChannelKey(me.UID, d.ChannelID, models.ChannelTypePerson)
			missed, mErr := g.store.ListChannelMessagesAfterTGID(ctx, chKey, models.ChannelTypePerson, req.Pts, 50)
			if mErr != nil || len(missed) == 0 {
				continue
			}
			for i := range missed {
				m, us, cs := g.mapAuditMessage(ctx, &missed[i], me.UID)
				newMsgs = append(newMsgs, m)
				collectUsersAndChats(userMap, chatMap, us, cs)
				g.ensureMessagePeersPopulated(ctx, me.UID, m, userMap, chatMap)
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
				Qts:  qts,
				Date: now,
				Seq:  0,
			},
		}
	}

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

	// Try exact pts_log replay first
	entries, err := g.store.ListMTProtoPtsLog(ctx, channelPtsScope(gid), int64(req.Pts), limit+1)
	if err == nil && len(entries) > 0 && req.Pts > 0 {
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
			case "new_message":
				if e.MessageID != "" {
					if audit, err := g.store.GetAuditMessage(ctx, e.MessageID); err == nil && audit != nil {
						m, us, cs := g.mapAuditMessage(ctx, audit, me.UID)
						if msgInRanges(m.ID, ranges) {
							newMsgs = append(newMsgs, m)
							collectUsersAndChats(userMap, chatMap, us, cs)
							g.ensureMessagePeersPopulated(ctx, me.UID, m, userMap, chatMap)
						}
					}
				}
			case "edit_message":
				if e.MessageID != "" {
					if audit, err := g.store.GetAuditMessage(ctx, e.MessageID); err == nil && audit != nil {
						m, us, cs := g.mapAuditMessage(ctx, audit, me.UID)
						if msgInRanges(m.ID, ranges) {
							otherUpds = append(otherUpds, &tg.UpdateEditChannelMessage{
								Message:  m,
								Pts:      int(e.Pts),
								PtsCount: ptsCount,
							})
							collectUsersAndChats(userMap, chatMap, us, cs)
							g.ensureMessagePeersPopulated(ctx, me.UID, m, userMap, chatMap)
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
			}
		}
		outPts := pts
		if hasMore && lastPts < pts {
			outPts = lastPts
		}
		return &tg.UpdatesChannelDifference{
			Final:       !hasMore,
			Pts:         outPts,
			NewMessages: newMsgs,
			OtherUpdates: otherUpds,
			Chats:       mapValuesChats(chatMap),
			Users:       mapValuesUsers(userMap),
		}
	}

	// If gap is huge (>2000) or initial sync (req.Pts == 0), return a SPEC-COMPLIANT
	// UpdatesChannelDifferenceTooLong with valid Dialog.Pts, Dialog.TopMessage, and DESC messages!
	if req.Pts == 0 || (pts-req.Pts) > 2000 {
		recent, _, _ := g.store.ListChannelMessagesByTGID(ctx, models.TGHistoryQuery{
			ChannelID:   gid,
			ChannelType: models.ChannelTypeGroup,
			Limit:       min(limit, 50),
		})
		// recent is already sorted DESC by TGMsgID (newest first)
		var topMsgs []tg.MessageClass
		topMsgID := 0
		for i := range recent {
			m, us, cs := g.mapAuditMessage(ctx, &recent[i], me.UID)
			if i == 0 && m.ID > topMsgID {
				topMsgID = m.ID
			}
			if !msgInRanges(m.ID, ranges) {
				continue
			}
			topMsgs = append(topMsgs, m)
			collectUsersAndChats(userMap, chatMap, us, cs)
			g.ensureMessagePeersPopulated(ctx, me.UID, m, userMap, chatMap)
		}
		notify := tg.PeerNotifySettings{}
		notify.SetShowPreviews(true)
		dlg := &tg.Dialog{
			Peer:           &tg.PeerChannel{ChannelID: ch.ChannelID},
			TopMessage:     topMsgID,
			NotifySettings: notify,
		}
		dlg.SetPts(pts)
		if readStates, rErr := g.store.GetChannelReadStates(ctx, gid, models.ChannelTypeGroup); rErr == nil {
			if rs, ok := readStates[me.UID]; ok && rs.LastReadMsgID != "" {
				if rid := g.idMap.LookupMsgID(rs.LastReadMsgID); rid > 0 {
					dlg.ReadInboxMaxID = rid
				}
			}
			for uid, rs := range readStates {
				if uid != me.UID && rs.LastReadMsgID != "" {
					if rid := g.idMap.LookupMsgID(rs.LastReadMsgID); rid > dlg.ReadOutboxMaxID {
						dlg.ReadOutboxMaxID = rid
					}
				}
			}
		}
		dlg.SetFlags()
		return &tg.UpdatesChannelDifferenceTooLong{
			Final:    true,
			Dialog:   dlg,
			Messages: topMsgs,
			Chats:    mapValuesChats(chatMap),
			Users:    mapValuesUsers(userMap),
		}
	}

	// Moderate gap without pts_log entries (pre-v4.6 messages): fetch incremental messages cleanly
	missed, mErr := g.store.ListChannelMessagesAfterTGID(ctx, gid, models.ChannelTypeGroup, req.Pts, limit)
	if mErr == nil && len(missed) > 0 {
		var newMsgs []tg.MessageClass
		for i := range missed {
			m, us, cs := g.mapAuditMessage(ctx, &missed[i], me.UID)
			if !msgInRanges(m.ID, ranges) {
				continue
			}
			newMsgs = append(newMsgs, m)
			collectUsersAndChats(userMap, chatMap, us, cs)
			g.ensureMessagePeersPopulated(ctx, me.UID, m, userMap, chatMap)
		}
		return &tg.UpdatesChannelDifference{
			Final:       len(missed) < limit,
			Pts:         pts,
			NewMessages: newMsgs,
			Chats:       mapValuesChats(chatMap),
			Users:       mapValuesUsers(userMap),
		}
	}
	return &tg.UpdatesChannelDifferenceEmpty{
		Final: true,
		Pts:   pts,
	}
}

// unused import guard
var _ sync.Locker
