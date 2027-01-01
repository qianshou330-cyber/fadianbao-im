package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"fadianbao/server/internal/models"

	"github.com/go-chi/chi/v5"
)

// redactedSettings returns a shallow copy of SystemSettings with all server-only
// secrets (TranslateAPIKey and SMS gateway credentials) stripped before sending to non-admin clients.
func redactedSettings(s models.SystemSettings) models.SystemSettings {
	out := s
	out.TranslateAPIKey = ""
	out.AIAPIKey = ""
	out.AIAPIKeyConfigured = false
	out.AIAPIURL = ""
	out.AIModel = ""
	out.SMSGatewayURL = ""
	out.SMSStatusURL = ""
	out.SMSCallURL = ""
	out.SMSUserID = ""
	out.SMSAccount = ""
	out.SMSPassword = ""
	out.SMSPasswordConfigured = false
	out.SMSTemplate = ""
	out.SMSExtNo = ""
	out.OSSUploadEndpoint = ""
	effDirect := models.EffectiveDirectOSSUploadEnabled(s)
	out.DirectOSSUploadEnabled = &effDirect
	effAIFallback := models.EffectiveAIFallbackToTranslate(s)
	out.AIFallbackToTranslate = &effAIFallback
	out.AIDailyLimit = models.EffectiveAIDailyLimit(s)
	out.AIRPMLimit = models.EffectiveAIRPMLimit(s)
	return out
}

func maskSecretKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "***"
	}
	return s[:3] + "***" + s[len(s)-4:]
}

// adminViewSettings prepares SystemSettings for the Admin Console, exposing non-secret
// SMS fields (with env fallback visibility) while keeping SMSPassword write-only
// and masking TranslateAPIKey and AIAPIKey.
func (s *Server) adminViewSettings(cur models.SystemSettings) models.SystemSettings {
	out := cur
	out.TranslateAPIKey = maskSecretKey(cur.TranslateAPIKey)
	out.AIAPIKeyConfigured = strings.TrimSpace(cur.AIAPIKey) != ""
	out.AIAPIKey = maskSecretKey(cur.AIAPIKey)
	effAIFallback := models.EffectiveAIFallbackToTranslate(cur)
	out.AIFallbackToTranslate = &effAIFallback
	out.AIDailyLimit = models.EffectiveAIDailyLimit(cur)
	out.AIRPMLimit = models.EffectiveAIRPMLimit(cur)
	resolved := resolveSMSConfig(cur, s.cfg)
	out.SMSEnabled = resolved.Enabled
	out.SMSGatewayURL = resolved.GatewayURL
	out.SMSStatusURL = resolved.StatusURL
	out.SMSCallURL = resolved.CallURL
	out.SMSUserID = resolved.UserID
	out.SMSAccount = resolved.Account
	out.SMSTemplate = resolved.Template
	out.SMSExtNo = resolved.ExtNo
	out.SMSPasswordConfigured = resolved.Password != ""
	out.SMSPassword = ""
	effDirect := models.EffectiveDirectOSSUploadEnabled(cur)
	out.DirectOSSUploadEnabled = &effDirect
	out.OSSUploadEndpoint = strings.TrimSpace(cur.OSSUploadEndpoint)
	return out
}

// SetMTProtoOnlineCounter registers a callback returning unique authenticated MTProto online users
// so /api/v1/health and the Admin Console dashboard reflect both WebSocket and Native MTProto users.
func (s *Server) SetMTProtoOnlineCounter(fn func() int) {
	s.mtprotoOnlineFn = fn
}

func (s *Server) totalOnlineStats() (int, int) {
	wsUsers, wsSessions := s.hub.OnlineStats()
	mtUsers := 0
	if s.mtprotoOnlineFn != nil {
		mtUsers = s.mtprotoOnlineFn()
	}
	return wsUsers + mtUsers, wsSessions + mtUsers
}

// claimsForUID builds a Claims object from the live DB user record (used inside WebSocket frame handlers
// where HTTP middleware context is not present, so AdminBypassFlags works accurately).
func (s *Server) claimsForUID(ctx context.Context, uid string) *Claims {
	if uid == "" {
		return nil
	}
	if u, err := s.store.GetUserByUID(ctx, uid); err == nil && u != nil {
		return &Claims{
			UID:      u.UID,
			Username: u.Username,
			Role:     u.Role,
		}
	}
	return &Claims{UID: uid, Role: models.RoleMember}
}

// canAccessChannel checks whether claims is authorized to access targetChannelID of channelType.
// targetChannelID may be either a raw peer UID / groupID OR a canonical DM audit key "p:<u1>:<u2>".
func (s *Server) canAccessChannel(ctx context.Context, claims *Claims, targetChannelID string, channelType uint8) bool {
	if claims == nil || strings.TrimSpace(targetChannelID) == "" {
		return false
	}
	if models.IsAdminRole(claims.Role) {
		return true
	}
	if channelType == models.ChannelTypeGroup {
		return s.store.IsGroupMember(ctx, targetChannelID, claims.UID)
	}
	// Person / DM channel: MUST use canonical "p:<u1>:<u2>" key to prove participation.
	// Bare peer UIDs without "p:" prefix cannot verify membership and are denied by default.
	if strings.HasPrefix(targetChannelID, "p:") {
		parts := strings.Split(targetChannelID, ":")
		if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
			return parts[1] == claims.UID || parts[2] == claims.UID
		}
		return false
	}
	return false
}

func (s *Server) requireGroupMember(w http.ResponseWriter, r *http.Request, groupID string) bool {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if models.IsAdminRole(claims.Role) || s.store.IsGroupMember(r.Context(), groupID, claims.UID) {
		return true
	}
	writeErr(w, http.StatusForbidden, "仅群成员可访问此群组")
	return false
}

func (s *Server) requireGroupManager(w http.ResponseWriter, r *http.Request, groupID string) bool {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if models.IsAdminRole(claims.Role) || s.store.IsGroupAdminOrOwner(r.Context(), groupID, claims.UID) {
		return true
	}
	writeErr(w, http.StatusForbidden, "仅群主或管理员可执行此操作")
	return false
}

func (s *Server) requireMessageAccess(w http.ResponseWriter, r *http.Request, messageID string) (*models.AuditMessage, bool) {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	msg, err := s.store.GetMessageByID(r.Context(), messageID)
	if err != nil || msg == nil {
		writeErr(w, http.StatusNotFound, "消息不存在")
		return nil, false
	}
	if !s.canAccessChannel(r.Context(), claims, msg.ChannelID, msg.ChannelType) ||
		(!models.IsAdminRole(claims.Role) && msg.ChannelType == models.ChannelTypeGroup && s.store.IsGroupBanned(r.Context(), msg.ChannelID, claims.UID)) ||
		s.isMessageHiddenForViewer(r.Context(), claims, msg) {
		writeErr(w, http.StatusForbidden, "无权访问此消息")
		return nil, false
	}
	return msg, true
}

func (s *Server) requireGroupPinRights(w http.ResponseWriter, r *http.Request, groupID string) bool {
	if !s.requireGroupMember(w, r, groupID) {
		return false
	}
	claims := getClaims(r.Context())
	if models.IsAdminRole(claims.Role) {
		return true
	}
	g, err := s.store.GetGroup(r.Context(), groupID)
	if err != nil || g == nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return false
	}
	if g.IsActiveOwner(claims.UID) {
		return true
	}
	isMgr := s.store.IsGroupAdminOrOwner(r.Context(), groupID, claims.UID)
	memberInfo, _ := s.store.GetGroupMemberInfo(r.Context(), groupID, claims.UID)
	if isMgr {
		if memberInfo != nil && len(memberInfo.AdminRights) > 0 && !memberInfo.AdminRights["pin_messages"] {
			writeErr(w, http.StatusForbidden, "您没有该群组的置顶消息权限")
			return false
		}
		return true
	}
	if memberInfo != nil {
		if memberInfo.IsMuted || g.IsMutedAll {
			writeErr(w, http.StatusForbidden, "您已被禁言，无法管理置顶消息")
			return false
		}
		if memberInfo.AdminRights["pin_messages"] {
			return true
		}
	}
	writeErr(w, http.StatusForbidden, "仅群主或拥有置顶权限的管理员可管理置顶消息")
	return false
}

// validateCallPeerAccess enforces uniform account status, system user, blocklist, interaction,
// and callee PrivacyKeyPhoneCall checks before initiating or relaying a 1v1 call offer/invite (R25-SRV-21).
func (s *Server) validateCallPeerAccess(ctx context.Context, claims *Claims, targetUID string) (int, string) {
	if claims == nil || claims.UID == "" {
		return http.StatusUnauthorized, "unauthorized"
	}
	targetUID = strings.TrimSpace(targetUID)
	if targetUID == "" || targetUID == claims.UID {
		return http.StatusBadRequest, "invalid target_uid"
	}
	target, err := s.store.GetUserByUID(ctx, targetUID)
	if err != nil || target == nil {
		return http.StatusNotFound, "对方用户不存在"
	}
	if target.Status != "" && target.Status != "active" {
		return http.StatusForbidden, "对方账号不可用"
	}
	if models.IsSystemUser(target.UID, target.Role) {
		return http.StatusForbidden, "系统账号不支持语音或视频通话"
	}
	if s.store.IsBlocked(ctx, targetUID, claims.UID) || s.store.IsBlocked(ctx, claims.UID, targetUID) {
		return http.StatusForbidden, "双方存在拉黑关系，无法发起通话"
	}
	if !s.canInteractWithUser(ctx, claims, targetUID) {
		return http.StatusForbidden, "当前暂不支持向非好友发起通话"
	}
	if !s.canCallTargetByPrivacy(ctx, claims.UID, claims.Role, target) {
		return http.StatusForbidden, "对方已通过隐私设置限制接听语音或视频通话"
	}
	return 0, ""
}

// isDangerousInlineFile returns true for active document formats (by MIME type or file extension)
// that could execute scripts if rendered inline on the same origin as the Web Client or Admin Console.
func isDangerousInlineFile(mimeType, fileName string) bool {
	base := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch base {
	case "text/html",
		"application/xhtml+xml",
		"image/svg+xml",
		"application/javascript",
		"text/javascript",
		"application/ecmascript",
		"text/xml",
		"application/xml",
		"text/xsl",
		"application/x-shockwave-flash":
		return true
	}
	if strings.Contains(base, "svg") || strings.Contains(base, "html") || strings.Contains(base, "script") {
		return true
	}
	lowerName := strings.ToLower(strings.TrimSpace(fileName))
	for _, ext := range []string{".html", ".htm", ".xhtml", ".svg", ".svgz", ".xml", ".xsl", ".js", ".mjs", ".swf"} {
		if strings.HasSuffix(lowerName, ext) {
			return true
		}
	}
	return false
}

// parseOptionalMediaClaims validates a Bearer JWT (Header or ?token= query param) for /api/v1/media/{fileID}.
func (s *Server) parseOptionalMediaClaims(r *http.Request) (*Claims, bool) {
	raw := ""
	if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, "Bearer ") {
		raw = strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer "))
	}
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if raw == "" {
		return nil, false
	}
	claims, err := s.parseHS256Claims(raw)
	if err != nil {
		return nil, false
	}
	if claims.SessionID != "" {
		revoked, revErr := s.store.IsSessionRevoked(r.Context(), claims.SessionID)
		if revErr != nil || revoked {
			return nil, false
		}
	}
	u, err := s.store.GetUserByUID(r.Context(), claims.UID)
	if err != nil || u == nil || u.Status != "active" || u.IsFrozen() {
		return nil, false
	}
	claims.Role = u.Role
	return claims, true
}

// isBlockedIP returns true if ip is private, loopback, link-local, multicast, unspecified,
// CGNAT (100.64.0.0/10), "this network" (0.0.0.0/8), IETF protocol (192.0.0.0/24),
// benchmark (198.18.0.0/15), or reserved (240.0.0.0/4).
func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
		if ip[0] == 0 { // 0.0.0.0/8
			return true
		}
		if ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127 { // 100.64.0.0/10 CGNAT
			return true
		}
		if ip[0] == 192 && ip[1] == 0 && ip[2] == 0 { // 192.0.0.0/24
			return true
		}
		if ip[0] == 198 && (ip[1] == 18 || ip[1] == 19) { // 198.18.0.0/15
			return true
		}
		if ip[0] >= 240 { // 240.0.0.0/4 reserved / broadcast
			return true
		}
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()
}

// newSSRFSafeHTTPClient creates an HTTP client that verifies resolved IPs right before dialing
// (preventing DNS rebinding) and re-checks every HTTP redirect target (preventing 302 SSRF).
func newSSRFSafeHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip := net.ParseIP(host); ip != nil {
				if isBlockedIP(ip) {
					return nil, errors.New("blocked private ip")
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, errors.New("dns resolution failed")
			}
			for _, ipAddr := range ips {
				if isBlockedIP(ipAddr.IP) {
					return nil, errors.New("blocked private resolved ip")
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("invalid redirect scheme")
			}
			if isPrivateOrBlockedHost(req.URL.Hostname()) {
				return errors.New("redirect to private host blocked")
			}
			return nil
		},
	}
}

// newSSRFSafeHTTPClientNoRedirect creates an SSRF-safe HTTP client that strictly disables redirects
// (used by WebPush delivery to prevent redirect-based SSRF).
func newSSRFSafeHTTPClientNoRedirect(timeout time.Duration) *http.Client {
	c := newSSRFSafeHTTPClient(timeout)
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return c
}

// handleJoinPublicGroup allows an authenticated user to join a public group/channel by groupID
// (fixes Web Client joinChannel passing numeric group ID instead of invite_slug).
func (s *Server) handleJoinPublicGroup(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil || g == nil {
		writeErr(w, http.StatusNotFound, "群组或频道不存在")
		return
	}
	if s.store.IsGroupMember(r.Context(), gid, claims.UID) {
		writeJSON(w, http.StatusOK, map[string]any{"group": g, "joined": true})
		return
	}
	if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), gid, claims.UID) {
		writeErr(w, http.StatusForbidden, "您已被移出该群组，无法重新加入")
		return
	}
	if strings.TrimSpace(g.PublicUsername) == "" && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "私密群组或频道需要通过邀请链接加入")
		return
	}
	if g.JoinRequestRequired && !models.IsAdminRole(claims.Role) {
		req := &models.GroupJoinRequest{
			GroupID: gid,
			UserUID: claims.UID,
			Bio:     "通过公开群组申请加入",
			Status:  "pending",
		}
		_ = s.store.CreateGroupJoinRequest(r.Context(), req)
		writeJSON(w, http.StatusAccepted, map[string]any{"pending_approval": true, "group": g})
		return
	}
	if err := s.store.AddGroupMembers(r.Context(), gid, []string{claims.UID}); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.messenger != nil {
		_ = s.messenger.AddSubscribers(r.Context(), gid, models.ChannelTypeGroup, []string{claims.UID})
	}
	s.hub.JoinGroupOnline(claims.UID, gid)
	s.deliverGroupWelcomeMessages(r.Context(), gid, claims.UID)
	updated, _ := s.store.GetGroup(r.Context(), gid)
	if updated == nil {
		updated = g
	}
	writeJSON(w, http.StatusOK, map[string]any{"group": updated, "joined": true})
}

// resolvedSafeBaseURL returns cfg.PublicAPIURL when configured, otherwise validates r.Host safely.
func (s *Server) resolvedSafeBaseURL(r *http.Request) string {
	if pub := strings.TrimRight(strings.TrimSpace(s.cfg.PublicAPIURL), "/"); pub != "" {
		if u, err := url.Parse(pub); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			return pub
		}
	}
	host := strings.TrimSpace(r.Host)
	if host == "" || strings.ContainsAny(host, " \t\r\n/@\\") {
		return ""
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + host
}

const defaultDownloadsCDNOrigin = "https://cdn.aiwl2027.com"

// preferredPublicDownloadsOrigin returns an HTTPS scheme://host origin for client updater/package downloads,
// preferring cfg.DownloadsCDNBaseURL, then an HTTPS cfg.PublicAPIURL / X-Forwarded-Proto, and defaulting to
// https://cdn.aiwl2027.com so iOS ATS and Android cleartext policies never see plaintext HTTP updater links.
func (s *Server) preferredPublicDownloadsOrigin(r *http.Request) string {
	if cdn := strings.TrimSpace(s.cfg.DownloadsCDNBaseURL); cdn != "" {
		if u, err := url.Parse(cdn); err == nil && strings.EqualFold(u.Scheme, "https") && u.Host != "" {
			return "https://" + u.Host
		}
	}
	if pub := strings.TrimSpace(s.cfg.PublicAPIURL); pub != "" {
		if u, err := url.Parse(pub); err == nil && strings.EqualFold(u.Scheme, "https") && u.Host != "" {
			return "https://" + u.Host
		}
	}
	if r != nil {
		if base := s.resolvedSafeBaseURL(r); strings.HasPrefix(strings.ToLower(base), "https://") {
			if u, err := url.Parse(base); err == nil && u.Host != "" {
				return "https://" + u.Host
			}
		}
	}
	return defaultDownloadsCDNOrigin
}

// resolvePublicDownloadURL normalizes relative paths or plaintext http:// download links onto the preferred
// HTTPS downloads CDN origin while preserving already-HTTPS third-party/CDN URLs intact (P1-SRV-4).
func (s *Server) resolvePublicDownloadURL(r *http.Request, rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	origin := s.preferredPublicDownloadsOrigin(r)
	if strings.HasPrefix(raw, "/") {
		return origin + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if strings.EqualFold(u.Scheme, "https") && u.Host != "" {
		return raw
	}
	if strings.EqualFold(u.Scheme, "http") && u.Host != "" {
		path := u.RequestURI()
		if path == "" || !strings.HasPrefix(path, "/") {
			path = "/" + strings.TrimPrefix(path, "/")
		}
		return origin + path
	}
	return raw
}

// hasGroupAdminRight checks whether claims holds the specified granular Telegram ChatAdminRight
// ("change_info", "delete_messages", "ban_users", "invite_users", "pin_messages", "manage_call", "add_admins").
// System admins and group owners always hold all rights; legacy admins with an empty AdminRights map
// retain default rights except "add_admins" (matching MTProto Gateway.hasGroupAdminRight).
func (s *Server) hasGroupAdminRight(ctx context.Context, claims *Claims, groupID, right string) bool {
	if claims == nil || strings.TrimSpace(groupID) == "" {
		return false
	}
	if models.IsAdminRole(claims.Role) {
		return true
	}
	g, err := s.store.GetGroup(ctx, groupID)
	if err != nil || g == nil {
		return false
	}
	if s.store.IsGroupBanned(ctx, groupID, claims.UID) {
		return false
	}
	if g.IsActiveOwner(claims.UID) {
		return true
	}
	if !s.store.IsGroupAdminOrOwner(ctx, groupID, claims.UID) {
		return false
	}
	info, err := s.store.GetGroupMemberInfo(ctx, groupID, claims.UID)
	if err != nil || info == nil {
		return right != "add_admins"
	}
	if len(info.AdminRights) == 0 {
		return right != "add_admins"
	}
	return info.AdminRights[right]
}

func (s *Server) requireGroupAdminRight(w http.ResponseWriter, r *http.Request, groupID, right, errMsg string) bool {
	claims := getClaims(r.Context())
	if claims == nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if s.hasGroupAdminRight(r.Context(), claims, groupID, right) {
		return true
	}
	if strings.TrimSpace(errMsg) == "" {
		errMsg = "仅拥有对应权限的群主或管理员可执行此操作"
	}
	writeErr(w, http.StatusForbidden, errMsg)
	return false
}

// sanitizeGroupForViewer returns a shallow copy of g with sensitive management fields
// (InviteSlug, BannedUIDs, and MemberUIDs for non-members) redacted according to caller privilege.
func (s *Server) sanitizeGroupForViewer(ctx context.Context, claims *Claims, g *models.Group) *models.Group {
	if g == nil {
		return nil
	}
	cp := *g
	if len(g.MemberUIDs) > 0 {
		cp.MemberUIDs = append([]string(nil), g.MemberUIDs...)
	}
	if len(g.BannedUIDs) > 0 {
		cp.BannedUIDs = append([]string(nil), g.BannedUIDs...)
	}
	isSysAdmin := claims != nil && models.IsAdminRole(claims.Role)
	isOwner := claims != nil && g.IsActiveOwner(claims.UID)
	if isSysAdmin || isOwner {
		return &cp
	}
	isMember := claims != nil && s.store.IsGroupMember(ctx, g.GroupID, claims.UID)
	if !isMember {
		cp.MemberUIDs = nil
		cp.BannedUIDs = nil
		cp.InviteSlug = ""
		return &cp
	}
	if !s.hasGroupAdminRight(ctx, claims, g.GroupID, "invite_users") {
		cp.InviteSlug = ""
	}
	if !s.hasGroupAdminRight(ctx, claims, g.GroupID, "ban_users") {
		cp.BannedUIDs = nil
	}
	if g.ParticipantsHidden && !s.store.IsGroupAdminOrOwner(ctx, g.GroupID, claims.UID) {
		cp.MemberUIDs = nil
	}
	return &cp
}

// PayloadHasSpoiler returns true when a message payload marks media spoiler=true
// or includes any Spoiler rich-text entity (supporting both MTProto short keys and Web A long keys).
func PayloadHasSpoiler(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	if sp, ok := payload["spoiler"].(bool); ok && sp {
		return true
	}
	if sp, ok := payload["has_spoiler"].(bool); ok && sp {
		return true
	}
	rawEnts, ok := payload["entities"]
	if !ok || rawEnts == nil {
		return false
	}
	checkEnt := func(t string) bool {
		low := strings.ToLower(strings.TrimSpace(t))
		return low == "spoiler" || low == "messageentityspoiler"
	}
	switch list := rawEnts.(type) {
	case []any:
		for _, item := range list {
			if em, ok := item.(map[string]any); ok {
				if t, _ := em["t"].(string); checkEnt(t) {
					return true
				}
				if t, _ := em["type"].(string); checkEnt(t) {
					return true
				}
			}
		}
	case []map[string]any:
		for _, em := range list {
			if t, _ := em["t"].(string); checkEnt(t) {
				return true
			}
			if t, _ := em["type"].(string); checkEnt(t) {
				return true
			}
		}
	}
	return false
}

// ShouldRedactPushPreview returns true if lock-screen push notifications must redact plaintext
// (message contains Spoiler entity/media, global protect_content is enabled, group has protect_content,
// or either side of a 1v1 conversation enabled protect_content).
func (s *Server) ShouldRedactPushPreview(ctx context.Context, fromUID, targetChannelID string, channelType uint8, payload map[string]any) bool {
	if PayloadHasSpoiler(payload) {
		return true
	}
	if s == nil || s.store == nil {
		return false
	}
	if settings, err := s.store.GetSettings(ctx); err == nil && settings.Features.GlobalProtectContent {
		return true
	}
	if channelType == models.ChannelTypeGroup {
		if g, err := s.store.GetGroup(ctx, targetChannelID); err == nil && g != nil && g.ProtectContent {
			return true
		}
		return false
	}
	if fromUID != "" && targetChannelID != "" && fromUID != targetChannelID {
		myProt, peerProt := s.get1v1ProtectContentFlags(ctx, fromUID, targetChannelID)
		if myProt || peerProt {
			return true
		}
	}
	return false
}

// isSafeHTTPOrRelativeURL allows only http://, https://, or single-slash relative paths ("/...")
// and rejects javascript:, data:, vbscript:, file:, protocol-relative "//", or control chars.
func isSafeHTTPOrRelativeURL(raw string) bool {
	u := strings.TrimSpace(raw)
	if u == "" {
		return false
	}
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if strings.HasPrefix(u, "/") {
		return !strings.HasPrefix(u, "//") && !strings.HasPrefix(u, "/\\")
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	return (scheme == "http" || scheme == "https") && strings.TrimSpace(parsed.Host) != ""
}


