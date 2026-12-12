package mtproto

import (
	"context"
	"encoding/json"
	"strings"
	"time"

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
			Qts:         int(g.qtsCounter.Load()),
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
		curPts := g.currentUserPts(me.UID)
		now := int(time.Now().Unix())
		// If client pts is wildly stale (e.g., pre-v4.0.1 restart) or far behind, instruct client to reload dialogs/history cleanly
		if req.Pts > 0 && curPts-req.Pts > 100 {
			return &tg.UpdatesDifferenceTooLong{Pts: curPts}, true, nil
		}
		if req.Pts < curPts {
			// Gather any missed DM / Saved Messages across the user's active person dialogs.
			sums, _, _ := g.store.ListDialogs(r.ctx, me.UID, false, "", 50)
			var newMsgs []tg.MessageClass
			userMap := map[int64]*tg.User{}
			chatMap := map[int64]*tg.Channel{}
			meTG := g.mapUser(r.ctx, me, me.UID, true)
			userMap[meTG.ID] = meTG
			if req.Pts > 0 {
				for _, d := range sums {
					if d.ChannelType != models.ChannelTypePerson {
						continue
					}
					chKey := auditChannelKey(me.UID, d.ChannelID, models.ChannelTypePerson)
					missed, err := g.store.ListChannelMessagesAfterTGID(r.ctx, chKey, models.ChannelTypePerson, req.Pts, 50)
					if err != nil || len(missed) == 0 {
						continue
					}
					for i := range missed {
						m, us, cs := g.mapAuditMessage(r.ctx, &missed[i], me.UID)
						newMsgs = append(newMsgs, m)
						collectUsersAndChats(userMap, chatMap, us, cs)
						g.ensureMessagePeersPopulated(r.ctx, me.UID, m, userMap, chatMap)
					}
				}
			}
			// ALWAYS return UpdatesDifference advancing State.Pts to curPts whenever req.Pts < curPts,
			// even when len(newMsgs) == 0, so iOS never gets stuck in an infinite "正在刷新..." loop!
			return &tg.UpdatesDifference{
				NewMessages: newMsgs,
				Chats:       mapValuesChats(chatMap),
				Users:       mapValuesUsers(userMap),
				State: tg.UpdatesState{
					Pts:  curPts,
					Qts:  int(g.qtsCounter.Load()),
					Date: now,
					Seq:  0,
				},
			}, true, nil
		}
		return &tg.UpdatesDifferenceEmpty{
			Date: now,
			Seq:  0,
		}, true, nil

	case tg.UpdatesGetChannelDifferenceRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.UpdatesGetChannelDifferenceRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		pts := int(g.ptsBaseline())
		if ch, ok := req.Channel.(*tg.InputChannel); ok {
			gid := g.idMap.ResolveGroupID(r.ctx, g.store, ch.ChannelID)
			if gid == "" {
				return nil, true, tgerr.New(400, "CHANNEL_INVALID")
			}
			if !g.canAccessChannel(r.ctx, me.UID, gid, models.ChannelTypeGroup) {
				return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
			}
			pts = g.currentChannelPts(gid)
			if req.Pts > 0 && pts-req.Pts > 100 {
				var topMsgs []tg.MessageClass
				userMap := map[int64]*tg.User{}
				chatMap := map[int64]*tg.Channel{}
				if grp, err := g.store.GetGroup(r.ctx, gid); err == nil && grp != nil {
					tgCh := g.mapChannel(r.ctx, grp, me.UID)
					chatMap[tgCh.ID] = tgCh
				}
				if recent, err := g.store.ListChannelMessagesKeyset(r.ctx, gid, models.ChannelTypeGroup, nil, nil, 30); err == nil {
					for i := range recent {
						m, us, cs := g.mapAuditMessage(r.ctx, &recent[i], me.UID)
						topMsgs = append(topMsgs, m)
						collectUsersAndChats(userMap, chatMap, us, cs)
						g.ensureMessagePeersPopulated(r.ctx, me.UID, m, userMap, chatMap)
					}
				}
				notify := tg.PeerNotifySettings{}
				notify.SetShowPreviews(true)
				res := &tg.UpdatesChannelDifferenceTooLong{
					Final:    true,
					Dialog:   &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: ch.ChannelID}, NotifySettings: notify},
					Messages: topMsgs,
					Chats:    mapValuesChats(chatMap),
					Users:    mapValuesUsers(userMap),
				}
				return res, true, nil
			}
			if req.Pts > 0 && req.Pts < pts {
				limit := req.Limit
				if limit <= 0 || limit > 100 {
					limit = 50
				}
				missed, err := g.store.ListChannelMessagesAfterTGID(r.ctx, gid, models.ChannelTypeGroup, req.Pts, limit)
				if err == nil && len(missed) > 0 {
					var newMsgs []tg.MessageClass
					userMap := map[int64]*tg.User{}
					chatMap := map[int64]*tg.Channel{}
					if grp, err := g.store.GetGroup(r.ctx, gid); err == nil && grp != nil {
						tgCh := g.mapChannel(r.ctx, grp, me.UID)
						chatMap[tgCh.ID] = tgCh
					}
					for i := range missed {
						m, us, cs := g.mapAuditMessage(r.ctx, &missed[i], me.UID)
						newMsgs = append(newMsgs, m)
						collectUsersAndChats(userMap, chatMap, us, cs)
						g.ensureMessagePeersPopulated(r.ctx, me.UID, m, userMap, chatMap)
					}
					return &tg.UpdatesChannelDifference{
						Final:       len(missed) < limit,
						Pts:         pts,
						NewMessages: newMsgs,
						Chats:       mapValuesChats(chatMap),
						Users:       mapValuesUsers(userMap),
					}, true, nil
				}
			}
		}
		return &tg.UpdatesChannelDifferenceEmpty{
			Final: true,
			Pts:   pts,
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

// pushUpdatesToUsers pushes an MTProto Updates object to all active desktop/mobile sessions of targetUIDs.
// If exclude is non-zero, that originating sessionKey is skipped (it already received the RPC result).
func (g *Gateway) pushUpdatesToUsers(targetUIDs []string, exclude sessionKey, buildForUser func(sessCtx context.Context, uid string) tg.UpdatesClass) {
	type pushTarget struct {
		sess *liveSession
		uid  string
	}
	g.mu.RLock()
	var targets []pushTarget
	if targetUIDs == nil {
		for sk, sess := range g.liveSessions {
			uid := sess.getUserUID()
			if uid != "" && (exclude == (sessionKey{}) || sk != exclude) {
				targets = append(targets, pushTarget{sess: sess, uid: uid})
			}
		}
	} else {
		seen := make(map[sessionKey]struct{}, len(targetUIDs))
		for _, uid := range targetUIDs {
			for sk, sess := range g.sessionsByUser[uid] {
				if exclude != (sessionKey{}) && sk == exclude {
					continue
				}
				if _, dup := seen[sk]; !dup {
					seen[sk] = struct{}{}
					curUID := sess.getUserUID()
					if curUID != "" {
						targets = append(targets, pushTarget{sess: sess, uid: curUID})
					}
				}
			}
		}
	}
	g.mu.RUnlock()

	if len(targets) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, t := range targets {
		sessCtx := withSessionDC(ctx, g.connDC(t.sess))
		upd := buildForUser(sessCtx, t.uid)
		if upd == nil {
			continue
		}
		_ = g.sendEncrypted(sessCtx, t.sess, proto.MessageFromServer, true, upd)
	}
}

func (g *Gateway) resolveEventTargets(ctx context.Context, evt wshub.Event, uids []string) []string {
	if evt.ChannelType != models.ChannelTypeGroup || evt.ChannelID == "" {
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
	chPts := 0
	if audit.ChannelType == models.ChannelTypeGroup {
		if orig.ChannelPts > 0 {
			chPts = orig.ChannelPts
		} else {
			chPts = g.nextChannelPts(audit.ChannelID)
		}
	}
	g.pushUpdatesToUsers(targets, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		msg, users, chats := g.mapAuditMessage(sessCtx, audit, viewerUID)
		var upd tg.UpdateClass
		if audit.ChannelType == models.ChannelTypeGroup {
			upd = &tg.UpdateEditChannelMessage{Message: msg, Pts: chPts, PtsCount: 1}
		} else {
			upd = &tg.UpdateEditMessage{Message: msg, Pts: g.nextUserPts(viewerUID), PtsCount: 1}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{upd},
			Users:   users,
			Chats:   chats,
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}
	})
}

// onHubEvent bridges real-time events from wshub.Hub (Web Client / REST / Admin / Invite Auto-Greeting)
// straight into live MTProto 2.0 sessions so FaDianBao Desktop/Mobile receives messages & updates with <10ms latency!
func (g *Gateway) onHubEvent(uids []string, evt wshub.Event) {
	// Always handle full-user session revocations (Admin Ban / Force Kick) even if the user has no live MTProto TCP socket
	// right now, so persisted DB auth keys are immediately unbound!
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

	// Skip fast if no live MTProto sessions exist
	g.mu.RLock()
	hasLive := len(g.liveSessions) > 0
	g.mu.RUnlock()
	if !hasLive {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Ensure MTProto-only group members (without an active WebSocket tab) always receive live group pushes!
	uids = g.resolveEventTargets(ctx, evt, uids)

	switch evt.Type {
	case "session.new_authorization":
		var p struct {
			SessionID   string `json:"session_id"`
			Hash        int64  `json:"hash"`
			DeviceName  string `json:"device_name"`
			Location    string `json:"location"`
			Unconfirmed bool   `json:"unconfirmed"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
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
			SessionID string `json:"session_id"`
			Hash      int64  `json:"hash"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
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

	case "group.updated":
		groupID := evt.ChannelID
		if groupID == "" {
			var p struct {
				GroupID string `json:"group_id"`
			}
			_ = json.Unmarshal(evt.Payload, &p)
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
			ClearAll       bool     `json:"clear_all"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil {
			return
		}
		tgIDs := make([]int, 0, len(p.MessageIDs))
		for _, mid := range p.MessageIDs {
			if id := g.idMap.MsgID(mid); id > 0 {
				tgIDs = append(tgIDs, id)
			}
		}
		if len(tgIDs) == 0 {
			return
		}
		now := int(time.Now().Unix())
		if p.ChannelType == models.ChannelTypeGroup {
			tgChID := g.idMap.GroupID(ctx, g.store, p.ChannelID)
			chPts := g.addChannelPts(p.ChannelID, len(tgIDs))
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
		g.pushUpdatesToUsers(uids, sessionKey{}, func(_ context.Context, viewerUID string) tg.UpdatesClass {
			pts := g.addUserPts(viewerUID, len(tgIDs))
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

	case "noforwards.updated":
		var p struct {
			ChannelType uint8  `json:"channel_type"`
			ActorUID    string `json:"actor_uid"`
			PeerUID     string `json:"peer_uid"`
			PrevValue   bool   `json:"prev_value"`
			Enabled     bool   `json:"enabled"`
			FromMTProto bool   `json:"from_mtproto"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.FromMTProto || p.ChannelType != models.ChannelTypePerson {
			return
		}
		if p.ActorUID != "" && p.PeerUID != "" {
			_, _ = g.push1v1NoForwardsUpdates(ctx, sessionKey{}, p.ActorUID, p.PeerUID, p.PrevValue, p.Enabled)
		}
		return

	case "todo.updated":
		var payload map[string]any
		if err := json.Unmarshal(evt.Payload, &payload); err == nil && payload != nil {
			g.handleTodoUpdatePush(ctx, uids, payload)
		}
		return

	case "user.updated":
		var p struct {
			User *models.User `json:"user"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.User == nil {
			return
		}
		tgID := g.idMap.RegisterUser(p.User)
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			tu := g.mapUser(sessCtx, p.User, viewerUID, false)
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
		tgID := g.idMap.UserID(ctx, g.store, p.UID)
		var st tg.UserStatusClass
		if p.Online {
			st = &tg.UserStatusOnline{Expires: int(time.Now().Unix()) + 300}
		} else {
			st = &tg.UserStatusOffline{WasOnline: int(time.Now().Unix())}
		}
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			if viewerUID != p.UID && !g.isOnlinePresenceAllowedForViewer(sessCtx, viewerUID) {
				return nil
			}
			return &tg.UpdateShort{
				Update: &tg.UpdateUserStatus{UserID: tgID, Status: st},
				Date:   int(time.Now().Unix()),
			}
		})

	case "typing.update":
		fromUID := evt.FromUID
		if fromUID == "" {
			return
		}
		var tp struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(evt.Payload, &tp)
		var act tg.SendMessageActionClass = &tg.SendMessageTypingAction{}
		if strings.EqualFold(strings.TrimSpace(tp.Action), "cancel") {
			act = &tg.SendMessageCancelAction{}
		}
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
				return &tg.UpdateShort{
					Update: &tg.UpdateChannelUserTyping{
						ChannelID: gid,
						FromID:    &tg.PeerUser{UserID: fromID},
						Action:    act,
					},
					Date: int(time.Now().Unix()),
				}
			}
			return &tg.UpdateShort{
				Update: &tg.UpdateUserTyping{
					UserID: fromID,
					Action: act,
				},
				Date: int(time.Now().Unix()),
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

	case "scheduled.sent":
		var p struct {
			ScheduledID string `json:"scheduled_id"`
			ChannelID   string `json:"channel_id"`
			ChannelType uint8  `json:"channel_type"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.ScheduledID == "" || evt.FromUID == "" {
			return
		}
		schedMsgID := g.idMap.LookupMsgID("sch:" + p.ScheduledID)
		if schedMsgID <= 0 {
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
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateDeleteScheduledMessages{
						Peer:     peer,
						Messages: []int{schedMsgID},
					},
				},
				Date: now,
				Seq:  0,
			}
		})
		return

	case "message.deleted":
		var p struct {
			MessageID  string   `json:"message_id"`
			MessageIDs []string `json:"message_ids"`
			TGMsgIDs   []int    `json:"tg_msg_ids"`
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
		for _, tid := range p.TGMsgIDs {
			addID(tid)
		}
		// Use read-only LookupMsgID — NEVER allocate brand-new tg_msg_ids for already-deleted messages!
		if p.MessageID != "" {
			addID(g.idMap.LookupMsgID(p.MessageID))
		}
		for _, midStr := range p.MessageIDs {
			addID(g.idMap.LookupMsgID(midStr))
		}
		if len(ids) == 0 {
			return
		}
		chPts := 0
		if evt.ChannelType == models.ChannelTypeGroup {
			chPts = g.nextChannelPts(evt.ChannelID)
		}
		g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			if evt.ChannelType == models.ChannelTypeGroup {
				gid := g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateDeleteChannelMessages{
							ChannelID: gid,
							Messages:  ids,
							Pts:       chPts,
							PtsCount:  1,
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  0,
				}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateDeleteMessages{
						Messages: ids,
						Pts:      g.nextUserPts(viewerUID),
						PtsCount: 1,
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
				orig := g.originForMsg("edit:" + targetID)
				chPts := 0
				if audit.ChannelType == models.ChannelTypeGroup {
					if orig.ChannelPts > 0 {
						chPts = orig.ChannelPts
					} else {
						chPts = g.nextChannelPts(audit.ChannelID)
					}
				}
				g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
					msg, users, chats := g.mapAuditMessage(sessCtx, audit, viewerUID)
					var upd tg.UpdateClass
					if audit.ChannelType == models.ChannelTypeGroup {
						upd = &tg.UpdateEditChannelMessage{Message: msg, Pts: chPts, PtsCount: 1}
					} else {
						upd = &tg.UpdateEditMessage{Message: msg, Pts: g.nextUserPts(viewerUID), PtsCount: 1}
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{upd},
						Users:   users,
						Chats:   chats,
						Date:    int(time.Now().Unix()),
						Seq:     0,
					}
				})
			}

		case models.MsgTypeRecall:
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
			chPts := 0
			if chType == models.ChannelTypeGroup && chID != "" {
				chPts = g.nextChannelPts(chID)
			}
			g.pushUpdatesToUsers(uids, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				if audit != nil && g.shouldRetainRecalledForViewer(sessCtx, settings, viewerUID) {
					msg, users, chats := g.mapAuditMessage(sessCtx, audit, viewerUID)
					var upd tg.UpdateClass
					if chType == models.ChannelTypeGroup {
						upd = &tg.UpdateEditChannelMessage{Message: msg, Pts: chPts, PtsCount: 1}
					} else {
						upd = &tg.UpdateEditMessage{Message: msg, Pts: g.nextUserPts(viewerUID), PtsCount: 1}
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{upd},
						Users:   users,
						Chats:   chats,
						Date:    int(time.Now().Unix()),
						Seq:     0,
					}
				}
				if chType == models.ChannelTypeGroup {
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
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateDeleteMessages{
							Messages: []int{tgMsgID},
							Pts:      g.nextUserPts(viewerUID),
							PtsCount: 1,
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  0,
				}
			})

		case models.MsgTypeRead:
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
			g.pushUpdatesToUsers(targets, readOrig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				if viewerUID == readerUID {
					// Multi-device read sync: clear unread badge on reader's OTHER logged-in devices!
					if evt.ChannelType == models.ChannelTypeGroup {
						gid := g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)
						return &tg.Updates{
							Updates: []tg.UpdateClass{
								&tg.UpdateReadChannelInbox{
									ChannelID:        gid,
									MaxID:            maxID,
									StillUnreadCount: 0,
									Pts:              g.currentChannelPts(evt.ChannelID),
								},
							},
							Date: int(time.Now().Unix()),
							Seq:  0,
						}
					}
					peerUID := evt.ChannelID
					if peerUID == readerUID {
						peerUID = evt.FromUID
					}
					if peerUID == "" {
						return nil
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdateReadHistoryInbox{
								Peer:             &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, peerUID)},
								MaxID:            maxID,
								StillUnreadCount: 0,
								Pts:              g.nextUserPts(viewerUID),
								PtsCount:         1,
							},
						},
						Date: int(time.Now().Unix()),
						Seq:  0,
					}
				}
				if evt.ChannelType == models.ChannelTypeGroup {
					gid := g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)
					return &tg.Updates{
						Updates: []tg.UpdateClass{
							&tg.UpdateReadChannelOutbox{
								ChannelID: gid,
								MaxID:     maxID,
							},
						},
						Date: int(time.Now().Unix()),
						Seq:  0,
					}
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateReadHistoryOutbox{
							Peer:     &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, readerUID)},
							MaxID:    maxID,
							Pts:      g.nextUserPts(viewerUID),
							PtsCount: 1,
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  0,
				}
			})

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
			chPts := 0
			if evt.ChannelType == models.ChannelTypeGroup {
				if orig.ChannelPts > 0 {
					chPts = orig.ChannelPts
				} else {
					chPts = g.nextChannelPts(evt.ChannelID)
				}
			}
			g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				if evt.ChannelType == models.ChannelTypeGroup {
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
				}
				otherUID := evt.FromUID
				if otherUID == viewerUID {
					otherUID = evt.ChannelID
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdatePinnedMessages{
							Pinned:   !unpin,
							Peer:     &tg.PeerUser{UserID: g.idMap.UserID(sessCtx, g.store, otherUID)},
							Messages: []int{tgMsgID},
							Pts:      g.nextUserPts(viewerUID),
							PtsCount: 1,
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  0,
				}
			})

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
			targets := append([]string(nil), uids...)
			if poll.ChannelType == models.ChannelTypeGroup && poll.ChannelID != "" {
				targets = append(targets, g.groupMemberUIDs(ctx, poll.ChannelID, nil)...)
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
			var audit *models.AuditMessage
			if msgIDStr != "" {
				if m, err := g.store.GetAuditMessage(ctx, msgIDStr); err == nil && m != nil {
					audit = m
				}
			}
			if audit == nil {
				chKey := evt.ChannelID
				if evt.ChannelType != models.ChannelTypeGroup && evt.FromUID != "" && evt.ChannelID != "" && len(evt.ChannelID) > 0 && evt.ChannelID[0] != 'p' {
					chKey = auditChannelKey(evt.FromUID, evt.ChannelID, models.ChannelTypePerson)
				}
				audit = &models.AuditMessage{
					MessageID:   msgIDStr,
					ChannelID:   chKey,
					ChannelType: evt.ChannelType,
					FromUID:     evt.FromUID,
					MsgType:     msgType,
					PayloadJSON: string(evt.Payload),
					CreatedAt:   time.Now(),
				}
			}
			// For MTProto-originated group messages, reuse the exact channelPts assigned to this message
			// so every receiver gets the EXACT same monotonic pts (+1) even during concurrent album sends!
			chPts := 0
			if audit.ChannelType == models.ChannelTypeGroup {
				if orig.ChannelPts > 0 {
					chPts = orig.ChannelPts
				} else {
					chPts = g.nextChannelPts(audit.ChannelID)
				}
			}
			g.pushUpdatesToUsers(uids, orig.Key, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				msg, users, chats := g.mapAuditMessage(sessCtx, audit, viewerUID)
				var upd tg.UpdateClass
				if audit.ChannelType == models.ChannelTypeGroup {
					upd = &tg.UpdateNewChannelMessage{Message: msg, Pts: chPts, PtsCount: 1}
				} else {
					upd = &tg.UpdateNewMessage{Message: msg, Pts: g.nextUserPts(viewerUID), PtsCount: 1}
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{upd},
					Users:   users,
					Chats:   chats,
					Date:    int(time.Now().Unix()),
					Seq:     0,
				}
			})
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

