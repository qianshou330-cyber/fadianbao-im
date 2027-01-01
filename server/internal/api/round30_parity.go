package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

// ==================== Round 30 (v4.6.22): 2FA Login Challenge + REST Parity Routes ====================

const (
	pending2FATokenTTL    = 5 * time.Minute
	maxPending2FANonces   = 5000
	maxPending2FAFailures = 5
	twoFAUIDFailWindow    = 5 * time.Minute
	twoFAUIDMaxFailures   = 5
)

type pending2FAEntry struct {
	UID      string
	Exp      int64
	Fails    int
	InFlight int
	Consumed bool
}

type pending2FAPayload struct {
	UID        string         `json:"uid"`
	DeviceFlag uint8          `json:"device_flag,omitempty"`
	DeviceName string         `json:"device_name,omitempty"`
	Platform   string         `json:"platform,omitempty"`
	Extra      map[string]any `json:"extra,omitempty"`
	Exp        int64          `json:"exp"`
	Nonce      string         `json:"nonce"`
}

func (s *Server) registerPending2FANonce(nonce, uid string, exp int64) {
	if s == nil || nonce == "" || uid == "" {
		return
	}
	now := time.Now().UTC().Unix()
	s.pending2FAMu.Lock()
	defer s.pending2FAMu.Unlock()
	if s.pending2FANonces == nil {
		s.pending2FANonces = make(map[string]*pending2FAEntry)
	}
	for k, e := range s.pending2FANonces {
		if e == nil || e.Consumed || now > e.Exp {
			delete(s.pending2FANonces, k)
		}
	}
	for len(s.pending2FANonces) >= maxPending2FANonces {
		var oldestKey string
		var oldestExp int64
		first := true
		for k, e := range s.pending2FANonces {
			if first || e.Exp < oldestExp {
				oldestKey = k
				oldestExp = e.Exp
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.pending2FANonces, oldestKey)
	}
	s.pending2FANonces[nonce] = &pending2FAEntry{
		UID: uid,
		Exp: exp,
	}
}

// reservePending2FANonceAttempt atomically reserves an in-flight attempt slot on nonce
// BEFORE running PBKDF2 so concurrent brute-force requests cannot bypass maxPending2FAFailures.
func (s *Server) reservePending2FANonceAttempt(nonce, uid string) bool {
	if s == nil || nonce == "" || uid == "" {
		return false
	}
	now := time.Now().UTC().Unix()
	s.pending2FAMu.Lock()
	defer s.pending2FAMu.Unlock()
	e, ok := s.pending2FANonces[nonce]
	if !ok || e == nil || e.Consumed || e.UID != uid || now > e.Exp || e.Fails >= maxPending2FAFailures {
		if ok && (e == nil || e.Consumed || now > e.Exp || e.Fails >= maxPending2FAFailures) {
			delete(s.pending2FANonces, nonce)
		}
		return false
	}
	if e.Fails+e.InFlight >= maxPending2FAFailures {
		return false
	}
	e.InFlight++
	return true
}

// releasePending2FANonceAttempt releases an unused in-flight reservation without recording a failure.
func (s *Server) releasePending2FANonceAttempt(nonce string) {
	if s == nil || nonce == "" {
		return
	}
	s.pending2FAMu.Lock()
	if e, ok := s.pending2FANonces[nonce]; ok && e != nil && e.InFlight > 0 {
		e.InFlight--
	}
	s.pending2FAMu.Unlock()
}

func (s *Server) invalidatePending2FANonce(nonce string) {
	if s == nil || nonce == "" {
		return
	}
	s.pending2FAMu.Lock()
	if e, ok := s.pending2FANonces[nonce]; ok && e != nil {
		e.Consumed = true
	}
	delete(s.pending2FANonces, nonce)
	s.pending2FAMu.Unlock()
}

// finalizePending2FANonceAttempt completes a reserved nonce attempt:
// - matched=false: decrements InFlight and increments Fails (invalidating & deleting at >= maxPending2FAFailures).
// - matched=true: decrements InFlight and atomically consumes the nonce once (returning true for strictly one caller).
func (s *Server) finalizePending2FANonceAttempt(nonce, uid string, matched bool) bool {
	if s == nil || nonce == "" || uid == "" {
		return false
	}
	now := time.Now().UTC().Unix()
	s.pending2FAMu.Lock()
	defer s.pending2FAMu.Unlock()
	e, ok := s.pending2FANonces[nonce]
	if !ok || e == nil {
		return false
	}
	if e.InFlight > 0 {
		e.InFlight--
	}
	if !matched {
		e.Fails++
		if e.Fails >= maxPending2FAFailures {
			e.Consumed = true
			delete(s.pending2FANonces, nonce)
		}
		return false
	}
	if e.Consumed || e.UID != uid || now > e.Exp || e.Fails >= maxPending2FAFailures {
		return false
	}
	e.Consumed = true
	delete(s.pending2FANonces, nonce)
	return true
}

// reserve2FAUIDAttempt atomically reserves a per-UID 2FA attempt slot BEFORE running PBKDF2
// so len(fails)+inFlight < twoFAUIDMaxFailures holds strictly under concurrency.
func (s *Server) reserve2FAUIDAttempt(uid string) (int64, bool) {
	if s == nil || strings.TrimSpace(uid) == "" {
		return 0, true
	}
	now := time.Now().UTC()
	cutoff := now.Add(-twoFAUIDFailWindow)
	s.twoFAFailRateMu.Lock()
	defer s.twoFAFailRateMu.Unlock()
	var kept []time.Time
	if s.twoFAFailRateMap != nil {
		if raw := s.twoFAFailRateMap[uid]; len(raw) > 0 {
			kept = raw[:0]
			for _, ts := range raw {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(s.twoFAFailRateMap, uid)
			} else {
				s.twoFAFailRateMap[uid] = kept
			}
		}
	}
	inFlight := 0
	if s.twoFAInFlightMap != nil {
		if active := s.twoFAInFlightMap[uid]; len(active) > 0 {
			for tok, ts := range active {
				if !ts.After(cutoff) {
					delete(active, tok)
				}
			}
			if len(active) == 0 {
				delete(s.twoFAInFlightMap, uid)
			} else {
				inFlight = len(active)
			}
		}
	}
	if len(kept)+inFlight >= twoFAUIDMaxFailures {
		return 0, false
	}
	if s.twoFAInFlightMap == nil {
		s.twoFAInFlightMap = make(map[string]map[int64]time.Time)
	}
	if s.twoFAInFlightMap[uid] == nil {
		s.twoFAInFlightMap[uid] = make(map[int64]time.Time)
	}
	s.twoFAInFlightSeq++
	tok := s.twoFAInFlightSeq
	s.twoFAInFlightMap[uid][tok] = now
	return tok, true
}

// finalize2FAUIDAttempt releases the tentative per-UID attempt slot; when matched is false,
// commits a timestamped failure into the 5-minute sliding window.
func (s *Server) finalize2FAUIDAttempt(uid string, token int64, matched bool) {
	if s == nil || strings.TrimSpace(uid) == "" {
		return
	}
	now := time.Now().UTC()
	cutoff := now.Add(-twoFAUIDFailWindow)
	s.twoFAFailRateMu.Lock()
	defer s.twoFAFailRateMu.Unlock()
	if s.twoFAInFlightMap != nil && token != 0 {
		if active := s.twoFAInFlightMap[uid]; active != nil {
			delete(active, token)
			if len(active) == 0 {
				delete(s.twoFAInFlightMap, uid)
			}
		}
	}
	if matched {
		return
	}
	if s.twoFAFailRateMap == nil {
		s.twoFAFailRateMap = make(map[string][]time.Time)
	}
	if len(s.twoFAFailRateMap) > 5000 {
		for k, times := range s.twoFAFailRateMap {
			kept := times[:0]
			for _, ts := range times {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(s.twoFAFailRateMap, k)
			} else {
				s.twoFAFailRateMap[k] = kept
			}
		}
	}
	cur := s.twoFAFailRateMap[uid]
	kept := cur[:0]
	for _, ts := range cur {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	s.twoFAFailRateMap[uid] = append(kept, now)
}

func write2FAFloodWaitError(w http.ResponseWriter) {
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"error":   "FLOOD_WAIT_300",
		"code":    "FLOOD_WAIT_300",
		"message": "二步验证尝试过于频繁，请 5 分钟后再试",
	})
}

func (s *Server) signPending2FAToken(p pending2FAPayload) (string, error) {
	if p.Exp == 0 {
		p.Exp = time.Now().UTC().Add(pending2FATokenTTL).Unix()
	}
	if p.Nonce == "" {
		var b [12]byte
		_, _ = rand.Read(b[:])
		p.Nonce = hex.EncodeToString(b[:])
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte("fdb2fa:"+s.cfg.JWTSecret))
	_, _ = mac.Write([]byte(enc))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	s.registerPending2FANonce(p.Nonce, p.UID, p.Exp)
	return "fdb2fa." + enc + "." + sig, nil
}

func (s *Server) verifyPending2FAToken(token string) (*pending2FAPayload, error) {
	token = strings.TrimSpace(token)
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "fdb2fa" {
		return nil, errors.New("invalid pending token format")
	}
	enc, sig := parts[1], parts[2]
	mac := hmac.New(sha256.New, []byte("fdb2fa:"+s.cfg.JWTSecret))
	_, _ = mac.Write([]byte(enc))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return nil, errors.New("invalid pending token signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return nil, err
	}
	var p pending2FAPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if p.UID == "" || p.Nonce == "" || time.Now().UTC().Unix() > p.Exp {
		return nil, errors.New("pending token expired")
	}
	return &p, nil
}

// checkLogin2FAChallenge checks whether u has 2FA enabled. If so, it writes HTTP 401
// SESSION_PASSWORD_NEEDED with a 5-minute signed pending_token and returns true.
// SRV-R31-01: Fail-closed — ONLY store.ErrNotFound (or disabled record) means 2FA disabled;
// any transient DB error writes HTTP 500 and returns true to block login!
func (s *Server) checkLogin2FAChallenge(w http.ResponseWriter, r *http.Request, u *models.User, deviceFlag uint8, deviceName, platform string, extra map[string]any) bool {
	if s == nil || s.store == nil || u == nil {
		return false
	}
	pw, err := s.store.GetUser2FAPassword(r.Context(), u.UID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false
		}
		writeErr(w, http.StatusInternalServerError, "无法校验二步验证状态，请稍后重试")
		return true
	}
	if pw == nil || !pw.Enabled || len(pw.Verifier) == 0 {
		return false
	}
	tok, err := s.signPending2FAToken(pending2FAPayload{
		UID:        u.UID,
		DeviceFlag: deviceFlag,
		DeviceName: deviceName,
		Platform:   platform,
		Extra:      extra,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to issue 2fa challenge")
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]any{
		"error":           "SESSION_PASSWORD_NEEDED",
		"code":            "SESSION_PASSWORD_NEEDED",
		"two_fa_required": true,
		"pending_token":   tok,
		"hint":            pw.Hint,
	})
	return true
}

// handleVerifyLogin2FA completes a pending 2FA login challenge via POST /api/v1/auth/2fa/verify.
func (s *Server) handleVerifyLogin2FA(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PendingToken string `json:"pending_token"`
		Password     string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	pending, err := s.verifyPending2FAToken(req.PendingToken)
	if err != nil || !s.reservePending2FANonceAttempt(pending.Nonce, pending.UID) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "AUTH_TOKEN_EXPIRED",
			"code":  "AUTH_TOKEN_EXPIRED",
		})
		return
	}
	nonceFinalized := false
	defer func() {
		if !nonceFinalized {
			s.releasePending2FANonceAttempt(pending.Nonce)
		}
	}()
	uidTok, uidAllowed := s.reserve2FAUIDAttempt(pending.UID)
	if !uidAllowed {
		write2FAFloodWaitError(w)
		return
	}
	uidFinalized := false
	defer func() {
		if !uidFinalized {
			s.finalize2FAUIDAttempt(pending.UID, uidTok, true)
		}
	}()
	u, err := s.store.GetUserByUID(r.Context(), pending.UID)
	if err != nil || u == nil {
		s.invalidatePending2FANonce(pending.Nonce)
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "AUTH_TOKEN_EXPIRED",
			"code":  "AUTH_TOKEN_EXPIRED",
		})
		return
	}
	if u.IsFrozen() {
		s.invalidatePending2FANonce(pending.Nonce)
		writeFrozenAccountError(w)
		return
	}
	if u.Status != "active" {
		s.invalidatePending2FANonce(pending.Nonce)
		writeErr(w, http.StatusForbidden, "账号已被管理员禁用")
		return
	}
	pw, pErr := s.store.GetUser2FAPassword(r.Context(), u.UID)
	if pErr != nil && !errors.Is(pErr, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, "failed to load 2fa state")
		return
	}
	// SRV-R31-04: If 2FA was disabled after pending_token issuance, invalidate the old nonce
	// and reject with 401 AUTH_TOKEN_EXPIRED (NEVER issue a passwordless JWT!).
	if errors.Is(pErr, store.ErrNotFound) || pw == nil || !pw.Enabled || len(pw.Verifier) == 0 {
		s.invalidatePending2FANonce(pending.Nonce)
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "AUTH_TOKEN_EXPIRED",
			"code":  "AUTH_TOKEN_EXPIRED",
		})
		return
	}
	matched := strings.TrimSpace(req.Password) != "" && models.VerifyTelegramSRPPlaintextPassword(pw, req.Password)
	uidFinalized = true
	s.finalize2FAUIDAttempt(u.UID, uidTok, matched)
	if !matched {
		nonceFinalized = true
		s.finalizePending2FANonceAttempt(pending.Nonce, pending.UID, false)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "PASSWORD_HASH_INVALID",
			"code":    "PASSWORD_HASH_INVALID",
			"message": "二步验证密码不正确",
		})
		return
	}
	// SRV-R31-04: Atomically consume nonce on success (one-time use).
	nonceFinalized = true
	if !s.finalizePending2FANonceAttempt(pending.Nonce, pending.UID, true) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "AUTH_TOKEN_EXPIRED",
			"code":  "AUTH_TOKEN_EXPIRED",
		})
		return
	}
	s.finishAuthResponseWithExtra(w, r, u, pending.DeviceFlag, pending.DeviceName, pending.Platform, pending.Extra)
}

// mountRound30Routes registers all Round 30 (v4.6.22) authenticated REST routes.
func (s *Server) mountRound30Routes(pr chi.Router) {
	// Group future creator preview (parity with MTProto channels.getFutureCreatorAfterLeave)
	pr.Get("/api/v1/groups/{groupID}/future-creator", s.handleGetGroupFutureCreator)

	// Shared folders / chatlists P2 parity
	pr.Patch("/api/v1/chatlists/invites/{slug}", s.handleUpdateChatlistInvite)
	pr.Post("/api/v1/chatlists/leave", s.handleLeaveChatlist)

	// Active sessions inactivity TTL (reused by MTProto account.setAuthorizationTTL / getAuthorizations)
	pr.Get("/api/v1/account/sessions/ttl", s.handleGetSessionTTL)
	pr.Put("/api/v1/account/sessions/ttl", s.handleSetSessionTTL)

	// Saved dialogs sub-dialog delete & pin
	pr.Delete("/api/v1/saved/dialogs/{peerKey}", s.handleDeleteSavedDialog)
	pr.Post("/api/v1/saved/dialogs/{peerKey}/pin", s.handleToggleSavedDialogPin)

	// Peer translations preferences (reused by MTProto messages.togglePeerTranslations)
	pr.Get("/api/v1/channels/translations", s.handleGetPeerTranslations)
	pr.Put("/api/v1/channels/translations", s.handleSetPeerTranslations)

	// Content settings (reused by MTProto account.getContentSettings / setContentSettings)
	pr.Get("/api/v1/account/content-settings", s.handleGetContentSettings)
	pr.Put("/api/v1/account/content-settings", s.handleSetContentSettings)
}

func (s *Server) handleGetGroupFutureCreator(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := strings.TrimSpace(chi.URLParam(r, "groupID"))
	if gid == "" {
		writeErr(w, http.StatusBadRequest, "groupID required")
		return
	}
	if !models.IsAdminRole(claims.Role) && !s.requireGroupMember(w, r, gid) {
		return
	}
	succUID, err := s.store.GetFutureGroupCreator(r.Context(), gid)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "group not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if succUID == "" {
		writeJSON(w, http.StatusOK, map[string]any{"user": nil, "user_uid": ""})
		return
	}
	u, err := s.store.GetUserByUID(r.Context(), succUID)
	if err != nil || u == nil {
		writeJSON(w, http.StatusOK, map[string]any{"user": nil, "user_uid": ""})
		return
	}
	viewer, _ := s.store.GetUserByUID(r.Context(), claims.UID)
	if viewer == nil {
		viewer = &models.User{UID: claims.UID, Role: claims.Role}
	}
	cp := *u
	s.sanitizeUserForViewer(r.Context(), viewer, &cp)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":     cp,
		"user_uid": cp.UID,
	})
}

func (s *Server) handleUpdateChatlistInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_shared_folders") {
		return
	}
	claims := getClaims(r.Context())
	slug := strings.TrimSpace(chi.URLParam(r, "slug"))
	if slug == "" {
		writeErr(w, http.StatusBadRequest, "slug required")
		return
	}
	var req struct {
		Title    *string  `json:"title"`
		GroupIDs []string `json:"group_ids"`
		Peers    []string `json:"peers"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	title := ""
	if req.Title != nil {
		title = strings.TrimSpace(*req.Title)
	}
	rawGroups := req.GroupIDs
	if rawGroups == nil && req.Peers != nil {
		rawGroups = req.Peers
	}
	var cleanedGroups []string
	if rawGroups != nil {
		isSiteAdmin := models.IsAdminRole(claims.Role)
		seen := make(map[string]struct{}, len(rawGroups))
		cleanedGroups = make([]string, 0, len(rawGroups))
		for _, rawGID := range rawGroups {
			gid := strings.TrimSpace(rawGID)
			if gid == "" {
				continue
			}
			if _, dup := seen[gid]; dup {
				continue
			}
			seen[gid] = struct{}{}
			if !s.requireGroupMember(w, r, gid) {
				return
			}
			grp, gErr := s.store.GetGroup(r.Context(), gid)
			if gErr != nil || grp == nil {
				writeErr(w, http.StatusNotFound, "群组不存在")
				return
			}
			if strings.TrimSpace(grp.PublicUsername) == "" && !isSiteAdmin && !grp.IsActiveOwner(claims.UID) {
				isMgr := s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID)
				if !isMgr {
					writeErr(w, http.StatusForbidden, "仅群主或具有邀请权限的管理员可分享私密群组")
					return
				}
				if mi, mErr := s.store.GetGroupMemberInfo(r.Context(), gid, claims.UID); mErr == nil && mi != nil && len(mi.AdminRights) > 0 && !mi.AdminRights["invite_users"] {
					writeErr(w, http.StatusForbidden, "您没有该私密群组的邀请成员权限")
					return
				}
			}
			cleanedGroups = append(cleanedGroups, gid)
		}
	}
	updated, err := s.store.UpdateChatlistInvite(r.Context(), claims.UID, slug, title, cleanedGroups)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "共享文件夹链接不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.pushUserSyncEvent(claims.UID, "folders.updated", map[string]any{"slug": slug, "action": "invite_updated"})
	writeJSON(w, http.StatusOK, map[string]any{"invite": updated})
}

func (s *Server) handleLeaveChatlist(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_shared_folders") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		FolderID   any      `json:"folder_id"`
		LeavePeers bool     `json:"leave_peers"`
		GroupIDs   []string `json:"group_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	folderIDStr := ""
	switch v := req.FolderID.(type) {
	case string:
		folderIDStr = strings.TrimSpace(v)
	case float64:
		if v > 0 {
			folderIDStr = strconv.Itoa(int(v))
		}
	}
	if folderIDStr == "" {
		writeErr(w, http.StatusBadRequest, "folder_id required")
		return
	}
	folders, _ := s.store.ListFolders(r.Context(), claims.UID)
	var matched *models.Folder
	mtfPrefix := fmt.Sprintf("mtf:%s:%s", claims.UID, folderIDStr)
	legacyPrefix := "mtfolder_" + folderIDStr
	for i := range folders {
		f := folders[i]
		if f.ID == folderIDStr || f.ID == mtfPrefix || f.ID == legacyPrefix {
			cp := f
			matched = &cp
			break
		}
	}
	if matched != nil {
		_ = s.store.DeleteFolder(r.Context(), claims.UID, matched.ID)
	} else {
		_ = s.store.DeleteFolder(r.Context(), claims.UID, folderIDStr)
		_ = s.store.DeleteFolder(r.Context(), claims.UID, mtfPrefix)
		_ = s.store.DeleteFolder(r.Context(), claims.UID, legacyPrefix)
	}
	leftGroups := make([]string, 0)
	if req.LeavePeers {
		targetGIDs := req.GroupIDs
		if len(targetGIDs) == 0 && matched != nil {
			for _, it := range matched.Items {
				if it.ChannelType == models.ChannelTypeGroup && it.ChannelID != "" {
					targetGIDs = append(targetGIDs, it.ChannelID)
				}
			}
		}
		for _, gid := range dedupStrings(targetGIDs) {
			if gid == "" || !s.store.IsGroupMember(r.Context(), gid, claims.UID) {
				continue
			}
			newOwner, dissolved, lErr := s.store.LeaveGroupWithSuccession(r.Context(), gid, claims.UID)
			if lErr == nil {
				leftGroups = append(leftGroups, gid)
				if !dissolved && newOwner != "" {
					s.emitGroupCreatorServiceMessage(r.Context(), gid, claims.UID, newOwner, "new_creator_pending")
				}
				var upd *models.Group
				if !dissolved {
					upd, _ = s.store.GetGroup(r.Context(), gid)
				}
				s.notifyGroupMemberRemoved(r.Context(), gid, claims.UID, "left", newOwner, dissolved, upd)
				if s.hub != nil {
					s.hub.LeaveGroupOnline(claims.UID, gid)
					s.hub.RemoveSubscriber(gid, models.ChannelTypeGroup, claims.UID)
				}
			}
		}
	}
	s.pushUserSyncEvent(claims.UID, "folders.updated", map[string]any{"folder_id": folderIDStr, "action": "left"})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"left_groups": leftGroups,
	})
}

func (s *Server) handleGetSessionTTL(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	days, err := s.store.GetSessionTTL(r.Context(), claims.UID)
	if err != nil || days <= 0 {
		days = 365
	}
	writeJSON(w, http.StatusOK, map[string]any{"ttl_days": days})
}

func (s *Server) handleSetSessionTTL(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		TTLDays int `json:"ttl_days"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	days := req.TTLDays
	if days < 7 {
		days = 7
	}
	if days > 365 {
		days = 365
	}
	if err := s.store.SetSessionTTL(r.Context(), claims.UID, days); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ttl_days": days})
}

func resolveSavedDialogPeerKeyFromPayload(selfUID string, payload map[string]any) (peerKey string, peerID string, peerType uint8) {
	if payload != nil {
		if sp, _ := payload["saved_peer_id"].(string); strings.TrimSpace(sp) != "" {
			sp = strings.TrimSpace(sp)
			if pt := intFromAny(payload["saved_peer_type"]); pt == int(models.ChannelTypeGroup) {
				return "g:" + sp, sp, models.ChannelTypeGroup
			}
			if strings.HasPrefix(sp, "g:") || strings.HasPrefix(sp, "u:") {
				parts := strings.SplitN(sp, ":", 2)
				if parts[0] == "g" {
					return sp, parts[1], models.ChannelTypeGroup
				}
				return sp, parts[1], models.ChannelTypePerson
			}
			return "u:" + sp, sp, models.ChannelTypePerson
		}
		if chID, _ := payload["fwd_from_channel_id"].(string); strings.TrimSpace(chID) != "" {
			chID = strings.TrimSpace(chID)
			return "g:" + chID, chID, models.ChannelTypeGroup
		}
		if fUID, _ := payload["fwd_from_uid"].(string); strings.TrimSpace(fUID) != "" {
			fUID = strings.TrimSpace(fUID)
			return "u:" + fUID, fUID, models.ChannelTypePerson
		}
	}
	return "u:" + selfUID, selfUID, models.ChannelTypePerson
}

func savedDialogPeerKeyAliasesREST(peerKey string) []string {
	pk := strings.TrimSpace(peerKey)
	if pk == "" {
		return nil
	}
	if strings.HasPrefix(pk, "g:") || strings.HasPrefix(pk, "c:") {
		id := strings.TrimSpace(pk[2:])
		if id == "" {
			return []string{pk}
		}
		return []string{"g:" + id, "c:" + id, id}
	}
	if strings.HasPrefix(pk, "u:") {
		id := strings.TrimSpace(pk[2:])
		if id == "" {
			return []string{pk}
		}
		return []string{"u:" + id, id}
	}
	return []string{pk, "u:" + pk, "g:" + pk, "c:" + pk}
}

func (s *Server) canonicalSavedDialogPeerKeyREST(ctx *http.Request, raw string) string {
	pk := strings.TrimSpace(raw)
	if pk == "" {
		return ""
	}
	if strings.HasPrefix(pk, "c:") {
		return "g:" + strings.TrimPrefix(pk, "c:")
	}
	if strings.HasPrefix(pk, "g:") || strings.HasPrefix(pk, "u:") {
		return pk
	}
	if s != nil && s.store != nil {
		if g, err := s.store.GetGroup(ctx.Context(), pk); err == nil && g != nil {
			return "g:" + pk
		}
		if u, err := s.store.GetUserByUID(ctx.Context(), pk); err == nil && u != nil {
			return "u:" + pk
		}
	}
	return pk
}

func (s *Server) updateSavedPinOrderKV(ctx *http.Request, uid, canonicalKey string, aliases []string, pinned bool) {
	if s == nil || s.store == nil || uid == "" {
		return
	}
	aliasSet := make(map[string]bool, len(aliases))
	for _, a := range aliases {
		aliasSet[a] = true
	}
	var order []string
	if raw, err := s.store.GetSystemKV(ctx.Context(), "saved_pin_order:"+uid); err == nil && strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &order)
	}
	nextOrder := make([]string, 0, len(order)+1)
	if pinned && canonicalKey != "" {
		nextOrder = append(nextOrder, canonicalKey)
	}
	for _, k := range order {
		if k != "" && !aliasSet[k] {
			nextOrder = append(nextOrder, k)
		}
	}
	raw, _ := json.Marshal(nextOrder)
	_ = s.store.SetSystemKV(ctx.Context(), "saved_pin_order:"+uid, string(raw))
}

func (s *Server) handleDeleteSavedDialog(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_saved_messages") {
		return
	}
	claims := getClaims(r.Context())
	rawPeerKey := chi.URLParam(r, "peerKey")
	if unescaped, uErr := url.PathUnescape(rawPeerKey); uErr == nil {
		rawPeerKey = unescaped
	}
	peerKey := strings.TrimSpace(rawPeerKey)
	if peerKey == "" {
		writeErr(w, http.StatusBadRequest, "peerKey required")
		return
	}
	aliases := savedDialogPeerKeyAliasesREST(peerKey)
	aliasSet := make(map[string]bool, len(aliases))
	for _, ak := range aliases {
		aliasSet[ak] = true
	}
	selfKey := auditChannelKey(claims.UID, claims.UID, models.ChannelTypePerson)
	msgs, _, err := s.store.SearchMessagesV34(r.Context(), models.MessageSearchFilter{
		UserUID:     claims.UID,
		ChannelKey:  selfKey,
		ChannelType: models.ChannelTypePerson,
		Limit:       200,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var hideIDs []string
	for _, m := range msgs {
		var pm map[string]any
		_ = json.Unmarshal([]byte(m.PayloadJSON), &pm)
		pk, pid, _ := resolveSavedDialogPeerKeyFromPayload(claims.UID, pm)
		if aliasSet[pk] || aliasSet[pid] {
			hideIDs = append(hideIDs, m.MessageID)
		}
	}
	for _, mid := range hideIDs {
		_ = s.store.HideMessageForUser(r.Context(), claims.UID, selfKey, mid)
	}
	for _, ak := range aliases {
		_ = s.store.SetSavedDialogPinned(r.Context(), claims.UID, ak, false)
	}
	s.updateSavedPinOrderKV(r, claims.UID, "", aliases, false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted_count": len(hideIDs)})
}

func (s *Server) handleToggleSavedDialogPin(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_saved_messages") {
		return
	}
	claims := getClaims(r.Context())
	rawPeerKey := chi.URLParam(r, "peerKey")
	if unescaped, uErr := url.PathUnescape(rawPeerKey); uErr == nil {
		rawPeerKey = unescaped
	}
	rawPeerKey = strings.TrimSpace(rawPeerKey)
	if rawPeerKey == "" {
		writeErr(w, http.StatusBadRequest, "peerKey required")
		return
	}
	canonKey := s.canonicalSavedDialogPeerKeyREST(r, rawPeerKey)
	aliases := savedDialogPeerKeyAliasesREST(canonKey)
	if canonKey != rawPeerKey {
		aliases = append(aliases, savedDialogPeerKeyAliasesREST(rawPeerKey)...)
	}
	aliasSet := make(map[string]bool, len(aliases))
	dedupAliases := make([]string, 0, len(aliases))
	for _, ak := range aliases {
		if ak != "" && !aliasSet[ak] {
			aliasSet[ak] = true
			dedupAliases = append(dedupAliases, ak)
		}
	}
	var req struct {
		Pinned *bool `json:"pinned"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req)
	pinned := true
	if req.Pinned != nil {
		pinned = *req.Pinned
	} else {
		if existing, err := s.store.ListPinnedSavedDialogs(r.Context(), claims.UID); err == nil {
			for _, pk := range existing {
				if aliasSet[pk] {
					pinned = false
					break
				}
			}
		}
	}
	if !pinned {
		var firstErr error
		for _, ak := range dedupAliases {
			if err := s.store.SetSavedDialogPinned(r.Context(), claims.UID, ak, false); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if firstErr != nil {
			writeErr(w, http.StatusInternalServerError, firstErr.Error())
			return
		}
	} else {
		for _, ak := range dedupAliases {
			if ak != canonKey {
				_ = s.store.SetSavedDialogPinned(r.Context(), claims.UID, ak, false)
			}
		}
		if err := s.store.SetSavedDialogPinned(r.Context(), claims.UID, canonKey, true); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.updateSavedPinOrderKV(r, claims.UID, canonKey, dedupAliases, pinned)
	s.pushUserSyncEvent(claims.UID, "saved_dialog.pinned", map[string]any{
		"peer_key": canonKey,
		"pinned":   pinned,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peer_key": canonKey, "pinned": pinned})
}

type peerTranslationPref struct {
	Disabled      bool `json:"disabled"`
	AutoTranslate bool `json:"auto_translate"`
}

func PeerTranslationKVKey(uid, channelID string, channelType uint8) string {
	return fmt.Sprintf("peer_translations:%s:%d:%s", uid, channelType, strings.TrimSpace(channelID))
}

func ContentSettingsKVKey(uid string) string {
	return "content_settings:" + strings.TrimSpace(uid)
}

func (s *Server) handleGetPeerTranslations(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	chID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	chType := uint8(models.ChannelTypePerson)
	if v, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("channel_type"))); err == nil && v == int(models.ChannelTypeGroup) {
		chType = models.ChannelTypeGroup
	}
	var pref peerTranslationPref
	if chID != "" {
		if raw, err := s.store.GetSystemKV(r.Context(), PeerTranslationKVKey(claims.UID, chID, chType)); err == nil && raw != "" {
			_ = json.Unmarshal([]byte(raw), &pref)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"channel_id":     chID,
		"channel_type":   chType,
		"disabled":       pref.Disabled,
		"auto_translate": pref.AutoTranslate,
	})
}

func (s *Server) handleSetPeerTranslations(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		ChannelID     string `json:"channel_id"`
		ChannelType   uint8  `json:"channel_type"`
		Disabled      *bool  `json:"disabled"`
		AutoTranslate *bool  `json:"auto_translate"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	chID := strings.TrimSpace(req.ChannelID)
	if chID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id required")
		return
	}
	chType := req.ChannelType
	if chType != models.ChannelTypeGroup {
		chType = models.ChannelTypePerson
	}
	key := PeerTranslationKVKey(claims.UID, chID, chType)
	var pref peerTranslationPref
	if raw, err := s.store.GetSystemKV(r.Context(), key); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &pref)
	}
	if req.Disabled != nil {
		pref.Disabled = *req.Disabled
	}
	if req.AutoTranslate != nil {
		pref.AutoTranslate = *req.AutoTranslate
	}
	rawBytes, _ := json.Marshal(pref)
	if err := s.store.SetSystemKV(r.Context(), key, string(rawBytes)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.pushUserSyncEvent(claims.UID, "peer.translations_updated", map[string]any{
		"channel_id":     chID,
		"channel_type":   chType,
		"disabled":       pref.Disabled,
		"auto_translate": pref.AutoTranslate,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"channel_id":     chID,
		"channel_type":   chType,
		"disabled":       pref.Disabled,
		"auto_translate": pref.AutoTranslate,
	})
}

func (s *Server) handleGetContentSettings(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var settings struct {
		SensitiveEnabled bool `json:"sensitive_enabled"`
	}
	if raw, err := s.store.GetSystemKV(r.Context(), ContentSettingsKVKey(claims.UID)); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &settings)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sensitive_enabled":   settings.SensitiveEnabled,
		"sensitive_can_change": true,
	})
}

func (s *Server) handleSetContentSettings(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		SensitiveEnabled bool `json:"sensitive_enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	rawBytes, _ := json.Marshal(map[string]any{"sensitive_enabled": req.SensitiveEnabled})
	if err := s.store.SetSystemKV(r.Context(), ContentSettingsKVKey(claims.UID), string(rawBytes)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"sensitive_enabled":   req.SensitiveEnabled,
		"sensitive_can_change": true,
	})
}

func (s *Server) pushUserSyncEvent(uid, eventType string, payload map[string]any) {
	if s == nil || s.hub == nil || uid == "" || eventType == "" {
		return
	}
	raw, _ := json.Marshal(payload)
	s.hub.PushToUIDs([]string{uid}, wshub.Event{
		Type:      eventType,
		FromUID:   uid,
		TargetUID: uid,
		Payload:   raw,
		Timestamp: time.Now().UnixMilli(),
	})
}

// buildGroupedSavedDialogs groups self-chat saved messages by saved_peer_id and merges SavedDialogPins.
func (s *Server) buildGroupedSavedDialogs(ctx *http.Request, claims *Claims) ([]map[string]any, error) {
	selfKey := auditChannelKey(claims.UID, claims.UID, models.ChannelTypePerson)
	msgs, _, err := s.store.SearchMessagesV34(ctx.Context(), models.MessageSearchFilter{
		UserUID:     claims.UID,
		ChannelKey:  selfKey,
		ChannelType: models.ChannelTypePerson,
		Limit:       200,
	})
	if err != nil {
		return nil, err
	}
	pinnedSet := map[string]int{}
	if pins, pErr := s.store.ListPinnedSavedDialogs(ctx.Context(), claims.UID); pErr == nil {
		for idx, pk := range pins {
			order := idx + 1
			for _, ak := range savedDialogPeerKeyAliasesREST(pk) {
				if pinnedSet[ak] == 0 {
					pinnedSet[ak] = order
				}
			}
		}
	}
	type grpEntry struct {
		peerKey  string
		peerID   string
		peerType uint8
		lastMsg  models.AuditMessage
		count    int
		pinOrder int
		isPinned bool
	}
	grouped := map[string]*grpEntry{}
	for _, m := range msgs {
		var pm map[string]any
		_ = json.Unmarshal([]byte(m.PayloadJSON), &pm)
		pk, pid, pt := resolveSavedDialogPeerKeyFromPayload(claims.UID, pm)
		ent, ok := grouped[pk]
		if !ok {
			po := pinnedSet[pk]
			if po == 0 && pt == models.ChannelTypeGroup {
				po = pinnedSet["c:"+pid]
			}
			if po == 0 {
				po = pinnedSet[pid]
			}
			grouped[pk] = &grpEntry{
				peerKey:  pk,
				peerID:   pid,
				peerType: pt,
				lastMsg:  m,
				count:    1,
				pinOrder: po,
				isPinned: po > 0,
			}
		} else {
			ent.count++
			if m.CreatedAt.After(ent.lastMsg.CreatedAt) {
				ent.lastMsg = m
			}
		}
	}
	list := make([]*grpEntry, 0, len(grouped))
	for _, ent := range grouped {
		list = append(list, ent)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].isPinned != list[j].isPinned {
			return list[i].isPinned
		}
		if list[i].isPinned && list[i].pinOrder != list[j].pinOrder {
			return list[i].pinOrder < list[j].pinOrder
		}
		return list[i].lastMsg.CreatedAt.After(list[j].lastMsg.CreatedAt)
	})
	out := make([]map[string]any, 0, len(list))
	for _, ent := range list {
		out = append(out, map[string]any{
			"peer_key":      ent.peerKey,
			"peer_id":       ent.peerID,
			"peer_type":     ent.peerType,
			"is_pinned":     ent.isPinned,
			"last_message":  ent.lastMsg,
			"message_count": ent.count,
		})
	}
	return out, nil
}
