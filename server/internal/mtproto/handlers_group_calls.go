package mtproto

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type mtGroupCallPeerMeta struct {
	UID                string
	Source             int
	PresentationSource int
	Muted              bool
	CanSelfUnmute      bool
	RaiseHandRating    int64
	VideoJoined        bool
	VideoPaused        bool
	Presenting         bool
	JoinedAt           int
	ActiveDate         int
}

type mtGroupCallMeta struct {
	CallID          string
	IntID           int64
	AccessHash      int64
	GroupID         string
	Title           string
	JoinMuted       bool
	MessagesEnabled bool
	Version         int
	CreatedAt       int
	Peers           map[string]*mtGroupCallPeerMeta
}

func deterministicGroupCallID(callID string) int64 {
	sum := sha256.Sum256([]byte("fdb-groupcall-id|" + callID))
	v := int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
	if v == 0 {
		v = 1
	}
	return v
}

func (g *Gateway) groupCallAccessHash(callIntID int64) int64 {
	return g.idMap.AccessHash("group_call", callIntID)
}

func (g *Gateway) groupCallSFUClient() *sfu.Client {
	if g.apiSrv == nil {
		return nil
	}
	c := g.apiSrv.SFUClient()
	if c == nil || !c.Enabled() {
		return nil
	}
	return c
}

func (g *Gateway) ensureGroupCallMetaLocked(gc *models.GroupCall) *mtGroupCallMeta {
	if g.groupCallByID == nil {
		g.groupCallByID = make(map[int64]*mtGroupCallMeta)
	}
	if g.groupCallByCallID == nil {
		g.groupCallByCallID = make(map[string]*mtGroupCallMeta)
	}
	if existing, ok := g.groupCallByCallID[gc.CallID]; ok && existing != nil {
		if gc.Title != "" && existing.Title == "" {
			existing.Title = gc.Title
		}
		return existing
	}
	intID := deterministicGroupCallID(gc.CallID)
	m := &mtGroupCallMeta{
		CallID:          gc.CallID,
		IntID:           intID,
		AccessHash:      g.groupCallAccessHash(intID),
		GroupID:         gc.GroupID,
		Title:           gc.Title,
		MessagesEnabled: true,
		Version:         1,
		CreatedAt:       int(gc.CreatedAt.Unix()),
		Peers:           make(map[string]*mtGroupCallPeerMeta),
	}
	if m.CreatedAt <= 0 {
		m.CreatedAt = int(time.Now().Unix())
	}
	g.groupCallByID[intID] = m
	g.groupCallByCallID[gc.CallID] = m
	return m
}

func (g *Gateway) lookupGroupCallMeta(ctx context.Context, input tg.InputGroupCallClass) (*mtGroupCallMeta, *models.GroupCall, error) {
	in, ok := input.(*tg.InputGroupCall)
	if !ok || in == nil || in.ID == 0 {
		return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
	}
	g.groupCallsMu.RLock()
	meta := g.groupCallByID[in.ID]
	g.groupCallsMu.RUnlock()
	if meta == nil {
		return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
	}
	if in.AccessHash != 0 && in.AccessHash != meta.AccessHash {
		return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
	}
	gc, err := g.store.GetGroupCall(ctx, meta.CallID)
	if err != nil || gc == nil || !gc.IsActive {
		return nil, nil, tgerr.New(400, "GROUPCALL_INVALID")
	}
	return meta, gc, nil
}

func (g *Gateway) buildActiveChannelInputGroupCall(ctx context.Context, groupID string) *tg.InputGroupCall {
	gc, err := g.store.GetActiveGroupCallByGroup(ctx, groupID)
	if err != nil || gc == nil || !gc.IsActive {
		return nil
	}
	g.groupCallsMu.Lock()
	meta := g.ensureGroupCallMetaLocked(gc)
	id, ah := meta.IntID, meta.AccessHash
	g.groupCallsMu.Unlock()
	return &tg.InputGroupCall{ID: id, AccessHash: ah}
}

func deterministicPeerSSRC(callID, uid string) int {
	sum := sha256.Sum256([]byte("fdb-ssrc|" + callID + "|" + uid))
	v := int(binary.BigEndian.Uint32(sum[:4]) & 0x7fffffff)
	if v == 0 {
		v = 1001
	}
	return v
}

func (g *Gateway) buildTGGroupCallObject(ctx context.Context, meta *mtGroupCallMeta, gc *models.GroupCall, viewer *models.User, grp *models.Group) *tg.GroupCall {
	g.groupCallsMu.RLock()
	title := meta.Title
	if title == "" {
		title = gc.Title
	}
	joinMuted := meta.JoinMuted
	msgsEnabled := meta.MessagesEnabled
	version := meta.Version
	intID := meta.IntID
	ah := meta.AccessHash
	unmutedVideo := 0
	for _, pm := range meta.Peers {
		if pm.VideoJoined || pm.Presenting {
			unmutedVideo++
		}
	}
	g.groupCallsMu.RUnlock()

	isMgr := viewer != nil && grp != nil && g.isGroupManager(ctx, grp, viewer)
	canStartVideo := g.isFeatureAllowed(ctx, viewer, "allow_video_call")
	partCount := len(gc.Participants)
	if partCount < gc.ParticipantCount {
		partCount = gc.ParticipantCount
	}
	out := &tg.GroupCall{
		JoinMuted:                joinMuted,
		CanChangeJoinMuted:       isMgr,
		CanStartVideo:            canStartVideo,
		Creator:                  viewer != nil && gc.CreatorUID == viewer.UID,
		MessagesEnabled:          msgsEnabled,
		CanChangeMessagesEnabled: isMgr,
		ID:                       intID,
		AccessHash:               ah,
		ParticipantsCount:        partCount,
		StreamDCID:               g.dcID,
		UnmutedVideoCount:        unmutedVideo,
		UnmutedVideoLimit:        9,
		Version:                  version,
	}
	if title != "" {
		out.SetTitle(title)
	}
	return out
}

func (g *Gateway) buildTGGroupCallParticipants(ctx context.Context, meta *mtGroupCallMeta, gc *models.GroupCall, viewer *models.User) ([]tg.GroupCallParticipant, []tg.UserClass, int) {
	// Optional live enrichment from fadianbao-sfu (speaking / SSRC state)
	sfuByUID := map[string]sfu.ParticipantState{}
	if sc := g.groupCallSFUClient(); sc != nil {
		if rm, err := sc.GetRoom(ctx, gc.CallID); err == nil && rm != nil {
			for _, sp := range rm.Participants {
				key := sp.UserID
				if key == "" {
					key = sp.PeerID
				}
				sfuByUID[key] = sp
			}
		}
	}

	g.groupCallsMu.RLock()
	version := meta.Version
	peersSnap := make(map[string]mtGroupCallPeerMeta, len(meta.Peers))
	for k, v := range meta.Peers {
		peersSnap[k] = *v
	}
	g.groupCallsMu.RUnlock()

	viewerUID := ""
	if viewer != nil {
		viewerUID = viewer.UID
	}
	out := make([]tg.GroupCallParticipant, 0, len(gc.Participants))
	usersMap := map[int64]*tg.User{}
	for _, p := range gc.Participants {
		tgUID := g.idMap.UserID(ctx, g.store, p.UID)
		if u, err := g.store.GetUserByUID(ctx, p.UID); err == nil && u != nil {
			tu := g.mapUser(ctx, u, viewerUID, u.UID == viewerUID)
			usersMap[tu.ID] = tu
			tgUID = tu.ID
		}
		pm, hasPM := peersSnap[p.UID]
		src := pm.Source
		if src == 0 {
			if sp, ok := sfuByUID[p.UID]; ok && sp.AudioSSRC != 0 {
				src = int(int32(sp.AudioSSRC))
			} else {
				src = deterministicPeerSSRC(gc.CallID, p.UID)
			}
		}
		joinedAt := int(p.JoinedAt.Unix())
		if joinedAt <= 0 && hasPM {
			joinedAt = pm.JoinedAt
		}
		if joinedAt <= 0 {
			joinedAt = int(time.Now().Unix())
		}
		gp := tg.GroupCallParticipant{
			Muted:         p.IsMuted,
			CanSelfUnmute: !p.IsMuted || (hasPM && pm.CanSelfUnmute) || p.UID == gc.CreatorUID,
			Self:          p.UID == viewerUID,
			VideoJoined:   p.IsVideoOn || (hasPM && pm.VideoJoined),
			Peer:          &tg.PeerUser{UserID: tgUID},
			Date:          joinedAt,
			Source:        src,
		}
		if sp, ok := sfuByUID[p.UID]; ok && sp.LastActiveUnix > 0 {
			gp.SetActiveDate(int(sp.LastActiveUnix))
		} else if hasPM && pm.ActiveDate > 0 {
			gp.SetActiveDate(pm.ActiveDate)
		}
		if p.IsHandRaised {
			rating := pm.RaiseHandRating
			if rating <= 0 {
				rating = time.Now().UnixNano()
			}
			gp.SetRaiseHandRating(rating)
		}
		if p.IsVideoOn || (hasPM && pm.VideoJoined) {
			gp.SetVideo(tg.GroupCallParticipantVideo{
				Paused:   hasPM && pm.VideoPaused,
				Endpoint: "v_" + p.UID,
				SourceGroups: []tg.GroupCallParticipantVideoSourceGroup{
					{Semantics: "SIM", Sources: []int{src}},
				},
			})
		}
		if p.IsPresenting || (hasPM && pm.Presenting) {
			presSrc := pm.PresentationSource
			if presSrc == 0 {
				presSrc = deterministicPeerSSRC(gc.CallID+"|pres", p.UID)
			}
			gp.SetPresentation(tg.GroupCallParticipantVideo{
				Endpoint: "p_" + p.UID,
				SourceGroups: []tg.GroupCallParticipantVideoSourceGroup{
					{Semantics: "SIM", Sources: []int{presSrc}},
				},
			})
		}
		out = append(out, gp)
	}
	return out, mapValuesUsers(usersMap), version
}

func reqSessionKey(r *reqCtx) sessionKey {
	if r == nil || r.session == nil {
		return sessionKey{}
	}
	return sessionKey{
		authKeyID: uint64(r.session.AuthKeyID64),
		sessionID: r.session.SessionID,
	}
}

func (g *Gateway) resolveGroupPeer(ctx context.Context, me *models.User, peer tg.InputPeerClass) (string, *models.Group, error) {
	rp, err := g.resolveInputPeer(ctx, me, peer)
	if err != nil || rp == nil || rp.ChannelType != models.ChannelTypeGroup || rp.TargetID == "" {
		return "", nil, tgerr.New(400, "PEER_ID_INVALID")
	}
	grp, err := g.store.GetGroup(ctx, rp.TargetID)
	if err != nil || grp == nil {
		return "", nil, tgerr.New(400, "CHANNEL_INVALID")
	}
	return rp.TargetID, grp, nil
}

func (g *Gateway) broadcastMTGroupCallUpdate(ctx context.Context, exclude sessionKey, grp *models.Group, meta *mtGroupCallMeta, gc *models.GroupCall, discarded bool, durationSec int) {
	if grp == nil {
		return
	}
	uids := g.groupMemberUIDs(ctx, grp.GroupID, nil)
	if len(uids) == 0 {
		return
	}
	chanTGID := g.idMap.GroupID(ctx, g.store, grp.GroupID)
	peer := &tg.PeerChannel{ChannelID: chanTGID}
	g.pushUpdatesToUsers(uids, exclude, func(sessCtx context.Context, targetUID string) tg.UpdatesClass {
		u, _ := g.store.GetUserByUID(sessCtx, targetUID)
		var callObj tg.GroupCallClass
		if discarded {
			callObj = &tg.GroupCallDiscarded{
				ID:         meta.IntID,
				AccessHash: meta.AccessHash,
				Duration:   durationSec,
			}
		} else {
			callObj = g.buildTGGroupCallObject(sessCtx, meta, gc, u, grp)
		}
		var chats []tg.ChatClass
		if u != nil {
			if ch := g.mapChannel(sessCtx, grp, u.UID); ch != nil {
				chats = append(chats, ch)
			}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: peer,
					Call: callObj,
				},
			},
			Chats: chats,
			Date:  int(time.Now().Unix()),
		}
	})
}

func (g *Gateway) broadcastMTGroupCallParticipants(ctx context.Context, exclude sessionKey, grp *models.Group, meta *mtGroupCallMeta, gc *models.GroupCall, leftUID string, leftSource int) {
	if grp == nil {
		return
	}
	uids := g.groupMemberUIDs(ctx, grp.GroupID, nil)
	if len(uids) == 0 {
		return
	}
	inCall := &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash}
	g.pushUpdatesToUsers(uids, exclude, func(sessCtx context.Context, targetUID string) tg.UpdatesClass {
		u, _ := g.store.GetUserByUID(sessCtx, targetUID)
		parts, users, ver := g.buildTGGroupCallParticipants(sessCtx, meta, gc, u)
		if leftUID != "" {
			leftTGID := g.idMap.UserID(sessCtx, g.store, leftUID)
			if lu, err := g.store.GetUserByUID(sessCtx, leftUID); err == nil && lu != nil {
				tu := g.mapUser(sessCtx, lu, targetUID, lu.UID == targetUID)
				leftTGID = tu.ID
				users = append(users, tu)
			}
			src := leftSource
			if src == 0 {
				src = deterministicPeerSSRC(gc.CallID, leftUID)
			}
			parts = append(parts, tg.GroupCallParticipant{
				Left:   true,
				Self:   leftUID == targetUID,
				Peer:   &tg.PeerUser{UserID: leftTGID},
				Date:   int(time.Now().Unix()),
				Source: src,
			})
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallParticipants{
					Call:         inCall,
					Participants: parts,
					Version:      ver,
				},
			},
			Users: users,
			Date:  int(time.Now().Unix()),
		}
	})
}

func mapSFUErrorToTG(err error) error {
	var se *sfu.SFUError
	if errors.As(err, &se) {
		switch se.Code {
		case sfu.ErrCodeParticipantsTooMuch:
			return tgerr.New(400, "GROUPCALL_PARTICIPANTS_TOO_MUCH")
		case sfu.ErrCodeVideoLimitExceeded:
			return tgerr.New(400, "GROUPCALL_VIDEO_TOO_MUCH")
		case sfu.ErrCodeRoomNotFound:
			return tgerr.New(400, "GROUPCALL_INVALID")
		case sfu.ErrCodePeerNotFound:
			return tgerr.New(400, "GROUPCALL_JOIN_MISSING")
		case sfu.ErrCodeInvalidPayload:
			return tgerr.New(400, "DATA_JSON_INVALID")
		}
	}
	return tgerr.New(503, "GROUPCALL_SFU_UNAVAILABLE")
}

// handleGroupCallsRPC implements all 14 official Telegram MTProto phone.*GroupCall RPCs
// backed by fadianbao-sfu (Go Pion Telegram-Native SFU) and unified with Web A group calls.
func (g *Gateway) handleGroupCallsRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.PhoneCreateGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneCreateGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		gid, grp, err := g.resolveGroupPeer(r.ctx, me, req.Peer)
		if err != nil {
			return nil, true, err
		}
		if !models.IsAdminRole(me.Role) {
			if !g.store.IsGroupMember(r.ctx, gid, me.UID) || g.store.IsGroupBanned(r.ctx, gid, me.UID) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
			if grp.Kind == models.GroupKindChannel && !g.isGroupManager(r.ctx, grp, me) {
				return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
			}
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = grp.Name + " 语音房"
		}
		gc, err := g.store.CreateOrGetGroupCall(r.ctx, gid, me.UID, title, false)
		if err != nil {
			return nil, true, tgerr.New(500, "GROUPCALL_CREATE_FAILED")
		}
		g.groupCallsMu.Lock()
		meta := g.ensureGroupCallMetaLocked(gc)
		meta.Title = title
		meta.Version++
		g.groupCallsMu.Unlock()

		if sc := g.groupCallSFUClient(); sc != nil {
			_, _ = sc.CreateRoom(r.ctx, sfu.CreateRoomRequest{RoomID: gc.CallID, Title: title})
		}
		g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, gc, false, 0)
		chanTGID := g.idMap.GroupID(r.ctx, g.store, gid)
		callObj := g.buildTGGroupCallObject(r.ctx, meta, gc, me, grp)
		var chats []tg.ChatClass
		if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
			chats = append(chats, ch)
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: chanTGID},
					Call: callObj,
				},
			},
			Chats: chats,
			Date:  int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneGetGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneGetGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && !g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, gc, me)
		var chats []tg.ChatClass
		if grp != nil {
			if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
				chats = append(chats, ch)
			}
		}
		return &tg.PhoneGroupCall{
			Call:         g.buildTGGroupCallObject(r.ctx, meta, gc, me, grp),
			Participants: parts,
			Chats:        chats,
			Users:        users,
		}, true, nil

	case tg.PhoneJoinGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneJoinGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && (!g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) || g.store.IsGroupBanned(r.ctx, grp.GroupID, me.UID)) {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		wantVideo := !req.VideoStopped
		if wantVideo && !g.isFeatureAllowed(r.ctx, me, "allow_video_call") {
			wantVideo = false
		}
		var parsedPayload sfu.GroupJoinPayload
		rawParams := strings.TrimSpace(req.Params.Data)
		if rawParams != "" {
			_ = json.Unmarshal([]byte(rawParams), &parsedPayload)
		}
		src := int(int32(parsedPayload.SSRC))
		if src == 0 && parsedPayload.Audio != nil && parsedPayload.Audio.SSRC != 0 {
			src = int(int32(parsedPayload.Audio.SSRC))
		}
		if src == 0 {
			src = deterministicPeerSSRC(gc.CallID, me.UID)
		}

		var connRespJSON string
		sc := g.groupCallSFUClient()
		if sc == nil {
			return nil, true, tgerr.New(503, "GROUPCALL_SFU_UNAVAILABLE")
		}
		_, _ = sc.CreateRoom(r.ctx, sfu.CreateRoomRequest{RoomID: gc.CallID, Title: gc.Title})
		joinResp, sfuErr := sc.JoinTelegramPeer(r.ctx, gc.CallID, sfu.JoinTelegramPeerRequest{
			PeerID:     me.UID,
			UserID:     me.UID,
			Muted:      req.Muted,
			HasVideo:   wantVideo,
			ParamsJSON: rawParams,
		})
		if sfuErr != nil {
			return nil, true, mapSFUErrorToTG(sfuErr)
		}
		connRespJSON = joinResp.ResponseJSON
		if joinResp.Participant.AudioSSRC != 0 {
			src = int(int32(joinResp.Participant.AudioSSRC))
		}

		updated, err := g.store.JoinGroupCall(r.ctx, gc.CallID, me.UID, req.Muted, wantVideo)
		if err != nil {
			return nil, true, tgerr.New(500, "GROUPCALL_JOIN_FAILED")
		}
		nowUnix := int(time.Now().Unix())
		g.groupCallsMu.Lock()
		meta.Peers[me.UID] = &mtGroupCallPeerMeta{
			UID:           me.UID,
			Source:        src,
			Muted:         req.Muted,
			CanSelfUnmute: !meta.JoinMuted || (grp != nil && g.isGroupManager(r.ctx, grp, me)),
			VideoJoined:   wantVideo,
			JoinedAt:      nowUnix,
			ActiveDate:    nowUnix,
		}
		meta.Version++
		ver := meta.Version
		g.groupCallsMu.Unlock()

		g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, "", 0)
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, updated, me)
		var chats []tg.ChatClass
		if grp != nil {
			if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
				chats = append(chats, ch)
			}
		}
		chanTGID := g.idMap.GroupID(r.ctx, g.store, gc.GroupID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallConnection{
					Presentation: false,
					Params:       tg.DataJSON{Data: connRespJSON},
				},
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: chanTGID},
					Call: g.buildTGGroupCallObject(r.ctx, meta, updated, me, grp),
				},
				&tg.UpdateGroupCallParticipants{
					Call:         &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
					Participants: parts,
					Version:      ver,
				},
			},
			Chats: chats,
			Users: users,
			Date:  nowUnix,
		}, true, nil

	case tg.PhoneLeaveGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneLeaveGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return &tg.Updates{Date: int(time.Now().Unix())}, true, nil
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if sc := g.groupCallSFUClient(); sc != nil {
			_, _ = sc.LeavePeer(r.ctx, gc.CallID, sfu.LeavePeerRequest{PeerID: me.UID})
		}
		g.groupCallsMu.Lock()
		leftSrc := req.Source
		if pm := meta.Peers[me.UID]; pm != nil {
			if leftSrc == 0 {
				leftSrc = pm.Source
			}
			delete(meta.Peers, me.UID)
		}
		meta.Version++
		g.groupCallsMu.Unlock()

		updated, _ := g.store.LeaveGroupCall(r.ctx, gc.CallID, me.UID)
		if updated != nil && !updated.IsActive {
			if sc := g.groupCallSFUClient(); sc != nil {
				_, _ = sc.DeleteRoom(r.ctx, gc.CallID)
			}
			dur := int(time.Now().Unix()) - meta.CreatedAt
			if dur < 0 {
				dur = 0
			}
			g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, updated, true, dur)
		} else if updated != nil {
			g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, me.UID, leftSrc)
		}
		return &tg.Updates{Date: int(time.Now().Unix())}, true, nil

	case tg.PhoneDiscardGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneDiscardGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if gc.CreatorUID != me.UID && (grp == nil || !g.isGroupManager(r.ctx, grp, me)) && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if sc := g.groupCallSFUClient(); sc != nil {
			_, _ = sc.DeleteRoom(r.ctx, gc.CallID)
		}
		_ = g.store.EndGroupCall(r.ctx, gc.CallID)
		gc.IsActive = false
		dur := int(time.Now().Unix()) - meta.CreatedAt
		if dur < 0 {
			dur = 0
		}
		g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, gc, true, dur)
		chanTGID := g.idMap.GroupID(r.ctx, g.store, gc.GroupID)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: chanTGID},
					Call: &tg.GroupCallDiscarded{
						ID:         meta.IntID,
						AccessHash: meta.AccessHash,
						Duration:   dur,
					},
				},
			},
			Date: int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneGetGroupParticipantsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneGetGroupParticipantsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if grp != nil && !models.IsAdminRole(me.Role) && !g.store.IsGroupMember(r.ctx, grp.GroupID, me.UID) {
			return nil, true, tgerr.New(403, "CHANNEL_PRIVATE")
		}
		parts, users, ver := g.buildTGGroupCallParticipants(r.ctx, meta, gc, me)
		var chats []tg.ChatClass
		if grp != nil {
			if ch := g.mapChannel(r.ctx, grp, me.UID); ch != nil {
				chats = append(chats, ch)
			}
		}
		return &tg.PhoneGroupParticipants{
			Count:        len(parts),
			Participants: parts,
			Chats:        chats,
			Users:        users,
			Version:      ver,
		}, true, nil

	case tg.PhoneEditGroupCallParticipantRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneEditGroupCallParticipantRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		targetUID := me.UID
		if req.Participant != nil {
			if rp, rErr := g.resolveInputPeer(r.ctx, me, req.Participant); rErr == nil && rp != nil && rp.ChannelType == models.ChannelTypePerson && rp.TargetID != "" {
				targetUID = rp.TargetID
			}
		}
		if targetUID != me.UID && (grp == nil || !g.isGroupManager(r.ctx, grp, me)) && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		var mutedPtr, handPtr, videoPtr *bool
		if req.Flags.Has(0) {
			v := req.Muted
			mutedPtr = &v
		}
		if req.Flags.Has(2) {
			v := req.RaiseHand
			handPtr = &v
		}
		if req.Flags.Has(3) {
			v := !req.VideoStopped
			if v && !g.isFeatureAllowed(r.ctx, me, "allow_video_call") {
				return nil, true, tgerr.New(403, "VIDEO_CALL_FORBIDDEN")
			}
			videoPtr = &v
		}
		updated, err := g.store.UpdateGroupCallParticipant(r.ctx, gc.CallID, targetUID, mutedPtr, handPtr, nil, videoPtr)
		if err != nil {
			return nil, true, tgerr.New(400, "USER_NOT_PARTICIPANT")
		}
		if mutedPtr != nil {
			if sc := g.groupCallSFUClient(); sc != nil {
				_, _ = sc.SetPeerMute(r.ctx, gc.CallID, sfu.SetPeerMuteRequest{PeerID: targetUID, Muted: *mutedPtr})
			}
		}
		g.groupCallsMu.Lock()
		pm := meta.Peers[targetUID]
		if pm == nil {
			pm = &mtGroupCallPeerMeta{UID: targetUID, Source: deterministicPeerSSRC(gc.CallID, targetUID), JoinedAt: int(time.Now().Unix())}
			meta.Peers[targetUID] = pm
		}
		if mutedPtr != nil {
			pm.Muted = *mutedPtr
			if targetUID != me.UID && *mutedPtr {
				pm.CanSelfUnmute = false
			} else if !*mutedPtr {
				pm.CanSelfUnmute = true
			}
		}
		if handPtr != nil {
			if *handPtr {
				pm.RaiseHandRating = time.Now().UnixNano()
			} else {
				pm.RaiseHandRating = 0
			}
		}
		if videoPtr != nil {
			pm.VideoJoined = *videoPtr
		}
		if req.Flags.Has(4) {
			pm.VideoPaused = req.VideoPaused
		}
		meta.Version++
		ver := meta.Version
		g.groupCallsMu.Unlock()

		g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, "", 0)
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, updated, me)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallParticipants{
					Call:         &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
					Participants: parts,
					Version:      ver,
				},
			},
			Users: users,
			Date:  int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneEditGroupCallTitleRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneEditGroupCallTitleRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if gc.CreatorUID != me.UID && (grp == nil || !g.isGroupManager(r.ctx, grp, me)) && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		newTitle := strings.TrimSpace(req.Title)
		g.groupCallsMu.Lock()
		meta.Title = newTitle
		meta.Version++
		g.groupCallsMu.Unlock()
		gc.Title = newTitle
		g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, gc, false, 0)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, gc.GroupID)},
					Call: g.buildTGGroupCallObject(r.ctx, meta, gc, me, grp),
				},
			},
			Date: int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneToggleGroupCallSettingsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneToggleGroupCallSettingsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		if gc.CreatorUID != me.UID && (grp == nil || !g.isGroupManager(r.ctx, grp, me)) && !models.IsAdminRole(me.Role) {
			return nil, true, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		g.groupCallsMu.Lock()
		if req.Flags.Has(0) {
			meta.JoinMuted = req.JoinMuted
		}
		if req.Flags.Has(2) {
			meta.MessagesEnabled = req.MessagesEnabled
		}
		meta.Version++
		g.groupCallsMu.Unlock()
		g.broadcastMTGroupCallUpdate(r.ctx, reqSessionKey(r), grp, meta, gc, false, 0)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCall{
					Peer: &tg.PeerChannel{ChannelID: g.idMap.GroupID(r.ctx, g.store, gc.GroupID)},
					Call: g.buildTGGroupCallObject(r.ctx, meta, gc, me, grp),
				},
			},
			Date: int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneCheckGroupCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneCheckGroupCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, _, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		g.groupCallsMu.RLock()
		pm := meta.Peers[me.UID]
		var active []int
		if pm != nil {
			for _, s := range req.Sources {
				if s == pm.Source || (pm.Presenting && pm.PresentationSource != 0 && s == pm.PresentationSource) {
					active = append(active, s)
				}
			}
		}
		g.groupCallsMu.RUnlock()
		if pm == nil {
			return nil, true, tgerr.New(400, "GROUPCALL_JOIN_MISSING")
		}
		return &tg.IntVector{Elems: active}, true, nil

	case tg.PhoneJoinGroupCallPresentationRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneJoinGroupCallPresentationRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_group_call") {
			return nil, true, tgerr.New(403, "GROUPCALL_FORBIDDEN")
		}
		if !g.isFeatureAllowed(r.ctx, me, "allow_screen_share") {
			return nil, true, tgerr.New(403, "SCREEN_SHARE_FORBIDDEN")
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return nil, true, err
		}
		sc := g.groupCallSFUClient()
		if sc == nil {
			return nil, true, tgerr.New(503, "GROUPCALL_SFU_UNAVAILABLE")
		}
		rawParams := strings.TrimSpace(req.Params.Data)
		var parsed sfu.GroupJoinPayload
		if rawParams != "" {
			_ = json.Unmarshal([]byte(rawParams), &parsed)
		}
		presResp, sfuErr := sc.JoinPresentation(r.ctx, gc.CallID, sfu.JoinPresentationRequest{
			PeerID:     me.UID,
			Action:     "join",
			Mode:       sfu.PeerModeTelegram,
			ParamsJSON: rawParams,
		})
		if sfuErr != nil {
			return nil, true, mapSFUErrorToTG(sfuErr)
		}
		presTrue := true
		updated, _ := g.store.UpdateGroupCallParticipant(r.ctx, gc.CallID, me.UID, nil, nil, &presTrue, nil)
		if updated == nil {
			updated = gc
		}
		presSrc := int(int32(parsed.SSRC))
		if presSrc == 0 {
			presSrc = deterministicPeerSSRC(gc.CallID+"|pres", me.UID)
		}
		g.groupCallsMu.Lock()
		if pm := meta.Peers[me.UID]; pm != nil {
			pm.Presenting = true
			pm.PresentationSource = presSrc
		}
		meta.Version++
		ver := meta.Version
		g.groupCallsMu.Unlock()

		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, "", 0)
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, updated, me)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallConnection{
					Presentation: true,
					Params:       tg.DataJSON{Data: presResp.ResponseJSON},
				},
				&tg.UpdateGroupCallParticipants{
					Call:         &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
					Participants: parts,
					Version:      ver,
				},
			},
			Users: users,
			Date:  int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneLeaveGroupCallPresentationRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneLeaveGroupCallPresentationRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meta, gc, err := g.lookupGroupCallMeta(r.ctx, req.Call)
		if err != nil {
			return &tg.Updates{Date: int(time.Now().Unix())}, true, nil
		}
		if sc := g.groupCallSFUClient(); sc != nil {
			_, _ = sc.LeavePresentation(r.ctx, gc.CallID, sfu.LeavePresentationRequest{PeerID: me.UID})
		}
		presFalse := false
		updated, _ := g.store.UpdateGroupCallParticipant(r.ctx, gc.CallID, me.UID, nil, nil, &presFalse, nil)
		if updated == nil {
			updated = gc
		}
		g.groupCallsMu.Lock()
		if pm := meta.Peers[me.UID]; pm != nil {
			pm.Presenting = false
			pm.PresentationSource = 0
		}
		meta.Version++
		ver := meta.Version
		g.groupCallsMu.Unlock()

		grp, _ := g.store.GetGroup(r.ctx, gc.GroupID)
		g.broadcastMTGroupCallParticipants(r.ctx, reqSessionKey(r), grp, meta, updated, "", 0)
		parts, users, _ := g.buildTGGroupCallParticipants(r.ctx, meta, updated, me)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateGroupCallParticipants{
					Call:         &tg.InputGroupCall{ID: meta.IntID, AccessHash: meta.AccessHash},
					Participants: parts,
					Version:      ver,
				},
			},
			Users: users,
			Date:  int(time.Now().Unix()),
		}, true, nil

	case tg.PhoneGetGroupCallJoinAsRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneGetGroupCallJoinAsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		meTG := g.mapUser(r.ctx, me, me.UID, true)
		return &tg.PhoneJoinAsPeers{
			Peers: []tg.PeerClass{&tg.PeerUser{UserID: meTG.ID}},
			Users: []tg.UserClass{meTG},
		}, true, nil

	case tg.PhoneSaveDefaultGroupCallJoinAsRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.PhoneSaveDefaultGroupCallJoinAsRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
}

var _ = sync.RWMutex{}
var _ = fmt.Sprintf
