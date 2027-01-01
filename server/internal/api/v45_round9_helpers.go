package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
)

const (
	jwtSessionTTL          = 365 * 24 * time.Hour
	jwtSlidingRefreshLeft  = 90 * 24 * time.Hour
	sessionTouchInterval   = 5 * time.Minute
	maskedSessionIPDisplay = "安全加密连接"
)

// SetMTProtoOnlineChecker registers a callback reporting whether a specific UID currently has an
// active MTProto TCP/WSS session (used by Module 2 777000 in-app OTP delivery).
func (s *Server) SetMTProtoOnlineChecker(fn func(uid string) bool) {
	s.mtprotoUserOnlineFn = fn
}

// SetMTProtoWSHandler mounts the /mtproto-ws binary WebSocket relay handler from cmd/server/main.go
// without introducing an api -> mtproto circular dependency.
func (s *Server) SetMTProtoWSHandler(h http.HandlerFunc) {
	s.mtprotoWSHandler = h
}

// SetMTProtoCallBridge registers the live MTProto Gateway call state machine so Web REST calls
// interoperate directly with native Android/iOS/Windows clients.
func (s *Server) SetMTProtoCallBridge(b MTProtoCallBridge) {
	s.mtprotoCallBridge = b
}

// SetAPNSSender allows injecting a configured or mock APNSSender.
func (s *Server) SetAPNSSender(sender *APNSSender) {
	s.apnsSender = sender
}

func (s *Server) handleMTProtoWS(w http.ResponseWriter, r *http.Request) {
	if s.mtprotoWSHandler == nil {
		writeErr(w, http.StatusServiceUnavailable, "mtproto-ws unavailable")
		return
	}
	s.mtprotoWSHandler(w, r)
}

func (s *Server) parseHS256Claims(raw string) (*Claims, error) {
	claims := &Claims{}
	tok, err := jwt.ParseWithClaims(raw, claims, func(token *jwt.Token) (any, error) {
		return []byte(s.cfg.JWTSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || !tok.Valid {
		return nil, jwt.ErrTokenInvalidClaims
	}
	return claims, nil
}

func (s *Server) touchSessionThrottled(ctx context.Context, sessionID string) {
	if sessionID == "" || s.store == nil {
		return
	}
	now := time.Now()
	s.sessionTouchMu.Lock()
	if s.sessionLastTouch == nil {
		s.sessionLastTouch = make(map[string]time.Time)
	}
	if last, ok := s.sessionLastTouch[sessionID]; ok && now.Sub(last) < sessionTouchInterval {
		s.sessionTouchMu.Unlock()
		return
	}
	if len(s.sessionLastTouch) > 50000 {
		s.sessionLastTouch = make(map[string]time.Time)
	}
	s.sessionLastTouch[sessionID] = now
	s.sessionTouchMu.Unlock()
	_ = s.store.TouchSession(ctx, sessionID)
}

// EffectiveWatchdogToken returns the configured WATCHDOG_TOKEN or a deterministic HMAC-derived
// token bound to JWTSecret so watchdog probes and daily triage never need /api/v1/auth/login.
func (s *Server) EffectiveWatchdogToken() string {
	if tok := strings.TrimSpace(s.cfg.WatchdogToken); tok != "" {
		return tok
	}
	mac := hmac.New(sha256.New, []byte(s.cfg.JWTSecret))
	_, _ = mac.Write([]byte("fdb-watchdog-v45:" + s.clusterID()))
	return "wd_" + hex.EncodeToString(mac.Sum(nil))[:32]
}

func (s *Server) isWatchdogTokenValid(r *http.Request) bool {
	got := strings.TrimSpace(r.Header.Get("X-Watchdog-Token"))
	if got == "" {
		return false
	}
	expected := s.EffectiveWatchdogToken()
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func (s *Server) watchdogOrAdminMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isWatchdogTokenValid(r) {
			ctx := context.WithValue(r.Context(), ctxClaimsKey, &Claims{
				UID:      "sys_watchdog",
				Username: "watchdog",
				Role:     models.RoleSuperAdmin,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		s.authMiddleware(s.adminMiddleware(next)).ServeHTTP(w, r)
	})
}

func (s *Server) routeSignPublicKey() string {
	if k := strings.TrimSpace(s.cfg.RouteSignPublicKey); k != "" {
		return k
	}
	return config.DefaultRouteSignPublicKey
}

func parseMTProtoPermKeyFromSessionID(sid string) (int64, bool) {
	if !strings.HasPrefix(sid, "mt_") {
		return 0, false
	}
	u, err := strconv.ParseUint(strings.TrimPrefix(sid, "mt_"), 16, 64)
	if err != nil {
		return 0, false
	}
	return int64(u), true
}

// handleRefreshToken serves POST /api/v1/auth/refresh, extending the caller's 365-day session JWT.
func (s *Server) handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil || strings.TrimSpace(claims.SessionID) == "" {
		writeErr(w, http.StatusUnauthorized, "旧版无会话令牌不支持续期，请重新登录")
		return
	}
	sess, sErr := s.store.GetSessionByID(r.Context(), claims.SessionID)
	if sErr != nil || sess == nil || sess.UID != claims.UID || sess.RevokedAt != nil {
		writeErr(w, http.StatusUnauthorized, "当前会话已失效，请重新登录")
		return
	}
	u, err := s.store.GetUserByUID(r.Context(), claims.UID)
	if err != nil || u == nil {
		writeErr(w, http.StatusUnauthorized, "账号不存在")
		return
	}
	fresh, err := s.signJWTWithSession(u, claims.SessionID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to refresh token")
		return
	}
	_ = s.store.TouchSession(r.Context(), claims.SessionID)
	w.Header().Set("X-Fdb-Refresh-Token", fresh)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"token":      fresh,
		"session_id": claims.SessionID,
		"expires_in": int64(jwtSessionTTL.Seconds()),
	})
}

// handleGetFeatures serves GET /api/v1/features with role-aware feature flags
// (respecting admin_bypass_flags while strictly honoring IsGlobalNonBypassFlag and voice_call_policy).
func (s *Server) handleGetFeatures(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	role := models.RoleMember
	if claims != nil && claims.Role != "" {
		role = claims.Role
	}
	feat := models.EffectiveFeatureFlagsForRole(settings, role)
	policy := models.EffectiveVoiceCallPolicy(settings)
	antiRecallMode := models.EffectiveAntiRecallMode(settings)
	writeJSON(w, http.StatusOK, map[string]any{
		"features":                  feat,
		"voice_call_policy":         policy,
		"allow_voice_call":          feat.AllowVoiceCall,
		"allow_incoming_admin_call": models.CanReceiveAdminVoiceCall(settings),
		"anti_recall_mode":          antiRecallMode,
		"anti_recall_policy":        settings.AntiRecallPolicy,
		"admin_bypass_flags":        settings.AdminBypassFlags,
		"is_admin":                  models.IsAdminRole(role),
	})
}

// handleConfirmSession serves PATCH /api/v1/account/sessions/{sessionID} ({"confirmed": true})
// to dismiss the new-device confirmation banner across Web and MTProto sessions.
func (s *Server) handleConfirmSession(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil || strings.TrimSpace(claims.SessionID) == "" {
		writeErr(w, http.StatusForbidden, "当前登录令牌缺少会话绑定，请重新登录后操作")
		return
	}
	sid := strings.TrimSpace(chi.URLParam(r, "sessionID"))
	if sid == "" {
		writeErr(w, http.StatusBadRequest, "sessionID required")
		return
	}
	var req struct {
		Confirmed          *bool `json:"confirmed"`
		CallsEnabled       *bool `json:"calls_enabled"`
		SecretChatsEnabled *bool `json:"secret_chats_enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Confirmed == nil && req.CallsEnabled == nil && req.SecretChatsEnabled == nil {
		writeErr(w, http.StatusBadRequest, "confirmed, calls_enabled, or secret_chats_enabled required")
		return
	}
	targetSess, err := s.store.GetSessionByID(r.Context(), sid)
	if err != nil || targetSess == nil || targetSess.UID != claims.UID || targetSess.RevokedAt != nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	resp := map[string]any{
		"ok":         true,
		"session_id": sid,
	}
	if req.Confirmed != nil {
		if !*req.Confirmed {
			writeErr(w, http.StatusBadRequest, "confirmed must be true")
			return
		}
		// P0-6 + R25-SRV-09: Fail-closed — reject self-confirmation and missing/empty/unconfirmed sessions.
		if _, code, errMsg := s.requireConfirmedActiveSession(r.Context(), claims, "未确认的新设备无权确认登录会话，请在已确认的旧设备上操作"); code != 0 {
			writeErr(w, code, errMsg)
			return
		}
		if claims.SessionID == sid && targetSess.Unconfirmed {
			writeErr(w, http.StatusForbidden, "新设备不能自行确认，请在已确认的旧设备上操作")
			return
		}
		if err := s.store.ConfirmSession(r.Context(), claims.UID, sid); err != nil {
			writeErr(w, http.StatusNotFound, "session not found")
			return
		}
		if s.hub != nil {
			payload, _ := json.Marshal(map[string]any{
				"session_id":        sid,
				"confirmed":         true,
				"origin":            "rest",
				"origin_session_id": claims.SessionID,
			})
			s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
				Type:      "session.authorization_confirmed",
				TargetUID: claims.UID,
				Payload:   payload,
				Timestamp: time.Now().UnixMilli(),
			})
		}
		resp["confirmed"] = true
	}
	if req.CallsEnabled != nil || req.SecretChatsEnabled != nil {
		st := s.loadSessionAuthSettings(r.Context(), claims.UID, sid)
		if req.CallsEnabled != nil {
			st.CallRequestsDisabled = !*req.CallsEnabled
			resp["calls_enabled"] = *req.CallsEnabled
		}
		if req.SecretChatsEnabled != nil {
			st.EncryptedRequestsDisabled = !*req.SecretChatsEnabled
			resp["secret_chats_enabled"] = *req.SecretChatsEnabled
		}
		if err := s.saveSessionAuthSettings(r.Context(), claims.UID, sid, st); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

type restSessionAuthSettings struct {
	CallRequestsDisabled      bool `json:"call_requests_disabled,omitempty"`
	EncryptedRequestsDisabled bool `json:"encrypted_requests_disabled,omitempty"`
}

func (s *Server) loadSessionAuthSettings(ctx context.Context, uid, sid string) restSessionAuthSettings {
	var out restSessionAuthSettings
	if s == nil || s.store == nil || uid == "" || sid == "" {
		return out
	}
	if raw, err := s.store.GetSystemKV(ctx, "auth_settings:"+uid+":"+sid); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func (s *Server) saveSessionAuthSettings(ctx context.Context, uid, sid string, st restSessionAuthSettings) error {
	if s == nil || s.store == nil || uid == "" || sid == "" {
		return nil
	}
	raw, _ := json.Marshal(st)
	return s.store.SetSystemKV(ctx, "auth_settings:"+uid+":"+sid, string(raw))
}

func (s *Server) notifyNewAuthorizationSession(uid string, sess *models.UserSession) {
	if s == nil || s.hub == nil || sess == nil || uid == "" {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"session_id":       sess.SessionID,
		"perm_auth_key_id": sess.PermAuthKeyID,
		"device_name":      sess.DeviceName,
		"platform":         sess.Platform,
		"location":         maskedSessionIPDisplay,
		"unconfirmed":      sess.Unconfirmed,
		"date":             time.Now().UTC().Unix(),
	})
	s.hub.PushToOtherSessions(uid, sess.SessionID, wshub.Event{
		Type:      "session.new_authorization",
		TargetUID: uid,
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
}

// antiRecallVisibility resolves whether a viewer may see original recalled payloads or if
// recalled rows should be hidden completely (in allow_normal / hide_member_revoke / disabled).
func antiRecallVisibility(settings models.SystemSettings, role string) (allowOriginal bool, hideRecalled bool) {
	mode := models.EffectiveAntiRecallMode(settings)
	if mode == models.AntiRecallModeAllowNormal || mode == models.AntiRecallModeHideMemberRevoke {
		return false, true
	}
	switch settings.AntiRecallPolicy {
	case models.PolicyDisabled:
		return false, true
	case models.PolicyAllUsers:
		return true, false
	default: // admins_only
		return models.IsAdminRole(role), false
	}
}

// applyAntiRecallToMessages applies anti_recall_policy consistently across history, search, mentions, and reactions.
func applyAntiRecallToMessages(msgs []models.AuditMessage, settings models.SystemSettings, role string) []models.AuditMessage {
	allowOriginal, hideRecalled := antiRecallVisibility(settings, role)
	if hideRecalled {
		filtered := make([]models.AuditMessage, 0, len(msgs))
		for _, m := range msgs {
			if m.IsRecalled {
				continue
			}
			filtered = append(filtered, m)
		}
		return filtered
	}
	if !allowOriginal {
		for i := range msgs {
			if msgs[i].IsRecalled {
				redacted, _ := json.Marshal(map[string]any{
					"type":       models.MsgTypeText,
					"message_id": msgs[i].MessageID,
					"text":       "[对方已撤回一条消息]",
					"redacted":   true,
				})
				msgs[i].PayloadJSON = string(redacted)
			}
		}
	}
	return msgs
}

// signLinkPreviewImageInMap re-signs verified server-cached wpt_* webpage_thumb URLs ONLY.
// Any non-webpage_thumb media reference is stripped to prevent HMAC signing oracles.
func (s *Server) signLinkPreviewImageInMap(ctx context.Context, lp map[string]any) bool {
	if s == nil || lp == nil {
		return false
	}
	rawImg, _ := lp["image_url"].(string)
	rawImg = strings.TrimSpace(rawImg)
	rawFID, _ := lp["image_file_id"].(string)
	rawFID = strings.TrimSpace(rawFID)
	if rawImg == "" && rawFID == "" {
		return false
	}
	fid, _ := extractSignedPathMediaFileID(rawImg)
	if fid == "" {
		fid = rawFID
	}
	validThumb := false
	if strings.HasPrefix(fid, "wpt_") {
		var mf *models.MediaFile
		if s.mediaCache != nil {
			if cached, ok := s.mediaCache.Get(fid); ok && cached != nil {
				mf = cached
			}
		}
		if mf == nil && s.store != nil {
			if loaded, err := s.store.GetMediaFile(ctx, fid); err == nil && loaded != nil {
				mf = loaded
				if s.mediaCache != nil {
					s.mediaCache.Put(loaded)
				}
			}
		}
		if mf != nil && strings.EqualFold(mf.Kind, "webpage_thumb") && strings.HasPrefix(mf.FileID, "wpt_") {
			validThumb = true
		}
	}
	if !validThumb {
		changed := false
		if _, exists := lp["image_url"]; exists {
			delete(lp, "image_url")
			changed = true
		}
		if _, exists := lp["image_file_id"]; exists {
			delete(lp, "image_file_id")
			changed = true
		}
		return changed
	}
	signed := s.SignMediaURLIfLocal("/api/v1/media/" + fid)
	changed := false
	if rawImg != signed {
		lp["image_url"] = signed
		changed = true
	}
	if rawFID != fid {
		lp["image_file_id"] = fid
		changed = true
	}
	return changed
}

// hydrateAuditMessageMediaOnly dynamically re-signs and hydrates media URLs and cached link_preview
// image URLs inside a message payload without triggering per-message reaction queries.
func (s *Server) hydrateAuditMessageMediaOnly(ctx context.Context, msg *models.AuditMessage) {
	if s == nil || msg == nil {
		return
	}
	hydrateColumnLinkPreview := func() {
		if strings.TrimSpace(msg.LinkPreviewJSON) == "" {
			return
		}
		if !strings.Contains(msg.LinkPreviewJSON, "/api/v1/media/") &&
			!strings.Contains(msg.LinkPreviewJSON, "image_url") &&
			!strings.Contains(msg.LinkPreviewJSON, "image_file_id") {
			return
		}
		var lp map[string]any
		if err := json.Unmarshal([]byte(msg.LinkPreviewJSON), &lp); err == nil && lp != nil {
			if s.signLinkPreviewImageInMap(ctx, lp) {
				if raw, mErr := json.Marshal(lp); mErr == nil {
					msg.LinkPreviewJSON = string(raw)
				}
			}
		}
	}
	if msg.PayloadJSON == "" {
		hydrateColumnLinkPreview()
		return
	}
	if !strings.Contains(msg.PayloadJSON, "file_id") &&
		!strings.Contains(msg.PayloadJSON, "/api/v1/media/") &&
		!strings.Contains(msg.PayloadJSON, "chat_edit_photo") &&
		!strings.Contains(msg.PayloadJSON, "link_preview") &&
		!strings.Contains(msg.PayloadJSON, "no_webpage") &&
		!strings.Contains(msg.PayloadJSON, "edited_msg_type") &&
		!strings.Contains(msg.PayloadJSON, "ttl_read") {
		hydrateColumnLinkPreview()
		return
	}
	var pm map[string]any
	if err := json.Unmarshal([]byte(msg.PayloadJSON), &pm); err != nil || pm == nil {
		hydrateColumnLinkPreview()
		return
	}
	lookupMF := func(fileID string) *models.MediaFile {
		fileID = strings.TrimSpace(fileID)
		if fileID == "" {
			return nil
		}
		if mf, ok := s.mediaCache.Get(fileID); ok && mf != nil {
			cp := *mf
			s.populateMediaURLs(&cp)
			return &cp
		}
		if mf, err := s.store.GetMediaFile(ctx, fileID); err == nil && mf != nil {
			s.populateMediaURLs(mf)
			s.mediaCache.Put(mf)
			return mf
		}
		return nil
	}

	changed := false
	if ttlRead, _ := pm["ttl_read"].(bool); ttlRead {
		for _, k := range []string{
			"transcription", "url", "thumb_url", "thumb_path", "media_url",
			"preview_url", "display_url", "poster_url",
			"file_id", "media_file_id", "thumb_file_id", "video_file_id", "thumb_data_uri",
		} {
			if _, exists := pm[k]; exists {
				delete(pm, k)
				changed = true
			}
		}
		if changed {
			if raw, err := json.Marshal(pm); err == nil {
				msg.PayloadJSON = string(raw)
			}
		}
		return
	}
	noWebpage, _ := pm["no_webpage"].(bool)
	_, hasEditedMsgType := pm["edited_msg_type"]
	if noWebpage || hasEditedMsgType {
		msg.LinkPreviewJSON = ""
		if _, hasLP := pm["link_preview"]; hasLP {
			delete(pm, "link_preview")
			changed = true
		}
	} else {
		// Sign cached verified wpt_* URL inside payload.link_preview
		if lpMap, ok := pm["link_preview"].(map[string]any); ok && lpMap != nil {
			if s.signLinkPreviewImageInMap(ctx, lpMap) {
				changed = true
			}
			if msg.IsEdited {
				if raw, mErr := json.Marshal(lpMap); mErr == nil {
					msg.LinkPreviewJSON = string(raw)
				}
			} else {
				hydrateColumnLinkPreview()
			}
		} else {
			hydrateColumnLinkPreview()
		}
	}
	// P1-4: Hydrate and sign MsgTypeService chat_edit_photo avatar_url & video_file_id -> avatar_video_url / is_video.
	if svcAct, _ := pm["service_action"].(string); svcAct == "chat_edit_photo" {
		if avURL, _ := pm["avatar_url"].(string); strings.TrimSpace(avURL) != "" {
			signed := s.SignMediaURLIfLocal(strings.TrimSpace(avURL))
			if signed != avURL {
				pm["avatar_url"] = signed
				changed = true
			}
		}
		if vFID, _ := pm["video_file_id"].(string); strings.TrimSpace(vFID) != "" {
			vFID = strings.TrimSpace(vFID)
			signedVid := s.SignMediaURLIfLocal("/api/v1/media/" + vFID)
			if curVid, _ := pm["avatar_video_url"].(string); curVid != signedVid {
				pm["avatar_video_url"] = signedVid
				changed = true
			}
			if curIsVid, _ := pm["is_video"].(bool); !curIsVid {
				pm["is_video"] = true
				changed = true
			}
			curAv, _ := pm["avatar_url"].(string)
			if strings.TrimSpace(curAv) == "" || s.isVideoAvatarOrigURL(ctx, curAv, vFID) {
				if vmf := lookupMF(vFID); vmf != nil && vmf.PosterURL != "" {
					pm["avatar_url"] = vmf.PosterURL
					changed = true
				}
			}
		}
	}

	hydrateMap := func(obj map[string]any) {
		fid, _ := obj["file_id"].(string)
		if strings.TrimSpace(fid) == "" {
			if rawURL, _ := obj["url"].(string); rawURL != "" {
				if extracted := extractMediaFileIDFromURLAPI(rawURL); extracted != "" {
					fid = extracted
					obj["file_id"] = fid
					changed = true
				}
			}
		}
		if strings.TrimSpace(fid) == "" {
			return
		}
		mf := lookupMF(fid)
		if mf == nil {
			return
		}
		if mf.URL != "" {
			obj["url"] = mf.URL
			changed = true
		}
		if mf.PreviewURL != "" {
			obj["preview_url"] = mf.PreviewURL
			if _, hasThumb := obj["thumb_url"]; hasThumb {
				obj["thumb_url"] = mf.PreviewURL
			}
			changed = true
		}
		if mf.DisplayURL != "" {
			obj["display_url"] = mf.DisplayURL
			changed = true
		}
		if mf.PosterURL != "" {
			obj["poster_url"] = mf.PosterURL
			changed = true
		}
		if mf.ThumbDataURI != "" {
			if cur, _ := obj["thumb_data_uri"].(string); cur == "" {
				obj["thumb_data_uri"] = mf.ThumbDataURI
				changed = true
			}
		}
	}

	if msg.MsgType != models.MsgTypeText || hasEditedMsgType {
		hydrateMap(pm)
		if items, ok := pm["items"].([]any); ok {
			for _, rawIt := range items {
				if itMap, ok := rawIt.(map[string]any); ok {
					hydrateMap(itMap)
				}
			}
		}
	}
	if changed {
		if raw, err := json.Marshal(pm); err == nil {
			msg.PayloadJSON = string(raw)
		}
	}
}

// backfillAuditMessagesReactions populates AuditMessage.Reactions in a single batched store query (P0-WEB-1).
func (s *Server) backfillAuditMessagesReactions(ctx context.Context, msgs []models.AuditMessage) {
	if s == nil || s.store == nil || len(msgs) == 0 {
		return
	}
	ids := make([]string, 0, len(msgs))
	for i := range msgs {
		if msgs[i].MessageID != "" {
			ids = append(ids, msgs[i].MessageID)
		}
	}
	if len(ids) == 0 {
		return
	}
	rxMap, err := s.store.GetReactionsForMessages(ctx, ids)
	if err != nil || len(rxMap) == 0 {
		return
	}
	for i := range msgs {
		if r := rxMap[msgs[i].MessageID]; len(r) > 0 {
			msgs[i].Reactions = r
		}
	}
}

// backfillAuditMessagePtrsReactions populates Reactions on a slice of *AuditMessage pointers in one batch.
func (s *Server) backfillAuditMessagePtrsReactions(ctx context.Context, ptrs []*models.AuditMessage) {
	if s == nil || s.store == nil || len(ptrs) == 0 {
		return
	}
	ids := make([]string, 0, len(ptrs))
	for _, m := range ptrs {
		if m != nil && m.MessageID != "" {
			ids = append(ids, m.MessageID)
		}
	}
	if len(ids) == 0 {
		return
	}
	rxMap, err := s.store.GetReactionsForMessages(ctx, ids)
	if err != nil || len(rxMap) == 0 {
		return
	}
	for _, m := range ptrs {
		if m != nil {
			if r := rxMap[m.MessageID]; len(r) > 0 {
				m.Reactions = r
			}
		}
	}
}

// hydrateAuditMessageMedia hydrates media URLs, signs link_preview images, and backfills Reactions on a single message.
func (s *Server) hydrateAuditMessageMedia(ctx context.Context, msg *models.AuditMessage) {
	s.hydrateAuditMessageMediaOnly(ctx, msg)
	if msg != nil && msg.MessageID != "" && msg.Reactions == nil && s.store != nil {
		s.backfillAuditMessagePtrsReactions(ctx, []*models.AuditMessage{msg})
	}
}

func (s *Server) hydrateAuditMessagesMedia(ctx context.Context, msgs []models.AuditMessage) {
	for i := range msgs {
		s.hydrateAuditMessageMediaOnly(ctx, &msgs[i])
	}
	s.backfillAuditMessagesReactions(ctx, msgs)
}

// resolveEffectiveAutoDeleteTTL determines the active auto-delete TTL (seconds) for a chat,
// combining explicit per-message TTL, per-chat auto_delete_sec, and user default_history_ttl.
func (s *Server) resolveEffectiveAutoDeleteTTL(ctx context.Context, selfUID, targetChannelID string, channelType uint8, explicitTTL int) int {
	if channelType == models.ChannelTypePerson && (models.IsSystemUser(targetChannelID, "") || models.IsSystemUser(selfUID, "")) {
		return 0
	}
	if explicitTTL > 0 {
		return explicitTTL
	}
	if s == nil || s.store == nil || targetChannelID == "" {
		return 0
	}
	findPrefTTL := func(ownerUID, chID string, chType uint8) int {
		prefs, err := s.store.ListChannelPrefs(ctx, ownerUID)
		if err != nil {
			return 0
		}
		for _, p := range prefs {
			if p.ChannelID == chID && p.ChannelType == chType {
				if p.HistoryTTLSec > 0 {
					return p.HistoryTTLSec
				}
				if p.AutoDeleteTTLSec > 0 {
					return p.AutoDeleteTTLSec
				}
			}
		}
		return 0
	}
	if channelType == models.ChannelTypeGroup {
		if grp, err := s.store.GetGroup(ctx, targetChannelID); err == nil && grp != nil && grp.HistoryTTLSec > 0 {
			return grp.HistoryTTLSec
		}
		return 0
	}
	if ttl := findPrefTTL(selfUID, targetChannelID, channelType); ttl > 0 {
		return ttl
	}
	if channelType == models.ChannelTypePerson && targetChannelID != selfUID {
		if ttl := findPrefTTL(targetChannelID, selfUID, models.ChannelTypePerson); ttl > 0 {
			return ttl
		}
		if ttl, err := s.store.GetUserDefaultHistoryTTL(ctx, selfUID); err == nil && ttl > 0 {
			return ttl
		}
	}
	return 0
}

type apiBannedRights struct {
	ViewMessages    bool `json:"view_messages,omitempty"`
	SendMessages    bool `json:"send_messages,omitempty"`
	SendMedia       bool `json:"send_media,omitempty"`
	SendStickers    bool `json:"send_stickers,omitempty"`
	SendGifs        bool `json:"send_gifs,omitempty"`
	SendPolls       bool `json:"send_polls,omitempty"`
	EmbedLinks      bool `json:"embed_links,omitempty"`
	SendPhotos      bool `json:"send_photos,omitempty"`
	SendVideos      bool `json:"send_videos,omitempty"`
	SendRoundvideos bool `json:"send_roundvideos,omitempty"`
	SendAudios      bool `json:"send_audios,omitempty"`
	SendVoices      bool `json:"send_voices,omitempty"`
	SendDocs        bool `json:"send_docs,omitempty"`
	SendPlain       bool `json:"send_plain,omitempty"`
	UntilDate       int  `json:"until_date,omitempty"`
}

func decodeAPIBannedRights(raw string, isMuted bool, until *time.Time) (apiBannedRights, bool) {
	now := time.Now()
	if until != nil && !until.After(now) {
		return apiBannedRights{}, false
	}
	var br apiBannedRights
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &br)
	}
	if br.UntilDate > 0 && !time.Unix(int64(br.UntilDate), 0).After(now) {
		br = apiBannedRights{}
		if until == nil {
			isMuted = false
		}
	}
	if isMuted {
		br.SendMessages = true
	}
	hasAny := br.ViewMessages || br.SendMessages || br.SendMedia || br.SendStickers ||
		br.SendGifs || br.SendPolls || br.EmbedLinks || br.SendPhotos || br.SendVideos ||
		br.SendRoundvideos || br.SendAudios || br.SendVoices || br.SendDocs || br.SendPlain
	return br, hasAny
}

func checkBannedRightsForMsg(br apiBannedRights, msgType int, isGIF bool) (bool, string) {
	if br.SendMessages {
		return false, "您在该群组中已被禁止发言"
	}
	if isGIF {
		if br.SendGifs || br.SendStickers || br.SendMedia {
			return false, "该群组禁止发送动图 GIF"
		}
		return true, ""
	}
	switch msgType {
	case models.MsgTypeText:
		if br.SendPlain {
			return false, "该群组禁止发送文本消息"
		}
	case models.MsgTypeImage, models.MsgTypeAlbum:
		if br.SendPhotos || br.SendMedia {
			return false, "该群组禁止发送图片"
		}
	case models.MsgTypeVideoNote:
		if br.SendVideos || br.SendRoundvideos || br.SendMedia {
			return false, "该群组禁止发送视频"
		}
	case models.MsgTypeVoice:
		if br.SendVoices || br.SendAudios || br.SendMedia {
			return false, "该群组禁止发送语音消息"
		}
	case models.MsgTypeFile:
		if br.SendDocs || br.SendMedia {
			return false, "该群组禁止发送文件"
		}
	case models.MsgTypeSticker:
		if br.SendStickers || br.SendMedia {
			return false, "该群组禁止发送贴纸"
		}
	case models.MsgTypePoll:
		if br.SendPolls {
			return false, "该群组禁止发起投票"
		}
	}
	return true, ""
}

// checkGroupSendRestrictions enforces channel ownership, group mute, default/member banned rights,
// and slow mode while honoring group owner/admin and system admin bypass.
func (s *Server) checkGroupSendRestrictions(ctx context.Context, claims *Claims, g *models.Group, msgType int, isGIF bool, recordSlowMode bool) (int, string) {
	return s.checkGroupSendRestrictionsEx(ctx, claims, g, msgType, isGIF, recordSlowMode, false)
}

func (s *Server) checkGroupSendRestrictionsEx(ctx context.Context, claims *Claims, g *models.Group, msgType int, isGIF bool, recordSlowMode bool, allowChannelComment bool) (int, string) {
	if g == nil || claims == nil {
		return 0, ""
	}
	if models.IsAdminRole(claims.Role) {
		return 0, ""
	}
	if !s.store.IsGroupMember(ctx, g.GroupID, claims.UID) {
		return http.StatusForbidden, "您不是该群组成员"
	}
	isGroupMgr := g.IsActiveOwner(claims.UID) || s.store.IsGroupAdminOrOwner(ctx, g.GroupID, claims.UID)
	if isGroupMgr {
		return 0, ""
	}
	if !allowChannelComment && g.Kind == models.GroupKindChannel {
		return http.StatusForbidden, "仅频道管理员可发布频道帖"
	}
	if g.IsMutedAll {
		return http.StatusForbidden, "当前群组已开启全员禁言"
	}
	if s.store.IsGroupMemberMuted(ctx, g.GroupID, claims.UID) {
		return http.StatusForbidden, "您在该群组中已被禁言"
	}
	if defBR, ok := decodeAPIBannedRights(g.DefaultBannedRightsJSON, g.IsMutedAll, nil); ok {
		if allowed, reason := checkBannedRightsForMsg(defBR, msgType, isGIF); !allowed {
			return http.StatusForbidden, reason
		}
	}
	if info, err := s.store.GetGroupMemberInfo(ctx, g.GroupID, claims.UID); err == nil && info != nil {
		if mbr, ok := decodeAPIBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); ok {
			if allowed, reason := checkBannedRightsForMsg(mbr, msgType, isGIF); !allowed {
				return http.StatusForbidden, reason
			}
		}
	}
	if g.SlowModeSec > 0 && recordSlowMode {
		if ok, remain := s.CheckAndRecordSlowMode(g.GroupID, claims.UID, g.SlowModeSec); !ok {
			return http.StatusTooManyRequests, fmt.Sprintf("群组慢速模式开启中，请 %d 秒后再发送", remain)
		}
	}
	return 0, ""
}

// checkGroupStructuredMediaAndLinksAllowed enforces group SendMedia (for location/contact)
// and EmbedLinks (for link previews / URLs) for non-admin members.
func (s *Server) checkGroupStructuredMediaAndLinksAllowed(ctx context.Context, claims *Claims, g *models.Group, isLocationOrContact, hasLink bool) (int, string) {
	if g == nil || claims == nil || (!isLocationOrContact && !hasLink) {
		return 0, ""
	}
	if models.IsAdminRole(claims.Role) || g.IsActiveOwner(claims.UID) || s.store.IsGroupAdminOrOwner(ctx, g.GroupID, claims.UID) {
		return 0, ""
	}
	checkBR := func(br apiBannedRights) (int, string) {
		if isLocationOrContact && br.SendMedia {
			return http.StatusForbidden, "该群组禁止发送媒体消息"
		}
		if hasLink && br.EmbedLinks {
			return http.StatusForbidden, "该群组禁止发送链接预览"
		}
		return 0, ""
	}
	if defBR, ok := decodeAPIBannedRights(g.DefaultBannedRightsJSON, g.IsMutedAll, nil); ok {
		if code, msg := checkBR(defBR); code != 0 {
			return code, msg
		}
	}
	if info, err := s.store.GetGroupMemberInfo(ctx, g.GroupID, claims.UID); err == nil && info != nil {
		if mbr, ok := decodeAPIBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); ok {
			if code, msg := checkBR(mbr); code != 0 {
				return code, msg
			}
		}
	}
	return 0, ""
}

// resolveValidLinkedDiscussionGroup resolves the bidirectionally linked non-channel
// discussion group for a broadcast channel, returning nil for non-channels, unlinked,
// self-linked, same-kind, missing, or unidirectional pointers.
func (s *Server) resolveValidLinkedDiscussionGroup(ctx context.Context, grp *models.Group) *models.Group {
	if s == nil || s.store == nil || grp == nil || grp.Kind != models.GroupKindChannel {
		return nil
	}
	linkedID := strings.TrimSpace(grp.LinkedDiscussionGroupID)
	if linkedID == "" || linkedID == grp.GroupID {
		return nil
	}
	discGrp, err := s.store.GetGroup(ctx, linkedID)
	if err != nil || discGrp == nil || discGrp.Kind == models.GroupKindChannel {
		return nil
	}
	if strings.TrimSpace(discGrp.LinkedDiscussionGroupID) != grp.GroupID {
		return nil
	}
	return discGrp
}

// checkLinkedDiscussionGroupCommentRestrictions enforces a linked discussion group's
// ban, JoinToSend, mute, text banned-rights, and optional slow-mode rules for channel
// post comments without blocking legitimate non-member broadcast channel subscribers
// when JoinToSend is false.
func (s *Server) checkLinkedDiscussionGroupCommentRestrictions(ctx context.Context, claims *Claims, discGrp *models.Group, recordSlowMode bool) (int, string) {
	if discGrp == nil || claims == nil {
		return 0, ""
	}
	if models.IsAdminRole(claims.Role) {
		return 0, ""
	}
	if s.store.IsGroupBanned(ctx, discGrp.GroupID, claims.UID) {
		return http.StatusForbidden, "您已被该讨论群组封禁"
	}
	if discGrp.IsActiveOwner(claims.UID) || s.store.IsGroupAdminOrOwner(ctx, discGrp.GroupID, claims.UID) {
		return 0, ""
	}
	if discGrp.JoinToSend && !s.store.IsGroupMember(ctx, discGrp.GroupID, claims.UID) {
		return http.StatusForbidden, "仅讨论群组成员可发表评论"
	}
	if discGrp.IsMutedAll {
		return http.StatusForbidden, "当前讨论群组已开启全员禁言"
	}
	if s.store.IsGroupMemberMuted(ctx, discGrp.GroupID, claims.UID) {
		return http.StatusForbidden, "您在该讨论群组中已被禁言"
	}
	if defBR, ok := decodeAPIBannedRights(discGrp.DefaultBannedRightsJSON, discGrp.IsMutedAll, nil); ok {
		if allowed, reason := checkBannedRightsForMsg(defBR, models.MsgTypeText, false); !allowed {
			return http.StatusForbidden, reason
		}
	}
	if info, err := s.store.GetGroupMemberInfo(ctx, discGrp.GroupID, claims.UID); err == nil && info != nil {
		if mbr, ok := decodeAPIBannedRights(info.BannedRightsJSON, info.IsMuted, info.BannedUntil); ok {
			if allowed, reason := checkBannedRightsForMsg(mbr, models.MsgTypeText, false); !allowed {
				return http.StatusForbidden, reason
			}
		}
	}
	if discGrp.SlowModeSec > 0 && recordSlowMode {
		if ok, remain := s.CheckAndRecordSlowMode(discGrp.GroupID, claims.UID, discGrp.SlowModeSec); !ok {
			return http.StatusTooManyRequests, fmt.Sprintf("群组慢速模式开启中，请 %d 秒后再发送", remain)
		}
	}
	return 0, ""
}

const maxSlowModeTrackedEntries = 10000

func (s *Server) pruneSlowModeMapLocked(now time.Time) {
	if len(s.slowModeLastSent) < maxSlowModeTrackedEntries {
		return
	}
	cutoff := now.Add(-time.Hour)
	for k, ts := range s.slowModeLastSent {
		if ts.Before(cutoff) {
			delete(s.slowModeLastSent, k)
		}
	}
	for len(s.slowModeLastSent) >= maxSlowModeTrackedEntries {
		for k := range s.slowModeLastSent {
			delete(s.slowModeLastSent, k)
			break
		}
	}
}

// CheckAndRecordSlowMode atomically verifies and reserves a slow-mode slot shared by REST and MTProto.
func (s *Server) CheckAndRecordSlowMode(groupID, uid string, slowModeSec int) (bool, int) {
	if s == nil || slowModeSec <= 0 || groupID == "" || uid == "" {
		return true, 0
	}
	key := groupID + ":" + uid
	now := time.Now()
	limit := time.Duration(slowModeSec) * time.Second
	s.slowModeMu.Lock()
	defer s.slowModeMu.Unlock()
	if s.slowModeLastSent == nil {
		s.slowModeLastSent = make(map[string]time.Time)
	}
	if last, ok := s.slowModeLastSent[key]; ok {
		elapsed := now.Sub(last)
		if elapsed < limit {
			remain := int((limit - elapsed + time.Second - 1) / time.Second)
			if remain < 1 {
				remain = 1
			}
			return false, remain
		}
	}
	s.pruneSlowModeMapLocked(now)
	s.slowModeLastSent[key] = now
	return true, 0
}

// RecordSlowModeSend updates the shared slow-mode timestamp for (groupID, uid).
func (s *Server) RecordSlowModeSend(groupID, uid string) {
	if s == nil || groupID == "" || uid == "" {
		return
	}
	now := time.Now()
	s.slowModeMu.Lock()
	if s.slowModeLastSent == nil {
		s.slowModeLastSent = make(map[string]time.Time)
	}
	s.pruneSlowModeMapLocked(now)
	s.slowModeLastSent[groupID+":"+uid] = now
	s.slowModeMu.Unlock()
}
