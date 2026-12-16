package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

const (
	defaultAASAAppID         = "C67CF9S4VU.com.fadianbao.im"
	defaultAndroidPackage    = "com.fadianbao.im"
	defaultAndroidCertSHA256 = "64:DC:B2:7A:92:2F:24:AE:5D:CB:A9:AF:A1:28:06:EA:FF:1F:6A:92:A5:06:C1:BA:19:6A:FB:61:E4:E2:C8:70"
)

// SetMTProtoActiveSessionChecker registers a callback reporting whether uid currently has
// a live non-auxiliary MTProto session.
func (s *Server) SetMTProtoActiveSessionChecker(fn func(uid string) bool) {
	s.mtprotoActiveSessionFn = fn
}

// SetMTProtoActiveIOSChecker registers a callback reporting whether uid currently has
// a live foreground iOS MTProto session (used by APNs message push so Web/Desktop online
// sessions never suppress iOS lock-screen push notifications).
func (s *Server) SetMTProtoActiveIOSChecker(fn func(uid string) bool) {
	s.mtprotoActiveIOSFn = fn
}

// SetMTProtoIDResolvers registers MTProto numeric ID resolvers so REST APNs pushes emit
// exact matching from_id / channel_id / userId values.
func (s *Server) SetMTProtoIDResolvers(
	userIDFn func(ctx context.Context, uid string) int64,
	groupIDFn func(ctx context.Context, gid string) int64,
) {
	s.mtprotoUserIDFn = userIDFn
	s.mtprotoGroupIDFn = groupIDFn
}

func (s *Server) isUserOnlineForPush(uid string) bool {
	if strings.TrimSpace(uid) == "" {
		return false
	}
	if s.hub != nil && s.hub.IsOnline(uid) {
		return true
	}
	if s.mtprotoActiveSessionFn != nil {
		return s.mtprotoActiveSessionFn(uid)
	}
	if s.mtprotoUserOnlineFn != nil {
		return s.mtprotoUserOnlineFn(uid)
	}
	return false
}

// isIOSClientOnline reports whether an active foreground iOS client session should suppress iOS APNs.
// Per R18-D4, an online Web WS or Desktop/Android MTProto session NEVER suppresses iOS APNs.
func (s *Server) isIOSClientOnline(uid string) bool {
	if strings.TrimSpace(uid) == "" {
		return false
	}
	if s.mtprotoActiveIOSFn != nil {
		return s.mtprotoActiveIOSFn(uid)
	}
	if s.mtprotoActiveSessionFn != nil {
		return s.mtprotoActiveSessionFn(uid)
	}
	return false
}

func (s *Server) resolveTGUserID(ctx context.Context, uid string) int64 {
	if uid == "" {
		return 0
	}
	if models.IsSystemUser(uid, "") {
		return models.SystemServiceTGID
	}
	if s.mtprotoUserIDFn != nil {
		if id := s.mtprotoUserIDFn(ctx, uid); id > 0 {
			return id
		}
	}
	if s.store != nil {
		if u, err := s.store.GetUserByUID(ctx, uid); err == nil && u != nil {
			if id := models.ComputeUserFdbID(u); id > 0 {
				return id
			}
		}
	}
	return models.DeterministicUserTGIDFallback(uid)
}

func (s *Server) resolveTGGroupID(ctx context.Context, gid string) int64 {
	if gid == "" {
		return 0
	}
	if s.mtprotoGroupIDFn != nil {
		if id := s.mtprotoGroupIDFn(ctx, gid); id > 0 {
			return id
		}
	}
	return models.DeterministicGroupTGID(gid)
}

// broadcastContactChanged notifies Web clients and the MTProto updates bridge whenever
// a user adds, updates, or deletes a one-way contact via REST.
func (s *Server) broadcastContactChanged(ctx context.Context, actorUID, peerUID, action string) {
	if s == nil || s.hub == nil || actorUID == "" || peerUID == "" {
		return
	}
	isContact := s.store != nil && s.store.HasContact(ctx, actorUID, peerUID)
	isMutual := s.store != nil && s.store.IsMutualContact(ctx, actorUID, peerUID)
	remark := ""
	if s.store != nil && isContact {
		remark, _, _, _ = s.store.GetFriendship(ctx, actorUID, peerUID)
	}
	payload, _ := json.Marshal(map[string]any{
		"actor_uid":         actorUID,
		"peer_uid":          peerUID,
		"action":            action,
		"is_contact":        isContact,
		"is_mutual_contact": isMutual,
		"remark":            remark,
		"origin":            "rest",
	})
	targets := []string{actorUID}
	if peerUID != actorUID {
		targets = append(targets, peerUID)
	}
	s.hub.PushToUIDs(targets, wshub.Event{
		Type:      "contact.updated",
		FromUID:   actorUID,
		TargetUID: peerUID,
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
}

// broadcastBlockChanged notifies actor's other Web and MTProto sessions when a user is blocked/unblocked via REST.
func (s *Server) broadcastBlockChanged(actorUID, targetUID string, blocked bool) {
	if s == nil || s.hub == nil || actorUID == "" || targetUID == "" {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"actor_uid":  actorUID,
		"target_uid": targetUID,
		"blocked":    blocked,
		"origin":     "rest",
	})
	s.hub.PushToUIDs([]string{actorUID}, wshub.Event{
		Type:      "block.updated",
		FromUID:   actorUID,
		TargetUID: targetUID,
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
}

// handleResolveUsername serves GET /api/v1/users/resolve/{username}: exact username lookup
// (never matches phone numbers, unaffected by allow_global_search).
func (s *Server) handleResolveUsername(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	isAdmin := claims != nil && models.IsAdminRole(claims.Role)
	uname := models.NormalizeSearchQuery(chi.URLParam(r, "username"))
	if !models.IsValidUsername(uname) {
		writeErr(w, http.StatusBadRequest, "无效的用户名格式")
		return
	}
	u, err := s.store.GetUserByUsername(r.Context(), uname)
	if err != nil || u == nil || models.IsSystemUser(u.UID, u.Role) || u.Status != "active" || u.IsFrozen() {
		writeErr(w, http.StatusNotFound, "未找到该用户名对应的用户")
		return
	}
	if !isAdmin && u.UID != claims.UID && s.store.IsBlocked(r.Context(), u.UID, claims.UID) {
		writeErr(w, http.StatusForbidden, "无法查看该用户")
		return
	}
	allowAddContact := isAdmin || s.checkFeature(r.Context(), claims, "allow_add_contact")
	if !allowAddContact && u.UID != claims.UID && !s.store.HasContact(r.Context(), claims.UID, u.UID) {
		writeErr(w, http.StatusForbidden, "管理员已关闭陌生人搜索与添加功能")
		return
	}
	viewer := s.viewerUser(r.Context(), claims)
	s.sanitizeUserForViewer(r.Context(), viewer, u)
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// handleExportContactToken serves POST /api/v1/contacts/token (15-minute HMAC QR add-contact token).
func (s *Server) handleExportContactToken(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	secret, err := models.ResolveContactTokenSecret(s.cfg.AccessHashSecret, s.cfg.JWTSecret)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "联系人二维码密钥未配置")
		return
	}
	exp := time.Now().UTC().Add(15 * time.Minute).Unix()
	tok, err := models.SignContactToken(secret, claims.UID, exp)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成联系人二维码失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token":   tok,
		"url":     "https://aiwl2027.com/contact/" + tok,
		"expires": exp,
	})
}

// handleImportContactToken serves POST /api/v1/contacts/token/import.
func (s *Server) handleImportContactToken(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	isAdmin := claims != nil && models.IsAdminRole(claims.Role)
	var req struct {
		Token string `json:"token"`
		URL   string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	raw := strings.TrimSpace(req.Token)
	if raw == "" {
		raw = strings.TrimSpace(req.URL)
	}
	if raw == "" {
		writeErr(w, http.StatusBadRequest, "token is required")
		return
	}
	secret, err := models.ResolveContactTokenSecret(s.cfg.AccessHashSecret, s.cfg.JWTSecret)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "联系人二维码密钥未配置")
		return
	}
	targetUID, ok := models.VerifyContactToken(secret, raw)
	if !ok || targetUID == "" {
		writeErr(w, http.StatusBadRequest, "联系人二维码无效或已过期")
		return
	}
	targetUser, err := s.store.GetUserByUID(r.Context(), targetUID)
	if err != nil || targetUser == nil || models.IsSystemUser(targetUser.UID, targetUser.Role) || targetUser.Status != "active" || targetUser.IsFrozen() {
		writeErr(w, http.StatusNotFound, "目标用户不存在或不可用")
		return
	}
	if targetUser.UID != claims.UID && !isAdmin && s.store.IsBlocked(r.Context(), targetUser.UID, claims.UID) {
		writeErr(w, http.StatusForbidden, "对方已将您拉黑")
		return
	}
	allowAdd := isAdmin || s.checkFeature(r.Context(), claims, "allow_add_contact")
	if targetUser.UID != claims.UID && !allowAdd && !s.store.HasContact(r.Context(), claims.UID, targetUser.UID) {
		writeErr(w, http.StatusForbidden, "管理员已关闭添加联系人功能")
		return
	}
	viewer := s.viewerUser(r.Context(), claims)
	s.sanitizeUserForViewer(r.Context(), viewer, targetUser)
	writeJSON(w, http.StatusOK, map[string]any{"user": targetUser})
}

func parseCSVTrimmed(raw, fallback string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if len(out) == 0 && fallback != "" {
		out = append(out, fallback)
	}
	return out
}

// handleAppleAppSiteAssociation serves GET/HEAD /.well-known/apple-app-site-association directly with HTTP 200.
func (s *Server) handleAppleAppSiteAssociation(w http.ResponseWriter, r *http.Request) {
	appIDs := parseCSVTrimmed(s.cfg.AASAAppIDs, defaultAASAAppID)
	paths := []string{"/u/*", "/join/*", "/joinchat/*", "/contact/*", "/c/*", "/+*"}
	components := make([]map[string]string, 0, len(paths))
	for _, p := range paths {
		components = append(components, map[string]string{"/": p})
	}
	body := map[string]any{
		"applinks": map[string]any{
			"apps": []string{},
			"details": []map[string]any{
				{
					"appIDs":     appIDs,
					"paths":      paths,
					"components": components,
				},
			},
		},
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

// handleAndroidAssetLinks serves GET/HEAD /.well-known/assetlinks.json directly with HTTP 200.
func (s *Server) handleAndroidAssetLinks(w http.ResponseWriter, r *http.Request) {
	rawFPs := parseCSVTrimmed(s.cfg.AndroidCertSHA256, defaultAndroidCertSHA256)
	fps := make([]string, 0, len(rawFPs))
	for _, fp := range rawFPs {
		fps = append(fps, strings.ToUpper(fp))
	}
	body := []map[string]any{
		{
			"relation": []string{"delegate_permission/common.handle_all_urls"},
			"target": map[string]any{
				"namespace":                "android_app",
				"package_name":             defaultAndroidPackage,
				"sha256_cert_fingerprints": fps,
			},
		},
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}
