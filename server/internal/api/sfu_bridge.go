package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

// SetSFUClient swaps the SFU control-plane client (primarily used in tests and custom wiring).
func (s *Server) SetSFUClient(c *sfu.Client) {
	s.sfuMu.Lock()
	s.sfuClient = c
	s.sfuMu.Unlock()
}

// SFUClient returns the active Go Pion SFU control-plane client (may be nil or disabled).
func (s *Server) SFUClient() *sfu.Client {
	s.sfuMu.RLock()
	c := s.sfuClient
	s.sfuMu.RUnlock()
	return c
}

func (s *Server) isSFUEnabled() bool {
	c := s.SFUClient()
	return c != nil && c.Enabled()
}

func (s *Server) sfuSharedSecret() string {
	if c := s.SFUClient(); c != nil && c.Enabled() {
		return strings.TrimSpace(c.SharedSecret())
	}
	return strings.TrimSpace(os.Getenv("SFU_SHARED_SECRET"))
}

func findGroupCallParticipant(gc *models.GroupCall, uid string) (models.GroupCallParticipant, bool) {
	if gc == nil || uid == "" {
		return models.GroupCallParticipant{}, false
	}
	for _, p := range gc.Participants {
		if p.UID == uid {
			return p, true
		}
	}
	return models.GroupCallParticipant{}, false
}

func writeSFUError(w http.ResponseWriter, err error) {
	var se *sfu.SFUError
	if errors.As(err, &se) {
		status := se.StatusCode
		if status < 400 || status >= 600 {
			status = http.StatusBadGateway
		}
		writeJSON(w, status, map[string]any{
			"error": se.Message,
			"code":  se.Code,
		})
		return
	}
	writeErr(w, http.StatusBadGateway, "SFU 媒体服务暂不可用: "+err.Error())
}

// handleGroupCallSFUJoin handles POST /api/v1/groups/{groupID}/call/sfu-join for Web A SDP Offer/Answer
// into the exact same fadianbao-sfu room used by native MTProto tgcalls clients.
func (s *Server) handleGroupCallSFUJoin(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	claims := getClaims(r.Context())
	gid := strings.TrimSpace(chi.URLParam(r, "groupID"))
	if gid == "" {
		writeErr(w, http.StatusBadRequest, "groupID required")
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	if !isSysAdmin && (!s.isUserInGroup(r.Context(), gid, claims.UID) || s.store.IsGroupBanned(r.Context(), gid, claims.UID)) {
		writeErr(w, http.StatusForbidden, "仅群成员可加入群通话")
		return
	}
	client := s.SFUClient()
	if client == nil || !client.Enabled() {
		writeJSON(w, http.StatusOK, map[string]any{"sfu_enabled": false})
		return
	}

	var req struct {
		CallID          string `json:"call_id"`
		SDPOffer        string `json:"sdp_offer"`
		Offer           string `json:"offer"`
		SDP             string `json:"sdp"`
		Muted           bool   `json:"muted"`
		IsMuted         bool   `json:"is_muted"`
		HasVideo        bool   `json:"has_video"`
		IsVideoOn       bool   `json:"is_video_on"`
		HasPresentation bool   `json:"has_presentation"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	sdpOffer := strings.TrimSpace(req.SDPOffer)
	if sdpOffer == "" {
		sdpOffer = strings.TrimSpace(req.Offer)
	}
	if sdpOffer == "" {
		sdpOffer = strings.TrimSpace(req.SDP)
	}
	if sdpOffer == "" {
		writeErr(w, http.StatusBadRequest, "sdp_offer is required")
		return
	}
	sdpOffer = strings.ReplaceAll(strings.ReplaceAll(sdpOffer, "\r\n", "\n"), "\n", "\r\n") + "\r\n"
	hasVideo := req.HasVideo || req.IsVideoOn
	if hasVideo && !s.requireFeature(w, r, "allow_video_call") {
		return
	}
	if req.HasPresentation && !s.requireFeature(w, r, "allow_screen_share") {
		return
	}
	allowVideo := s.checkFeature(r.Context(), claims, "allow_video_call")
	allowScreen := s.checkFeature(r.Context(), claims, "allow_screen_share")
	if !allowVideo && !req.HasPresentation {
		hasVideo = false
	}

	var gc *models.GroupCall
	var err error
	if cid := strings.TrimSpace(req.CallID); cid != "" {
		gc, err = s.store.GetGroupCall(r.Context(), cid)
		if err != nil || gc == nil || !gc.IsActive || gc.GroupID != gid {
			gc = nil
		}
	}
	if gc == nil {
		gc, err = s.store.GetActiveGroupCallByGroup(r.Context(), gid)
		if err != nil || gc == nil || !gc.IsActive {
			g, gErr := s.store.GetGroup(r.Context(), gid)
			if gErr != nil || g == nil {
				writeErr(w, http.StatusNotFound, "群组不存在")
				return
			}
			if !isSysAdmin && g.Kind == models.GroupKindChannel {
				if !s.hasGroupAdminRight(r.Context(), claims, gid, "manage_call") && !s.hasGroupAdminRight(r.Context(), claims, gid, "post_messages") {
					writeErr(w, http.StatusForbidden, "仅频道主或拥有直播/管理权限的管理员可发起频道直播通话")
					return
				}
			}
			gc, err = s.store.CreateOrGetGroupCall(r.Context(), gid, claims.UID, g.Name+" 语音房", hasVideo)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	}

	_, _ = client.CreateRoom(r.Context(), sfu.CreateRoomRequest{
		RoomID: gc.CallID,
		Title:  gc.Title,
	})
	isMgrOrAdmin := isSysAdmin || s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID)
	prevP, wasInCall := findGroupCallParticipant(gc, claims.UID)
	muted := req.Muted || req.IsMuted
	canSelfUnmute := true
	if !isMgrOrAdmin {
		if (wasInCall && !prevP.CanSelfUnmute) || gc.JoinMuted {
			muted = true
			canSelfUnmute = false
		}
	}
	joinResp, err := client.JoinSDPPeer(r.Context(), gc.CallID, sfu.JoinSDPPeerRequest{
		PeerID:               claims.UID,
		UserID:               claims.UID,
		Muted:                muted,
		HasVideo:             hasVideo,
		HasPresentation:      req.HasPresentation,
		DisallowVideo:        !allowVideo,
		DisallowPresentation: !allowScreen,
		SDP:                  sdpOffer,
		Type:                 "offer",
	})
	if err != nil {
		writeSFUError(w, err)
		return
	}

	updated, err := s.store.JoinGroupCall(r.Context(), gc.CallID, claims.UID, muted, hasVideo)
	if err == nil && updated != nil {
		gc = updated
		s.persistSFUParticipantMeta(r.Context(), gc, claims.UID, muted, hasVideo, req.HasPresentation, &canSelfUnmute, joinResp.Participant)
		if refreshed, rErr := s.store.GetGroupCall(r.Context(), gc.CallID); rErr == nil && refreshed != nil {
			gc = refreshed
		}
		s.broadcastGroupCallEvent(r.Context(), "group_call.updated", gc)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sfu_enabled":         true,
		"mode":                "pion_sfu",
		"call_id":             gc.CallID,
		"room_id":             gc.CallID,
		"sdp_answer":          joinResp.SDP,
		"answer":              joinResp.SDP,
		"sdp":                 joinResp.SDP,
		"type":                "answer",
		"needs_renegotiation": joinResp.NeedsRenegotiation,
		"participant":         joinResp.Participant,
		"participants":        joinResp.Participants,
		"stream_ids": map[string]string{
			"audio":        "fdb-u-" + claims.UID + "-aud",
			"video":        "fdb-u-" + claims.UID + "-cam",
			"presentation": "fdb-u-" + claims.UID + "-scr",
		},
		"call": gc,
	})
}

func (s *Server) persistSFUParticipantMeta(ctx context.Context, gc *models.GroupCall, uid string, muted, hasVideo, hasPresentation bool, canSelfUnmuteOverride *bool, ps sfu.ParticipantState) {
	if gc == nil || strings.TrimSpace(uid) == "" {
		return
	}
	var existing models.GroupCallParticipant
	found := false
	for _, p := range gc.Participants {
		if p.UID == uid {
			existing = p
			found = true
			break
		}
	}
	if !found {
		existing = models.GroupCallParticipant{
			CallID:        gc.CallID,
			UID:           uid,
			CanSelfUnmute: !muted || !gc.JoinMuted,
			Volume:        10000,
			JoinedAt:      time.Now().UTC(),
		}
	}
	if canSelfUnmuteOverride != nil {
		existing.CanSelfUnmute = *canSelfUnmuteOverride
	}
	existing.CallID = gc.CallID
	existing.UID = uid
	existing.IsMuted = muted
	existing.IsVideoOn = hasVideo
	if !hasVideo {
		existing.VideoPaused = false
	}
	existing.IsPresenting = hasPresentation
	if !hasPresentation {
		existing.PresentationPaused = false
	}
	if ps.OutboundAudioSSRC != 0 {
		existing.Source = int(int32(ps.OutboundAudioSSRC))
	} else if ps.AudioSSRC != 0 {
		existing.Source = int(int32(ps.AudioSSRC))
	}
	if len(ps.PresentationSSRCs) > 0 {
		existing.PresentationSource = int(int32(ps.PresentationSSRCs[0]))
	} else if !hasPresentation {
		existing.PresentationSource = 0
	}
	if raw, err := json.Marshal(struct {
		OutboundAudioSSRC      uint32            `json:"outbound_audio_ssrc,omitempty"`
		VideoSSRCs             []uint32          `json:"video_ssrcs,omitempty"`
		VideoSSRCGroups        []sfu.TGSSRCGroup `json:"video_ssrc_groups,omitempty"`
		PresentationSSRCs      []uint32          `json:"presentation_ssrcs,omitempty"`
		PresentationSSRCGroups []sfu.TGSSRCGroup `json:"presentation_ssrc_groups,omitempty"`
	}{
		OutboundAudioSSRC:      ps.OutboundAudioSSRC,
		VideoSSRCs:             ps.VideoSSRCs,
		VideoSSRCGroups:        ps.VideoSSRCGroups,
		PresentationSSRCs:      ps.PresentationSSRCs,
		PresentationSSRCGroups: ps.PresentationSSRCGroups,
	}); err == nil {
		existing.VideoSSRCsJSON = string(raw)
	}
	if existing.Volume <= 0 {
		existing.Volume = 10000
	}
	_ = s.store.UpsertGroupCallParticipantMeta(ctx, &existing)
}

// handleGroupCallSFURenegotiate handles POST /api/v1/groups/{groupID}/call/sfu-renegotiate.
func (s *Server) handleGroupCallSFURenegotiate(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	claims := getClaims(r.Context())
	gid := strings.TrimSpace(chi.URLParam(r, "groupID"))
	if gid == "" {
		writeErr(w, http.StatusBadRequest, "groupID required")
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	if !isSysAdmin && (!s.isUserInGroup(r.Context(), gid, claims.UID) || s.store.IsGroupBanned(r.Context(), gid, claims.UID)) {
		writeErr(w, http.StatusForbidden, "仅群成员可操作群通话")
		return
	}
	client := s.SFUClient()
	if client == nil || !client.Enabled() {
		writeJSON(w, http.StatusOK, map[string]any{"sfu_enabled": false})
		return
	}
	var req struct {
		CallID          string `json:"call_id"`
		SDP             string `json:"sdp"`
		Type            string `json:"type"`
		HasVideo        *bool  `json:"has_video"`
		HasPresentation *bool  `json:"has_presentation"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.HasVideo != nil && *req.HasVideo && !s.requireFeature(w, r, "allow_video_call") {
		return
	}
	if req.HasPresentation != nil && *req.HasPresentation && !s.requireFeature(w, r, "allow_screen_share") {
		return
	}
	disallowVideo := !s.checkFeature(r.Context(), claims, "allow_video_call")
	disallowScreen := !s.checkFeature(r.Context(), claims, "allow_screen_share")
	var gc *models.GroupCall
	var err error
	if cid := strings.TrimSpace(req.CallID); cid != "" {
		gc, err = s.store.GetGroupCall(r.Context(), cid)
		if err != nil || gc == nil || !gc.IsActive {
			writeErr(w, http.StatusNotFound, "群通话不存在")
			return
		}
		if gc.GroupID != gid {
			writeErr(w, http.StatusForbidden, "群通话不属于当前群组")
			return
		}
	} else {
		gc, err = s.store.GetActiveGroupCallByGroup(r.Context(), gid)
		if err != nil || gc == nil || !gc.IsActive {
			writeErr(w, http.StatusNotFound, "群通话不存在")
			return
		}
	}
	roomID := gc.CallID
	resp, err := client.RenegotiateSDPPeer(r.Context(), roomID, sfu.RenegotiateSDPPeerRequest{
		PeerID:               claims.UID,
		SDP:                  req.SDP,
		Type:                 req.Type,
		HasVideo:             req.HasVideo,
		HasPresentation:      req.HasPresentation,
		DisallowVideo:        &disallowVideo,
		DisallowPresentation: &disallowScreen,
	})
	if err != nil {
		writeSFUError(w, err)
		return
	}
	if req.HasVideo != nil || req.HasPresentation != nil {
		if updated, uErr := s.store.UpdateGroupCallParticipant(r.Context(), roomID, claims.UID, nil, nil, req.HasPresentation, req.HasVideo); uErr == nil && updated != nil {
			s.persistSFUParticipantMeta(r.Context(), updated, claims.UID, resp.Participant.Muted, resp.Participant.HasVideo, resp.Participant.HasPresentation, nil, resp.Participant)
			if refreshed, rErr := s.store.GetGroupCall(r.Context(), roomID); rErr == nil && refreshed != nil {
				updated = refreshed
			}
			s.broadcastGroupCallEvent(r.Context(), "group_call.updated", updated)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sfu_enabled":         true,
		"room_id":             resp.RoomID,
		"sdp":                 resp.SDP,
		"sdp_answer":          resp.SDP,
		"type":                resp.Type,
		"needs_renegotiation": resp.NeedsRenegotiation,
		"participant":         resp.Participant,
		"stream_ids": map[string]string{
			"audio":        "fdb-u-" + claims.UID + "-aud",
			"video":        "fdb-u-" + claims.UID + "-cam",
			"presentation": "fdb-u-" + claims.UID + "-scr",
		},
	})
}

func (s *Server) syncSFURoomCreate(ctx context.Context, gc *models.GroupCall) {
	if gc == nil {
		return
	}
	if c := s.SFUClient(); c != nil && c.Enabled() {
		_, _ = c.CreateRoom(ctx, sfu.CreateRoomRequest{RoomID: gc.CallID, Title: gc.Title})
	}
}

func (s *Server) syncSFUPeerMute(ctx context.Context, callID, uid string, muted bool) {
	if c := s.SFUClient(); c != nil && c.Enabled() {
		_, _ = c.SetPeerMute(ctx, callID, sfu.SetPeerMuteRequest{PeerID: uid, Muted: muted})
	}
}

func (s *Server) syncSFUPeerMedia(ctx context.Context, callID, uid string, hasVideo, hasPresentation, disallowVideo, disallowPresentation *bool) error {
	c := s.SFUClient()
	if c == nil || !c.Enabled() {
		return nil
	}
	if hasVideo != nil || hasPresentation != nil || disallowVideo != nil || disallowPresentation != nil {
		if _, err := c.UpdatePeerMedia(ctx, callID, sfu.UpdatePeerMediaRequest{
			PeerID:               uid,
			HasVideo:             hasVideo,
			HasPresentation:      hasPresentation,
			DisallowVideo:        disallowVideo,
			DisallowPresentation: disallowPresentation,
		}); err != nil {
			var se *sfu.SFUError
			if errors.As(err, &se) {
				switch se.Code {
				case sfu.ErrCodePeerNotFound, sfu.ErrCodeRoomNotFound:
					// Peer is not attached to SFU (mesh fallback or pre-SFU REST join).
				case sfu.ErrCodeVideoLimitExceeded, sfu.ErrCodeInvalidPayload:
					return err
				}
			}
		}
	}
	if hasPresentation != nil && !*hasPresentation {
		_, _ = c.LeavePresentation(ctx, callID, sfu.LeavePresentationRequest{PeerID: uid})
	}
	return nil
}

func (s *Server) syncSFUPeerLeave(ctx context.Context, callID, uid string) {
	if c := s.SFUClient(); c != nil && c.Enabled() {
		_, _ = c.LeavePeer(ctx, callID, sfu.LeavePeerRequest{PeerID: uid})
	}
}

func (s *Server) syncSFURoomDelete(ctx context.Context, callID string) {
	if c := s.SFUClient(); c != nil && c.Enabled() {
		_, _ = c.DeleteRoom(ctx, callID)
	}
}

// handleInternalSFUEvents handles POST /api/v1/internal/sfu/events from fadianbao-sfu (Contract W1-1 / SRV-08).
// Authenticated strictly via constant-time X-SFU-Secret verification (fail-closed when secret is empty).
func (s *Server) handleInternalSFUEvents(w http.ResponseWriter, r *http.Request) {
	expected := s.sfuSharedSecret()
	got := r.Header.Get(sfu.HeaderSFUSecret)
	if expected == "" || got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		writeErr(w, http.StatusUnauthorized, "invalid or missing SFU secret")
		return
	}

	var req struct {
		Event  string `json:"event"`
		Type   string `json:"type"`
		RoomID string `json:"room_id"`
		PeerID string `json:"peer_id"`
		UserID string `json:"user_id"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	evType := strings.TrimSpace(req.Event)
	if evType == "" {
		evType = strings.TrimSpace(req.Type)
	}
	roomID := strings.TrimSpace(req.RoomID)
	peerID := strings.TrimSpace(req.PeerID)
	targetUID := strings.TrimSpace(req.UserID)
	if targetUID == "" {
		targetUID = peerID
	}
	reason := strings.TrimSpace(req.Reason)
	if evType == "" || roomID == "" {
		writeErr(w, http.StatusBadRequest, "event and room_id are required")
		return
	}

	gc, err := s.store.GetGroupCall(r.Context(), roomID)
	if err != nil || gc == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"relayed": false,
			"reason":  "call_not_found",
		})
		return
	}

	switch evType {
	case "renegotiation_needed":
		if !gc.IsActive || targetUID == "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"relayed": false,
				"event":   evType,
			})
			return
		}
		_, inCall := findGroupCallParticipant(gc, targetUID)
		if !inCall && !s.isUserInGroup(r.Context(), gc.GroupID, targetUID) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"relayed": false,
				"reason":  "target_not_in_group",
			})
			return
		}
		if s.hub != nil {
			payload, _ := json.Marshal(map[string]any{
				"call_id":     gc.CallID,
				"group_id":    gc.GroupID,
				"peer_id":     peerID,
				"from_uid":    "sfu",
				"to_uid":      targetUID,
				"signal_type": "sfu_renegotiate",
				"reason":      reason,
			})
			s.hub.PushToUIDs([]string{targetUID}, wshub.Event{
				Type:        "group_call.signal",
				ChannelID:   gc.GroupID,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     "sfu",
				TargetUID:   targetUID,
				Payload:     payload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"relayed":    true,
			"event":      evType,
			"call_id":    gc.CallID,
			"group_id":   gc.GroupID,
			"target_uid": targetUID,
		})

	case "disconnected", "peer_disconnected":
		if !gc.IsActive || targetUID == "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"relayed": false,
				"event":   evType,
			})
			return
		}
		if _, inCall := findGroupCallParticipant(gc, targetUID); !inCall {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"relayed": false,
				"event":   evType,
				"reason":  "not_in_call",
			})
			return
		}
		updated, lErr := s.store.LeaveGroupCall(r.Context(), gc.CallID, targetUID)
		if lErr == nil && updated != nil {
			wsEv := "group_call.updated"
			if !updated.IsActive {
				wsEv = "group_call.ended"
				s.syncSFURoomDelete(r.Context(), gc.CallID)
			}
			s.broadcastGroupCallEvent(r.Context(), wsEv, updated)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"relayed":    true,
			"event":      evType,
			"call_id":    gc.CallID,
			"group_id":   gc.GroupID,
			"target_uid": targetUID,
		})

	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"relayed": false,
			"ignored": true,
			"event":   evType,
		})
	}
}

// Probe 15: sfu_health — verifies the independent fadianbao-sfu Go Pion sidecar healthz & UDP/TCP mux ports.
func (s *Server) probeSFUHealth(ctx context.Context) ([]models.InspectorFinding, string) {
	c := s.SFUClient()
	if c == nil || !c.Enabled() {
		return nil, "sfu sidecar not configured (SFU_CONTROL_URL empty; optional in unit tests)"
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	health, err := c.Health(checkCtx)
	if err != nil {
		return []models.InspectorFinding{{
			Fingerprint:       "sfu:sidecar_unreachable",
			Severity:          "P1",
			Category:          "calls",
			Title:             "Go Pion SFU 群通话侧车不可达",
			Summary:           fmt.Sprintf("fadianbao-sfu /healthz 探针失败: %v", err),
			RootCause:         "fadianbao-sfu 容器未启动、端口异常或内网环回阻断。",
			AffectedPlatforms: "web,ios,android,windows",
			SampleJSON:        mustMarshalSample(map[string]any{"control_url": c.BaseURL(), "error": err.Error()}),
		}}, "sfu sidecar unreachable"
	}
	if health.Status != "ok" || health.UDPPort <= 0 || health.TCPPort <= 0 {
		return []models.InspectorFinding{{
			Fingerprint:       "sfu:sidecar_degraded",
			Severity:          "P1",
			Category:          "calls",
			Title:             "Go Pion SFU 群通话媒体端口未就绪",
			Summary:           fmt.Sprintf("fadianbao-sfu 健康检查异常: status=%s udp=%d tcp=%d", health.Status, health.UDPPort, health.TCPPort),
			RootCause:         "SFU UDP/TCP Mux 监听端口绑定失败。",
			AffectedPlatforms: "web,ios,android,windows",
			SampleJSON:        mustMarshalSample(health),
		}}, "sfu sidecar degraded"
	}
	return nil, fmt.Sprintf("sfu healthy (v%s udp=%d tcp=%d rooms=%d peers=%d cap=%d/%d)",
		health.Version, health.UDPPort, health.TCPPort, health.Rooms, health.Peers, health.MaxVoice, health.MaxVideo)
}
