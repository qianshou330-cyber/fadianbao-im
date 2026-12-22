package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// StandardDHPrime2048Hex is the canonical 2048-bit RFC 3526 Group 14 / Telegram safe prime (p), g=3.
const StandardDHPrime2048Hex = "" +
	"C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F" +
	"48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
	"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F64" +
	"2477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
	"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754" +
	"FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
	"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F" +
	"0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"

// StandardDHPrime2048 returns the 256-byte canonical 2048-bit safe prime used for MTProto & Web call E2E DH.
func StandardDHPrime2048() []byte {
	b, _ := hex.DecodeString(StandardDHPrime2048Hex)
	return b
}

// TURNCredentials holds RFC 8489 HMAC-SHA1 time-limited STUN/TURN credentials.
type TURNCredentials struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	STUNURL  string `json:"stun_url"`
	TURNURL  string `json:"turn_url"`
	Expires  int64  `json:"expires_at"`
}

// GenerateTURNCredentials generates RFC 8489 / coturn use-auth-secret HMAC-SHA1 credentials.
func GenerateTURNCredentials(host string, port int, secret, uid string, ttlSec int64) *TURNCredentials {
	h := strings.TrimSpace(host)
	if h == "" {
		return nil
	}
	if port <= 0 {
		port = 3478
	}
	if ttlSec <= 0 {
		ttlSec = 3600
	}
	if strings.TrimSpace(uid) == "" {
		uid = "fdb"
	}
	exp := time.Now().UTC().Unix() + ttlSec
	username := fmt.Sprintf("%d:%s", exp, uid)
	password := ""
	if sec := strings.TrimSpace(secret); sec != "" {
		mac := hmac.New(sha1.New, []byte(sec))
		_, _ = mac.Write([]byte(username))
		password = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	return &TURNCredentials{
		Host:     h,
		Port:     port,
		Username: username,
		Password: password,
		STUNURL:  fmt.Sprintf("stun:%s:%d", h, port),
		TURNURL:  fmt.Sprintf("turn:%s:%d", h, port),
		Expires:  exp,
	}
}

// CallConnectionDTO describes a WebRTC STUN/TURN relay endpoint returned to both MTProto and Web clients.
type CallConnectionDTO struct {
	ID       int64  `json:"id"`
	IP       string `json:"ip"`
	Port     int    `json:"port"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Turn     bool   `json:"turn"`
	Stun     bool   `json:"stun"`
}

// CallDHConfigDTO represents messages.dhConfig returned to Web clients for MTProto E2E call key agreement.
type CallDHConfigDTO struct {
	G       int    `json:"g"`
	PB64    string `json:"p_b64"`
	Version int    `json:"version"`
	RandB64 string `json:"random_b64"`
}

// CallStateDTO represents an active or transitional call shared between Web vibecalls and MTProto phone.*.
type CallStateDTO struct {
	CallID         int64               `json:"call_id"`
	AccessHash     int64               `json:"access_hash"`
	State          string              `json:"state"` // waiting | requested | accepted | active | discarded
	AdminUID       string              `json:"admin_uid"`
	ParticipantUID string              `json:"participant_uid"`
	IsVideo        bool                `json:"is_video"`
	GAHashB64      string              `json:"g_a_hash_b64,omitempty"`
	GAB64          string              `json:"g_a_b64,omitempty"`
	GBB64          string              `json:"g_b_b64,omitempty"`
	KeyFingerprint int64               `json:"key_fingerprint,omitempty"`
	Connections    []CallConnectionDTO `json:"connections,omitempty"`
	Date           int64               `json:"date"`
	StartDate      int64               `json:"start_date,omitempty"`
	DiscardReason  string              `json:"discard_reason,omitempty"`
	Duration       int                 `json:"duration,omitempty"`
}

var (
	ErrCallPolicyDenied = errors.New("voice call forbidden by policy")
	ErrCallNotFound     = errors.New("call not found")
	ErrCallForbidden    = errors.New("not a participant in call")
	ErrCallBusy         = errors.New("participant busy")
	ErrCallInvalidState = errors.New("invalid call state or handshake")
)

// MTProtoCallBridge is implemented by *mtproto.Gateway so Web REST calls share the EXACT
// same active call state machine as native Android/iOS/Windows MTProto clients.
type MTProtoCallBridge interface {
	GetDHConfig(ctx context.Context) (*CallDHConfigDTO, error)
	RequestCall(ctx context.Context, callerUID, callerRole, calleeUID string, gAHash []byte, isVideo bool) (*CallStateDTO, error)
	ReceivedCall(ctx context.Context, calleeUID string, callID int64) error
	AcceptCall(ctx context.Context, calleeUID string, callID int64, gB []byte) (*CallStateDTO, error)
	ConfirmCall(ctx context.Context, callerUID string, callID int64, gA []byte, keyFingerprint int64) (*CallStateDTO, error)
	DiscardCall(ctx context.Context, actorUID string, callID int64, duration int, reason string) error
	SendSignalingData(ctx context.Context, actorUID string, callID int64, data []byte) error
}

// BuildCallConnections constructs dynamic STUN/TURN WebRTC endpoints for a user.
// Round 10: STUN and TURN are emitted as separate entries so Android/libtgcalls never drops P2P STUN.
func (s *Server) BuildCallConnections(uid string) []CallConnectionDTO {
	conns := make([]CallConnectionDTO, 0, 3)
	if tc := GenerateTURNCredentials(s.cfg.TURNHost, s.cfg.TURNPort, s.cfg.TURNSecret, uid, 3600); tc != nil {
		conns = append(conns, CallConnectionDTO{
			ID:   1,
			IP:   tc.Host,
			Port: tc.Port,
			Stun: true,
			Turn: false,
		})
		if tc.Password != "" {
			conns = append(conns, CallConnectionDTO{
				ID:       2,
				IP:       tc.Host,
				Port:     tc.Port,
				Username: tc.Username,
				Password: tc.Password,
				Stun:     false,
				Turn:     true,
			})
		}
	}
	if len(conns) == 0 {
		conns = append(conns, CallConnectionDTO{
			ID:   1,
			IP:   "stun.miwifi.com",
			Port: 3478,
			Stun: true,
			Turn: false,
		})
	}
	return conns
}

// SaveCallHistoryAndNotifyMissed persists a call log record into DM history and sends
// a 777000 missed-call wakeup reminder when an admin call times out or goes unanswered.
func (s *Server) SaveCallHistoryAndNotifyMissed(ctx context.Context, callerUID, calleeUID string, callID int64, duration int, reason string, isVideo bool) {
	if s == nil || s.store == nil || callerUID == "" || calleeUID == "" {
		return
	}
	callerName := callerUID
	isAdminCaller := false
	if caller, err := s.store.GetUserByUID(ctx, callerUID); err == nil && caller != nil {
		isAdminCaller = models.IsAdminRole(caller.Role)
		if strings.TrimSpace(caller.Nickname) != "" {
			callerName = caller.Nickname
		} else if caller.Username != "" {
			callerName = caller.Username
		}
	}
	summary := "语音通话已结束"
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "missed":
		summary = "未接语音通话"
	case "busy":
		summary = "对方忙线，未接通"
	case "disconnect":
		summary = "通话连接中断"
	default:
		if duration > 0 {
			summary = fmt.Sprintf("语音通话 %02d:%02d", duration/60, duration%60)
		}
	}
	msgID := "call_" + uuid.NewString()
	payload, _ := json.Marshal(map[string]any{
		"type":       models.MsgTypeText,
		"message_id": msgID,
		"from_uid":   callerUID,
		"from_name":  callerName,
		"text":       "📞 " + summary,
		"call_id":    callID,
		"call_event": true,
		"duration":   duration,
		"reason":     reason,
		"is_video":   isVideo,
		"sent_at":    time.Now().UTC().Format(time.RFC3339),
	})
	_ = s.store.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   msgID,
		ChannelID:   canonicalPersonChannel(callerUID, calleeUID),
		ChannelType: models.ChannelTypePerson,
		FromUID:     callerUID,
		MsgType:     models.MsgTypeText,
		PayloadJSON: string(payload),
	})
	if s.hub != nil {
		_ = s.hub.SendMessage(ctx, callerUID, calleeUID, models.ChannelTypePerson, payload)
	}
	// On missed/timeout admin call, push an Official 777000 wakeup reminder to the callee.
	if strings.EqualFold(reason, "missed") && isAdminCaller {
		body := fmt.Sprintf("管理员「%s」刚才尝试通过语音通话联系您，但您未能接听。\n请看到消息后及时在聊天窗口中回复联系。", callerName)
		_, _ = s.SendServiceNotification(ctx, calleeUID, "未接管理员语音通话提醒", body, true)
	}
}

// --- Standalone API Fallback Call Bridge (used when MTProto Gateway isn't attached) ---

type fallbackCallEntry struct {
	dto   CallStateDTO
	timer *time.Timer
}

type apiFallbackCallBridge struct {
	s     *Server
	mu    sync.Mutex
	calls map[int64]*fallbackCallEntry
}

func (s *Server) activeCallBridge() MTProtoCallBridge {
	if s.mtprotoCallBridge != nil {
		return s.mtprotoCallBridge
	}
	s.fallbackCallOnce.Do(func() {
		s.fallbackCallBridge = &apiFallbackCallBridge{
			s:     s,
			calls: make(map[int64]*fallbackCallEntry),
		}
	})
	return s.fallbackCallBridge
}

func randomInt64Positive() int64 {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	v := int64(binary.BigEndian.Uint64(buf[:]) & 0x7fffffffffffffff)
	if v == 0 {
		v = time.Now().UnixNano()
	}
	return v
}

func (b *apiFallbackCallBridge) pushWSPhoneCall(uids []string, dto CallStateDTO) {
	if b.s.hub == nil || len(uids) == 0 {
		return
	}
	raw, _ := json.Marshal(dto)
	b.s.hub.PushToUIDs(uids, wshub.Event{
		Type:      "phone.call",
		FromUID:   dto.AdminUID,
		TargetUID: dto.ParticipantUID,
		Payload:   raw,
		Timestamp: time.Now().UnixMilli(),
	})
}

func (b *apiFallbackCallBridge) GetDHConfig(_ context.Context) (*CallDHConfigDTO, error) {
	rnd := make([]byte, 256)
	_, _ = rand.Read(rnd)
	return &CallDHConfigDTO{
		G:       3,
		PB64:    base64.StdEncoding.EncodeToString(StandardDHPrime2048()),
		Version: 1,
		RandB64: base64.StdEncoding.EncodeToString(rnd),
	}, nil
}

func (b *apiFallbackCallBridge) RequestCall(ctx context.Context, callerUID, callerRole, calleeUID string, gAHash []byte, isVideo bool) (*CallStateDTO, error) {
	settings, _ := b.s.store.GetSettings(ctx)
	if isVideo {
		if !settings.Features.AllowVideoCall {
			return nil, ErrCallPolicyDenied
		}
	} else if !models.CanInitiateVoiceCall(settings, callerRole) {
		return nil, ErrCallPolicyDenied
	}
	if b.s.store != nil {
		target, err := b.s.store.GetUserByUID(ctx, calleeUID)
		if err != nil || target == nil || (target.Status != "" && target.Status != "active") || models.IsSystemUser(target.UID, target.Role) {
			return nil, ErrCallForbidden
		}
		if b.s.store.IsBlocked(ctx, calleeUID, callerUID) || b.s.store.IsBlocked(ctx, callerUID, calleeUID) {
			return nil, ErrCallForbidden
		}
		if !b.s.canCallTargetByPrivacy(ctx, callerUID, callerRole, target) {
			return nil, ErrCallForbidden
		}
	}
	b.mu.Lock()
	for _, existing := range b.calls {
		if existing == nil || existing.dto.State == "discarded" {
			continue
		}
		if existing.dto.AdminUID == callerUID || existing.dto.ParticipantUID == callerUID ||
			existing.dto.AdminUID == calleeUID || existing.dto.ParticipantUID == calleeUID {
			b.mu.Unlock()
			return nil, ErrCallBusy
		}
	}
	callID := randomInt64Positive()
	accessHash := randomInt64Positive()
	now := time.Now().UTC().Unix()
	dto := CallStateDTO{
		CallID:         callID,
		AccessHash:     accessHash,
		State:          "waiting",
		AdminUID:       callerUID,
		ParticipantUID: calleeUID,
		IsVideo:        isVideo,
		GAHashB64:      base64.StdEncoding.EncodeToString(gAHash),
		Date:           now,
	}
	entry := &fallbackCallEntry{dto: dto}
	entry.timer = time.AfterFunc(45*time.Second, func() {
		_ = b.DiscardCall(context.Background(), "", callID, 0, "missed")
	})
	b.calls[callID] = entry
	b.mu.Unlock()

	calleeDTO := dto
	calleeDTO.State = "requested"
	b.pushWSPhoneCall([]string{calleeUID}, calleeDTO)

	callerName := callerUID
	if caller, err := b.s.store.GetUserByUID(ctx, callerUID); err == nil && caller != nil {
		if caller.Nickname != "" {
			callerName = caller.Nickname
		} else if caller.Username != "" {
			callerName = caller.Username
		}
	}
	b.s.NotifyIncomingCallAPNs(ctx, calleeUID, callerName, callID, models.IsAdminRole(callerRole))

	cp := dto
	return &cp, nil
}

func (b *apiFallbackCallBridge) ReceivedCall(_ context.Context, calleeUID string, callID int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	ent, ok := b.calls[callID]
	if !ok {
		return ErrCallNotFound
	}
	if ent.dto.ParticipantUID != calleeUID {
		return ErrCallForbidden
	}
	if ent.dto.State != "waiting" {
		return nil
	}
	ent.dto.State = "ringing"
	b.pushWSPhoneCall([]string{ent.dto.AdminUID}, ent.dto)
	return nil
}

func (b *apiFallbackCallBridge) AcceptCall(_ context.Context, calleeUID string, callID int64, gB []byte) (*CallStateDTO, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ent, ok := b.calls[callID]
	if !ok {
		return nil, ErrCallNotFound
	}
	if ent.dto.ParticipantUID != calleeUID {
		return nil, ErrCallForbidden
	}
	if ent.timer != nil {
		ent.timer.Stop()
	}
	ent.dto.State = "accepted"
	ent.dto.GBB64 = base64.StdEncoding.EncodeToString(gB)
	cp := ent.dto
	b.pushWSPhoneCall([]string{ent.dto.AdminUID}, cp)
	return &cp, nil
}

func (b *apiFallbackCallBridge) ConfirmCall(_ context.Context, callerUID string, callID int64, gA []byte, keyFingerprint int64) (*CallStateDTO, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ent, ok := b.calls[callID]
	if !ok {
		return nil, ErrCallNotFound
	}
	if ent.dto.AdminUID != callerUID {
		return nil, ErrCallForbidden
	}
	if ent.dto.State != "accepted" {
		return nil, ErrCallInvalidState
	}
	if ent.dto.GAHashB64 != "" {
		expectedHash, decErr := base64.StdEncoding.DecodeString(ent.dto.GAHashB64)
		if decErr == nil && len(expectedHash) == sha256.Size {
			actualHash := sha256.Sum256(gA)
			if subtle.ConstantTimeCompare(actualHash[:], expectedHash) != 1 {
				return nil, ErrCallInvalidState
			}
		}
	}
	if ent.timer != nil {
		ent.timer.Stop()
	}
	ent.dto.State = "active"
	ent.dto.GAB64 = base64.StdEncoding.EncodeToString(gA)
	ent.dto.KeyFingerprint = keyFingerprint
	ent.dto.StartDate = time.Now().UTC().Unix()
	ent.dto.Connections = b.s.BuildCallConnections(callerUID)

	calleeDTO := ent.dto
	calleeDTO.Connections = b.s.BuildCallConnections(ent.dto.ParticipantUID)
	b.pushWSPhoneCall([]string{ent.dto.ParticipantUID}, calleeDTO)

	cp := ent.dto
	return &cp, nil
}

func (b *apiFallbackCallBridge) DiscardCall(ctx context.Context, actorUID string, callID int64, duration int, reason string) error {
	b.mu.Lock()
	ent, ok := b.calls[callID]
	if !ok {
		b.mu.Unlock()
		return ErrCallNotFound
	}
	if actorUID != "" && ent.dto.AdminUID != actorUID && ent.dto.ParticipantUID != actorUID {
		b.mu.Unlock()
		return ErrCallForbidden
	}
	if ent.timer != nil {
		ent.timer.Stop()
	}
	if strings.TrimSpace(reason) == "" {
		reason = "hangup"
	}
	ent.dto.State = "discarded"
	ent.dto.DiscardReason = reason
	ent.dto.Duration = duration
	dto := ent.dto
	delete(b.calls, callID)
	b.mu.Unlock()

	b.pushWSPhoneCall([]string{dto.AdminUID, dto.ParticipantUID}, dto)
	b.s.SaveCallHistoryAndNotifyMissed(ctx, dto.AdminUID, dto.ParticipantUID, callID, duration, reason, dto.IsVideo)
	return nil
}

func (b *apiFallbackCallBridge) SendSignalingData(_ context.Context, actorUID string, callID int64, data []byte) error {
	b.mu.Lock()
	ent, ok := b.calls[callID]
	if !ok {
		b.mu.Unlock()
		return ErrCallNotFound
	}
	peerUID := ""
	if ent.dto.AdminUID == actorUID {
		peerUID = ent.dto.ParticipantUID
	} else if ent.dto.ParticipantUID == actorUID {
		peerUID = ent.dto.AdminUID
	} else {
		b.mu.Unlock()
		return ErrCallForbidden
	}
	b.mu.Unlock()

	if b.s.hub != nil {
		payload, _ := json.Marshal(map[string]any{
			"call_id":  callID,
			"from_uid": actorUID,
			"data_b64": base64.StdEncoding.EncodeToString(data),
		})
		b.s.hub.PushToUIDs([]string{peerUID}, wshub.Event{
			Type:      "phone.signaling",
			FromUID:   actorUID,
			TargetUID: peerUID,
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	}
	return nil
}

// --- REST Handlers for /api/v1/calls/mtproto/* ---

func (s *Server) handleCallMTProtoDHConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.activeCallBridge().GetDHConfig(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleCallMTProtoRequest(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		TargetUID string `json:"target_uid"`
		CalleeUID string `json:"callee_uid"`
		GAHashB64 string `json:"g_a_hash_b64"`
		IsVideo   bool   `json:"is_video"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	calleeUID := strings.TrimSpace(req.TargetUID)
	if calleeUID == "" {
		calleeUID = strings.TrimSpace(req.CalleeUID)
	}
	if calleeUID == "" || calleeUID == claims.UID {
		writeErr(w, http.StatusBadRequest, "target_uid required")
		return
	}
	if code, msg := s.validateCallPeerAccess(r.Context(), claims, calleeUID); code != 0 {
		writeErr(w, code, msg)
		return
	}
	var gAHash []byte
	if strings.TrimSpace(req.GAHashB64) != "" {
		var err error
		gAHash, err = base64.StdEncoding.DecodeString(strings.TrimSpace(req.GAHashB64))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid g_a_hash_b64")
			return
		}
	}
	dto, err := s.activeCallBridge().RequestCall(r.Context(), claims.UID, claims.Role, calleeUID, gAHash, req.IsVideo)
	if err != nil {
		if errors.Is(err, ErrCallPolicyDenied) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": "管理员已限制当前角色发起语音通话",
				"code":  "VOICE_CALL_POLICY_DENIED",
			})
			return
		}
		if errors.Is(err, ErrCallBusy) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "对方或您当前正在通话中",
				"code":  "PARTICIPANT_BUSY",
			})
			return
		}
		if errors.Is(err, ErrCallForbidden) {
			writeErr(w, http.StatusForbidden, "无法向该用户发起通话")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "call": dto})
}

func parseCallIDParam(r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(chi.URLParam(r, "callID"))
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0
}

func (s *Server) handleCallMTProtoReceived(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	callID, ok := parseCallIDParam(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid callID")
		return
	}
	if err := s.activeCallBridge().ReceivedCall(r.Context(), claims.UID, callID); err != nil {
		if errors.Is(err, ErrCallNotFound) {
			writeErr(w, http.StatusNotFound, "call not found")
			return
		}
		if errors.Is(err, ErrCallForbidden) {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleCallMTProtoAccept(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	callID, ok := parseCallIDParam(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid callID")
		return
	}
	var req struct {
		GBB64 string `json:"g_b_b64"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var gB []byte
	if strings.TrimSpace(req.GBB64) != "" {
		var err error
		gB, err = base64.StdEncoding.DecodeString(strings.TrimSpace(req.GBB64))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid g_b_b64")
			return
		}
	}
	dto, err := s.activeCallBridge().AcceptCall(r.Context(), claims.UID, callID, gB)
	if err != nil {
		if errors.Is(err, ErrCallNotFound) {
			writeErr(w, http.StatusNotFound, "call not found")
			return
		}
		if errors.Is(err, ErrCallForbidden) {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "call": dto})
}

func (s *Server) handleCallMTProtoConfirm(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	callID, ok := parseCallIDParam(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid callID")
		return
	}
	var req struct {
		GAB64          string `json:"g_a_b64"`
		KeyFingerprint int64  `json:"key_fingerprint"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var gA []byte
	if strings.TrimSpace(req.GAB64) != "" {
		var err error
		gA, err = base64.StdEncoding.DecodeString(strings.TrimSpace(req.GAB64))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid g_a_b64")
			return
		}
	}
	dto, err := s.activeCallBridge().ConfirmCall(r.Context(), claims.UID, callID, gA, req.KeyFingerprint)
	if err != nil {
		if errors.Is(err, ErrCallNotFound) {
			writeErr(w, http.StatusNotFound, "call not found")
			return
		}
		if errors.Is(err, ErrCallForbidden) {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		if errors.Is(err, ErrCallInvalidState) {
			writeErr(w, http.StatusBadRequest, "invalid call state or g_a hash mismatch")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "call": dto})
}

func (s *Server) handleCallMTProtoDiscard(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	callID, ok := parseCallIDParam(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid callID")
		return
	}
	var req struct {
		Duration int    `json:"duration"`
		Reason   string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if err := s.activeCallBridge().DiscardCall(r.Context(), claims.UID, callID, req.Duration, req.Reason); err != nil {
		if errors.Is(err, ErrCallNotFound) {
			writeErr(w, http.StatusNotFound, "call not found")
			return
		}
		if errors.Is(err, ErrCallForbidden) {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleCallMTProtoSignaling(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	callID, ok := parseCallIDParam(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid callID")
		return
	}
	var req struct {
		DataB64 string `json:"data_b64"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.DataB64))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid data_b64")
		return
	}
	if err := s.activeCallBridge().SendSignalingData(r.Context(), claims.UID, callID, data); err != nil {
		if errors.Is(err, ErrCallNotFound) {
			writeErr(w, http.StatusNotFound, "call not found")
			return
		}
		if errors.Is(err, ErrCallForbidden) {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
