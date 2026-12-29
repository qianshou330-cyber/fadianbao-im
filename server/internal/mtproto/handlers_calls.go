package mtproto

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const (
	callRingTimeout       = 45 * time.Second
	callActiveMaxDuration = 4 * time.Hour
)

// mtPhoneCall holds the unified in-memory state for a 1-on-1 E2E encrypted call
// shared seamlessly between MTProto native clients (Android/iOS/Windows/macOS) and Web vibecalls.
type mtPhoneCall struct {
	ID                  int64
	AccessHash          int64
	AdminUID            string
	ParticipantUID      string
	AdminTGID           int64
	ParticipantTGID     int64
	CalleeAcceptSession sessionKey
	IsVideo             bool
	State               string // waiting | ringing | accepted | active | discarded
	GAHash              []byte
	GA                  []byte
	GB                  []byte
	KeyFingerprint      int64
	Protocol            tg.PhoneCallProtocol
	Date                int64
	ReceiveDate         int64
	StartDate           int64
	Timer               *time.Timer
	Discarded           bool
}

func defaultPhoneCallProtocol() tg.PhoneCallProtocol {
	p := tg.PhoneCallProtocol{
		UDPP2P:          true,
		UDPReflector:    true,
		MinLayer:        65,
		MaxLayer:        93,
		LibraryVersions: []string{"13.0.0"},
	}
	p.SetFlags()
	return p
}

func parseCallLibVersion(v string) [3]int {
	parts := strings.Split(strings.TrimSpace(v), ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		n, _ := strconv.Atoi(parts[i])
		out[i] = n
	}
	return out
}

func compareCallLibVersionDesc(a, b string) bool {
	va, vb := parseCallLibVersion(a), parseCallLibVersion(b)
	for i := 0; i < 3; i++ {
		if va[i] != vb[i] {
			return va[i] > vb[i]
		}
	}
	return a > b
}

func mergePhoneCallProtocol(a, b tg.PhoneCallProtocol) tg.PhoneCallProtocol {
	if a.MaxLayer == 0 && b.MaxLayer == 0 {
		return defaultPhoneCallProtocol()
	}
	out := a
	if out.MinLayer <= 0 {
		out.MinLayer = b.MinLayer
	}
	if b.MinLayer > out.MinLayer {
		out.MinLayer = b.MinLayer
	}
	if out.MaxLayer <= 0 {
		out.MaxLayer = b.MaxLayer
	}
	if b.MaxLayer > 0 && b.MaxLayer < out.MaxLayer {
		out.MaxLayer = b.MaxLayer
	}
	if out.MaxLayer < out.MinLayer {
		out.MinLayer = out.MaxLayer
	}
	if len(b.LibraryVersions) > 0 {
		if len(out.LibraryVersions) == 0 {
			sortedB := append([]string(nil), b.LibraryVersions...)
			sort.Slice(sortedB, func(i, j int) bool { return compareCallLibVersionDesc(sortedB[i], sortedB[j]) })
			out.LibraryVersions = sortedB[:1]
		} else {
			setB := make(map[string]struct{}, len(b.LibraryVersions))
			for _, v := range b.LibraryVersions {
				setB[strings.TrimSpace(v)] = struct{}{}
			}
			var common []string
			seen := make(map[string]struct{})
			for _, v := range out.LibraryVersions {
				vt := strings.TrimSpace(v)
				if _, ok := setB[vt]; ok {
					if _, dup := seen[vt]; !dup {
						seen[vt] = struct{}{}
						common = append(common, vt)
					}
				}
			}
			if len(common) > 0 {
				sort.Slice(common, func(i, j int) bool { return compareCallLibVersionDesc(common[i], common[j]) })
				out.LibraryVersions = common[:1]
			} else {
				sortedA := append([]string(nil), out.LibraryVersions...)
				sort.Slice(sortedA, func(i, j int) bool { return compareCallLibVersionDesc(sortedA[i], sortedA[j]) })
				out.LibraryVersions = sortedA[:1]
			}
		}
	} else if len(out.LibraryVersions) > 1 {
		sortedA := append([]string(nil), out.LibraryVersions...)
		sort.Slice(sortedA, func(i, j int) bool { return compareCallLibVersionDesc(sortedA[i], sortedA[j]) })
		out.LibraryVersions = sortedA[:1]
	}
	if len(out.LibraryVersions) == 0 {
		out.LibraryVersions = []string{"13.0.0"}
	}
	out.UDPP2P = a.UDPP2P || b.UDPP2P
	out.UDPReflector = true
	out.SetFlags()
	return out
}

func randomPositiveCallID() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := int64(binary.BigEndian.Uint64(b[:]) & 0x7fffffffffffffff)
	if v == 0 {
		v = time.Now().UnixNano()
	}
	return v
}

func discardReasonToString(r tg.PhoneCallDiscardReasonClass) string {
	switch r.(type) {
	case *tg.PhoneCallDiscardReasonMissed:
		return "missed"
	case *tg.PhoneCallDiscardReasonBusy:
		return "busy"
	case *tg.PhoneCallDiscardReasonDisconnect:
		return "disconnect"
	case *tg.PhoneCallDiscardReasonHangup:
		return "hangup"
	default:
		return "hangup"
	}
}

func stringToDiscardReason(reason string) tg.PhoneCallDiscardReasonClass {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "missed":
		return &tg.PhoneCallDiscardReasonMissed{}
	case "busy":
		return &tg.PhoneCallDiscardReasonBusy{}
	case "disconnect":
		return &tg.PhoneCallDiscardReasonDisconnect{}
	default:
		return &tg.PhoneCallDiscardReasonHangup{}
	}
}

func (c *mtPhoneCall) toDTO(stateOverride string, conns []api.CallConnectionDTO, discardReason string, duration int) api.CallStateDTO {
	st := c.State
	if stateOverride != "" {
		st = stateOverride
	}
	return api.CallStateDTO{
		CallID:         c.ID,
		AccessHash:     c.AccessHash,
		State:          st,
		AdminUID:       c.AdminUID,
		ParticipantUID: c.ParticipantUID,
		IsVideo:        c.IsVideo,
		GAHashB64:      base64.StdEncoding.EncodeToString(c.GAHash),
		GAB64:          base64.StdEncoding.EncodeToString(c.GA),
		GBB64:          base64.StdEncoding.EncodeToString(c.GB),
		KeyFingerprint: c.KeyFingerprint,
		Connections:    conns,
		Date:           c.Date,
		StartDate:      c.StartDate,
		DiscardReason:  discardReason,
		Duration:       duration,
	}
}

func (c *mtPhoneCall) toTGWaiting() *tg.PhoneCallWaiting {
	w := &tg.PhoneCallWaiting{
		Video:         c.IsVideo,
		ID:            c.ID,
		AccessHash:    c.AccessHash,
		Date:          int(c.Date),
		AdminID:       c.AdminTGID,
		ParticipantID: c.ParticipantTGID,
		Protocol:      c.Protocol,
	}
	if c.ReceiveDate > 0 {
		w.SetReceiveDate(int(c.ReceiveDate))
	}
	w.SetFlags()
	return w
}

func (c *mtPhoneCall) toTGRequested() *tg.PhoneCallRequested {
	r := &tg.PhoneCallRequested{
		Video:         c.IsVideo,
		ID:            c.ID,
		AccessHash:    c.AccessHash,
		Date:          int(c.Date),
		AdminID:       c.AdminTGID,
		ParticipantID: c.ParticipantTGID,
		GAHash:        append([]byte(nil), c.GAHash...),
		Protocol:      c.Protocol,
	}
	r.SetFlags()
	return r
}

func (c *mtPhoneCall) toTGAccepted() *tg.PhoneCallAccepted {
	a := &tg.PhoneCallAccepted{
		Video:         c.IsVideo,
		ID:            c.ID,
		AccessHash:    c.AccessHash,
		Date:          int(c.Date),
		AdminID:       c.AdminTGID,
		ParticipantID: c.ParticipantTGID,
		GB:            append([]byte(nil), c.GB...),
		Protocol:      c.Protocol,
	}
	a.SetFlags()
	return a
}

func (c *mtPhoneCall) toTGActive(gAOrB []byte, conns []tg.PhoneConnectionClass) *tg.PhoneCall {
	p := &tg.PhoneCall{
		P2PAllowed:     true,
		Video:          c.IsVideo,
		ID:             c.ID,
		AccessHash:     c.AccessHash,
		Date:           int(c.Date),
		AdminID:        c.AdminTGID,
		ParticipantID:  c.ParticipantTGID,
		GAOrB:          append([]byte(nil), gAOrB...),
		KeyFingerprint: c.KeyFingerprint,
		Protocol:       c.Protocol,
		Connections:    conns,
		StartDate:      int(c.StartDate),
	}
	p.SetFlags()
	return p
}

func (c *mtPhoneCall) toTGDiscarded(reason tg.PhoneCallDiscardReasonClass, duration int) *tg.PhoneCallDiscarded {
	d := &tg.PhoneCallDiscarded{
		Video: c.IsVideo,
		ID:    c.ID,
	}
	if reason != nil {
		d.SetReason(reason)
	}
	if duration > 0 {
		d.SetDuration(duration)
	}
	d.SetFlags()
	return d
}

func (g *Gateway) buildCallConnectionDTOs(uid string) []api.CallConnectionDTO {
	if g.apiSrv != nil {
		return g.apiSrv.BuildCallConnections(uid)
	}
	if tc := api.GenerateTURNCredentials(g.cfg.TURNHost, g.cfg.TURNPort, g.cfg.TURNSecret, uid, 3600); tc != nil {
		out := []api.CallConnectionDTO{{
			ID:   1,
			IP:   tc.Host,
			Port: tc.Port,
			Stun: true,
			Turn: false,
		}}
		if tc.Password != "" {
			out = append(out, api.CallConnectionDTO{
				ID:       2,
				IP:       tc.Host,
				Port:     tc.Port,
				Username: tc.Username,
				Password: tc.Password,
				Stun:     false,
				Turn:     true,
			})
		}
		return out
	}
	return []api.CallConnectionDTO{{
		ID:   1,
		IP:   "stun.miwifi.com",
		Port: 3478,
		Stun: true,
		Turn: false,
	}}
}

func (g *Gateway) buildTGCallConnections(uid string) []tg.PhoneConnectionClass {
	dtos := g.buildCallConnectionDTOs(uid)
	out := make([]tg.PhoneConnectionClass, 0, len(dtos))
	for _, d := range dtos {
		c := &tg.PhoneConnectionWebrtc{
			Turn:     d.Turn,
			Stun:     d.Stun,
			ID:       d.ID,
			IP:       d.IP,
			Ipv6:     "",
			Port:     d.Port,
			Username: d.Username,
			Password: d.Password,
		}
		c.SetFlags()
		out = append(out, c)
	}
	return out
}

func (g *Gateway) buildCallUsersForViewer(ctx context.Context, viewerUID, uidA, uidB string) []tg.UserClass {
	var users []tg.UserClass
	seen := map[string]bool{}
	for _, uid := range []string{uidA, uidB} {
		if uid == "" || seen[uid] {
			continue
		}
		seen[uid] = true
		if u, err := g.store.GetUserByUID(ctx, uid); err == nil && u != nil {
			users = append(users, g.mapUser(ctx, u, viewerUID, uid == viewerUID))
		}
	}
	return users
}

func (g *Gateway) pushWSPhoneCall(uids []string, dto api.CallStateDTO) {
	if g.hub == nil || len(uids) == 0 {
		return
	}
	raw, _ := json.Marshal(dto)
	g.hub.PushToUIDs(uids, wshub.Event{
		Type:      "phone.call",
		FromUID:   dto.AdminUID,
		TargetUID: dto.ParticipantUID,
		Payload:   raw,
		Timestamp: time.Now().UnixMilli(),
	})
}

func (g *Gateway) pushWSPhoneSignaling(uids []string, fromUID string, callID int64, data []byte) {
	if g.hub == nil || len(uids) == 0 {
		return
	}
	raw, _ := json.Marshal(map[string]any{
		"call_id":  callID,
		"data_b64": base64.StdEncoding.EncodeToString(data),
	})
	g.hub.PushToUIDs(uids, wshub.Event{
		Type:      "phone.signaling",
		FromUID:   fromUID,
		Payload:   raw,
		Timestamp: time.Now().UnixMilli(),
	})
}

func (g *Gateway) pushTGPhoneCallUpdate(targetUID string, phoneCall tg.PhoneCallClass, uidA, uidB string) {
	g.pushTGPhoneCallUpdateExclude(targetUID, sessionKey{}, phoneCall, uidA, uidB)
}

func (g *Gateway) pushTGPhoneCallUpdateExclude(targetUID string, exclude sessionKey, phoneCall tg.PhoneCallClass, uidA, uidB string) {
	if targetUID == "" {
		return
	}
	now := int(time.Now().Unix())
	g.pushUpdatesToUsers([]string{targetUID}, exclude, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdatePhoneCall{PhoneCall: phoneCall}},
			Users:   g.buildCallUsersForViewer(sessCtx, viewerUID, uidA, uidB),
			Date:    now,
			Seq:     0,
		}
	})
}

func (g *Gateway) pushUpdatesToOnlySession(targetUID string, targetSK sessionKey, build func(sessCtx context.Context, uid string) tg.UpdatesClass) bool {
	if targetUID == "" || targetSK == (sessionKey{}) {
		return false
	}
	g.mu.RLock()
	sess := g.sessionsByUser[targetUID][targetSK]
	g.mu.RUnlock()
	if sess == nil || sess.getConn() == nil || isAuxiliaryMediaOnlySession(sess) {
		return false
	}
	sessCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	upd := build(sessCtx, targetUID)
	if upd == nil {
		return false
	}
	_ = g.sendEncrypted(sessCtx, sess, proto.MessageFromServer, true, upd)
	return true
}

func (g *Gateway) pushTGPhoneCallUpdateOnlySession(targetUID string, targetSK sessionKey, phoneCall tg.PhoneCallClass, uidA, uidB string) {
	if targetSK != (sessionKey{}) {
		now := int(time.Now().Unix())
		if g.pushUpdatesToOnlySession(targetUID, targetSK, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
			return &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdatePhoneCall{PhoneCall: phoneCall}},
				Users:   g.buildCallUsersForViewer(sessCtx, viewerUID, uidA, uidB),
				Date:    now,
				Seq:     0,
			}
		}) {
			return
		}
	}
	g.pushTGPhoneCallUpdate(targetUID, phoneCall, uidA, uidB)
}

func (g *Gateway) resolveCallTargetUID(ctx context.Context, me *models.User, in tg.InputUserClass) string {
	uid, _, err := g.checkUserAccessHash(ctx, me, in)
	if err != nil {
		return ""
	}
	return uid
}

// handleCallsRPC handles Layer 236 1-on-1 E2E Voice/Video Call RPCs.
func (g *Gateway) handleCallsRPC(r *reqCtx, id uint32) (bin.Encoder, bool, error) {
	switch id {
	case tg.MessagesGetDhConfigRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.MessagesGetDhConfigRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		rndLen := req.RandomLength
		if rndLen <= 0 {
			rndLen = 256
		}
		if rndLen > 1024 {
			rndLen = 1024
		}
		rnd := make([]byte, rndLen)
		_, _ = rand.Read(rnd)
		return &tg.MessagesDhConfig{
			G:       3,
			P:       api.StandardDHPrime2048(),
			Version: 1,
			Random:  rnd,
		}, true, nil

	case tg.PhoneGetCallConfigRequestTypeID:
		if _, err := g.requireAuth(r); err != nil {
			return nil, true, err
		}
		var req tg.PhoneGetCallConfigRequest
		_ = req.Decode(r.buf)
		cfgJSON, _ := json.Marshal(map[string]any{
			"audio_max_bitrate":   32000,
			"audio_init_bitrate":  16000,
			"enable_vp8_encoder":  true,
			"enable_h264_encoder": true,
			"use_system_ns":       true,
			"use_system_aec":      true,
			"use_tcp":             false,
		})
		return &tg.DataJSON{Data: string(cfgJSON)}, true, nil

	case tg.PhoneRequestCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneRequestCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if req.Video && !g.isFeatureAllowed(r.ctx, me, "allow_video_call") {
			return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
		}
		if !req.Video && !g.isFeatureAllowed(r.ctx, me, "allow_voice_call") {
			return nil, true, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
		}
		calleeUID := g.resolveCallTargetUID(r.ctx, me, req.UserID)
		if calleeUID == "" || calleeUID == me.UID || models.IsSystemUser(calleeUID, "") {
			return nil, true, tgerr.New(400, "USER_ID_INVALID")
		}
		call, err := g.requestCallCore(r.ctx, me.UID, me.Role, calleeUID, req.GAHash, req.Video, req.Protocol)
		if err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		return &tg.PhonePhoneCall{
			PhoneCall: call.toTGWaiting(),
			Users:     g.buildCallUsersForViewer(r.ctx, me.UID, call.AdminUID, call.ParticipantUID),
		}, true, nil

	case tg.PhoneReceivedCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneReceivedCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if err := g.verifyCallAccessHash(req.Peer.ID, req.Peer.AccessHash); err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		if err := g.ReceivedCall(r.ctx, me.UID, req.Peer.ID); err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		return &tg.BoolTrue{}, true, nil

	case tg.PhoneAcceptCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneAcceptCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if err := g.verifyCallAccessHash(req.Peer.ID, req.Peer.AccessHash); err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		var acceptSK sessionKey
		if r.session != nil {
			acceptSK = r.session.key()
		}
		call, err := g.acceptCallCoreWithSession(r.ctx, me.UID, acceptSK, req.Peer.ID, req.GB, req.Protocol)
		if err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		// Per Telegram MTProto spec, phone.acceptCall returns PhoneCallWaiting to the callee
		// while the server delivers UpdatePhoneCall(PhoneCallAccepted{gB}) to the caller.
		return &tg.PhonePhoneCall{
			PhoneCall: call.toTGWaiting(),
			Users:     g.buildCallUsersForViewer(r.ctx, me.UID, call.AdminUID, call.ParticipantUID),
		}, true, nil

	case tg.PhoneConfirmCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneConfirmCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if err := g.verifyCallAccessHash(req.Peer.ID, req.Peer.AccessHash); err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		call, err := g.confirmCallCore(r.ctx, me.UID, req.Peer.ID, req.GA, req.KeyFingerprint, req.Protocol)
		if err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		// Caller already knows gA; Telegram spec returns gB in GAOrB to the caller.
		return &tg.PhonePhoneCall{
			PhoneCall: call.toTGActive(call.GB, g.buildTGCallConnections(me.UID)),
			Users:     g.buildCallUsersForViewer(r.ctx, me.UID, call.AdminUID, call.ParticipantUID),
		}, true, nil

	case tg.PhoneDiscardCallRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneDiscardCallRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if err := g.verifyCallAccessHash(req.Peer.ID, req.Peer.AccessHash); err != nil && !errors.Is(err, api.ErrCallNotFound) {
			return nil, true, mapCallErrToTG(err)
		}
		reasonStr := discardReasonToString(req.Reason)
		var excludeKey sessionKey
		if r.session != nil {
			excludeKey = r.session.key()
		}
		discarded, err := g.discardCallCoreWithExclude(r.ctx, me.UID, excludeKey, req.Peer.ID, req.Duration, reasonStr, req.Reason)
		if err != nil {
			if errors.Is(err, api.ErrCallNotFound) {
				d := &tg.PhoneCallDiscarded{Video: req.Video, ID: req.Peer.ID}
				if req.Reason != nil {
					d.SetReason(req.Reason)
				}
				if req.Duration > 0 {
					d.SetDuration(req.Duration)
				}
				d.SetFlags()
				return &tg.Updates{
					Updates: []tg.UpdateClass{&tg.UpdatePhoneCall{PhoneCall: d}},
					Date:    int(time.Now().Unix()),
				}, true, nil
			}
			return nil, true, mapCallErrToTG(err)
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdatePhoneCall{PhoneCall: discarded}},
			Date:    int(time.Now().Unix()),
			Seq:     0,
		}, true, nil

	case tg.PhoneSendSignalingDataRequestTypeID:
		me, err := g.requireAuth(r)
		if err != nil {
			return nil, true, err
		}
		var req tg.PhoneSendSignalingDataRequest
		if err := req.Decode(r.buf); err != nil {
			return nil, true, err
		}
		if err := g.verifyCallAccessHash(req.Peer.ID, req.Peer.AccessHash); err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		if err := g.SendSignalingData(r.ctx, me.UID, req.Peer.ID, req.Data); err != nil {
			return nil, true, mapCallErrToTG(err)
		}
		return &tg.BoolTrue{}, true, nil
	}
	return nil, false, nil
}

func (g *Gateway) verifyCallAccessHash(callID, accessHash int64) error {
	g.callsMu.Lock()
	defer g.callsMu.Unlock()
	call, ok := g.activeCalls[callID]
	if !ok || call == nil || call.Discarded {
		return api.ErrCallNotFound
	}
	if accessHash != call.AccessHash {
		return api.ErrCallForbidden
	}
	return nil
}

func mapCallErrToTG(err error) error {
	switch {
	case errors.Is(err, api.ErrCallPolicyDenied):
		return tgerr.New(403, "USER_PRIVACY_RESTRICTED")
	case errors.Is(err, api.ErrCallBusy):
		return tgerr.New(400, "PARTICIPANT_BUSY")
	case errors.Is(err, api.ErrCallInvalidState):
		return tgerr.New(400, "CALL_PROTOCOL_FLAGS_INVALID")
	case errors.Is(err, api.ErrCallNotFound):
		return tgerr.New(400, "CALL_ALREADY_DECLINED")
	case errors.Is(err, api.ErrCallForbidden):
		return tgerr.New(403, "CALL_PEER_INVALID")
	default:
		var tge *tgerr.Error
		if errors.As(err, &tge) {
			return tge
		}
		return tgerr.New(400, err.Error())
	}
}

// --- Core unified call state machine (shared by MTProto RPCs & api.MTProtoCallBridge) ---

func (g *Gateway) requestCallCore(ctx context.Context, callerUID, callerRole, calleeUID string, gAHash []byte, isVideo bool, proto tg.PhoneCallProtocol) (*mtPhoneCall, error) {
	settings, _ := g.store.GetSettings(ctx)
	if isVideo {
		callerStub := &models.User{UID: callerUID, Role: callerRole}
		if !g.isFeatureAllowed(ctx, callerStub, "allow_video_call") {
			return nil, api.ErrCallPolicyDenied
		}
	} else if !models.CanInitiateVoiceCall(settings, callerRole) {
		return nil, api.ErrCallPolicyDenied
	}
	if calleeUID == "" || calleeUID == callerUID || models.IsSystemUser(calleeUID, "") {
		return nil, tgerr.New(400, "USER_ID_INVALID")
	}
	caller, _ := g.store.GetUserByUID(ctx, callerUID)
	callee, err := g.store.GetUserByUID(ctx, calleeUID)
	if err != nil || callee == nil || callee.Status != "active" || models.IsSystemUser(callee.UID, callee.Role) {
		return nil, tgerr.New(400, "USER_ID_INVALID")
	}
	if g.store.IsBlocked(ctx, calleeUID, callerUID) || g.store.IsBlocked(ctx, callerUID, calleeUID) {
		return nil, api.ErrCallPolicyDenied
	}
	adminBypass := models.IsAdminRole(callerRole) && settings.AdminBypassFlags
	if !adminBypass && !models.IsAdminRole(callerRole) {
		if !g.canUserCallTarget(ctx, callerUID, calleeUID) {
			return nil, api.ErrCallPolicyDenied
		}
	}
	if !adminBypass && !models.IsAdminRole(callerRole) && !models.IsAdminRole(callee.Role) && !settings.Features.AllowStrangerDM && !g.store.HasContact(ctx, calleeUID, callerUID) && !g.store.HasConversationHistory(ctx, callerUID, calleeUID) {
		return nil, api.ErrCallPolicyDenied
	}
	_ = caller
	if proto.MaxLayer == 0 {
		proto = defaultPhoneCallProtocol()
	} else {
		proto.SetFlags()
	}

	callID := randomPositiveCallID()
	accessHash := randomPositiveCallID()
	now := time.Now().UTC().Unix()
	call := &mtPhoneCall{
		ID:              callID,
		AccessHash:      accessHash,
		AdminUID:        callerUID,
		ParticipantUID:  calleeUID,
		AdminTGID:       g.idMap.UserID(ctx, g.store, callerUID),
		ParticipantTGID: g.idMap.UserID(ctx, g.store, calleeUID),
		IsVideo:         isVideo,
		State:           "waiting",
		GAHash:          append([]byte(nil), gAHash...),
		Protocol:        proto,
		Date:            now,
	}

	g.callsMu.Lock()
	if g.activeCalls == nil {
		g.activeCalls = make(map[int64]*mtPhoneCall)
	}
	if g.callByUser == nil {
		g.callByUser = make(map[string]int64)
	}
	// P1-11: Reject concurrent calls if either caller or callee is already in an active call.
	if existingID := g.callByUser[callerUID]; existingID != 0 {
		if existing := g.activeCalls[existingID]; existing != nil && !existing.Discarded {
			g.callsMu.Unlock()
			return nil, api.ErrCallBusy
		}
	}
	if existingID := g.callByUser[calleeUID]; existingID != 0 {
		if existing := g.activeCalls[existingID]; existing != nil && !existing.Discarded {
			g.callsMu.Unlock()
			return nil, api.ErrCallBusy
		}
	}
	call.Timer = time.AfterFunc(callRingTimeout, func() {
		// P1-11: Pass actorUID="" so PhoneCallDiscarded{Missed} is pushed to BOTH caller AND callee!
		_, _ = g.discardCallCore(context.Background(), "", callID, 0, "missed", &tg.PhoneCallDiscardReasonMissed{})
	})
	g.activeCalls[callID] = call
	g.callByUser[callerUID] = callID
	g.callByUser[calleeUID] = callID
	g.callsMu.Unlock()

	// Notify callee via BOTH MTProto UpdatePhoneCall(PhoneCallRequested) AND WebSocket phone.call!
	g.pushTGPhoneCallUpdate(calleeUID, call.toTGRequested(), callerUID, calleeUID)
	g.pushWSPhoneCall([]string{calleeUID}, call.toDTO("requested", nil, "", 0))

	// Fire iOS APNs VoIP/Alert wakeup when configured.
	if g.apiSrv != nil {
		callerName := callerUID
		if caller != nil {
			if strings.TrimSpace(caller.Nickname) != "" {
				callerName = caller.Nickname
			} else if caller.Username != "" {
				callerName = caller.Username
			}
		}
		g.apiSrv.NotifyIncomingCallAPNs(ctx, calleeUID, callerName, callID, models.IsAdminRole(callerRole))
	}
	return call, nil
}

// canUserCallTarget enforces the callee's "phoneCall" privacy rule (everybody / contacts / nobody + allow/disallow lists).
func (g *Gateway) canUserCallTarget(ctx context.Context, callerUID, calleeUID string) bool {
	if callerUID == "" || calleeUID == "" || callerUID == calleeUID || g.store == nil {
		return true
	}
	rulesMap := g.getUserPrivacyCached(ctx, calleeUID)
	if rulesMap == nil {
		return true
	}
	rule, ok := rulesMap["phoneCall"]
	if !ok {
		return true
	}
	for _, id := range rule.BlockUserIDs {
		if id == callerUID {
			return false
		}
	}
	for _, id := range rule.AllowUserIDs {
		if id == callerUID {
			return true
		}
	}
	switch rule.Visibility {
	case "nobody":
		return false
	case "contacts":
		return g.store.HasContact(ctx, calleeUID, callerUID)
	default:
		return true
	}
}

func (g *Gateway) acceptCallCore(ctx context.Context, calleeUID string, callID int64, gB []byte, proto tg.PhoneCallProtocol) (*mtPhoneCall, error) {
	return g.acceptCallCoreWithSession(ctx, calleeUID, sessionKey{}, callID, gB, proto)
}

func (g *Gateway) acceptCallCoreWithSession(ctx context.Context, calleeUID string, acceptSK sessionKey, callID int64, gB []byte, proto tg.PhoneCallProtocol) (*mtPhoneCall, error) {
	g.callsMu.Lock()
	call, ok := g.activeCalls[callID]
	if !ok || call == nil || call.Discarded {
		g.callsMu.Unlock()
		return nil, api.ErrCallNotFound
	}
	if call.ParticipantUID != calleeUID {
		g.callsMu.Unlock()
		return nil, api.ErrCallForbidden
	}
	if call.State != "waiting" && call.State != "ringing" {
		g.callsMu.Unlock()
		return nil, api.ErrCallInvalidState
	}
	if call.Timer != nil {
		call.Timer.Stop()
		call.Timer = nil
	}
	call.State = "accepted"
	call.CalleeAcceptSession = acceptSK
	call.GB = append([]byte(nil), gB...)
	if proto.MaxLayer > 0 {
		call.Protocol = mergePhoneCallProtocol(call.Protocol, proto)
	}
	// Guard against abandoned accepted calls waiting for confirm forever
	call.Timer = time.AfterFunc(callRingTimeout, func() {
		_, _ = g.discardCallCore(context.Background(), "", callID, 0, "disconnect", &tg.PhoneCallDiscardReasonDisconnect{})
	})
	cp := *call
	cp.GB = append([]byte(nil), call.GB...)
	g.callsMu.Unlock()

	g.pushTGPhoneCallUpdate(cp.AdminUID, cp.toTGAccepted(), cp.AdminUID, cp.ParticipantUID)
	if acceptSK != (sessionKey{}) {
		g.pushTGPhoneCallUpdateExclude(cp.ParticipantUID, acceptSK, cp.toTGDiscarded(&tg.PhoneCallDiscardReasonHangup{}, 0), cp.AdminUID, cp.ParticipantUID)
	}
	g.pushWSPhoneCall([]string{cp.AdminUID}, cp.toDTO("accepted", nil, "", 0))
	return &cp, nil
}

func (g *Gateway) confirmCallCore(ctx context.Context, callerUID string, callID int64, gA []byte, keyFingerprint int64, proto tg.PhoneCallProtocol) (*mtPhoneCall, error) {
	g.callsMu.Lock()
	call, ok := g.activeCalls[callID]
	if !ok || call == nil || call.Discarded {
		g.callsMu.Unlock()
		return nil, api.ErrCallNotFound
	}
	if call.AdminUID != callerUID {
		g.callsMu.Unlock()
		return nil, api.ErrCallForbidden
	}
	// P1-12: Enforce state machine (must be accepted first) and SHA256(gA) == GAHash commitment!
	if call.State != "accepted" {
		g.callsMu.Unlock()
		return nil, api.ErrCallInvalidState
	}
	if len(call.GAHash) == 32 {
		sum := sha256.Sum256(gA)
		if !bytes.Equal(sum[:], call.GAHash) {
			g.callsMu.Unlock()
			return nil, api.ErrCallInvalidState
		}
	}
	if call.Timer != nil {
		call.Timer.Stop()
		call.Timer = nil
	}
	call.State = "active"
	call.GA = append([]byte(nil), gA...)
	call.KeyFingerprint = keyFingerprint
	call.StartDate = time.Now().UTC().Unix()
	if proto.MaxLayer > 0 {
		call.Protocol = mergePhoneCallProtocol(call.Protocol, proto)
	}
	// Round 12: Active call 4-hour watchdog prevents permanent PARTICIPANT_BUSY deadlock if both clients crash/disconnect!
	activeLimit := g.activeCallMaxDuration()
	call.Timer = time.AfterFunc(activeLimit, func() {
		_, _ = g.discardCallCore(context.Background(), "", callID, 0, "disconnect", &tg.PhoneCallDiscardReasonDisconnect{})
	})
	cp := *call
	cp.GA = append([]byte(nil), call.GA...)
	cp.GB = append([]byte(nil), call.GB...)
	g.callsMu.Unlock()

	// Callee receives gA in GAOrB + dynamic STUN/TURN WebRTC connections!
	calleeTGConns := g.buildTGCallConnections(cp.ParticipantUID)
	g.pushTGPhoneCallUpdateOnlySession(cp.ParticipantUID, cp.CalleeAcceptSession, cp.toTGActive(cp.GA, calleeTGConns), cp.AdminUID, cp.ParticipantUID)
	calleeDTOConns := g.buildCallConnectionDTOs(cp.ParticipantUID)
	g.pushWSPhoneCall([]string{cp.ParticipantUID}, cp.toDTO("active", calleeDTOConns, "", 0))
	return &cp, nil
}

// activeCallMaxDurationHook allows tests to shorten the active-call watchdog duration cleanly.
var activeCallMaxDurationOverride time.Duration

func (g *Gateway) activeCallMaxDuration() time.Duration {
	if activeCallMaxDurationOverride > 0 {
		return activeCallMaxDurationOverride
	}
	return callActiveMaxDuration
}

func (g *Gateway) discardCallCore(ctx context.Context, actorUID string, callID int64, duration int, reasonStr string, tgReason tg.PhoneCallDiscardReasonClass) (*tg.PhoneCallDiscarded, error) {
	return g.discardCallCoreWithExclude(ctx, actorUID, sessionKey{}, callID, duration, reasonStr, tgReason)
}

func (g *Gateway) discardCallCoreWithExclude(ctx context.Context, actorUID string, exclude sessionKey, callID int64, duration int, reasonStr string, tgReason tg.PhoneCallDiscardReasonClass) (*tg.PhoneCallDiscarded, error) {
	g.callsMu.Lock()
	call, ok := g.activeCalls[callID]
	if !ok || call == nil {
		g.callsMu.Unlock()
		return nil, api.ErrCallNotFound
	}
	if actorUID != "" && call.AdminUID != actorUID && call.ParticipantUID != actorUID {
		g.callsMu.Unlock()
		return nil, api.ErrCallForbidden
	}
	if call.Discarded {
		g.callsMu.Unlock()
		return nil, api.ErrCallNotFound
	}
	call.Discarded = true
	call.State = "discarded"
	if call.Timer != nil {
		call.Timer.Stop()
		call.Timer = nil
	}
	delete(g.activeCalls, callID)
	if g.callByUser[call.AdminUID] == callID {
		delete(g.callByUser, call.AdminUID)
	}
	if g.callByUser[call.ParticipantUID] == callID {
		delete(g.callByUser, call.ParticipantUID)
	}
	cp := *call
	g.callsMu.Unlock()

	if tgReason == nil {
		tgReason = stringToDiscardReason(reasonStr)
	}
	if reasonStr == "" {
		reasonStr = discardReasonToString(tgReason)
	}
	if duration <= 0 && cp.StartDate > 0 {
		if d := int(time.Now().UTC().Unix() - cp.StartDate); d > 0 {
			duration = d
		}
	}
	discarded := cp.toTGDiscarded(tgReason, duration)

	if actorUID == "" {
		// System timeout (missed / watchdog): notify BOTH caller and callee over MTProto!
		if cp.AdminUID != "" {
			g.pushTGPhoneCallUpdate(cp.AdminUID, discarded, cp.AdminUID, cp.ParticipantUID)
		}
		if cp.ParticipantUID != "" && cp.ParticipantUID != cp.AdminUID {
			g.pushTGPhoneCallUpdate(cp.ParticipantUID, discarded, cp.AdminUID, cp.ParticipantUID)
		}
	} else {
		peerUID := cp.ParticipantUID
		if actorUID == cp.ParticipantUID {
			peerUID = cp.AdminUID
		}
		if peerUID != "" {
			g.pushTGPhoneCallUpdate(peerUID, discarded, cp.AdminUID, cp.ParticipantUID)
		}
		// Sync PhoneCallDiscarded to actor's OTHER logged-in devices (exclude initiating session).
		g.pushTGPhoneCallUpdateExclude(actorUID, exclude, discarded, cp.AdminUID, cp.ParticipantUID)
	}
	g.pushWSPhoneCall([]string{cp.AdminUID, cp.ParticipantUID}, cp.toDTO("discarded", nil, reasonStr, duration))

	if g.apiSrv != nil {
		g.apiSrv.SaveCallHistoryAndNotifyMissed(ctx, cp.AdminUID, cp.ParticipantUID, cp.ID, duration, reasonStr, cp.IsVideo)
	}
	return discarded, nil
}

// --- api.MTProtoCallBridge implementation on *Gateway ---

func (g *Gateway) GetDHConfig(_ context.Context) (*api.CallDHConfigDTO, error) {
	rnd := make([]byte, 256)
	_, _ = rand.Read(rnd)
	return &api.CallDHConfigDTO{
		G:       3,
		PB64:    base64.StdEncoding.EncodeToString(api.StandardDHPrime2048()),
		Version: 1,
		RandB64: base64.StdEncoding.EncodeToString(rnd),
	}, nil
}

func (g *Gateway) RequestCall(ctx context.Context, callerUID, callerRole, calleeUID string, gAHash []byte, isVideo bool) (*api.CallStateDTO, error) {
	call, err := g.requestCallCore(ctx, callerUID, callerRole, calleeUID, gAHash, isVideo, defaultPhoneCallProtocol())
	if err != nil {
		return nil, err
	}
	dto := call.toDTO("waiting", nil, "", 0)
	return &dto, nil
}

func (g *Gateway) ReceivedCall(_ context.Context, calleeUID string, callID int64) error {
	g.callsMu.Lock()
	call, ok := g.activeCalls[callID]
	if !ok || call == nil || call.Discarded {
		g.callsMu.Unlock()
		return api.ErrCallNotFound
	}
	if call.ParticipantUID != calleeUID {
		g.callsMu.Unlock()
		return api.ErrCallForbidden
	}
	if call.State != "waiting" {
		g.callsMu.Unlock()
		return nil
	}
	call.State = "ringing"
	call.ReceiveDate = time.Now().UTC().Unix()
	cp := *call
	g.callsMu.Unlock()

	g.pushTGPhoneCallUpdate(cp.AdminUID, cp.toTGWaiting(), cp.AdminUID, cp.ParticipantUID)
	g.pushWSPhoneCall([]string{cp.AdminUID}, cp.toDTO("ringing", nil, "", 0))
	return nil
}

func (g *Gateway) AcceptCall(ctx context.Context, calleeUID string, callID int64, gB []byte) (*api.CallStateDTO, error) {
	call, err := g.acceptCallCore(ctx, calleeUID, callID, gB, defaultPhoneCallProtocol())
	if err != nil {
		return nil, err
	}
	dto := call.toDTO("accepted", nil, "", 0)
	return &dto, nil
}

func (g *Gateway) ConfirmCall(ctx context.Context, callerUID string, callID int64, gA []byte, keyFingerprint int64) (*api.CallStateDTO, error) {
	call, err := g.confirmCallCore(ctx, callerUID, callID, gA, keyFingerprint, defaultPhoneCallProtocol())
	if err != nil {
		return nil, err
	}
	dto := call.toDTO("active", g.buildCallConnectionDTOs(callerUID), "", 0)
	return &dto, nil
}

func (g *Gateway) DiscardCall(ctx context.Context, actorUID string, callID int64, duration int, reason string) error {
	_, err := g.discardCallCore(ctx, actorUID, callID, duration, reason, stringToDiscardReason(reason))
	return err
}

func (g *Gateway) SendSignalingData(_ context.Context, actorUID string, callID int64, data []byte) error {
	g.callsMu.Lock()
	call, ok := g.activeCalls[callID]
	if !ok || call == nil || call.Discarded {
		g.callsMu.Unlock()
		return api.ErrCallNotFound
	}
	if call.AdminUID != actorUID && call.ParticipantUID != actorUID {
		g.callsMu.Unlock()
		return api.ErrCallForbidden
	}
	peerUID := call.ParticipantUID
	targetSK := call.CalleeAcceptSession
	if actorUID == call.ParticipantUID {
		peerUID = call.AdminUID
		targetSK = sessionKey{}
	}
	g.callsMu.Unlock()

	payload := append([]byte(nil), data...)
	now := int(time.Now().Unix())
	buildUpd := func(_ context.Context, _ string) tg.UpdatesClass {
		return &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdatePhoneCallSignalingData{
				PhoneCallID: callID,
				Data:        payload,
			}},
			Date: now,
			Seq:  0,
		}
	}
	if targetSK == (sessionKey{}) || !g.pushUpdatesToOnlySession(peerUID, targetSK, buildUpd) {
		g.pushUpdatesToUsers([]string{peerUID}, sessionKey{}, buildUpd)
	}
	g.pushWSPhoneSignaling([]string{peerUID}, actorUID, callID, payload)
	return nil
}
