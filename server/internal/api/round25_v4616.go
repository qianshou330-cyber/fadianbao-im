package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"fadianbao/server/internal/models"
)

const (
	miniAppProxySessionTTL     = 12 * time.Hour
	miniAppProxyTicketTTL      = 30 * time.Second
	miniAppProxyTicketMaxCache = 4096
	maxActiveBroadcastsPerUser = 3
	ossDeadQuarantineTTL       = 24 * time.Hour
	ossDeadQuarantineMax       = 4096
)

// SetAllowLocalProxyTargetsForTest toggles loopback/private proxy targets for automated tests.
// Production code leaves this false (fail-closed SSRF protection).
func (s *Server) SetAllowLocalProxyTargetsForTest(allow bool) {
	if s == nil {
		return
	}
	s.allowLocalProxyTargetsForTest.Store(allow)
}

// Shutdown cancels background broadcast/lifecycle work owned by Server.
func (s *Server) Shutdown() {
	if s == nil {
		return
	}
	if s.lifecycleCancel != nil {
		s.lifecycleCancel()
	}
}

func (s *Server) lifecycleContext() context.Context {
	if s != nil && s.lifecycleCtx != nil {
		return s.lifecycleCtx
	}
	return context.Background()
}

// validateAdminExternalURL enforces http(s) scheme and SSRF host/IP blocking when saving
// external integration URLs (TranslateAPIURL, SMSGatewayURL, SMSStatusURL, SMSCallURL) (R25-SRV-03).
func (s *Server) validateAdminExternalURL(rawURL, label string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 2048 {
		return "", fmt.Errorf("%s 地址过长", label)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%s 包含非法控制字符", label)
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("无效的 %s", label)
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%s 仅支持 http:// 或 https:// 协议", label)
	}
	if !s.allowLocalProxyTargetsForTest.Load() && isSSRFBlockedHostname(parsed.Hostname()) {
		return "", fmt.Errorf("%s 禁止指向内网、回环或受限地址", label)
	}
	return trimmed, nil
}

// isMessageHiddenForViewer checks expiry, per-user local hide, clear watermark, and group pre_history_hidden
// (denying non-members, exempting system admins, group owner, group admins, and message sender) (R25-SRV-06).
func (s *Server) isMessageHiddenForViewer(ctx context.Context, claims *Claims, msg *models.AuditMessage) bool {
	if s == nil || s.store == nil || claims == nil || msg == nil {
		return false
	}
	if msg.ExpiresAt != nil && !msg.ExpiresAt.IsZero() && !msg.ExpiresAt.After(time.Now().UTC()) {
		return true
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	if hidden, err := s.store.ListHiddenMessageIDs(ctx, claims.UID, msg.ChannelID); err == nil {
		if _, ok := hidden[msg.MessageID]; ok {
			return true
		}
	}
	if cw, err := s.store.GetUserChannelClearWatermark(ctx, claims.UID, msg.ChannelID); err == nil && cw != nil && !cw.IsZero() && !msg.CreatedAt.After(*cw) {
		if isSysAdmin || !models.IsScreenshotTakenServiceMessage(msg) {
			return true
		}
	}
	if msg.ChannelType == models.ChannelTypeGroup && !isSysAdmin && msg.FromUID != claims.UID {
		grp, err := s.store.GetGroup(ctx, msg.ChannelID)
		if err == nil && grp != nil && grp.PreHistoryHidden && !grp.IsActiveOwner(claims.UID) {
			mi, mErr := s.store.GetGroupMemberInfo(ctx, msg.ChannelID, claims.UID)
			if mErr != nil || mi == nil {
				// Non-member MUST NOT view or forward pre_history_hidden group messages!
				return true
			}
			if mi.Role != "owner" && mi.Role != "admin" {
				if !mi.JoinedAt.IsZero() && msg.CreatedAt.Before(mi.JoinedAt) {
					return true
				}
			}
		}
	}
	return false
}

// requireConfirmedActiveSession enforces fail-closed confirmed-session validation on sensitive endpoints (R25-SRV-09).
// Empty SessionIDs (legacy sessionless JWTs), missing DB sessions, revoked sessions, and unconfirmed sessions are ALL rejected.
func (s *Server) requireConfirmedActiveSession(ctx context.Context, claims *Claims, errMsg string) (*models.UserSession, int, string) {
	if claims == nil || claims.UID == "" {
		return nil, http.StatusUnauthorized, "unauthorized"
	}
	if strings.TrimSpace(claims.SessionID) == "" {
		return nil, http.StatusForbidden, "当前登录令牌缺少会话绑定，请重新登录后再执行此敏感操作"
	}
	sess, err := s.store.GetSessionByID(ctx, claims.SessionID)
	if err != nil || sess == nil || sess.UID != claims.UID || sess.RevokedAt != nil {
		return nil, http.StatusForbidden, "当前会话状态无效或已失效，请重新登录"
	}
	if sess.Unconfirmed {
		if errMsg == "" {
			errMsg = "未确认的新设备无权执行此操作，请先在已确认的旧设备上确认"
		}
		return nil, http.StatusForbidden, errMsg
	}
	return sess, 0, ""
}

// canCallTargetByPrivacy evaluates callee's PrivacyKeyPhoneCall rule (R25-SRV-21).
func (s *Server) canCallTargetByPrivacy(ctx context.Context, callerUID, callerRole string, target *models.User) bool {
	if s == nil || s.store == nil || target == nil || callerUID == "" || callerUID == target.UID {
		return true
	}
	if models.IsAdminRole(callerRole) {
		return true
	}
	rules := s.loadUserPrivacyRules(ctx, target.UID)
	var rulePtr *models.PrivacyRule
	if r, ok := rules[models.PrivacyKeyPhoneCall]; ok {
		cp := r
		rulePtr = &cp
	} else if r, ok := rules["phoneCall"]; ok {
		cp := r
		rulePtr = &cp
	}
	if rulePtr == nil {
		return true
	}
	isContact := s.store.HasContact(ctx, target.UID, callerUID)
	return evalAPIPrivacyRule(&models.User{UID: callerUID, Role: callerRole}, target, isContact, rulePtr)
}

// ==================== Broadcast Concurrency & Active-Task Guards (R25-SRV-20) ====================

func (s *Server) tryAcquireBroadcastRun(uid, taskID string) (int, string) {
	s.broadcastRunMu.Lock()
	defer s.broadcastRunMu.Unlock()
	if s.broadcastActiveTasks == nil {
		s.broadcastActiveTasks = make(map[string]struct{})
	}
	if s.broadcastActiveByUser == nil {
		s.broadcastActiveByUser = make(map[string]int)
	}
	if _, running := s.broadcastActiveTasks[taskID]; running {
		return http.StatusConflict, "该群发任务正在执行中，请勿重复重试"
	}
	if s.broadcastActiveByUser[uid] >= maxActiveBroadcastsPerUser {
		return http.StatusTooManyRequests, fmt.Sprintf("同时进行中的群发任务已达上限（最多 %d 个），请等待完成后再试", maxActiveBroadcastsPerUser)
	}
	s.broadcastActiveTasks[taskID] = struct{}{}
	s.broadcastActiveByUser[uid]++
	return 0, ""
}

func (s *Server) releaseBroadcastRun(uid, taskID string) {
	s.broadcastRunMu.Lock()
	defer s.broadcastRunMu.Unlock()
	if _, ok := s.broadcastActiveTasks[taskID]; ok {
		delete(s.broadcastActiveTasks, taskID)
		if s.broadcastActiveByUser[uid] > 1 {
			s.broadcastActiveByUser[uid]--
		} else {
			delete(s.broadcastActiveByUser, uid)
		}
	}
}

// ==================== OSS Retry Dead-Row Quarantine (R25-SRV-15) ====================

func (s *Server) isOSSDeadQuarantined(fileID string, now time.Time) bool {
	if s == nil || fileID == "" {
		return false
	}
	s.ossDeadMu.Lock()
	defer s.ossDeadMu.Unlock()
	exp, ok := s.ossDeadQuarantine[fileID]
	if !ok {
		return false
	}
	if now.After(exp) {
		delete(s.ossDeadQuarantine, fileID)
		return false
	}
	return true
}

func (s *Server) markOSSDeadQuarantined(fileID string, now time.Time) {
	if s == nil || fileID == "" {
		return
	}
	s.ossDeadMu.Lock()
	defer s.ossDeadMu.Unlock()
	if s.ossDeadQuarantine == nil {
		s.ossDeadQuarantine = make(map[string]time.Time, 64)
	}
	if len(s.ossDeadQuarantine) >= ossDeadQuarantineMax {
		for k, exp := range s.ossDeadQuarantine {
			if now.After(exp) {
				delete(s.ossDeadQuarantine, k)
			}
		}
		if len(s.ossDeadQuarantine) >= ossDeadQuarantineMax {
			s.ossDeadQuarantine = make(map[string]time.Time, 64)
		}
	}
	s.ossDeadQuarantine[fileID] = now.Add(ossDeadQuarantineTTL)
}

// ==================== App-Scoped Mini-App Proxy Session & Single-Use Ticket (R25-WEB-05) ====================

type miniAppScopedTokenClaims struct {
	Purpose   string `json:"purpose"`
	AppID     int64  `json:"app_id"`
	UID       string `json:"uid"`
	SessionID string `json:"sid,omitempty"`
	Role      string `json:"role,omitempty"`
	JTI       string `json:"jti,omitempty"`
	Iat       int64  `json:"iat"`
	Exp       int64  `json:"exp"`
}

func (s *Server) miniAppProxySessionSigningKey() []byte {
	return []byte("fdb-miniapp-proxy-session-v1:" + s.cfg.JWTSecret)
}

func (s *Server) miniAppProxyTicketSigningKey() []byte {
	return []byte("fdb-miniapp-proxy-ticket-v1:" + s.cfg.JWTSecret)
}

func signMiniAppHMACToken(key []byte, typ string, claims miniAppScopedTokenClaims) (string, error) {
	hdrJSON := `{"alg":"HS256","typ":"` + typ + `"}`
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON)) + "." + base64.RawURLEncoding.EncodeToString(payloadJSON)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig, nil
}

func verifyMiniAppHMACToken(key []byte, rawToken, expectedPurpose string, expectedAppID int64) (*miniAppScopedTokenClaims, error) {
	parts := strings.Split(strings.TrimSpace(rawToken), ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed mini-app token")
	}
	signingInput := parts[0] + "." + parts[1]
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(gotSig) == 0 {
		return nil, errors.New("invalid mini-app token signature encoding")
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(signingInput))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return nil, errors.New("invalid mini-app token signature")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid mini-app token payload")
	}
	var c miniAppScopedTokenClaims
	if err := json.Unmarshal(payloadBytes, &c); err != nil {
		return nil, err
	}
	if c.Purpose != expectedPurpose || c.UID == "" || c.AppID <= 0 {
		return nil, errors.New("invalid mini-app token scope")
	}
	if expectedAppID > 0 && c.AppID != expectedAppID {
		return nil, errors.New("mini-app token app mismatch")
	}
	if time.Now().UTC().Unix() >= c.Exp {
		return nil, errors.New("mini-app token expired")
	}
	return &c, nil
}

func (s *Server) signMiniAppProxySessionCookie(appID int64, claims *Claims) (string, error) {
	now := time.Now().UTC()
	return signMiniAppHMACToken(s.miniAppProxySessionSigningKey(), "FDB-MA-SESS", miniAppScopedTokenClaims{
		Purpose:   "miniapp_session",
		AppID:     appID,
		UID:       claims.UID,
		SessionID: claims.SessionID,
		Role:      claims.Role,
		Iat:       now.Unix(),
		Exp:       now.Add(miniAppProxySessionTTL).Unix(),
	})
}

func (s *Server) signMiniAppProxyTicket(appID int64, claims *Claims) (string, error) {
	now := time.Now().UTC()
	return signMiniAppHMACToken(s.miniAppProxyTicketSigningKey(), "FDB-MA-TKT", miniAppScopedTokenClaims{
		Purpose:   "miniapp_proxy_ticket",
		AppID:     appID,
		UID:       claims.UID,
		SessionID: claims.SessionID,
		Role:      claims.Role,
		JTI:       randomHex(16),
		Iat:       now.Unix(),
		Exp:       now.Add(miniAppProxyTicketTTL).Unix(),
	})
}

func (s *Server) verifyLiveClaims(ctx context.Context, uid, sessionID string) (*Claims, bool) {
	if s == nil || s.store == nil || uid == "" {
		return nil, false
	}
	if sessionID != "" {
		revoked, revErr := s.store.IsSessionRevoked(ctx, sessionID)
		if revErr != nil || revoked {
			return nil, false
		}
	}
	u, err := s.store.GetUserByUID(ctx, uid)
	if err != nil || u == nil || u.Status != "active" || u.IsFrozen() {
		return nil, false
	}
	return &Claims{
		UID:       u.UID,
		Username:  u.Username,
		Role:      u.Role,
		SessionID: sessionID,
	}, true
}

func (s *Server) parseMiniAppAuthCookie(ctx context.Context, rawCookie string, expectedAppID int64) (*Claims, bool) {
	rawCookie = strings.TrimSpace(rawCookie)
	if rawCookie == "" {
		return nil, false
	}
	// Preferred: app-scoped signed cookie (_fdb_ma_auth minted by /proxy-session or ticket redemption).
	if sc, err := verifyMiniAppHMACToken(s.miniAppProxySessionSigningKey(), rawCookie, "miniapp_session", expectedAppID); err == nil && sc != nil {
		return s.verifyLiveClaims(ctx, sc.UID, sc.SessionID)
	}
	// Backward compatibility for existing legacy _fdb_ma_auth cookies minted before v4.6.16.
	return s.parseRawJWTClaims(ctx, rawCookie)
}

func (s *Server) redeemMiniAppProxyTicket(ctx context.Context, rawTicket string, expectedAppID int64) (*Claims, bool) {
	tc, err := verifyMiniAppHMACToken(s.miniAppProxyTicketSigningKey(), rawTicket, "miniapp_proxy_ticket", expectedAppID)
	if err != nil || tc == nil || tc.JTI == "" {
		return nil, false
	}
	now := time.Now().UTC()
	s.miniAppProxyTicketMu.Lock()
	if s.miniAppProxyTicketUsed == nil {
		s.miniAppProxyTicketUsed = make(map[string]time.Time, 64)
	}
	if _, used := s.miniAppProxyTicketUsed[tc.JTI]; used {
		s.miniAppProxyTicketMu.Unlock()
		return nil, false
	}
	if len(s.miniAppProxyTicketUsed) >= miniAppProxyTicketMaxCache {
		for k, exp := range s.miniAppProxyTicketUsed {
			if now.After(exp) {
				delete(s.miniAppProxyTicketUsed, k)
			}
		}
		if len(s.miniAppProxyTicketUsed) >= miniAppProxyTicketMaxCache {
			s.miniAppProxyTicketUsed = make(map[string]time.Time, 64)
		}
	}
	s.miniAppProxyTicketUsed[tc.JTI] = time.Unix(tc.Exp, 0).UTC().Add(5 * time.Second)
	s.miniAppProxyTicketMu.Unlock()

	return s.verifyLiveClaims(ctx, tc.UID, tc.SessionID)
}

func (s *Server) setMiniAppScopedSessionCookie(w http.ResponseWriter, r *http.Request, appID int64, claims *Claims) error {
	val, err := s.signMiniAppProxySessionCookie(appID, claims)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     miniAppAuthCookieName,
		Value:    val,
		Path:     fmt.Sprintf("/api/v1/mini-apps/%d/", appID),
		HttpOnly: true,
		Secure:   isRequestHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(miniAppProxySessionTTL.Seconds()),
	})
	return nil
}

// handleCreateMiniAppProxySession serves POST /api/v1/mini-apps/{id}/proxy-session (R25-WEB-05).
// Sets an app-scoped HttpOnly _fdb_ma_auth cookie AND returns a 30s single-use app-bound ticket
// so clients NEVER pass the long-lived main Bearer JWT in iframe URLs.
func (s *Server) handleCreateMiniAppProxySession(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil || claims.UID == "" {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !s.requireFeature(w, r, "allow_mini_apps") {
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "id")), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid mini app id")
		return
	}
	app, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || app == nil || !app.Enabled {
		writeErr(w, http.StatusNotFound, "小程序不存在或已禁用")
		return
	}
	if strings.EqualFold(app.Visibility, "admin_only") && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅管理员可访问该小程序")
		return
	}
	if err := s.setMiniAppScopedSessionCookie(w, r, app.ID, claims); err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to mint mini-app session")
		return
	}
	ticket, err := s.signMiniAppProxyTicket(app.ID, claims)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to mint mini-app ticket")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"ticket":     ticket,
		"expires_in": int(miniAppProxyTicketTTL.Seconds()),
	})
}
