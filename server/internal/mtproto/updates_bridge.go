package mtproto

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func extractTargetMsgID(payload map[string]any) string {
	for _, key := range []string{"target_message_id", "target_msg_id", "message_id"} {
		if v, _ := payload[key].(string); v != "" {
			return v
		}
	}
	return ""
}

func (g *Gateway) handleUpdatesRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.UpdatesGetStateRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UpdatesGetStateRequest
		_ = req.Decode(r.buf)
		return &tg.UpdatesState{
			Pts:         g.currentUserPts(me.UID),
			Qts:         g.currentUserQts(me.UID),
			Date:        int(time.Now().Unix()),
			Seq:         0,
			UnreadCount: 0,
		}, true, nil

	case tg.UpdatesGetDifferenceRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UpdatesGetDifferenceRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return g.handleGetDifferenceV46(r.ctx, me, &req), true, nil

	case 0x25939651: // Android legacy updates.getDifference#25939651
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		if err := r.buf.ConsumeID(0x25939651); err != nil {
			return nil, true, err
		}
		var flags bin.Fields
		if err := flags.Decode(r.buf); err != nil {
			return nil, true, err
		}
		pts, err := r.buf.Int()
		if err != nil {
			return nil, true, err
		}
		var ptsTotalLimit int
		hasTotalLimit := flags.Has(0)
		if hasTotalLimit {
			ptsTotalLimit, err = r.buf.Int()
			if err != nil {
				return nil, true, err
			}
		}
		date, err := r.buf.Int()
		if err != nil {
			return nil, true, err
		}
		qts, err := r.buf.Int()
		if err != nil {
			return nil, true, err
		}
		req := tg.UpdatesGetDifferenceRequest{
			Pts:  pts,
			Date: date,
			Qts:  qts,
		}
		if hasTotalLimit {
			req.SetPtsTotalLimit(ptsTotalLimit)
		}
		return g.handleGetDifferenceV46(r.ctx, me, &req), true, nil

	case tg.UpdatesGetChannelDifferenceRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UpdatesGetChannelDifferenceRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if ch, ok := req.Channel.(*tg.InputChannel); ok {
			gid := g.idMap.ResolveGroupID(r.ctx, g.store, ch.ChannelID)
			if gid == "" {
				return nil, true, tgerr.New(400, "CHANNEL_INVALID")
			}
			if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
			}
			return g.handleGetChannelDifferenceV46(r.ctx, me, ch, gid, &req), true, nil
		}
		return &tg.UpdatesChannelDifferenceEmpty{
			Final: true,
			Pts:   int(g.ptsBaseline()),
		}, true, nil
	}
	return nil, false, nil
}

func (g *Gateway) ensureMessagePeersPopulated(ctx context.Context, viewerUID string, m *tg.Message, userMap map[int64]*tg.User, chatMap map[int64]*tg.Channel) {
	if m == nil {
		return
	}
	addPeer := func(p tg.PeerClass) {
		switch v := p.(type) {
		case *tg.PeerUser:
			if v.UserID > 0 {
				if _, ok := userMap[v.UserID]; !ok {
					if uid := g.idMap.ResolveUserUID(ctx, g.store, v.UserID); uid != "" {
						if u, err := g.store.GetUserByUID(ctx, uid); err == nil && u != nil {
							userMap[v.UserID] = g.mapUser(ctx, u, viewerUID, false)
						}
					}
				}
			}
		case *tg.PeerChannel:
			if v.ChannelID > 0 {
				if _, ok := chatMap[v.ChannelID]; !ok {
					if gid := g.idMap.ResolveGroupID(ctx, g.store, v.ChannelID); gid != "" {
						if grp, err := g.store.GetGroup(ctx, gid); err == nil && grp != nil {
							chatMap[v.ChannelID] = g.mapChannel(ctx, grp, viewerUID)
						}
					}
				}
			}
		}
	}
	addPeer(m.PeerID)
	if m.FromID != nil {
		addPeer(m.FromID)
	}
}

func isAuxiliaryMediaOnlySession(sess *liveSession) bool {
	if sess == nil {
		return true
	}
	if sess.withoutUpdates.Load() {
		return true
	}
	return sess.seenWithoutUpdatesMedia.Load() && !sess.seenUpdatesRPC.Load()
}

// pushUpdatesToUsers pushes an MTProto Updates object to all active desktop/mobile sessions of targetUIDs.
// Round 10 / v4.6.5:
//   - NEVER delivers business updates or allocates PTS for sessions marked withoutUpdates or pure-media auxiliary sockets.
//   - Groups sessions by uid, serializes per-uid via 64-shard userPushMu, and invokes buildForUser ONCE per user
//     so every logged-in device of that user receives the EXACT same PTS in strict monotonic order.
//   - If exclude is non-zero, that originating sessionKey is skipped (it already received the RPC result).
func (g *Gateway) pushUpdatesToUsers(targetUIDs []string, exclude sessionKey, buildForUser func(sessCtx context.Context, uid string) tg.UpdatesClass) {
	g.mu.RLock()
	byUser := make(map[string][]*liveSession)
	var uidOrder []string
	addSess := func(sk sessionKey, sess *liveSession) {
		if isAuxiliaryMediaOnlySession(sess) {
			return
		}
		if exclude != (sessionKey{}) && sk == exclude {
			return
		}
		uid := sess.getUserUID()
		if uid == "" {
			return
		}
		if _, exists := byUser[uid]; !exists {
			uidOrder = append(uidOrder, uid)
		}
		byUser[uid] = append(byUser[uid], sess)
	}
	if targetUIDs == nil {
		for sk, sess := range g.liveSessions {
			addSess(sk, sess)
		}
	} else {
		seen := make(map[sessionKey]struct{}, len(targetUIDs))
		for _, uid := range targetUIDs {
			for sk, sess := range g.sessionsByUser[uid] {
				if _, dup := seen[sk]; dup {
					continue
				}
				seen[sk] = struct{}{}
				addSess(sk, sess)
			}
		}
	}
	g.mu.RUnlock()

	if len(uidOrder) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, uid := range uidOrder {
		sessions := byUser[uid]
		if len(sessions) == 0 {
			continue
		}
		unlock := g.lockUserPush(uid)
		// Build ONCE per logical user so PTS advances exactly once per event and all devices get identical PTS.
		primaryDC := g.connDC(sessions[0])
		sessCtx := withSessionDC(ctx, primaryDC)
		upd := buildForUser(sessCtx, uid)
		unlock()
		if upd != nil {
			for _, sess := range sessions {
				wctx, wcancel := context.WithTimeout(withSessionDC(ctx, g.connDC(sess)), pushWriteTimeout)
				_ = g.sendEncrypted(wctx, sess, proto.MessageFromServer, true, upd)
				wcancel()
			}
		}
	}
}

// pushDMUpdatesSerialized serializes per-viewerUID logUserPts* + sendEncrypted under the 64-shard userPushMu
// so concurrent cross-conversation DMs NEVER reorder PTS on the same user's TCP socket, while offline users
// still get their exact PTS logged in mtproto_pts_log for updates.getDifference replay.
func (g *Gateway) pushDMUpdatesSerialized(
	ctx context.Context,
	targetUIDs []string,
	exclude sessionKey,
	allocateAndBuild func(sessCtx context.Context, viewerUID string, hasLiveSessions bool) tg.UpdatesClass,
) {
	seen := make(map[string]struct{}, len(targetUIDs))
	unique := make([]string, 0, len(targetUIDs))
	for _, uid := range targetUIDs {
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		unique = append(unique, uid)
	}
	if len(unique) == 0 {
		return
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	for _, uid := range unique {
		unlock := g.lockUserPush(uid)
		g.mu.RLock()
		var sessions []*liveSession
		for sk, sess := range g.sessionsByUser[uid] {
			if isAuxiliaryMediaOnlySession(sess) {
				continue
			}
			if exclude != (sessionKey{}) && sk == exclude {
				continue
			}
			sessions = append(sessions, sess)
		}
		g.mu.RUnlock()

		sessCtx := ctx
		if len(sessions) > 0 {
			sessCtx = withSessionDC(ctx, g.connDC(sessions[0]))
		}
		upd := allocateAndBuild(sessCtx, uid, len(sessions) > 0)
		if upd != nil && len(sessions) > 0 {
			for _, sess := range sessions {
				wctx, wcancel := context.WithTimeout(withSessionDC(ctx, g.connDC(sess)), pushWriteTimeout)
				_ = g.sendEncrypted(wctx, sess, proto.MessageFromServer, true, upd)
				wcancel()
			}
		}
		unlock()
	}
}

func isLocalOnlyDeleteEvent(evt wshub.Event) bool {
	if evt.Type != "message.deleted" || len(evt.Payload) == 0 {
		return false
	}
	var p struct {
		LocalOnly bool `json:"local_only"`
	}
	if err := json.Unmarshal(evt.Payload, &p); err != nil {
		return false
	}
	return p.LocalOnly
}

func (g *Gateway) resolveEventTargets(ctx context.Context, evt wshub.Event, uids []string) []string {
	if evt.ChannelType != models.ChannelTypeGroup || evt.ChannelID == "" {
		return uids
	}
	// P0-SYNC-1: Group local-only deletes MUST NEVER expand to all group members.
	if isLocalOnlyDeleteEvent(evt) {
		return uids
	}
	var fallback []string
	memberUIDs := g.groupMemberUIDs(ctx, evt.ChannelID, nil)
	if len(memberUIDs) == 0 {
		if grp, err := g.store.GetGroup(ctx, evt.ChannelID); err == nil && grp != nil {
			fallback = grp.MemberUIDs
		}
		memberUIDs = fallback
	}
	if len(memberUIDs) == 0 {
		return uids
	}
	out := make([]string, 0, len(uids)+len(memberUIDs))
	out = append(out, uids...)
	out = append(out, memberUIDs...)
	return out
}

func (g *Gateway) handleTodoUpdatePush(ctx context.Context, uids []string, payload map[string]any) {
	targetID := extractTargetMsgID(payload)
	if targetID == "" {
		if todoMap, ok := payload["todo"].(map[string]any); ok {
			targetID, _ = todoMap["message_id"].(string)
		}
	}
	if targetID == "" {
		return
	}
	audit, err := g.store.GetAuditMessage(ctx, targetID)
	if err != nil || audit == nil {
		return
	}
	targets := append([]string(nil), uids...)
	if audit.ChannelType == models.ChannelTypeGroup {
		targets = append(targets, g.groupMemberUIDs(ctx, audit.ChannelID, nil)...)
	} else if strings.HasPrefix(audit.ChannelID, "p:") {
		parts := strings.Split(audit.ChannelID, ":")
		if len(parts) == 3 {
			targets = append(targets, parts[1], parts[2])
		}
	}
	orig := g.originForMsg("todo:" + targetID)
	if audit.ChannelType == models.ChannelTypeGroup {
		chPts := orig.ChannelPts
		if chPts <= 0 {
			chPts = g.logChannelPtsMessage(ctx, audit.ChannelID, "edit_message", audit)
		}
		g.pushUpdatesToUsers(targets, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			msg, users, chats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateEditChannelMessage{Message: msg, Pts: chPts, PtsCount: 1}},
				Users:   users,
				Chats:   chats,
				Date:    int(time.Now().Unix()),
				Seq:     0,
			}
		})
		return
	}
	actorUID, _ := payload["actor_uid"].(string)
	g.pushDMUpdatesSerialized(ctx, targets, orig.Key, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
		var uPts int
		if orig.Key != (sessionKey{}) && orig.ChannelPts > 0 && actorUID != "" && viewerUID == actorUID {
			uPts = orig.ChannelPts
		} else {
			uPts = g.logUserPtsMessage(sessCtx, viewerUID, "edit_message", audit)
		}
		if !hasLive {
			return nil
		}
		msg, users, chats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdateEditMessage{Message: msg, Pts: uPts, PtsCount: 1}},
			Users:   users,
			Chats:   chats,
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}
	})
}

// onHubEvent bridges real-time events from wshub.Hub (Web Client / REST / Admin / Invite Auto-Greeting)
// straight into live MTProto 2.0 sessions so FaDianBao Desktop/Mobile receives messages & updates with <10ms latency!
// Round 10: chat/channel events are serialized per channelKey across 32 deterministic shards so
// rapid-fire and album messages never reorder across MTProto pushes.
func (g *Gateway) onHubEvent(uids []string, evt wshub.Event) {
	// Always handle full-user session revocations (Admin Ban / Force Kick) immediately even if the user
	// has no live MTProto TCP socket right now, so persisted DB auth keys are immediately unbound!
	if evt.Type == "session.revoked" {
		var p struct {
			SessionID     string `json:"session_id"`
			KeepSessionID string `json:"keep_session_id"`
			PermAuthKeyID int64  `json:"perm_auth_key_id"`
			Reason        string `json:"reason"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		targets := append([]string(nil), uids...)
		if evt.TargetUID != "" {
			targets = append(targets, evt.TargetUID)
		}
		seen := make(map[string]struct{}, len(targets))
		for _, uid := range targets {
			if uid == "" {
				continue
			}
			if _, ok := seen[uid]; ok {
				continue
			}
			seen[uid] = struct{}{}
			if p.SessionID != "" || p.PermAuthKeyID != 0 {
				g.kickMTProtoSession(ctx, uid, p.SessionID, p.PermAuthKeyID)
			} else if p.KeepSessionID != "" {
				keepPerm, _ := parsePermAuthKeyIDFromSessionID(p.KeepSessionID)
				g.kickOtherUserSessionsByPermKey(ctx, uid, keepPerm, nil)
			} else {
				g.kickUserSessions(ctx, uid)
			}
		}
		return
	}

	// Copy uids slice before handing off to sharded worker
	uidsCopy := append([]string(nil), uids...)
	shardKey := evt.Type
	if evt.ChannelType == models.ChannelTypeGroup && evt.ChannelID != "" {
		shardKey = "g:" + evt.ChannelID
	} else if strings.HasPrefix(evt.ChannelID, "p:") {
		shardKey = evt.ChannelID
	} else if evt.ChannelID != "" && evt.FromUID != "" {
		shardKey = auditChannelKey(evt.FromUID, evt.ChannelID, models.ChannelTypePerson)
	} else if evt.TargetUID != "" {
		shardKey = "u:" + evt.TargetUID
	} else if len(uidsCopy) > 0 {
		shardKey = "u:" + uidsCopy[0]
	}

	g.enqueueBridgeTask(shardKey, func() {
		g.processHubEventOrdered(uidsCopy, evt)
	})
}

func (g *Gateway) processHubEventOrdered(uids []string, evt wshub.Event) {
	// Offline users need pts_log persisted for all PTS-bearing events so getDifference replays cleanly on reconnect,
	// and media ACL invalidation events must always run even when no live MTProto session is currently attached.
	isPtsCritical := evt.Type == "message.event" ||
		evt.Type == "message.deleted" ||
		evt.Type == "message.contents_read" ||
		evt.Type == "history.cleared" ||
		evt.Type == "noforwards.updated" ||
		evt.Type == "todo.updated" ||
		evt.Type == "pin.updated" ||
		evt.Type == "group.deleted" ||
		evt.Type == "group.updated" ||
		evt.Type == "group_call.updated" ||
		evt.Type == "group_call.ended" ||
		evt.Type == "block.updated"
	g.mu.RLock()
	hasLive := len(g.liveSessions) > 0
	g.mu.RUnlock()
	if !hasLive && !isPtsCritical {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Ensure MTProto-only group members (without an active WebSocket tab) always receive live group pushes!
	uids = g.resolveEventTargets(ctx, evt, uids)

	switch evt.Type {
	case "session.new_authorization":
		var p struct {
			Origin      string `json:"origin"`
			SessionID   string `json:"session_id"`
			Hash        int64  `json:"hash"`
			DeviceName  string `json:"device_name"`
			Location    string `json:"location"`
			Unconfirmed bool   `json:"unconfirmed"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" {
			// recordMTProtoUserSession already pushed UpdateNewAuthorization directly to other MTProto devices.
			return
		}
		if p.Hash == 0 && p.SessionID != "" {
			p.Hash = g.sessionHash(p.SessionID)
		}
		if p.Location == "" {
			p.Location = "安全加密连接"
		}
		if p.DeviceName == "" {
			p.DeviceName = "新设备"
		}
		now := int(time.Now().Unix())
		upd := &tg.UpdateNewAuthorization{
			Unconfirmed: p.Unconfirmed,
			Hash:        p.Hash,
		}
		upd.SetDate(now)
		upd.SetDevice(p.DeviceName)
		upd.SetLocation(p.Location)
		g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.UpdateShort{Update: upd, Date: now}
		})
		return

	case "session.authorization_confirmed":
		var p struct {
			SessionID       string `json:"session_id"`
			Hash            int64  `json:"hash"`
			Origin          string `json:"origin"`
			OriginSessionID string `json:"origin_session_id"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" {
			return
		}
		if p.Hash == 0 && p.SessionID != "" {
			p.Hash = g.sessionHash(p.SessionID)
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.UpdateShort{
				Update: &tg.UpdateNewAuthorization{Unconfirmed: false, Hash: p.Hash},
				Date:   now,
			}
		})
		return

	case "group_call.updated", "group_call.ended":
		var p struct {
			Call   *models.GroupCall `json:"call"`
			Origin string            `json:"origin"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.Origin == "mtproto" || p.Call == nil || p.Call.CallID == "" {
			return
		}
		gc := p.Call
		if fresh, err := g.store.GetGroupCall(ctx, p.Call.CallID); err == nil && fresh != nil {
			gc = fresh
		}
		grp, err := g.store.GetGroup(ctx, gc.GroupID)
		if err != nil || grp == nil {
			return
		}
		if evt.Type == "group_call.ended" || !gc.IsActive {
			g.groupCallsMu.Lock()
			meta := g.groupCallByCallID[gc.CallID]
			if meta == nil {
				intID := gc.IntID
				if intID == 0 {
					intID = deterministicGroupCallID(gc.CallID)
				}
				createdAt := int(gc.CreatedAt.Unix())
				if createdAt <= 0 {
					createdAt = int(time.Now().Unix())
				}
				meta = &mtGroupCallMeta{
					CallID:     gc.CallID,
					IntID:      intID,
					AccessHash: g.groupCallAccessHash(intID),
					GroupID:    gc.GroupID,
					Title:      gc.Title,
					CreatedAt:  createdAt,
				}
			}
			delete(g.groupCallByID, meta.IntID)
			delete(g.groupCallByCallID, meta.CallID)
			g.groupCallsMu.Unlock()

			dur := int(time.Now().Unix()) - meta.CreatedAt
			if dur < 0 {
				dur = 0
			}
			g.broadcastMTGroupCallUpdate(ctx, sessionKey{}, grp, meta, gc, true, dur)
			return
		}

		msgsEnabled, hasOverride := g.loadGroupCallMessagesEnabled(ctx, gc.CallID)
		g.groupCallsMu.Lock()
		meta, leftPeers := g.ensureAndSyncGroupCallMetaLocked(gc, msgsEnabled, hasOverride)
		meta.Version++
		g.groupCallsMu.Unlock()
		if gc.IntID == 0 {
			g.persistGroupCallMeta(ctx, meta, gc)
		}
		g.broadcastMTGroupCallUpdate(ctx, sessionKey{}, grp, meta, gc, false, 0)
		g.broadcastMTGroupCallParticipantsWithLeft(ctx, sessionKey{}, grp, meta, gc, leftPeers)
		return

	case "message.contents_read":
		var p struct {
			MessageID   string `json:"message_id"`
			TGMsgID     int    `json:"tg_msg_id"`
			ChannelID   string `json:"channel_id"`
			ChannelType uint8  `json:"channel_type"`
			ReaderUID   string `json:"reader_uid"`
			Burned      bool   `json:"burned"`
			Origin      string `json:"origin"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.Origin == "mtproto" {
			return
		}
		var audit *models.AuditMessage
		if strings.TrimSpace(p.MessageID) != "" {
			if m, err := g.store.GetAuditMessage(ctx, p.MessageID); err == nil && m != nil {
				audit = m
			}
		}
		chType := p.ChannelType
		if chType == 0 && audit != nil {
			chType = audit.ChannelType
		}
		if chType == 0 {
			chType = evt.ChannelType
		}
		chID := strings.TrimSpace(p.ChannelID)
		if chID == "" && audit != nil {
			chID = audit.ChannelID
		}
		if chID == "" {
			chID = strings.TrimSpace(evt.ChannelID)
		}
		tgMsgID := p.TGMsgID
		if tgMsgID <= 0 && audit != nil && audit.TGMsgID > 0 {
			tgMsgID = audit.TGMsgID
		}
		if tgMsgID <= 0 && strings.TrimSpace(p.MessageID) != "" {
			tgMsgID = g.idMap.MsgID(p.MessageID)
		}
		if tgMsgID <= 0 {
			return
		}
		readerUID := strings.TrimSpace(p.ReaderUID)
		if readerUID == "" {
			readerUID = strings.TrimSpace(evt.FromUID)
		}
		senderUID := ""
		if audit != nil {
			senderUID = strings.TrimSpace(audit.FromUID)
		}
		seenTargets := make(map[string]struct{}, 4)
		targets := make([]string, 0, 4)
		addTarget := func(uid string) {
			uid = strings.TrimSpace(uid)
			if uid == "" {
				return
			}
			if _, ok := seenTargets[uid]; ok {
				return
			}
			seenTargets[uid] = struct{}{}
			targets = append(targets, uid)
		}
		addTarget(readerUID)
		addTarget(senderUID)
		if chType != models.ChannelTypeGroup && strings.HasPrefix(chID, "p:") {
			parts := strings.Split(chID, ":")
			if len(parts) == 3 {
				addTarget(parts[1])
				addTarget(parts[2])
			}
		}
		if len(targets) == 0 {
			for _, u := range uids {
				addTarget(u)
			}
		}
		if len(targets) == 0 {
			return
		}
		now := int(time.Now().Unix())
		if chType == models.ChannelTypeGroup {
			tgChID := g.idMap.GroupID(ctx, g.store, chID)
			if tgChID == 0 {
				return
			}
			upd := &tg.UpdateChannelReadMessagesContents{
				ChannelID: tgChID,
				Messages:  []int{tgMsgID},
			}
			g.pushUpdatesToUsers(targets, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{upd},
					Date:    now,
				}
			})
			return
		}
		raw, _ := json.Marshal(ptsLogDeletePayload{TGIDs: []int{tgMsgID}})
		g.pushDMUpdatesSerialized(ctx, targets, sessionKey{}, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
			pts := g.advanceUserPtsLogged(sessCtx, viewerUID, 1, &models.MTProtoPtsLogEntry{
				Kind:        "read_contents",
				ChannelType: models.ChannelTypePerson,
				PtsCount:    1,
				PayloadJSON: string(raw),
			})
			if !hasLive {
				return nil
			}
			upd := &tg.UpdateReadMessagesContents{
				Messages: []int{tgMsgID},
				Pts:      pts,
				PtsCount: 1,
			}
			upd.SetDate(now)
			return &tg.Updates{
				Updates: []tg.UpdateClass{upd},
				Date:    now,
				Seq:     0,
			}
		})
		return

	case "group.deleted":
		var p struct {
			GroupID string `json:"group_id"`
			Title   string `json:"title"`
			Origin  string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		g.invalidateMediaACLCache()
		if p.Origin == "mtproto" {
			return
		}
		groupID := evt.ChannelID
		if groupID == "" {
			groupID = p.GroupID
		}
		if groupID == "" {
			return
		}
		gid := g.idMap.GroupID(ctx, g.store, groupID)
		if gid == 0 {
			return
		}
		title := strings.TrimSpace(p.Title)
		if title == "" {
			title = "已解散的群组"
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			ch := &tg.ChannelForbidden{
				ID:         gid,
				AccessHash: g.idMap.AccessHash("channel", gid),
				Title:      title,
				Megagroup:  true,
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: gid}},
				Chats:   []tg.ChatClass{ch},
				Date:    now,
			}
		})
		return

	case "pin.updated":
		var p struct {
			Action      string   `json:"action"`
			ChannelID   string   `json:"channel_id"`
			ChannelType uint8    `json:"channel_type"`
			MessageID   string   `json:"message_id"`
			MessageIDs  []string `json:"message_ids"`
			ActorUID    string   `json:"actor_uid"`
			Origin      string   `json:"origin"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.Origin == "mtproto" {
			return
		}
		chType := p.ChannelType
		if chType == 0 {
			chType = evt.ChannelType
		}
		chID := p.ChannelID
		if chID == "" {
			chID = evt.ChannelID
		}
		tgIDs := make([]int, 0, len(p.MessageIDs)+1)
		seenTG := make(map[int]struct{}, len(p.MessageIDs)+1)
		addGoID := func(goID string) {
			if goID == "" {
				return
			}
			if id := g.idMap.MsgID(goID); id > 0 {
				if _, dup := seenTG[id]; !dup {
					seenTG[id] = struct{}{}
					tgIDs = append(tgIDs, id)
				}
			}
		}
		for _, mid := range p.MessageIDs {
			addGoID(mid)
		}
		if p.MessageID != "" {
			addGoID(p.MessageID)
		}
		pinned := strings.EqualFold(p.Action, "pin")
		now := int(time.Now().Unix())
		if chType == models.ChannelTypeGroup && chID != "" {
			tgChID := g.idMap.GroupID(ctx, g.store, chID)
			if tgChID == 0 {
				return
			}
			if len(tgIDs) > 0 {
				chPts := g.logChannelPtsPin(ctx, chID, tgIDs, pinned)
				g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdatePinnedChannelMessages{
							Pinned:    pinned,
							ChannelID: tgChID,
							Messages:  tgIDs,
							Pts:       chPts,
							PtsCount:  1,
						}},
						Date: now,
					}
				})
			} else {
				g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: tgChID}},
						Date:    now,
					}
				})
			}
			return
		}
		if len(tgIDs) == 0 {
			return
		}
		actorUID := p.ActorUID
		if actorUID == "" {
			actorUID = evt.FromUID
		}
		g.pushDMUpdatesSerialized(ctx, uids, sessionKey{}, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
			otherUID := chID
			if strings.HasPrefix(otherUID, "p:") {
				parts := strings.SplitN(strings.TrimPrefix(otherUID, "p:"), ":", 2)
				if len(parts) == 2 {
					if parts[0] == viewerUID {
						otherUID = parts[1]
					} else {
						otherUID = parts[0]
					}
				}
			} else if viewerUID == chID && actorUID != "" {
				otherUID = actorUID
			}
			if otherUID == "" {
				otherUID = viewerUID
			}
			uPts := g.logUserPtsPin(sessCtx, viewerUID, otherUID, tgIDs, pinned)
			if !hasLive {
				return nil
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdatePinnedMessages{
					Pinned:   pinned,
					Peer:     &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, otherUID)},
					Messages: tgIDs,
					Pts:      uPts,
					PtsCount: 1,
				}},
				Date: now,
			}
		})
		return

	case "group.updated":
		var p struct {
			GroupID   string `json:"group_id"`
			Action    string `json:"action"`
			TargetUID string `json:"target_uid"`
			MemberUID string `json:"member_uid"`
			UID       string `json:"uid"`
			Origin    string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		// Round 25 (R25-SRV-25): Immediately invalidate cached media ACL when membership/ban state changes.
		act := strings.ToLower(strings.TrimSpace(p.Action))
		if act == "kicked" || act == "banned" || act == "member_kicked" || act == "member_banned" ||
			act == "left" || act == "removed" || act == "member_removed" || act == "unbanned" {
			affected := p.TargetUID
			if affected == "" {
				affected = p.MemberUID
			}
			if affected == "" {
				affected = p.UID
			}
			if affected == "" {
				affected = evt.TargetUID
			}
			if affected != "" {
				g.invalidateMediaACLForUser(affected)
			} else {
				g.invalidateMediaACLCache()
			}
		} else if p.TargetUID != "" {
			g.invalidateMediaACLForUser(p.TargetUID)
		}
		if p.Origin == "mtproto" {
			// MTProto origin already pushed UpdateChannel / UpdateChatDefaultBannedRights directly.
			return
		}
		groupID := evt.ChannelID
		if groupID == "" {
			groupID = p.GroupID
		}
		if groupID == "" {
			return
		}
		grp, err := g.store.GetGroup(ctx, groupID)
		if err != nil || grp == nil {
			return
		}
		gid := g.idMap.GroupID(ctx, g.store, groupID)
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: gid}},
				Chats:   []tg.ChatClass{g.mapChannel(sessCtx, grp, viewerUID)},
				Date:    now,
			}
		})
		return

	case "user.muted":
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			var users []tg.UserClass
			if u, err := g.store.GetUserByUID(sessCtx, viewerUID); err == nil && u != nil {
				users = []tg.UserClass{g.mapUser(sessCtx, u, viewerUID, true)}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateConfig{},
					&tg.UpdateUser{UserID: g.idMap.UserID(sessCtx, g.store, viewerUID)},
				},
				Users: users,
				Date:  now,
			}
		})
		return

	case "config.updated":
		// Live Admin Console feature-flag toggle -> immediately notify ALL online MTProto clients
		// (Windows EXE, Android, iOS) to refresh help.getAppConfig with zero restart!
		now := int(time.Now().Unix())
		targetList := uids
		if len(targetList) == 0 {
			targetList = nil
		}
		g.pushUpdatesToUsers(targetList, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.UpdateShort{
				Update: &tg.UpdateConfig{},
				Date:   now,
			}
		})
		return

	case "mini_apps.updated":
		// Live Admin Mini App CRUD -> refresh side/attach menu bots AND help.getAppConfig
		// (so fdb_miniapp_insecure_hosts updates immediately on Android/Windows/iOS with zero restart).
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(nil, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateAttachMenuBots{},
					&tg.UpdateConfig{},
				},
				Date: now,
			}
		})
		return

	case "saved_gifs.updated":
		now := int(time.Now().Unix())
		if len(uids) > 0 {
			g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.UpdateShort{
					Update: &tg.UpdateSavedGifs{},
					Date:   now,
				}
			})
		}
		return

	case "story.updated":
		var p struct {
			Action        string `json:"action"`
			OwnerUID      string `json:"owner_uid"`
			StoryID       string `json:"story_id"`
			StoryIntID    int    `json:"story_int_id"`
			Origin        string `json:"origin"`
			AdminTakedown bool   `json:"admin_takedown"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.Origin == "mtproto" {
			return
		}
		if p.OwnerUID == "" || p.StoryID == "" {
			return
		}
		g.idMap.ClearMsgMissCache()
		ownerTGID := g.idMap.UserID(ctx, g.store, p.OwnerUID)
		if ownerTGID == 0 {
			return
		}
		storyIntID := p.StoryIntID
		if storyIntID <= 0 {
			storyIntID = g.idMap.MsgID(p.StoryID)
		}
		if storyIntID <= 0 {
			return
		}
		now := int(time.Now().Unix())
		ownerPeer := &tg.PeerUser{UserID: ownerTGID}
		if p.Action == "deleted" {
			targetUIDs := uids
			if p.AdminTakedown || len(targetUIDs) == 0 {
				targetUIDs = nil // broadcast to all online sessions so everyone clears the taken-down story immediately
			}
			g.pushUpdatesToUsers(targetUIDs, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateStory{
							Peer:  ownerPeer,
							Story: &tg.StoryItemDeleted{ID: storyIntID},
						},
					},
					Date: now,
				}
			})
			return
		}
		st, err := g.store.GetStory(ctx, p.StoryID)
		if err != nil || st == nil {
			return
		}
		ownerUser, _ := g.store.GetUserByUID(ctx, st.UserUID)
		targetUIDs := uids
		if len(targetUIDs) == 0 {
			targetUIDs = []string{st.UserUID}
			if contacts, cErr := g.store.ListContacts(ctx, st.UserUID); cErr == nil {
				for _, c := range contacts {
					if c.UID != "" {
						targetUIDs = append(targetUIDs, c.UID)
					}
				}
			}
		}
		g.pushUpdatesToUsers(targetUIDs, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			if viewerUID != st.UserUID && !g.canViewerSeeStory(sessCtx, st, viewerUID) {
				return nil
			}
			stCopy := *st
			var users []tg.UserClass
			if ownerUser != nil {
				users = []tg.UserClass{g.mapUser(sessCtx, ownerUser, viewerUID, viewerUID == st.UserUID)}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateStory{
						Peer:  ownerPeer,
						Story: g.mapStoryItem(sessCtx, stCopy, viewerUID),
					},
				},
				Users: users,
				Date:  now,
			}
		})
		return

	case "recent_stickers.updated":
		now := int(time.Now().Unix())
		if len(uids) > 0 {
			g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.UpdateShort{
					Update: &tg.UpdateRecentStickers{},
					Date:   now,
				}
			})
		}
		return

	case "service.banner":
		var p struct {
			Type    string `json:"type"`
			Title   string `json:"title"`
			Message string `json:"message"`
			Popup   bool   `json:"popup"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err == nil && strings.TrimSpace(p.Message) != "" && len(uids) > 0 {
			// P1-OTP-SRV: Never emit plaintext login OTP as a modal UpdateServiceNotification popup.
			if api.IsOTPServiceNotification(p.Title, p.Message) {
				return
			}
			now := int(time.Now().Unix())
			notifType := strings.TrimSpace(p.Type)
			if notifType == "" {
				notifType = "FDB_SERVICE"
			}
			g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.UpdateShort{
					Update: &tg.UpdateServiceNotification{
						Popup:   p.Popup,
						Type:    notifType,
						Message: p.Message,
						Media:   &tg.MessageMediaEmpty{},
					},
					Date: now,
				}
			})
		}
		return

	case "history.cleared":
		var p struct {
			ChannelID      string   `json:"channel_id"`
			AuditChannelID string   `json:"audit_channel_id"`
			ChannelType    uint8    `json:"channel_type"`
			PeerUID        string   `json:"peer_uid"`
			Scope          string   `json:"scope"`
			MessageIDs     []string `json:"message_ids"`
			TGMsgIDs       []int    `json:"tg_msg_ids"`
			ClearAll       bool     `json:"clear_all"`
			Origin         string   `json:"origin"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.Origin == "mtproto" {
			return
		}
		g.invalidateMediaACLCache()
		tgIDs := make([]int, 0, len(p.MessageIDs)+len(p.TGMsgIDs))
		seenTG := make(map[int]struct{}, len(p.MessageIDs)+len(p.TGMsgIDs))
		for _, mid := range p.MessageIDs {
			if id := g.idMap.MsgID(mid); id > 0 {
				if _, dup := seenTG[id]; !dup {
					seenTG[id] = struct{}{}
					tgIDs = append(tgIDs, id)
				}
			}
		}
		for _, id := range p.TGMsgIDs {
			if id > 0 {
				if _, dup := seenTG[id]; !dup {
					seenTG[id] = struct{}{}
					tgIDs = append(tgIDs, id)
				}
			}
		}
		chType := p.ChannelType
		if chType == 0 {
			chType = evt.ChannelType
		}
		chID := p.ChannelID
		if chID == "" {
			chID = evt.ChannelID
		}
		if len(tgIDs) == 0 && (p.ClearAll || chID != "") {
			lookupCh := p.AuditChannelID
			if lookupCh == "" {
				lookupCh = chID
			}
			if lookupCh != "" {
				tgIDs = g.collectChannelTGMsgIDsForDelete(ctx, "", lookupCh, chType, 5000)
			}
		}
		now := int(time.Now().Unix())
		if chType == models.ChannelTypeGroup {
			tgChID := g.idMap.GroupID(ctx, g.store, chID)
			if tgChID == 0 {
				return
			}
			if len(tgIDs) == 0 {
				// Even if all rows were already physically deleted before bridging, push UpdateChannel
				// so MTProto clients refresh the cleared group history immediately.
				g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: tgChID}},
						Date:    now,
						Seq:     0,
					}
				})
				return
			}
			chPts := g.logChannelPtsDelete(ctx, chID, tgIDs, len(tgIDs))
			g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateDeleteChannelMessages{
							ChannelID: tgChID,
							Messages:  tgIDs,
							Pts:       chPts,
							PtsCount:  len(tgIDs),
						},
					},
					Date: now,
					Seq:  0,
				}
			})
			return
		}
		if len(tgIDs) == 0 {
			return
		}
		g.pushDMUpdatesSerialized(ctx, uids, sessionKey{}, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
			pts := g.logUserPtsDelete(sessCtx, viewerUID, tgIDs, len(tgIDs))
			if !hasLive {
				return nil
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateDeleteMessages{
						Messages: tgIDs,
						Pts:      pts,
						PtsCount: len(tgIDs),
					},
				},
				Date: now,
				Seq:  0,
			}
		})
		return

	case "topic.updated":
		groupID := evt.ChannelID
		if groupID == "" {
			var tp struct {
				GroupID string `json:"group_id"`
			}
			_ = json.Unmarshal(evt.Payload, &tp)
			groupID = tp.GroupID
		}
		if groupID == "" {
			return
		}
		tgChID := g.idMap.GroupID(ctx, g.store, groupID)
		if tgChID == 0 {
			return
		}
		now := int(time.Now().Unix())
		grp, _ := g.store.GetGroup(ctx, groupID)
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			var chats []tg.ChatClass
			if grp != nil {
				chats = []tg.ChatClass{g.mapChannel(sessCtx, grp, viewerUID)}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: tgChID}},
				Chats:   chats,
				Date:    now,
				Seq:     0,
			}
		})
		return

	case "noforwards.updated":
		var p struct {
			ChannelType       uint8  `json:"channel_type"`
			ActorUID          string `json:"actor_uid"`
			PeerUID           string `json:"peer_uid"`
			PrevValue         bool   `json:"prev_value"`
			Enabled           bool   `json:"enabled"`
			FromMTProto       bool   `json:"from_mtproto"`
			SkipMTProtoBridge bool   `json:"skip_mtproto_bridge"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.FromMTProto || p.SkipMTProtoBridge || p.ChannelType != models.ChannelTypePerson {
			return
		}
		if p.ActorUID != "" && p.PeerUID != "" && p.ActorUID != p.PeerUID {
			_, _ = g.push1v1NoForwardsUpdates(ctx, sessionKey{}, p.ActorUID, p.PeerUID, p.PrevValue, p.Enabled)
		}
		return

	case "todo.updated":
		var payload map[string]any
		if err := json.Unmarshal(evt.Payload, &payload); err == nil && payload != nil {
			g.handleTodoUpdatePush(ctx, uids, payload)
		}
		return

	case "draft.updated":
		var p struct {
			models.UserDraft
			Origin string `json:"origin"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return
		}
		if p.Origin == "mtproto" {
			return
		}
		targetUID := evt.TargetUID
		if targetUID == "" {
			targetUID = p.UserUID
		}
		if targetUID == "" || p.ChannelID == "" {
			return
		}
		var peer tg.PeerClass
		if p.ChannelType == models.ChannelTypeGroup {
			peer = &tg.PeerChannel{ChannelID: g.idMap.GroupID(ctx, g.store, p.ChannelID)}
		} else {
			peer = &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, p.ChannelID)}
		}
		var draftObj tg.DraftMessageClass
		if strings.TrimSpace(p.Text) == "" && strings.TrimSpace(p.ReplyToMsgID) == "" {
			draftObj = &tg.DraftMessageEmpty{}
		} else {
			dm := &tg.DraftMessage{
				Message: p.Text,
				Date:    int(time.Now().Unix()),
			}
			if p.ReplyToMsgID != "" {
				if replyNum := g.idMap.LookupMsgID(p.ReplyToMsgID); replyNum > 0 {
					dm.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyNum})
				}
			}
			draftObj = dm
		}
		g.pushUpdatesToUsers([]string{targetUID}, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateDraftMessage{Peer: peer, Draft: draftObj}},
				Date:    int(time.Now().Unix()),
			}
		})
		return

	case "user.updated":
		var p struct {
			UID    string       `json:"uid"`
			User   *models.User `json:"user"`
			Origin string       `json:"origin"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return
		}
		// Deduplicate: MTProto broadcastProfileUpdate already pushed tg.UpdateUser directly.
		if p.Origin == "mtproto" {
			return
		}
		actorUID := strings.TrimSpace(p.UID)
		if actorUID == "" && p.User != nil {
			actorUID = strings.TrimSpace(p.User.UID)
		}
		if actorUID == "" {
			actorUID = strings.TrimSpace(evt.FromUID)
		}
		if actorUID == "" {
			return
		}
		freshUser := p.User
		if g.store != nil {
			if loaded, err := g.store.GetUserByUID(ctx, actorUID); err == nil && loaded != nil {
				freshUser = loaded
			}
		}
		if freshUser == nil {
			return
		}
		tgID := g.idMap.RegisterUser(freshUser)
		filteredUIDs := make([]string, 0, len(uids))
		for _, viewerUID := range uids {
			if viewerUID == "" {
				continue
			}
			if viewerUID != freshUser.UID && g.store != nil && g.store.IsBlocked(ctx, freshUser.UID, viewerUID) {
				continue
			}
			filteredUIDs = append(filteredUIDs, viewerUID)
		}
		if len(filteredUIDs) == 0 {
			return
		}
		g.pushUpdatesToUsers(filteredUIDs, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			tu := g.mapUser(sessCtx, freshUser, viewerUID, viewerUID == freshUser.UID)
			var usernames []tg.Username
			if tu.Username != "" {
				usernames = []tg.Username{{Editable: true, Active: true, Username: tu.Username}}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateUserName{
						UserID:    tgID,
						FirstName: tu.FirstName,
						LastName:  tu.LastName,
						Usernames: usernames,
					},
					&tg.UpdateUser{
						UserID: tgID,
					},
				},
				Users: []tg.UserClass{tu},
				Date:  int(time.Now().Unix()),
				Seq:   0,
			}
		})

	case "presence.update":
		var p struct {
			UID    string `json:"uid"`
			Online bool   `json:"online"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.UID == "" {
			return
		}
		g.statusPushMu.Lock()
		if prev, ok := g.statusLastPush[p.UID]; ok && prev.offline == !p.Online && time.Since(prev.sentAt) < 2*time.Second {
			g.statusPushMu.Unlock()
			return
		}
		g.statusPushMu.Unlock()
		tgID := g.idMap.UserID(ctx, g.store, p.UID)
		var st tg.UserStatusClass
		if p.Online {
			st = &tg.UserStatusOnline{Expires: int(time.Now().Unix()) + 300}
		} else {
			st = &tg.UserStatusOffline{WasOnline: int(time.Now().Unix())}
		}
		targetUser, _ := g.store.GetUserByUID(ctx, p.UID)
		var lastSeenRule *models.PrivacyRule
		if targetUser != nil && g.store != nil {
			if rules := g.getUserPrivacyCached(ctx, p.UID); rules != nil {
				if r, ok := rules[models.PrivacyKeyLastSeen]; ok {
					cp := r
					lastSeenRule = &cp
				}
			}
		}
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			if viewerUID != p.UID {
				if g.store != nil && g.store.IsBlocked(sessCtx, p.UID, viewerUID) {
					return nil
				}
				viewer, _ := g.store.GetUserByUID(sessCtx, viewerUID)
				isAdminViewer := viewer != nil && models.IsAdminRole(viewer.Role)
				if !isAdminViewer {
					if !g.isOnlinePresenceAllowedForViewer(sessCtx, viewerUID) {
						return nil
					}
					if targetUser != nil {
						isContact := g.store != nil && g.store.HasContact(sessCtx, p.UID, viewerUID)
						if !models.CanViewUserLastSeen(viewer, targetUser, isContact, lastSeenRule) {
							return nil
						}
					}
				}
			}
			return &tg.UpdateShort{
				Update: &tg.UpdateUserStatus{UserID: tgID, Status: st},
				Date:   int(time.Now().Unix()),
			}
		})

	case "contact.updated":
		var p struct {
			ActorUID string `json:"actor_uid"`
			PeerUID  string `json:"peer_uid"`
			Action   string `json:"action"`
			Origin   string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || p.ActorUID == "" || p.PeerUID == "" {
			return
		}
		g.notifyContactChanged(ctx, p.ActorUID, p.PeerUID, sessionKey{}, p.Action, false)

	case "block.updated":
		var p struct {
			ActorUID  string `json:"actor_uid"`
			TargetUID string `json:"target_uid"`
			Blocked   bool   `json:"blocked"`
			Origin    string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.ActorUID != "" {
			g.invalidateMediaACLForUser(p.ActorUID)
		}
		if p.TargetUID != "" {
			g.invalidateMediaACLForUser(p.TargetUID)
		}
		if p.Origin == "mtproto" || p.ActorUID == "" || p.TargetUID == "" {
			return
		}
		g.notifyBlockChanged(ctx, p.ActorUID, p.TargetUID, sessionKey{}, p.Blocked, false)

	case "typing.update":
		fromUID := evt.FromUID
		if fromUID == "" {
			return
		}
		var tp struct {
			Action   string `json:"action"`
			TopMsgID int    `json:"top_msg_id"`
			Emoji    string `json:"emoji"`
		}
		_ = json.Unmarshal(evt.Payload, &tp)
		act := decodeTypingActionClassR27(tp.Action, tp.Emoji)
		fromID := g.idMap.UserID(ctx, g.store, fromUID)
		settings, _ := g.store.GetSettings(ctx)
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			if viewerUID == fromUID {
				return nil
			}
			if !settings.Features.AllowTypingIndicator {
				viewer, _ := g.store.GetUserByUID(sessCtx, viewerUID)
				if viewer == nil || !models.IsAdminRole(viewer.Role) || !settings.AdminBypassFlags {
					return nil
				}
			}
			if evt.ChannelType == models.ChannelTypeGroup {
				gid := g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)
				upd := &tg.UpdateChannelUserTyping{
					ChannelID: gid,
					FromID:    &tg.PeerUser{UserID: fromID},
					Action:    act,
				}
				if tp.TopMsgID > 0 {
					upd.SetTopMsgID(tp.TopMsgID)
				}
				return &tg.UpdateShort{
					Update: upd,
					Date:   int(time.Now().Unix()),
				}
			}
			upd := &tg.UpdateUserTyping{
				UserID: fromID,
				Action: act,
			}
			if tp.TopMsgID > 0 {
				upd.SetTopMsgID(tp.TopMsgID)
			}
			return &tg.UpdateShort{
				Update: upd,
				Date:   int(time.Now().Unix()),
			}
		})

	case "sticker_pack.updated":
		var p struct {
			Pack *models.StickerPack `json:"pack"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		g.refreshDBStickerCache(ctx, "")
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(nil, sessionKey{}, func(sessCtx context.Context, _ string) tg.UpdatesClass {
			dcID := g.dcFromCtx(sessCtx)
			if p.Pack != nil && p.Pack.IsPublic && len(p.Pack.Items) > 0 {
				set := g.buildDBMessagesStickerSet(sessCtx, *p.Pack, dcID)
				return &tg.UpdateShort{
					Update: &tg.UpdateNewStickerSet{Stickerset: set},
					Date:   now,
				}
			}
			return &tg.UpdateShort{
				Update: &tg.UpdateStickerSets{},
				Date:   now,
			}
		})
		return

	case "sticker_pack.deleted":
		g.dbStickerMu.Lock()
		g.dbStickerByDocID = make(map[int64]dbStickerRef)
		g.dbStickerBySetID = make(map[int64]models.StickerPack)
		g.dbStickerByShort = make(map[string]models.StickerPack)
		g.dbStickerMu.Unlock()
		g.refreshDBStickerCache(ctx, "")
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(nil, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.UpdateShort{
				Update: &tg.UpdateStickerSets{},
				Date:   now,
			}
		})
		return

	case "scheduled.created":
		var p struct {
			ScheduledID string `json:"scheduled_id"`
			ChannelID   string `json:"channel_id"`
			ChannelType uint8  `json:"channel_type"`
			Origin      string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || p.ScheduledID == "" || evt.FromUID == "" {
			return
		}
		me, mErr := g.store.GetUserByUID(ctx, evt.FromUID)
		if mErr != nil || me == nil {
			return
		}
		sm, sErr := g.store.GetScheduledMessage(ctx, p.ScheduledID)
		if sErr != nil || sm == nil {
			return
		}
		rp := g.resolvedPeerFromScheduled(ctx, me.UID, sm.ChannelID, sm.ChannelType)
		if rp == nil {
			return
		}
		tgMsg, us, cs := g.mapScheduledMessage(ctx, sm, me, rp)
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{evt.FromUID}, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateNewScheduledMessage{Message: tgMsg}},
				Users:   us,
				Chats:   cs,
				Date:    now,
			}
		})
		return

	case "scheduled.sent":
		var p struct {
			ScheduledID     string `json:"scheduled_id"`
			NextScheduledID string `json:"next_scheduled_id"`
			ChannelID       string `json:"channel_id"`
			ChannelType     uint8  `json:"channel_type"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.ScheduledID == "" || evt.FromUID == "" {
			return
		}
		// P1-4: mapScheduledMessage registers sm.ID directly (without "sch:" prefix); fall back to "sch:" for legacy compatibility.
		schedMsgID := g.idMap.LookupMsgID(p.ScheduledID)
		if schedMsgID <= 0 {
			schedMsgID = g.idMap.LookupMsgID("sch:" + p.ScheduledID)
		}
		var nextMsg tg.MessageClass
		var nextUsers []tg.UserClass
		var nextChats []tg.ChatClass
		if p.NextScheduledID != "" {
			if me, mErr := g.store.GetUserByUID(ctx, evt.FromUID); mErr == nil && me != nil {
				if nextSM, sErr := g.store.GetScheduledMessage(ctx, p.NextScheduledID); sErr == nil && nextSM != nil {
					if rp := g.resolvedPeerFromScheduled(ctx, me.UID, nextSM.ChannelID, nextSM.ChannelType); rp != nil {
						nextMsg, nextUsers, nextChats = g.mapScheduledMessage(ctx, nextSM, me, rp)
					}
				}
			}
		}
		if schedMsgID <= 0 && nextMsg == nil {
			return
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers([]string{evt.FromUID}, sessionKey{}, func(sessCtx context.Context, _ string) tg.UpdatesClass {
			var peer tg.PeerClass
			if p.ChannelType == models.ChannelTypeGroup {
				peer = &tg.PeerChannel{ChannelID: g.idMap.GroupID(sessCtx, g.store, p.ChannelID)}
			} else {
				peer = &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, p.ChannelID)}
			}
			var upds []tg.UpdateClass
			if schedMsgID > 0 {
				upds = append(upds, &tg.UpdateDeleteScheduledMessages{
					Peer:     peer,
					Messages: []int{schedMsgID},
				})
			}
			if nextMsg != nil {
				upds = append(upds, &tg.UpdateNewScheduledMessage{Message: nextMsg})
			}
			return &tg.Updates{
				Updates: upds,
				Users:   nextUsers,
				Chats:   nextChats,
				Date:    now,
				Seq:     0,
			}
		})
		return

	case "channel.pref_updated":
		var p struct {
			ChannelID    string `json:"channel_id"`
			ChannelType  uint8  `json:"channel_type"`
			IsPinned     bool   `json:"is_pinned"`
			IsArchived   bool   `json:"is_archived"`
			IsMuted      bool   `json:"is_muted"`
			MuteUntil    int64  `json:"mute_until"`
			MarkedUnread bool   `json:"marked_unread"`
			Origin       string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || p.ChannelID == "" || len(uids) == 0 {
			return
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			var peer tg.PeerClass
			if p.ChannelType == models.ChannelTypeGroup {
				peer = &tg.PeerChannel{ChannelID: g.idMap.GroupID(sessCtx, g.store, p.ChannelID)}
			} else {
				peer = &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, p.ChannelID)}
			}
			pinUpd := &tg.UpdateDialogPinned{Pinned: p.IsPinned, Peer: &tg.DialogPeer{Peer: peer}}
			folderID := 0
			if p.IsArchived {
				folderID = 1
				pinUpd.SetFolderID(1)
			}
			ns := tg.PeerNotifySettings{}
			ns.SetShowPreviews(true)
			ns.SetSilent(p.IsMuted)
			if p.MuteUntil > int64(now) {
				ns.SetMuteUntil(int(p.MuteUntil))
			} else if p.IsMuted {
				ns.SetMuteUntil(2147483647)
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					pinUpd,
					&tg.UpdateFolderPeers{
						FolderPeers: []tg.FolderPeer{{Peer: peer, FolderID: folderID}},
						Pts:         g.currentUserPts(viewerUID),
						PtsCount:    0,
					},
					&tg.UpdateNotifySettings{
						Peer:           &tg.NotifyPeer{Peer: peer},
						NotifySettings: ns,
					},
					&tg.UpdateDialogUnreadMark{
						Unread: p.MarkedUnread,
						Peer:   &tg.DialogPeer{Peer: peer},
					},
				},
				Date: now,
			}
		})
		return

	case "folders.updated":
		var p struct {
			Origin string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || len(uids) == 0 {
			return
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateDialogFilters{}},
				Date:    now,
			}
		})
		return

	case "channel.theme_updated":
		var p struct {
			ChannelID     string `json:"channel_id"`
			ChannelType   uint8  `json:"channel_type"`
			ThemeEmoticon string `json:"theme_emoticon"`
			Origin        string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || p.ChannelID == "" || len(uids) == 0 {
			return
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			if p.ChannelType == models.ChannelTypeGroup {
				if grp, err := g.store.GetGroup(sessCtx, p.ChannelID); err == nil && grp != nil {
					ch := g.mapChannel(sessCtx, grp, viewerUID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
						Chats:   []tg.ChatClass{ch},
						Date:    now,
					}
				}
				return nil
			}
			peerUID := p.ChannelID
			if viewerUID == p.ChannelID && evt.FromUID != "" {
				peerUID = evt.FromUID
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdatePeerSettings{
						Peer:     &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, peerUID)},
						Settings: tg.PeerSettings{},
					},
				},
				Date: now,
			}
		})
		return

	case "profile.updated":
		var p struct {
			UID    string `json:"uid"`
			Origin string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" {
			return
		}
		targetUID := p.UID
		if targetUID == "" {
			targetUID = evt.FromUID
		}
		if targetUID == "" {
			return
		}
		if u, err := g.store.GetUserByUID(ctx, targetUID); err == nil && u != nil {
			now := int(time.Now().Unix())
			g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				tu := g.mapUser(sessCtx, u, viewerUID, viewerUID == u.UID)
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateUser{UserID: tu.ID}},
					Users:   []tg.UserClass{tu},
					Date:    now,
				}
			})
		}
		return

	case "privacy.updated":
		var p struct {
			Key    string `json:"key"`
			Origin string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || len(uids) == 0 {
			return
		}
		for _, uid := range uids {
			g.InvalidatePrivacyCache(uid)
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateConfig{}},
				Date:    now,
			}
		})
		return

	case "notifications.updated":
		var p struct {
			Origin string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || len(uids) == 0 {
			return
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			ns, err := g.store.GetUserNotificationSettings(sessCtx, viewerUID)
			if err != nil {
				return nil
			}
			mk := func(sc models.NotificationScopeSetting) tg.PeerNotifySettings {
				out := tg.PeerNotifySettings{}
				out.SetShowPreviews(sc.ShowPreviews)
				out.SetSilent(sc.Silent)
				if sc.MuteUntil > 0 {
					out.SetMuteUntil(sc.MuteUntil)
				}
				return out
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateNotifySettings{Peer: &tg.NotifyUsers{}, NotifySettings: mk(ns.Private)},
					&tg.UpdateNotifySettings{Peer: &tg.NotifyChats{}, NotifySettings: mk(ns.Group)},
					&tg.UpdateNotifySettings{Peer: &tg.NotifyBroadcasts{}, NotifySettings: mk(ns.Channels)},
				},
				Date: now,
			}
		})
		return

	case "saved_tags.updated":
		var p struct {
			Origin string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || len(uids) == 0 {
			return
		}
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateSavedReactionTags{}},
				Date:    now,
			}
		})
		return

	case "group.welcome_updated":
		var p struct {
			GroupID string `json:"group_id"`
			Origin  string `json:"origin"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.Origin == "mtproto" || p.GroupID == "" || len(uids) == 0 {
			return
		}
		if grp, err := g.store.GetGroup(ctx, p.GroupID); err == nil && grp != nil {
			now := int(time.Now().Unix())
			g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				ch := g.mapChannel(sessCtx, grp, viewerUID)
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
					Chats:   []tg.ChatClass{ch},
					Date:    now,
				}
			})
		}
		return

	case "message.deleted":
		var p struct {
			MessageID  string   `json:"message_id"`
			MessageIDs []string `json:"message_ids"`
			TGMsgID    int      `json:"tg_msg_id"`
			TGMsgIDs   []int    `json:"tg_msg_ids"`
			LocalOnly  bool     `json:"local_only"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		seenIDs := make(map[int]struct{})
		var ids []int
		addID := func(mid int) {
			if mid <= 0 {
				return
			}
			if _, dup := seenIDs[mid]; dup {
				return
			}
			seenIDs[mid] = struct{}{}
			ids = append(ids, mid)
		}
		if p.TGMsgID > 0 {
			addID(p.TGMsgID)
		}
		for _, tid := range p.TGMsgIDs {
			addID(tid)
		}
		// Use read-only LookupMsgID — NEVER allocate brand-new tg_msg_ids for already-deleted messages!
		firstGoID := p.MessageID
		if firstGoID == "" && len(p.MessageIDs) > 0 {
			firstGoID = p.MessageIDs[0]
		}
		if p.MessageID != "" {
			addID(g.idMap.LookupMsgID(p.MessageID))
		}
		for _, midStr := range p.MessageIDs {
			addID(g.idMap.LookupMsgID(midStr))
		}
		if len(ids) == 0 {
			return
		}
		g.invalidateMediaACLCache()
		orig := g.originForMsg("del:" + firstGoID)
		ptsCount := maxInt(len(ids), 1)
		if evt.ChannelType == models.ChannelTypeGroup {
			chPts := 0
			chPtsCount := ptsCount
			if p.LocalOnly {
				// P0-SYNC-1: Local-only group delete MUST NOT advance shared channel PTS or write mtproto_pts_log!
				chPts = g.currentChannelPts(evt.ChannelID)
				chPtsCount = 0
			} else if orig.ChannelPts > 0 {
				chPts = orig.ChannelPts
			} else {
				chPts = g.logChannelPtsDelete(ctx, evt.ChannelID, ids, ptsCount)
			}
			g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, _ string) tg.UpdatesClass {
				gid := g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateDeleteChannelMessages{
							ChannelID: gid,
							Messages:  ids,
							Pts:       chPts,
							PtsCount:  chPtsCount,
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  0,
				}
			})
			return
		}
		// SRV-13: Serialize per-viewer DM PTS allocation + write inside lockUserPush(viewerUID),
		// ensuring offline users still get delete_messages recorded in mtproto_pts_log cleanly.
		g.pushDMUpdatesSerialized(ctx, uids, orig.Key, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
			var uPts int
			if orig.Key != (sessionKey{}) && viewerUID == evt.FromUID && orig.ChannelPts > 0 {
				uPts = orig.ChannelPts
			} else {
				uPts = g.logUserPtsDelete(sessCtx, viewerUID, ids, ptsCount)
			}
			if !hasLive {
				return nil
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateDeleteMessages{
						Messages: ids,
						Pts:      uPts,
						PtsCount: ptsCount,
					},
				},
				Date: int(time.Now().Unix()),
				Seq:  0,
			}
		})

	case "message.event":
		var payload map[string]any
		if err := json.Unmarshal(evt.Payload, &payload); err != nil {
			return
		}
		msgType := 1
		if t, ok := payload["type"].(float64); ok {
			msgType = int(t)
		}
		switch msgType {
		case models.MsgTypeEdit:
			targetID := extractTargetMsgID(payload)
			if targetID == "" {
				return
			}
			if audit, err := g.store.GetAuditMessage(ctx, targetID); err == nil && audit != nil {
				var orig recentOrigin
				if editVer := int64(asFloat(payload["edit_ver"])); editVer > 0 {
					orig = g.originForMsg(fmt.Sprintf("edit:%s:%d", targetID, editVer))
				}
				if orig.Key == (sessionKey{}) && orig.ChannelPts == 0 {
					orig = g.originForMsg("edit:" + targetID)
				}
				if audit.ChannelType == models.ChannelTypeGroup {
					chPts := orig.ChannelPts
					if chPts <= 0 {
						chPts = g.logChannelPtsMessage(ctx, audit.ChannelID, "edit_message", audit)
					}
					g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
						msg, users, chats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
						return &tg.Updates{
							Updates: []tg.UpdateClass{&tg.UpdateEditChannelMessage{Message: msg, Pts: chPts, PtsCount: 1}},
							Users:   users,
							Chats:   chats,
							Date:    int(time.Now().Unix()),
							Seq:     0,
						}
					})
				} else {
					g.pushDMUpdatesSerialized(ctx, uids, orig.Key, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
						var uPts int
						if orig.Key != (sessionKey{}) && viewerUID == evt.FromUID && orig.ChannelPts > 0 {
							uPts = orig.ChannelPts
						} else {
							uPts = g.logUserPtsMessage(sessCtx, viewerUID, "edit_message", audit)
						}
						if !hasLive {
							return nil
						}
						msg, users, chats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
						return &tg.Updates{
							Updates: []tg.UpdateClass{&tg.UpdateEditMessage{Message: msg, Pts: uPts, PtsCount: 1}},
							Users:   users,
							Chats:   chats,
							Date:    int(time.Now().Unix()),
							Seq:     0,
						}
					})
				}
			}

		case models.MsgTypeRecall:
			g.invalidateMediaACLCache()
			targetID := extractTargetMsgID(payload)
			if targetID == "" {
				return
			}
			audit, _ := g.store.GetAuditMessage(ctx, targetID)
			tgMsgID := g.idMap.MsgID(targetID)
			if tgMsgID <= 0 {
				return
			}
			chType := evt.ChannelType
			chID := evt.ChannelID
			if audit != nil {
				chType = audit.ChannelType
				chID = audit.ChannelID
			}
			settings, _ := g.store.GetSettings(ctx)
			orig := g.originForMsg("del:" + targetID)
			if chType == models.ChannelTypeGroup && chID != "" {
				chPts := orig.ChannelPts
				if chPts <= 0 {
					if audit != nil && models.EffectiveAntiRecallMode(settings) == models.AntiRecallModeKeepWithNotice {
						chPts = g.logChannelPtsMessage(ctx, chID, "edit_message", audit)
					} else {
						chPts = g.logChannelPtsDelete(ctx, chID, []int{tgMsgID}, 1)
					}
				}
				g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
					if audit != nil && g.shouldRetainRecalledForViewer(sessCtx, settings, viewerUID) {
						msg, users, chats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
						return &tg.Updates{
							Updates: []tg.UpdateClass{&tg.UpdateEditChannelMessage{Message: msg, Pts: chPts, PtsCount: 1}},
							Users:   users,
							Chats:   chats,
							Date:    int(time.Now().Unix()),
							Seq:     0,
						}
					}
					gid := g.idMap.GroupID(sessCtx, g.store, chID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdateDeleteChannelMessages{
								ChannelID: gid,
								Messages:  []int{tgMsgID},
								Pts:       chPts,
								PtsCount:  1,
							},
						},
						Date: int(time.Now().Unix()),
						Seq:  0,
					}
				})
			} else {
				g.pushDMUpdatesSerialized(ctx, uids, orig.Key, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
					retain := audit != nil && g.shouldRetainRecalledForViewer(sessCtx, settings, viewerUID)
					var uPts int
					if orig.Key != (sessionKey{}) && viewerUID == evt.FromUID && orig.ChannelPts > 0 {
						uPts = orig.ChannelPts
					} else if retain {
						uPts = g.logUserPtsMessage(sessCtx, viewerUID, "edit_message", audit)
					} else {
						uPts = g.logUserPtsDelete(sessCtx, viewerUID, []int{tgMsgID}, 1)
					}
					if !hasLive {
						return nil
					}
					if retain {
						msg, users, chats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
						return &tg.Updates{
							Updates: []tg.UpdateClass{&tg.UpdateEditMessage{Message: msg, Pts: uPts, PtsCount: 1}},
							Users:   users,
							Chats:   chats,
							Date:    int(time.Now().Unix()),
							Seq:     0,
						}
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdateDeleteMessages{
								Messages: []int{tgMsgID},
								Pts:      uPts,
								PtsCount: 1,
							},
						},
						Date: int(time.Now().Unix()),
						Seq:  0,
					}
				})
			}

		case models.MsgTypeRead:
			if adv, hasAdv := payload["advanced"].(bool); hasAdv && !adv {
				// v4.6.5: Non-advancing duplicate read MUST NOT touch PTS or emit updates.
				return
			}
			lastID, _ := payload["last_msg_id"].(string)
			readerUID, _ := payload["reader_uid"].(string)
			if lastID == "" || readerUID == "" {
				return
			}
			maxID := g.idMap.MsgID(lastID)
			readOrig := g.originForMsg("read:" + readerUID + ":" + lastID)
			targets := uids
			hasReader := false
			for _, u := range targets {
				if u == readerUID {
					hasReader = true
					break
				}
			}
			if !hasReader {
				targets = append(append([]string(nil), targets...), readerUID)
			}
			if evt.ChannelType == models.ChannelTypeGroup {
				// v4.6.5 + SRV-5: Reading a supergroup NEVER advances shared channel PTS and NEVER
				// fans out UpdateReadChannelOutbox to all N members (prevents O(N^2) read-receipt storm).
				// Only sync UpdateReadChannelInbox to the reader's own other devices.
				groupReadPts := g.currentChannelPts(evt.ChannelID)
				g.pushUpdatesToUsers([]string{readerUID}, readOrig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
					gid := g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)
					stillUnread := g.computeStillUnreadCount(sessCtx, viewerUID, evt.ChannelID, models.ChannelTypeGroup, maxID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdateReadChannelInbox{
								ChannelID:        gid,
								MaxID:            maxID,
								StillUnreadCount: stillUnread,
								Pts:              groupReadPts,
							},
						},
						Date: int(time.Now().Unix()),
						Seq:  0,
					}
				})
			} else {
				resolvePeerUID := func(myUID string) string {
					p := evt.ChannelID
					if strings.HasPrefix(p, "p:") {
						return peerUIDFromAuditKey(myUID, p)
					}
					if p == myUID {
						return evt.FromUID
					}
					return p
				}
				g.pushDMUpdatesSerialized(ctx, targets, readOrig.Key, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
					if viewerUID == readerUID {
						// v4.6.5: If originating MTProto read recorded ChannelPts == 0 (no advance), NEVER fabricate a +1 logUserPtsRead!
						if readOrig.Key != (sessionKey{}) && readOrig.ChannelPts == 0 {
							return nil
						}
						peerUID := resolvePeerUID(viewerUID)
						if peerUID == "" {
							return nil
						}
						var uPts int
						if readOrig.Key != (sessionKey{}) && readOrig.ChannelPts > 0 {
							uPts = readOrig.ChannelPts
						} else {
							uPts = g.logUserPtsRead(sessCtx, viewerUID, "read_inbox", peerUID, maxID)
						}
						if !hasLive {
							return nil
						}
						dmKey := auditChannelKey(viewerUID, peerUID, models.ChannelTypePerson)
						stillUnread := g.computeStillUnreadCount(sessCtx, viewerUID, dmKey, models.ChannelTypePerson, maxID)
						return &tg.Updates{
							Updates: []tg.UpdateClass{
								&tg.UpdateReadHistoryInbox{
									Peer:             &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, peerUID)},
									MaxID:            maxID,
									StillUnreadCount: stillUnread,
									Pts:              uPts,
									PtsCount:         1,
								},
							},
							Date: int(time.Now().Unix()),
							Seq:  0,
						}
					}
					uPts := g.logUserPtsRead(sessCtx, viewerUID, "read_outbox", readerUID, maxID)
					if !hasLive {
						return nil
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdateReadHistoryOutbox{
								Peer:     &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, readerUID)},
								MaxID:    maxID,
								Pts:      uPts,
								PtsCount: 1,
							},
						},
						Date: int(time.Now().Unix()),
						Seq:  0,
					}
				})
			}

		case models.MsgTypeReaction:
			targetID := extractTargetMsgID(payload)
			if targetID == "" {
				return
			}
			tgMsgID := g.idMap.MsgID(targetID)
			orig := g.originForMsg("react:" + targetID)
			g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				var peer tg.PeerClass
				if evt.ChannelType == models.ChannelTypeGroup {
					peer = &tg.PeerChannel{ChannelID: g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)}
				} else {
					otherUID := evt.FromUID
					if otherUID == viewerUID {
						otherUID = evt.ChannelID
						if strings.HasPrefix(otherUID, "p:") {
							otherUID = peerUIDFromAuditKey(viewerUID, otherUID)
						}
					}
					peer = &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, otherUID)}
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateMessageReactions{
							Peer:      peer,
							MsgID:     tgMsgID,
							Reactions: g.buildMessageReactions(sessCtx, targetID, viewerUID),
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  0,
				}
			})

		case models.MsgTypePin:
			targetID := extractTargetMsgID(payload)
			if targetID == "" {
				return
			}
			unpin, _ := payload["unpin"].(bool)
			if actionStr, _ := payload["action"].(string); strings.EqualFold(strings.TrimSpace(actionStr), "unpin") {
				unpin = true
			}
			tgMsgID := g.idMap.MsgID(targetID)
			orig := g.originForMsg("pin:" + targetID)
			if evt.ChannelType == models.ChannelTypeGroup {
				chPts := orig.ChannelPts
				if chPts <= 0 {
					chPts = g.logChannelPtsPin(ctx, evt.ChannelID, []int{tgMsgID}, !unpin)
				}
				g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
					gid := g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdatePinnedChannelMessages{
								Pinned:    !unpin,
								ChannelID: gid,
								Messages:  []int{tgMsgID},
								Pts:       chPts,
								PtsCount:  1,
							},
						},
						Date: int(time.Now().Unix()),
						Seq:  0,
					}
				})
			} else {
				g.pushDMUpdatesSerialized(ctx, uids, orig.Key, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
					otherUID := evt.FromUID
					if otherUID == viewerUID {
						otherUID = evt.ChannelID
					}
					if strings.HasPrefix(otherUID, "p:") {
						otherUID = peerUIDFromAuditKey(viewerUID, otherUID)
					}
					var uPts int
					if orig.Key != (sessionKey{}) && viewerUID == evt.FromUID && orig.ChannelPts > 0 {
						uPts = orig.ChannelPts
					} else {
						uPts = g.logUserPtsPin(sessCtx, viewerUID, otherUID, []int{tgMsgID}, !unpin)
					}
					if !hasLive {
						return nil
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdatePinnedMessages{
								Pinned:   !unpin,
								Peer:     &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, otherUID)},
								Messages: []int{tgMsgID},
								Pts:      uPts,
								PtsCount: 1,
							},
						},
						Date: int(time.Now().Unix()),
						Seq:  0,
					}
				})
			}

		case models.MsgTypePollVote:
			pollID, _ := payload["poll_id"].(string)
			if pollID == "" {
				if pollMap, ok := payload["poll"].(map[string]any); ok {
					pollID, _ = pollMap["poll_id"].(string)
				}
			}
			if pollID == "" {
				return
			}
			poll, err := g.store.GetPoll(ctx, pollID)
			if err != nil || poll == nil {
				return
			}
			var targets []string
			if onlyUID, _ := payload["only_uid"].(string); strings.TrimSpace(onlyUID) != "" {
				targets = []string{strings.TrimSpace(onlyUID)}
			} else {
				targets = append([]string(nil), uids...)
				if poll.ChannelType == models.ChannelTypeGroup && poll.ChannelID != "" {
					targets = append(targets, g.groupMemberUIDs(ctx, poll.ChannelID, nil)...)
				} else if poll.ChannelType == models.ChannelTypePerson && strings.HasPrefix(poll.ChannelID, "p:") {
					parts := strings.Split(poll.ChannelID, ":")
					if len(parts) == 3 {
						if parts[1] != "" {
							targets = append(targets, parts[1])
						}
						if parts[2] != "" {
							targets = append(targets, parts[2])
						}
					}
				}
			}
			orig := g.originForMsg("poll:" + pollID)
			g.pushUpdatesToUsers(targets, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				tgPoll, tgResults := g.mapPoll(sessCtx, poll, viewerUID)
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateMessagePoll{
							PollID:  tgPoll.ID,
							Poll:    *tgPoll,
							Results: *tgResults,
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  0,
				}
			})

		case models.MsgTypeTodoUpdate:
			g.handleTodoUpdatePush(ctx, uids, payload)

		default:
			msgIDStr, _ := payload["message_id"].(string)
			orig := g.originForMsg(msgIDStr)
			expectedChKey := evt.ChannelID
			if evt.ChannelType != models.ChannelTypeGroup && evt.FromUID != "" && evt.ChannelID != "" && !strings.HasPrefix(evt.ChannelID, "p:") {
				expectedChKey = auditChannelKey(evt.FromUID, evt.ChannelID, models.ChannelTypePerson)
			}
			var audit *models.AuditMessage
			if msgIDStr != "" {
				if m, err := g.store.GetAuditMessage(ctx, msgIDStr); err == nil && m != nil {
					// P0-R23-SRV-1: Strictly verify fetched audit record belongs to the exact event channel/sender
					// so a colliding message_id can NEVER leak foreign chat plaintext or media into another session.
					if m.ChannelType != evt.ChannelType ||
						(expectedChKey != "" && m.ChannelID != expectedChKey) ||
						(evt.FromUID != "" && m.FromUID != "" && m.FromUID != evt.FromUID) {
						return
					}
					audit = m
				}
			}
			if audit == nil {
				audit = &models.AuditMessage{
					MessageID:   msgIDStr,
					ChannelID:   expectedChKey,
					ChannelType: evt.ChannelType,
					FromUID:     evt.FromUID,
					MsgType:     msgType,
					PayloadJSON: string(evt.Payload),
					CreatedAt:   time.Now(),
				}
			}
			if audit.ChannelType == models.ChannelTypeGroup {
				chPts := orig.ChannelPts
				if chPts <= 0 {
					chPts = g.logChannelPtsMessage(ctx, audit.ChannelID, "new_message", audit)
				}
				g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
					msg, users, chats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: msg, Pts: chPts, PtsCount: 1}},
						Users:   users,
						Chats:   chats,
						Date:    int(time.Now().Unix()),
						Seq:     0,
					}
				})
			} else {
				g.pushDMUpdatesSerialized(ctx, uids, orig.Key, func(sessCtx context.Context, viewerUID string, hasLive bool) tg.UpdatesClass {
					var uPts int
					if orig.Key != (sessionKey{}) && viewerUID == evt.FromUID && orig.ChannelPts > 0 {
						uPts = orig.ChannelPts
					} else {
						uPts = g.logUserPtsMessage(sessCtx, viewerUID, "new_message", audit)
					}
					if !hasLive {
						return nil
					}
					msg, users, chats := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: msg, Pts: uPts, PtsCount: 1}},
						Users:   users,
						Chats:   chats,
						Date:    int(time.Now().Unix()),
						Seq:     0,
					}
				})
			}
		}
	}
}

// sendServiceNotification delivers a canonical DM from sys_777000 ("发电报") to targetUID.
// Delegates to api.Server when attached, or persists and pushes directly via store + MTProto sessions
// when Gateway runs standalone (e.g. in unit tests).
func (g *Gateway) sendServiceNotification(ctx context.Context, targetUID, title, body string, showBanner bool) {
	targetUID = strings.TrimSpace(targetUID)
	if targetUID == "" || models.IsSystemUser(targetUID, "") {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if g.apiSrv != nil {
		_, _ = g.apiSrv.SendServiceNotification(ctx, targetUID, title, body, showBanner)
		return
	}
	if g.store == nil {
		return
	}
	if u, err := g.store.GetUserByUID(ctx, models.SystemServiceUID); err != nil || u == nil {
		_ = g.store.CreateUser(ctx, &models.User{
			UID:            models.SystemServiceUID,
			Username:       models.SystemServiceUsername,
			UsernameLocked: true,
			Nickname:       models.SystemServiceNickname,
			Bio:            "发电报官方安全与系统服务通知（只读）",
			PasswordHash:   "!system_locked!",
			Role:           models.RoleSystem,
			Status:         "active",
			OnlinePrivacy:  "nobody",
		})
	}
	cleanTitle := strings.TrimSpace(title)
	cleanBody := strings.TrimSpace(body)
	fullText := cleanBody
	if cleanTitle != "" && cleanBody != "" {
		fullText = "【" + cleanTitle + "】\n" + cleanBody
	} else if cleanTitle != "" {
		fullText = cleanTitle
	}
	if fullText == "" {
		return
	}
	if api.IsOTPServiceNotification(cleanTitle, cleanBody) {
		showBanner = false
	}
	now := time.Now().UTC()
	shortID := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	msgID := "svc_" + shortID
	payloadBytes, _ := json.Marshal(map[string]any{
		"message_id":    msgID,
		"from_uid":      models.SystemServiceUID,
		"from_name":     models.SystemServiceNickname,
		"type":          models.MsgTypeText,
		"msg_type":      models.MsgTypeText,
		"text":          fullText,
		"title":         cleanTitle,
		"service_notif": true,
		"show_banner":   showBanner,
		"sent_at":       now.Format(time.RFC3339),
		"created_at":    now.Format(time.RFC3339),
	})
	audit := &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   auditChannelKey(models.SystemServiceUID, targetUID, models.ChannelTypePerson),
		ChannelType: models.ChannelTypePerson,
		FromUID:     models.SystemServiceUID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: string(payloadBytes),
		CreatedAt:   now,
	}
	if err := g.store.SaveAuditMessage(ctx, audit); err != nil {
		return
	}
	if g.hub != nil {
		_ = g.hub.SendMessage(ctx, models.SystemServiceUID, targetUID, models.ChannelTypePerson, payloadBytes)
		if showBanner {
			bannerPayload, _ := json.Marshal(map[string]any{
				"type":    "FDB_SERVICE_" + shortID[:8],
				"title":   cleanTitle,
				"message": fullText,
				"popup":   true,
			})
			g.hub.PushToUIDs([]string{targetUID}, wshub.Event{
				Type:      "service.banner",
				Payload:   bannerPayload,
				Timestamp: time.Now().UnixMilli(),
			})
		}
		return
	}
	g.pushUpdatesToUsers([]string{targetUID}, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		msg, users, chats := g.mapAuditMessage(sessCtx, audit, viewerUID)
		var upds []tg.UpdateClass
		upds = append(upds, &tg.UpdateNewMessage{Message: msg, Pts: g.nextUserPts(viewerUID), PtsCount: 1})
		if showBanner {
			upds = append(upds, &tg.UpdateServiceNotification{
				Popup:   true,
				Type:    "FDB_SERVICE_" + shortID[:8],
				Message: fullText,
				Media:   &tg.MessageMediaEmpty{},
			})
		}
		return &tg.Updates{
			Updates: upds,
			Users:   users,
			Chats:   chats,
			Date:    int(now.Unix()),
			Seq:     0,
		}
	})
}

func encodeTypingActionNameR27(act tg.SendMessageActionClass) (name string, emoji string) {
	switch v := act.(type) {
	case *tg.SendMessageCancelAction:
		return "cancel", ""
	case *tg.SendMessageRecordAudioAction:
		return "recordAudio", ""
	case *tg.SendMessageUploadAudioAction:
		return "uploadAudio", ""
	case *tg.SendMessageRecordVideoAction:
		return "recordVideo", ""
	case *tg.SendMessageUploadVideoAction:
		return "uploadVideo", ""
	case *tg.SendMessageUploadPhotoAction:
		return "uploadPhoto", ""
	case *tg.SendMessageUploadDocumentAction:
		return "uploadFile", ""
	case *tg.SendMessageRecordRoundAction:
		return "recordRound", ""
	case *tg.SendMessageUploadRoundAction:
		return "uploadRound", ""
	case *tg.SendMessageChooseStickerAction:
		return "chooseSticker", ""
	case *tg.SendMessageGeoLocationAction:
		return "geoLocation", ""
	case *tg.SendMessageChooseContactAction:
		return "chooseContact", ""
	case *tg.SendMessageGamePlayAction:
		return "gamePlay", ""
	case *tg.SpeakingInGroupCallAction:
		return "speakingInGroupCall", ""
	case *tg.SendMessageEmojiInteraction:
		return "emojiInteraction", v.Emoticon
	case *tg.SendMessageEmojiInteractionSeen:
		return "emojiInteractionSeen", v.Emoticon
	default:
		return encodeTypingActionName(act), ""
	}
}

func decodeTypingActionClassR27(name, emoji string) tg.SendMessageActionClass {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "uploadfile", "upload_file", "uploaddocument", "upload_document":
		return &tg.SendMessageUploadDocumentAction{}
	case "choosecontact", "choose_contact":
		return &tg.SendMessageChooseContactAction{}
	case "gameplay", "game_play":
		return &tg.SendMessageGamePlayAction{}
	case "speakingingroupcall", "speaking_in_group_call":
		return &tg.SpeakingInGroupCallAction{}
	case "emojiinteraction", "emoji_interaction":
		return &tg.SendMessageEmojiInteraction{Emoticon: emoji}
	case "emojiinteractionseen", "emoji_interaction_seen":
		return &tg.SendMessageEmojiInteractionSeen{Emoticon: emoji}
	default:
		return decodeTypingActionClass(name)
	}
}

func (g *Gateway) resolvedPeerFromScheduled(ctx context.Context, selfUID, channelID string, channelType uint8) *resolvedPeer {
	if channelID == "" {
		return nil
	}
	if channelType == models.ChannelTypeGroup {
		chID := g.idMap.GroupID(ctx, g.store, channelID)
		return &resolvedPeer{
			ChannelType: models.ChannelTypeGroup,
			TargetID:    channelID,
			ChannelKey:  channelID,
			TGPeer:      &tg.PeerChannel{ChannelID: chID},
		}
	}
	targetUID := channelID
	if strings.HasPrefix(channelID, "p:") {
		targetUID = peerUIDFromAuditKey(selfUID, channelID)
	}
	if targetUID == "" {
		targetUID = selfUID
	}
	return &resolvedPeer{
		ChannelType: models.ChannelTypePerson,
		TargetID:    targetUID,
		ChannelKey:  auditChannelKey(selfUID, targetUID, models.ChannelTypePerson),
		TGPeer:      &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, targetUID)},
	}
}



