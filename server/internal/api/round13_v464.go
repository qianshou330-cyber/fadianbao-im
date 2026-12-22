package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"fadianbao/server/internal/models"

	"github.com/go-chi/chi/v5"
)

// Uniform Round 13 (v4.6.4) anti-bomb & protocol limits enforced identically across REST and MTProto.
const (
	MaxMessageTextRunes   = 4096
	MaxMediaCaptionRunes  = 1024
	MaxMessageEntities    = 100
	MaxAlbumItems         = 10
	MaxPollOptions        = 10
	MaxTodoItems          = 30
	MaxEditHistoryEntries = 20
	MaxJSONActionBodySize = 64 << 10 // 64 KiB cap for JSON message/edit/action endpoints
)

// TruncateSID redacts a session ID to at most its first 8 characters for safe server logging.
func TruncateSID(sid string) string {
	s := strings.TrimSpace(sid)
	if len(s) <= 8 {
		return s
	}
	return s[:8] + "..."
}

// SanitizeFilename strips directory traversal components, control characters, quotes,
// and Unicode BiDi override/isolate spoofing code points from any user-supplied filename.
func SanitizeFilename(raw string) string {
	s := strings.TrimSpace(raw)
	// Normalize both POSIX and Windows separators before taking filepath.Base
	s = strings.ReplaceAll(s, "\\", "/")
	s = filepath.Base(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		// Strip quotes, slashes, semicolons, and Unicode BiDi override/isolate controls
		if r == '"' || r == '/' || r == '\\' || r == ';' {
			continue
		}
		if (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	for strings.Contains(cleaned, "..") {
		cleaned = strings.ReplaceAll(cleaned, "..", "")
	}
	cleaned = strings.TrimLeft(cleaned, ".")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" || cleaned == "." {
		return "file"
	}
	runes := []rune(cleaned)
	if len(runes) > 200 {
		cleaned = string(runes[:200])
	}
	return cleaned
}

func sanitizeFilenameForHeader(raw string) string {
	return SanitizeFilename(raw)
}

// BuildContentDisposition constructs an injection-safe RFC 6266 Content-Disposition header value.
func BuildContentDisposition(disposition, rawFilename string) string {
	disp := "inline"
	if strings.EqualFold(strings.TrimSpace(disposition), "attachment") {
		disp = "attachment"
	}
	safe := SanitizeFilename(rawFilename)
	var asciiB strings.Builder
	for _, r := range safe {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && r != ';' {
			asciiB.WriteRune(r)
		} else {
			asciiB.WriteByte('_')
		}
	}
	asciiName := strings.TrimSpace(asciiB.String())
	if asciiName == "" {
		asciiName = "file"
	}
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, disp, asciiName, url.PathEscape(safe))
}

// UTF16Len returns the UTF-16 code unit length of s (matching Telegram/JS entity offset semantics).
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// ValidateTextURLScheme enforces the allowed URL scheme list for text_url entities:
// http, https, fdb, mailto. Explicitly rejects javascript:, data:, file:, vbscript:, etc.
func ValidateTextURLScheme(rawURL string) bool {
	u := strings.TrimSpace(rawURL)
	if u == "" || len(u) > 4096 {
		return false
	}
	// Strip ASCII control characters before checking scheme to prevent bypasses like "java\tscript:"
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme == "" {
		// Bare host/path without scheme is allowed only if it contains no colon before slash
		if idx := strings.IndexByte(u, ':'); idx >= 0 {
			slashIdx := strings.IndexByte(u, '/')
			if slashIdx < 0 || idx < slashIdx {
				return false
			}
		}
		return true
	}
	switch scheme {
	case "http", "https", "fdb", "mailto":
		return true
	default:
		return false
	}
}

// ValidateMessageLength enforces uniform text (<=4096 runes) and media caption (<=1024 runes) limits.
func ValidateMessageLength(text string, hasMedia bool) (string, string) {
	n := utf8.RuneCountInString(text)
	if hasMedia {
		if n > MaxMediaCaptionRunes {
			return "MESSAGE_TOO_LONG", fmt.Sprintf("媒体附言超过上限（最多 %d 字符）", MaxMediaCaptionRunes)
		}
		return "", ""
	}
	if n > MaxMessageTextRunes {
		return "MESSAGE_TOO_LONG", fmt.Sprintf("消息文本超过上限（最多 %d 字符）", MaxMessageTextRunes)
	}
	return "", ""
}

// ValidateEntityList validates entity count (<=100), offset/length bounds against UTF-16 length of text,
// and URL scheme allowlist for text_url entities.
func ValidateEntityList(rawEntities []any, text string) (string, string) {
	if len(rawEntities) == 0 {
		return "", ""
	}
	if len(rawEntities) > MaxMessageEntities {
		return "MESSAGE_TOO_LONG", fmt.Sprintf("消息格式实体超过上限（最多 %d 个）", MaxMessageEntities)
	}
	textLen16 := UTF16Len(text)
	for _, item := range rawEntities {
		m, ok := item.(map[string]any)
		if !ok || m == nil {
			continue
		}
		var offset, length int
		if _, has := m["offset"]; has {
			offset = intFromAny(m["offset"])
		} else {
			offset = intFromAny(m["o"])
		}
		if _, has := m["length"]; has {
			length = intFromAny(m["length"])
		} else {
			length = intFromAny(m["l"])
		}
		if offset < 0 || length <= 0 || offset > textLen16 || length > textLen16-offset {
			return "MESSAGE_TOO_LONG", "消息实体 offset/length 越界"
		}
		rawType := m["type"]
		if rawType == nil {
			rawType = m["t"]
		}
		et := strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", rawType)))
		if et == "text_url" || et == "texturl" || et == "messageentitytexturl" || et == "url" || et == "messageentityurl" {
			if rawURL, ok := m["url"].(string); ok && strings.TrimSpace(rawURL) != "" {
				if !ValidateTextURLScheme(rawURL) {
					return "MESSAGE_TOO_LONG", "链接协议不受支持（仅允许 http/https/fdb/mailto）"
				}
			} else if et == "text_url" || et == "texturl" || et == "messageentitytexturl" {
				return "MESSAGE_TOO_LONG", "text_url 实体缺少合法链接"
			}
		}
	}
	return "", ""
}

// ValidatePayloadAntiBomb validates REST message payloads against all v4.6.4 anti-bomb limits.
func ValidatePayloadAntiBomb(payload map[string]any, msgType int) (string, string) {
	if payload == nil {
		return "", ""
	}
	hasMedia := msgType != 0 && msgType != models.MsgTypeText
	if !hasMedia {
		if fid, _ := payload["file_id"].(string); strings.TrimSpace(fid) != "" {
			hasMedia = true
		} else if u, _ := payload["url"].(string); strings.TrimSpace(u) != "" {
			hasMedia = true
		}
	}
	text, _ := payload["text"].(string)
	if text == "" {
		text, _ = payload["caption"].(string)
	}
	if code, msg := ValidateMessageLength(text, hasMedia); code != "" {
		return code, msg
	}
	if rawEnts, ok := payload["entities"].([]any); ok && len(rawEnts) > 0 {
		if code, msg := ValidateEntityList(rawEnts, text); code != "" {
			return code, msg
		}
	}
	if rawAlbum, ok := payload["items"].([]any); ok && msgType == models.MsgTypeAlbum {
		if len(rawAlbum) > MaxAlbumItems {
			return "MESSAGE_TOO_LONG", fmt.Sprintf("相册最多包含 %d 个媒体项", MaxAlbumItems)
		}
	}
	return "", ""
}

func writeValidationErr(w http.ResponseWriter, code, detail string) {
	if code == "" {
		code = "MESSAGE_TOO_LONG"
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{
		"error":   code,
		"code":    code,
		"message": detail,
	})
}

// ==================== Mini-App Scoped Short-Lived WS Ticket ====================

type miniAppWSTicketClaims struct {
	UID       string `json:"uid"`
	Role      string `json:"role"`
	SessionID string `json:"sid,omitempty"`
	MiniAppID int64  `json:"mini_app_id"`
	Purpose   string `json:"purpose"`
	Exp       int64  `json:"exp"`
	Iat       int64  `json:"iat"`
}

func (s *Server) miniAppWSTicketSigningKey() []byte {
	return []byte("fdb-miniapp-ws-ticket-v1:" + s.cfg.JWTSecret)
}

func (s *Server) signMiniAppWSTicket(uid, role, sessionID string, miniAppID int64, ttl time.Duration) (string, int64, error) {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	now := time.Now().UTC()
	exp := now.Add(ttl).Unix()
	hdrJSON := `{"alg":"HS256","typ":"FDB-MA-WS"}`
	payloadJSON, err := json.Marshal(miniAppWSTicketClaims{
		UID:       uid,
		Role:      role,
		SessionID: sessionID,
		MiniAppID: miniAppID,
		Purpose:   "miniapp_ws",
		Exp:       exp,
		Iat:       now.Unix(),
	})
	if err != nil {
		return "", 0, err
	}
	signingInput := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON)) + "." + base64.RawURLEncoding.EncodeToString(payloadJSON)
	mac := hmac.New(sha256.New, s.miniAppWSTicketSigningKey())
	_, _ = mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig, exp, nil
}

// VerifyMiniAppWSTicket validates a scoped mini-app WS ticket bound strictly to (user_id, expectedAppID, purpose="miniapp_ws").
// Because it uses a domain-separated HMAC key, normal /api/v1/* endpoints will ALWAYS reject this ticket with 401.
func (s *Server) VerifyMiniAppWSTicket(rawToken string, expectedAppID int64) (*miniAppWSTicketClaims, error) {
	parts := strings.Split(strings.TrimSpace(rawToken), ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed ticket")
	}
	signingInput := parts[0] + "." + parts[1]
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(gotSig) == 0 {
		return nil, errors.New("invalid ticket signature encoding")
	}
	mac := hmac.New(sha256.New, s.miniAppWSTicketSigningKey())
	_, _ = mac.Write([]byte(signingInput))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return nil, errors.New("invalid ticket signature")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid ticket payload")
	}
	var c miniAppWSTicketClaims
	if err := json.Unmarshal(payloadBytes, &c); err != nil {
		return nil, err
	}
	if c.Purpose != "miniapp_ws" || c.UID == "" || c.MiniAppID <= 0 {
		return nil, errors.New("invalid ticket scope")
	}
	if expectedAppID > 0 && c.MiniAppID != expectedAppID {
		return nil, errors.New("ticket app mismatch")
	}
	if time.Now().UTC().Unix() >= c.Exp {
		return nil, errors.New("ticket expired")
	}
	return &c, nil
}

// handleIssueMiniAppWSTicket serves POST /api/v1/mini-apps/{id}/ws-ticket (authenticated user).
func (s *Server) handleIssueMiniAppWSTicket(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil || claims.UID == "" {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !s.requireFeature(w, r, "allow_mini_apps") {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid mini app id")
		return
	}
	app, err := s.store.GetMiniAppByID(r.Context(), id)
	if err != nil || app == nil || !app.Enabled {
		writeErr(w, http.StatusNotFound, "小程序不存在或已禁用")
		return
	}
	if app.Visibility == "admin_only" && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅管理员可访问该小程序")
		return
	}
	ticket, exp, err := s.signMiniAppWSTicket(claims.UID, claims.Role, claims.SessionID, app.ID, 5*time.Minute)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":      ticket,
		"mini_app_id": app.ID,
		"purpose":     "miniapp_ws",
		"expires_at":  exp,
		"ttl_seconds": 300,
	})
}

// ==================== Web Privacy Rules REST (/api/v1/privacy/rules) ====================

// handlePutPrivacyRules serves PUT /api/v1/privacy/rules, accepting either a single rule update
// {key, visibility, allow_user_ids, block_user_ids, allow_chat_ids, block_chat_ids}
// or a batch map {rules: {"lastSeen": {...}, "phoneNumber": {...}}}.
func (s *Server) handlePutPrivacyRules(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var raw struct {
		Key          string                        `json:"key"`
		Visibility   string                        `json:"visibility"`
		AllowUserIDs []string                      `json:"allow_user_ids"`
		BlockUserIDs []string                      `json:"block_user_ids"`
		AllowChatIDs []string                      `json:"allow_chat_ids"`
		BlockChatIDs []string                      `json:"block_chat_ids"`
		Rules        map[string]models.PrivacyRule `json:"rules"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&raw); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	normalizeVis := func(v string) string {
		switch strings.TrimSpace(v) {
		case "everybody", "contacts", "nobody":
			return strings.TrimSpace(v)
		default:
			return "everybody"
		}
	}
	updatedCount := 0
	if len(raw.Rules) > 0 {
		for k, rule := range raw.Rules {
			key := normalizePrivacyKeyAlias(k)
			if key == "" {
				continue
			}
			rule.Visibility = normalizeVis(rule.Visibility)
			if err := s.store.SetUserPrivacyRule(r.Context(), claims.UID, key, rule); err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			updatedCount++
		}
	}
	if k := normalizePrivacyKeyAlias(raw.Key); k != "" {
		rule := models.PrivacyRule{
			Visibility:   normalizeVis(raw.Visibility),
			AllowUserIDs: raw.AllowUserIDs,
			BlockUserIDs: raw.BlockUserIDs,
			AllowChatIDs: raw.AllowChatIDs,
			BlockChatIDs: raw.BlockChatIDs,
		}
		if err := s.store.SetUserPrivacyRule(r.Context(), claims.UID, k, rule); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		updatedCount++
	}
	if updatedCount == 0 {
		writeErr(w, http.StatusBadRequest, "key or rules is required")
		return
	}
	s.notifyPrivacyUpdated(claims.UID)
	rules, err := s.store.GetUserPrivacySettings(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rules = fillPrivacyRulesWithAliases(rules)
	resp := map[string]any{"ok": true, "rules": rules}
	if k := normalizePrivacyKeyAlias(raw.Key); k != "" {
		resp["key"] = k
		resp["rule"] = rules[k]
	}
	writeJSON(w, http.StatusOK, resp)
}

// ==================== Compliant Chinese Legal Pages (/privacy, /terms, /tos) ====================

const legalPageStyleCSS = `
:root { color-scheme: light dark; --bg: #f6f8fb; --card: #ffffff; --text: #18202c; --muted: #5a677a; --border: #e3e8f0; --accent: #2481cc; }
@media (prefers-color-scheme: dark) {
  :root { --bg: #0f141c; --card: #171f2b; --text: #edf2f7; --muted: #98a6b8; --border: #263244; --accent: #4aa3f0; }
}
* { box-sizing: border-box; }
body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "PingFang SC", "Microsoft YaHei", "Segoe UI", sans-serif; background: var(--bg); color: var(--text); line-height: 1.75; }
main { max-width: 820px; margin: 32px auto; padding: 32px 28px; background: var(--card); border: 1px solid var(--border); border-radius: 14px; }
h1 { margin: 0 0 8px; font-size: 26px; }
h2 { margin-top: 28px; font-size: 18px; border-bottom: 1px solid var(--border); padding-bottom: 6px; }
p, li { font-size: 15px; }
.meta { color: var(--muted); font-size: 13px; margin-bottom: 24px; }
footer { margin-top: 32px; padding-top: 16px; border-top: 1px solid var(--border); color: var(--muted); font-size: 13px; display: flex; justify-content: space-between; flex-wrap: wrap; gap: 12px; }
a { color: var(--accent); text-decoration: none; }
a:hover { text-decoration: underline; }
@media (max-width: 640px) { main { margin: 12px; padding: 20px 18px; } }
`

const privacyPolicyHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>发电报隐私政策 - FaDianBao</title>
<style>` + legalPageStyleCSS + `</style>
</head>
<body>
<main>
  <h1>发电报（FaDianBao）隐私政策</h1>
  <div class="meta">生效日期：2026 年 4 月 1 日 &nbsp;|&nbsp; 适用范围：发电报 Web / Windows / macOS / Android / iOS 客户端</div>
  <p>欢迎使用发电报（FaDianBao）即时通讯服务。我们高度重视您的个人信息与通讯隐私保护，本政策说明我们在您使用发电报时如何收集、存储、使用和保护您的信息，以及您享有的隐私控制权。</p>
  <h2>一、我们收集的信息</h2>
  <ul>
    <li><strong>账号基本信息</strong>：您在注册和完善个人资料时主动提供的用户名、昵称、头像、个人简介及可选绑定的手机号。</li>
    <li><strong>通讯与媒体数据</strong>：为实现多端同步与离线送达，您的文字消息、图片、语音、视频与文件将在受保护的服务器及加密对象存储中安全保存。</li>
    <li><strong>设备与安全日志</strong>：设备型号、客户端版本、登录时间及会话标识（脱敏记录），用于多端会话管理、异地登录提醒与账号风控保护。</li>
  </ul>
  <h2>二、信息的使用与保护</h2>
  <ul>
    <li>全链路采用 TLS / MTProto 加密传输，媒体文件通过限时签名机制防未授权访问。</li>
    <li>我们不会向无关第三方出售、出租或非法共享您的个人资料与聊天内容。</li>
    <li>内置小程序严格隔离于独立沙箱与短效权限票据之下，无法获取您的主账号凭证或聊天记录。</li>
  </ul>
  <h2>三、您的隐私权利</h2>
  <ul>
    <li>您可在客户端「设置 → 隐私与安全」中自主设置手机号、在线状态、头像、群组邀请与语音通话的可见范围。</li>
    <li>您可随时查看并下线其他已登录设备、开启两步验证（2FA），或联系站点管理员申请注销账号及清理个人数据。</li>
  </ul>
  <footer>
    <span>© 2026 发电报 FaDianBao</span>
    <span><a href="/terms">服务条款</a></span>
  </footer>
</main>
</body>
</html>`

const termsOfServiceHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>发电报服务条款 - FaDianBao</title>
<style>` + legalPageStyleCSS + `</style>
</head>
<body>
<main>
  <h1>发电报（FaDianBao）服务条款</h1>
  <div class="meta">生效日期：2026 年 4 月 1 日 &nbsp;|&nbsp; 适用范围：发电报全平台客户端与在线服务</div>
  <p>在注册或使用发电报（FaDianBao）服务前，请您仔细阅读并理解本服务条款。使用本服务即视为您同意遵守本条款及适用的法律法规。</p>
  <h2>一、账号注册与安全</h2>
  <ul>
    <li>您应妥善保管账号密码及两步验证凭据，对账号下的全部操作承担相应责任。</li>
    <li>禁止以自动化脚本批量注册、冒充官方或管理员、恶意攻击或探测服务端接口。</li>
  </ul>
  <h2>二、合法合规使用规范</h2>
  <ul>
    <li>您不得利用发电报制作、复制、发布或传播违反法律法规、侵害他人合法权益、诈骗、垃圾广告或恶意软件的内容。</li>
    <li>禁止发送畸形超长数据包、恶意脚本链接或实施刷屏干扰他人正常通讯。</li>
  </ul>
  <h2>三、服务保障与变更</h2>
  <ul>
    <li>我们致力于持续提升消息送达率、媒体加载速度与跨平台兼容性，并可能根据系统安全需求进行维护与版本升级。</li>
    <li>如您违反本条款，站点管理员有权视情节采取限制功能、禁言、清理违规内容或停用账号等措施。</li>
  </ul>
  <footer>
    <span>© 2026 发电报 FaDianBao</span>
    <span><a href="/privacy">隐私政策</a></span>
  </footer>
</main>
</body>
</html>`

func (s *Server) handlePrivacyPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Del("Vary")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(privacyPolicyHTML))
	}
}

func (s *Server) handleTermsPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Del("Vary")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(termsOfServiceHTML))
	}
}
