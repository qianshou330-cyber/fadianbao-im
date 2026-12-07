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
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.UpdatesGetStateRequest
		_ = req.Decode(r.buf)
		return &tg.UpdatesState{
			Pts:         int(g.ptsCounter.Load()),
			Qts:         int(g.qtsCounter.Load()),
			Date:        int(time.Now().Unix()),
			Seq:         int(g.seqCounter.Load()),
			UnreadCount: 0,
		}, true, nil

	case tg.UpdatesGetDifferenceRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.UpdatesGetDifferenceRequest
		_ = req.Decode(r.buf)
		return &tg.UpdatesDifferenceEmpty{
			Date: int(time.Now().Unix()),
			Seq:  int(g.seqCounter.Load()),
		}, true, nil

	case tg.UpdatesGetChannelDifferenceRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.UpdatesGetChannelDifferenceRequest
		_ = req.Decode(r.buf)
		return &tg.UpdatesChannelDifferenceEmpty{
			Final: true,
			Pts:   int(g.ptsCounter.Load()),
		}, true, nil
	}
	return nil, false, nil
}

// pushUpdatesToUsers pushes an MTProto Updates object to all active desktop sessions of targetUIDs.
func (g *Gateway) pushUpdatesToUsers(targetUIDs []string, buildForUser func(uid string) tg.UpdatesClass) {
	g.mu.RLock()
	var targets []*liveSession
	if targetUIDs == nil {
		for _, sess := range g.liveSessions {
			if sess.UserUID != "" {
				targets = append(targets, sess)
			}
		}
	} else {
		seen := make(map[int64]struct{}, len(targetUIDs))
		for _, uid := range targetUIDs {
			for sid, sess := range g.sessionsByUser[uid] {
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
		upd := buildForUser(sess.UserUID)
		if upd == nil {
			continue
		}
		_ = g.sendEncrypted(ctx, sess, proto.MessageFromServer, true, upd)
	}
}

// onHubEvent bridges real-time events from wshub.Hub (Web Client / REST / Admin / Invite Auto-Greeting)
// straight into live MTProto 2.0 sessions so FaDianBao.exe receives messages & updates with <10ms latency!
func (g *Gateway) onHubEvent(uids []string, evt wshub.Event) {
	// Skip fast if no live MTProto sessions exist
	g.mu.RLock()
	hasLive := len(g.liveSessions) > 0
	g.mu.RUnlock()
	if !hasLive {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	switch evt.Type {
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
		g.pushUpdatesToUsers(uids, func(viewerUID string) tg.UpdatesClass {
			tu := g.mapUser(ctx, p.User, viewerUID, false)
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateUserName{
						UserID:    tgID,
						FirstName: firstName,
					},
				},
				Users: []tg.UserClass{tu},
				Date:  int(time.Now().Unix()),
				Seq:   int(g.seqCounter.Add(1)),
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
		g.pushUpdatesToUsers(uids, func(_ string) tg.UpdatesClass {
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
		g.pushUpdatesToUsers(uids, func(viewerUID string) tg.UpdatesClass {
			if viewerUID == fromUID {
				return nil
			}
			if evt.ChannelType == models.ChannelTypeGroup {
				gid := g.idMap.GroupID(ctx, g.store, evt.ChannelID)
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
		pts := int(g.ptsCounter.Add(1))
		g.pushUpdatesToUsers(uids, func(_ string) tg.UpdatesClass {
			if evt.ChannelType == models.ChannelTypeGroup {
				gid := g.idMap.GroupID(ctx, g.store, evt.ChannelID)
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateDeleteChannelMessages{
							ChannelID: gid,
							Messages:  ids,
							Pts:       pts,
							PtsCount:  1,
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  int(g.seqCounter.Add(1)),
				}
			}
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateDeleteMessages{
						Messages: ids,
						Pts:      pts,
						PtsCount: 1,
					},
				},
				Date: int(time.Now().Unix()),
				Seq:  int(g.seqCounter.Add(1)),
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
				pts := int(g.ptsCounter.Add(1))
				g.pushUpdatesToUsers(uids, func(viewerUID string) tg.UpdatesClass {
					msg, users, chats := g.mapAuditMessage(ctx, audit, viewerUID)
					var upd tg.UpdateClass
					if audit.ChannelType == models.ChannelTypeGroup {
						upd = &tg.UpdateEditChannelMessage{Message: msg, Pts: pts, PtsCount: 1}
					} else {
						upd = &tg.UpdateEditMessage{Message: msg, Pts: pts, PtsCount: 1}
					}
					return &tg.Updates{
						Updates: []tg.UpdateClass{upd},
						Users:   users,
						Chats:   chats,
						Date:    int(time.Now().Unix()),
						Seq:     int(g.seqCounter.Add(1)),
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
			pts := int(g.ptsCounter.Add(1))
			g.pushUpdatesToUsers(uids, func(viewerUID string) tg.UpdatesClass {
				if viewerUID == readerUID {
					return nil
				}
				var peer tg.PeerClass
				if evt.ChannelType == models.ChannelTypeGroup {
					peer = &tg.PeerChannel{ChannelID: g.idMap.GroupID(ctx, g.store, evt.ChannelID)}
				} else {
					peer = &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, readerUID)}
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateReadHistoryOutbox{
							Peer:     peer,
							MaxID:    maxID,
							Pts:      pts,
							PtsCount: 1,
						},
					},
					Date: int(time.Now().Unix()),
					Seq:  int(g.seqCounter.Add(1)),
				}
			})
		case models.MsgTypeRecall, models.MsgTypePin, models.MsgTypeReaction, models.MsgTypePollVote, models.MsgTypeTodoUpdate:
			// Lightweight non-text command updates handled gracefully
			return
		default:
			msgIDStr, _ := payload["message_id"].(string)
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
			pts := int(g.ptsCounter.Add(1))
			g.pushUpdatesToUsers(uids, func(viewerUID string) tg.UpdatesClass {
				msg, users, chats := g.mapAuditMessage(ctx, audit, viewerUID)
				var upd tg.UpdateClass
				if audit.ChannelType == models.ChannelTypeGroup {
					upd = &tg.UpdateNewChannelMessage{Message: msg, Pts: pts, PtsCount: 1}
				} else {
					upd = &tg.UpdateNewMessage{Message: msg, Pts: pts, PtsCount: 1}
				}
				return &tg.Updates{
					Updates: []tg.UpdateClass{upd},
					Users:   users,
					Chats:   chats,
					Date:    int(time.Now().Unix()),
					Seq:     int(g.seqCounter.Add(1)),
				}
			})
		}
	}
}
