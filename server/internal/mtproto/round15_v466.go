package mtproto

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// buildPeerSettings computes the official Telegram PeerSettings action bar for me viewing target.
// Shared by messages.getPeerSettings, users.getFullUser, and notifyContactChanged.
func (g *Gateway) buildPeerSettings(ctx context.Context, me, target *models.User) tg.PeerSettings {
	ps := tg.PeerSettings{}
	if me == nil || target == nil || target.UID == me.UID || models.IsSystemUser(target.UID, target.Role) {
		return ps
	}
	if g.store != nil && !g.store.HasContact(ctx, me.UID, target.UID) {
		ps.AddContact = true
		ps.BlockContact = true
		ps.ReportSpam = true
		ps.ShareContact = true
	}
	return ps
}

// checkUserAccessHash enforces P0-4 user access_hash validation on MTProto user/contact RPCs.
// Zero hash is permitted ONLY for self, system user 777000, admins, or existing one-way contacts.
// InputUserFromMessage verifies message existence and peer ownership.
func (g *Gateway) checkUserAccessHash(ctx context.Context, me *models.User, in tg.InputUserClass) (string, int64, error) {
	if me == nil || in == nil {
		return "", 0, tgerr.New(400, "USER_ID_INVALID")
	}
	switch v := in.(type) {
	case *tg.InputUserSelf:
		return me.UID, g.idMap.UserID(ctx, g.store, me.UID), nil
	case *tg.InputUser:
		if v.UserID <= 0 {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		if v.UserID == models.SystemServiceTGID {
			return models.SystemServiceUID, models.SystemServiceTGID, nil
		}
		uid := g.idMap.ResolveUserUID(ctx, g.store, v.UserID)
		if uid == "" {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		if uid == me.UID {
			return me.UID, v.UserID, nil
		}
		want := g.idMap.AccessHash("user", v.UserID)
		if v.AccessHash == want {
			return uid, v.UserID, nil
		}
		if v.AccessHash == 0 {
			if models.IsAdminRole(me.Role) || models.IsSystemUser(uid, "") || (g.store != nil && g.store.HasContact(ctx, me.UID, uid)) {
				return uid, v.UserID, nil
			}
		}
		return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
	case *tg.InputUserFromMessage:
		if v.UserID <= 0 {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		uid := g.idMap.ResolveUserUID(ctx, g.store, v.UserID)
		if uid == "" {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		if uid == me.UID || models.IsAdminRole(me.Role) || (g.store != nil && g.store.HasContact(ctx, me.UID, uid)) {
			return uid, v.UserID, nil
		}
		if v.Peer == nil || v.MsgID <= 0 || g.store == nil {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		if _, nested := v.Peer.(*tg.InputPeerUserFromMessage); nested {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		rp, err := g.resolveInputPeer(ctx, me, v.Peer)
		if err != nil || rp == nil || !g.canAccessChannel(ctx, me.UID, rp.ChannelKey, rp.ChannelType) {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		goMsgID := g.idMap.ResolveGoMsgID(v.MsgID)
		if goMsgID == "" {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		msg, err := g.store.GetAuditMessage(ctx, goMsgID)
		if err != nil || msg == nil || msg.ChannelID != rp.ChannelKey || msg.ChannelType != rp.ChannelType {
			return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
		}
		if msg.FromUID == uid || (rp.ChannelType == models.ChannelTypeGroup && g.store.IsGroupMember(ctx, rp.TargetID, uid)) {
			return uid, v.UserID, nil
		}
		return "", v.UserID, tgerr.New(400, "USER_ID_INVALID")
	default:
		return "", 0, tgerr.New(400, "USER_ID_INVALID")
	}
}

// checkPeerUserAccessHash validates user access_hash on InputPeerClass (used by resolveInputPeer,
// messages.getPeerDialogs, messages.getPeerSettings, contacts.block/unblock).
// In addition to checkUserAccessHash exemptions (self/system/admin/HasContact), zero hash is
// also allowed when me and target already have DM conversation history to avoid breaking legacy
// dialog sessions without cached access_hash.
func (g *Gateway) checkPeerUserAccessHash(ctx context.Context, me *models.User, in tg.InputPeerClass) (string, int64, error) {
	if me == nil || in == nil {
		return "", 0, tgerr.New(400, "PEER_ID_INVALID")
	}
	switch ip := in.(type) {
	case *tg.InputPeerSelf:
		return me.UID, g.idMap.UserID(ctx, g.store, me.UID), nil
	case *tg.InputPeerUser:
		uid, tgID, err := g.checkUserAccessHash(ctx, me, &tg.InputUser{UserID: ip.UserID, AccessHash: ip.AccessHash})
		if err == nil {
			return uid, tgID, nil
		}
		if ip.AccessHash == 0 && ip.UserID > 0 && g.store != nil {
			if histUID := g.idMap.ResolveUserUID(ctx, g.store, ip.UserID); histUID != "" && g.store.HasConversationHistory(ctx, me.UID, histUID) {
				return histUID, ip.UserID, nil
			}
		}
		return "", ip.UserID, tgerr.New(400, "PEER_ID_INVALID")
	case *tg.InputPeerUserFromMessage:
		uid, tgID, err := g.checkUserAccessHash(ctx, me, &tg.InputUserFromMessage{Peer: ip.Peer, MsgID: ip.MsgID, UserID: ip.UserID})
		if err != nil {
			return "", ip.UserID, tgerr.New(400, "PEER_ID_INVALID")
		}
		return uid, tgID, nil
	default:
		return "", 0, tgerr.New(400, "PEER_ID_INVALID")
	}
}

// notifyContactChanged fans out full official MTProto updates (UpdateUser + UpdatePeerSettings + UpdateContactsReset)
// to actor's other online sessions, real-relationship UpdateUser to peer's sessions, and optional WS contact.updated.
func (g *Gateway) notifyContactChanged(ctx context.Context, actorUID, peerUID string, originSK sessionKey, action string, emitWS bool) {
	if g == nil || g.store == nil || actorUID == "" || peerUID == "" {
		return
	}
	actorUser, _ := g.store.GetUserByUID(ctx, actorUID)
	peerUser, _ := g.store.GetUserByUID(ctx, peerUID)
	now := int(time.Now().Unix())

	if peerUser != nil {
		g.pushUpdatesToUsers([]string{actorUID}, originSK, func(sessCtx context.Context, _ string) tg.UpdatesClass {
			tu := g.mapUser(sessCtx, peerUser, actorUID, false)
			ps := g.buildPeerSettings(sessCtx, actorUser, peerUser)
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateUser{UserID: tu.ID},
					&tg.UpdatePeerSettings{Peer: &tg.PeerUser{UserID: tu.ID}, Settings: ps},
					&tg.UpdateContactsReset{},
				},
				Users: []tg.UserClass{tu},
				Date:  now,
				Seq:   0,
			}
		})
	}

	if actorUser != nil && peerUID != actorUID {
		g.pushUpdatesToUsers([]string{peerUID}, sessionKey{}, func(sessCtx context.Context, _ string) tg.UpdatesClass {
			// Compute actor's Contact/MutualContact strictly from peerUID's perspective (NEVER force true).
			actorForPeer := g.mapUser(sessCtx, actorUser, peerUID, false)
			return &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateUser{UserID: actorForPeer.ID},
				},
				Users: []tg.UserClass{actorForPeer},
				Date:  now,
				Seq:   0,
			}
		})
	}

	if emitWS && g.hub != nil {
		isContact := g.store.HasContact(ctx, actorUID, peerUID)
		isMutual := g.store.IsMutualContact(ctx, actorUID, peerUID)
		remark := ""
		if isContact {
			remark, _, _, _ = g.store.GetFriendship(ctx, actorUID, peerUID)
		}
		payload, _ := json.Marshal(map[string]any{
			"actor_uid":         actorUID,
			"peer_uid":          peerUID,
			"action":            action,
			"is_contact":        isContact,
			"is_mutual_contact": isMutual,
			"remark":            remark,
			"origin":            "mtproto",
		})
		targets := []string{actorUID}
		if peerUID != actorUID {
			targets = append(targets, peerUID)
		}
		g.hub.PushToUIDs(targets, wshub.Event{
			Type:      "contact.updated",
			FromUID:   actorUID,
			TargetUID: peerUID,
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	}
}

// notifyBlockChanged synchronizes UpdatePeerBlocked across actor's other online MTProto sessions and Web WS.
func (g *Gateway) notifyBlockChanged(ctx context.Context, actorUID, targetUID string, originSK sessionKey, blocked bool, emitWS bool) {
	if g == nil || g.store == nil || actorUID == "" || targetUID == "" {
		return
	}
	targetTGID := g.idMap.UserID(ctx, g.store, targetUID)
	now := int(time.Now().Unix())
	if targetTGID > 0 {
		g.pushUpdatesToUsers([]string{actorUID}, originSK, func(_ context.Context, _ string) tg.UpdatesClass {
			upd := &tg.UpdatePeerBlocked{
				PeerID:  &tg.PeerUser{UserID: targetTGID},
				Blocked: blocked,
			}
			upd.SetFlags()
			return &tg.UpdateShort{
				Update: upd,
				Date:   now,
			}
		})
	}
	if emitWS && g.hub != nil {
		payload, _ := json.Marshal(map[string]any{
			"actor_uid":  actorUID,
			"target_uid": targetUID,
			"blocked":    blocked,
			"origin":     "mtproto",
		})
		g.hub.PushToUIDs([]string{actorUID}, wshub.Event{
			Type:      "block.updated",
			FromUID:   actorUID,
			TargetUID: targetUID,
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	}
}

func encodeTypingActionName(act tg.SendMessageActionClass) string {
	switch act.(type) {
	case *tg.SendMessageCancelAction:
		return "cancel"
	case *tg.SendMessageRecordAudioAction:
		return "recordAudio"
	case *tg.SendMessageUploadAudioAction:
		return "uploadAudio"
	case *tg.SendMessageRecordVideoAction:
		return "recordVideo"
	case *tg.SendMessageUploadVideoAction:
		return "uploadVideo"
	case *tg.SendMessageUploadPhotoAction:
		return "uploadPhoto"
	case *tg.SendMessageUploadDocumentAction:
		return "uploadDocument"
	case *tg.SendMessageRecordRoundAction:
		return "recordRound"
	case *tg.SendMessageUploadRoundAction:
		return "uploadRound"
	case *tg.SendMessageChooseStickerAction:
		return "chooseSticker"
	case *tg.SendMessageGeoLocationAction:
		return "geoLocation"
	default:
		return "typing"
	}
}

func decodeTypingActionClass(name string) tg.SendMessageActionClass {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "cancel":
		return &tg.SendMessageCancelAction{}
	case "recordaudio", "record_audio":
		return &tg.SendMessageRecordAudioAction{}
	case "uploadaudio", "upload_audio":
		return &tg.SendMessageUploadAudioAction{}
	case "recordvideo", "record_video":
		return &tg.SendMessageRecordVideoAction{}
	case "uploadvideo", "upload_video":
		return &tg.SendMessageUploadVideoAction{}
	case "uploadphoto", "upload_photo":
		return &tg.SendMessageUploadPhotoAction{}
	case "uploaddocument", "upload_document":
		return &tg.SendMessageUploadDocumentAction{}
	case "recordround", "record_round":
		return &tg.SendMessageRecordRoundAction{}
	case "uploadround", "upload_round":
		return &tg.SendMessageUploadRoundAction{}
	case "choosesticker", "choose_sticker":
		return &tg.SendMessageChooseStickerAction{}
	case "geolocation", "geo_location":
		return &tg.SendMessageGeoLocationAction{}
	default:
		return &tg.SendMessageTypingAction{}
	}
}

// packWaveform5BitFromAny converts either a Base64-encoded MTProto 5-bit waveform string
// OR a Web JSON numeric array ([]any / []int / []float64) into Telegram's standard 5-bit LSB-first waveform bytes.
func packWaveform5BitFromAny(raw any) []byte {
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		if wf, err := base64.StdEncoding.DecodeString(s); err == nil && len(wf) > 0 {
			return wf
		}
		if wf, err := base64.RawStdEncoding.DecodeString(s); err == nil && len(wf) > 0 {
			return wf
		}
		return nil
	case []any:
		if len(v) == 0 {
			return nil
		}
		n := len(v)
		if n > 100 {
			n = 100
		}
		floats := make([]float64, n)
		maxVal := 0.0
		for i := 0; i < n; i++ {
			f := asFloat(v[i])
			if f < 0 {
				f = 0
			}
			floats[i] = f
			if f > maxVal {
				maxVal = f
			}
		}
		return packWaveform5BitFloats(floats, maxVal)
	case []int:
		if len(v) == 0 {
			return nil
		}
		n := len(v)
		if n > 100 {
			n = 100
		}
		floats := make([]float64, n)
		maxVal := 0.0
		for i := 0; i < n; i++ {
			f := float64(v[i])
			if f < 0 {
				f = 0
			}
			floats[i] = f
			if f > maxVal {
				maxVal = f
			}
		}
		return packWaveform5BitFloats(floats, maxVal)
	default:
		return nil
	}
}

func packWaveform5BitFloats(samples []float64, maxVal float64) []byte {
	n := len(samples)
	if n == 0 {
		return nil
	}
	scale := 1.0
	if maxVal > 31.0 {
		scale = 31.0 / maxVal
	}
	out := make([]byte, (n*5+7)/8)
	for i, f := range samples {
		val := int(math.Round(f * scale))
		if val < 0 {
			val = 0
		} else if val > 31 {
			val = 31
		}
		bitIdx := i * 5
		byteIdx := bitIdx / 8
		shift := uint(bitIdx % 8)
		out[byteIdx] |= byte((val & 0x1F) << shift)
		if shift > 3 && byteIdx+1 < len(out) {
			out[byteIdx+1] |= byte((val & 0x1F) >> (8 - shift))
		}
	}
	return out
}
