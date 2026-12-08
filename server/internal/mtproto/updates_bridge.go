package mtproto

import (
	"context"
	"encoding/json"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
)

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
		// If client pts is wildly stale (e.g., pre-v4.0.1 restart) or far behind, instruct client to reload dialogs/history cleanly
		if req.Pts > 0 && curPts-req.Pts > 100 {
			return &tg.UpdatesDifferenceTooLong{Pts: curPts}, true, nil
		}
		if req.Pts > 0 && req.Pts < curPts {
			// Gather any missed DM / Saved Messages across the user's active person dialogs
			sums, _, _ := g.store.ListDialogs(r.ctx, me.UID, false, "", 50)
			var newMsgs []tg.MessageClass
			userMap := map[int64]*tg.User{}
			chatMap := map[int64]*tg.Channel{}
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
				}
			}
			if len(newMsgs) > 0 {
				return &tg.UpdatesDifference{
					NewMessages: newMsgs,
					Chats:       mapValuesChats(chatMap),
					Users:       mapValuesUsers(userMap),
					State: tg.UpdatesState{
						Pts:  curPts,
						Qts:  int(g.qtsCounter.Load()),
						Date: int(time.Now().Unix()),
						Seq:  0,
					},
				}, true, nil
			}
		}
		return &tg.UpdatesDifferenceEmpty{
			Date: int(time.Now().Unix()),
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
			if gid := g.idMap.ResolveGroupID(r.ctx, g.store, ch.ChannelID); gid != "" {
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
						}
					}
					res := &tg.UpdatesChannelDifferenceTooLong{
						Final:    true,
						Dialog:   &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: ch.ChannelID}, NotifySettings: tg.PeerNotifySettings{ShowPreviews: true}},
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
		}
		return &tg.UpdatesChannelDifferenceEmpty{
			Final: true,
			Pts:   pts,
		}, true, nil
	}
	return nil, false, nil
}

// pushUpdatesToUsers pushes an MTProto Updates object to all active desktop sessions of targetUIDs.
// If excludeSessionID != 0, that originating session is skipped (it already received the RPC result).
func (g *Gateway) pushUpdatesToUsers(targetUIDs []string, excludeSessionID int64, buildForUser func(sessCtx context.Context, uid string) tg.UpdatesClass) {
	g.mu.RLock()
	var targets []*liveSession
	if targetUIDs == nil {
		for _, sess := range g.liveSessions {
			if sess.UserUID != "" && (excludeSessionID == 0 || sess.SessionID != excludeSessionID) {
				targets = append(targets, sess)
			}
		}
	} else {
		seen := make(map[int64]struct{}, len(targetUIDs))
		for _, uid := range targetUIDs {
			for sid, sess := range g.sessionsByUser[uid] {
				if excludeSessionID != 0 && sid == excludeSessionID {
					continue
				}
				if _, dup := seen[sid]; !dup {
					seen[sid] = struct{}{}
					targets = append(targets, sess)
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

	for _, sess := range targets {
		sessCtx := withSessionDC(ctx, g.connDC(sess))
		upd := buildForUser(sessCtx, sess.UserUID)
		if upd == nil {
			continue
		}
		_ = g.sendEncrypted(sessCtx, sess, proto.MessageFromServer, true, upd)
	}
}

func (g *Gateway) resolveEventTargets(ctx context.Context, evt wshub.Event, uids []string) []string {
	if evt.ChannelType != models.ChannelTypeGroup || evt.ChannelID == "" {
		return uids
	}
	grp, err := g.store.GetGroup(ctx, evt.ChannelID)
	if err != nil || grp == nil || len(grp.MemberUIDs) == 0 {
		return uids
	}
	out := make([]string, 0, len(uids)+len(grp.MemberUIDs))
	out = append(out, uids...)
	out = append(out, grp.MemberUIDs...)
	return out
}

// onHubEvent bridges real-time events from wshub.Hub (Web Client / REST / Admin / Invite Auto-Greeting)
// straight into live MTProto 2.0 sessions so FaDianBao.exe receives messages & updates with <10ms latency!
func (g *Gateway) onHubEvent(uids []string, evt wshub.Event) {
	// Always handle full-user session revocations (Admin Ban / Force Kick) even if the user has no live MTProto TCP socket
	// right now, so persisted DB auth keys are immediately unbound!
	if evt.Type == "session.revoked" {
		var p struct {
			SessionID string `json:"session_id"`
			Reason    string `json:"reason"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		if p.SessionID == "" {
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
	case "config.updated":
		// Live Admin Console feature-flag toggle -> immediately notify ALL online MTProto clients
		// (Windows EXE, Android, iOS) to refresh help.getAppConfig with zero restart!
		now := int(time.Now().Unix())
		g.pushUpdatesToUsers(nil, 0, func(_ context.Context, _ string) tg.UpdatesClass {
			return &tg.UpdateShort{
				Update: &tg.UpdateConfig{},
				Date:   now,
			}
		})
		return

	case "user.updated":
		var p struct {
			User *models.User `json:"user"`
		}
		if err := json.Unmarshal(evt.Payload, &p); err != nil || p.User == nil {
			return
		}
		tgID := g.idMap.RegisterUser(p.User)
		firstName := p.User.Nickname
		if firstName == "" {
			firstName = p.User.Username
		}
		g.pushUpdatesToUsers(uids, 0, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			tu := g.mapUser(sessCtx, p.User, viewerUID, false)
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateUserName{
						UserID:    tgID,
						FirstName: firstName,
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
		g.pushUpdatesToUsers(uids, 0, func(_ context.Context, _ string) tg.UpdatesClass {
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
		fromID := g.idMap.UserID(ctx, g.store, fromUID)
		g.pushUpdatesToUsers(uids, 0, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			if viewerUID == fromUID {
				return nil
			}
			if evt.ChannelType == models.ChannelTypeGroup {
				gid := g.idMap.GroupID(sessCtx, g.store, evt.ChannelID)
				return &tg.UpdateShort{
					Update: &tg.UpdateChannelUserTyping{
						ChannelID: gid,
						FromID:    &tg.PeerUser{UserID: fromID},
						Action:    &tg.SendMessageTypingAction{},
					},
					Date: int(time.Now().Unix()),
				}
			}
			return &tg.UpdateShort{
				Update: &tg.UpdateUserTyping{
					UserID: fromID,
					Action: &tg.SendMessageTypingAction{},
				},
				Date: int(time.Now().Unix()),
			}
		})

	case "message.deleted":
		var p struct {
			MessageID  string   `json:"message_id"`
			MessageIDs []string `json:"message_ids"`
		}
		_ = json.Unmarshal(evt.Payload, &p)
		var ids []int
		if p.MessageID != "" {
			if mid := g.idMap.MsgID(p.MessageID); mid > 0 {
				ids = append(ids, mid)
			}
		}
		for _, midStr := range p.MessageIDs {
			if mid := g.idMap.MsgID(midStr); mid > 0 {
				ids = append(ids, mid)
			}
		}
		if len(ids) == 0 {
			return
		}
		chPts := 0
		if evt.ChannelType == models.ChannelTypeGroup {
			chPts = g.nextChannelPts(evt.ChannelID)
		}
		g.pushUpdatesToUsers(uids, 0, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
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
			targetID, _ := payload["target_message_id"].(string)
			if targetID == "" {
				targetID, _ = payload["message_id"].(string)
			}
			if targetID == "" {
				return
			}
			if audit, err := g.store.GetAuditMessage(ctx, targetID); err == nil && audit != nil {
				chPts := 0
				if audit.ChannelType == models.ChannelTypeGroup {
					chPts = g.nextChannelPts(audit.ChannelID)
				}
				g.pushUpdatesToUsers(uids, 0, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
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
		case models.MsgTypeRead:
			lastID, _ := payload["last_msg_id"].(string)
			readerUID, _ := payload["reader_uid"].(string)
			if lastID == "" || readerUID == "" {
				return
			}
			maxID := g.idMap.MsgID(lastID)
			g.pushUpdatesToUsers(uids, 0, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
				if viewerUID == readerUID {
					return nil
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
			targetID, _ := payload["target_message_id"].(string)
			if targetID == "" {
				targetID, _ = payload["message_id"].(string)
			}
			if targetID == "" {
				return
			}
			tgMsgID := g.idMap.MsgID(targetID)
			orig := g.originForMsg("react:" + targetID)
			g.pushUpdatesToUsers(uids, orig.SessionID, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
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
			targetID, _ := payload["target_message_id"].(string)
			if targetID == "" {
				targetID, _ = payload["message_id"].(string)
			}
			if targetID == "" {
				return
			}
			unpin, _ := payload["unpin"].(bool)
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
			g.pushUpdatesToUsers(uids, orig.SessionID, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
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

		case models.MsgTypeRecall, models.MsgTypePollVote, models.MsgTypeTodoUpdate:
			// Lightweight non-text command updates handled gracefully
			return
		default:
			msgIDStr, _ := payload["message_id"].(string)
			orig := g.originForMsg(msgIDStr)
			originSessID := orig.SessionID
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
			g.pushUpdatesToUsers(uids, originSessID, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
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
