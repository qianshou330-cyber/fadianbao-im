package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
)

func (s *Server) mountV3Routes(pr chi.Router) {
	// Account Profile & Multi-Device Session Management
	pr.Patch("/api/v1/account/profile", s.handleUpdateProfile)
	pr.Get("/api/v1/account/sessions", s.handleListSessions)
	pr.Delete("/api/v1/account/sessions/{sessionID}", s.handleRevokeSession)
	pr.Post("/api/v1/account/sessions/revoke-others", s.handleRevokeOtherSessions)

	// Online Presence & Typing Indicators
	pr.Get("/api/v1/presence", s.handleGetPresence)
	pr.Post("/api/v1/presence/typing", s.handleTypingStatus)

	// Multi-Pinned Messages & Auto-Delete Timer
	pr.Get("/api/v1/channels/pins", s.handleListChannelPins)
	pr.Post("/api/v1/channels/pins", s.handleAddChannelPin)
	pr.Delete("/api/v1/channels/pins/{messageID}", s.handleRemoveChannelPin)
	pr.Post("/api/v1/channels/auto-delete", s.handleSetAutoDelete)

	// Link Rich Preview (SSRF-protected)
	pr.Get("/api/v1/links/preview", s.handleLinkPreview)

	// Groups, Channels, Invite Links & Forum Topics
	pr.Patch("/api/v1/groups/{groupID}/settings", s.handleUpdateGroupSettings)
	pr.Get("/api/v1/groups/{groupID}/admin-log", s.handleGetGroupAdminLog)
	pr.Post("/api/v1/groups/join/{inviteSlug}", s.handleJoinGroupByInvite)
	pr.Delete("/api/v1/groups/{groupID}/members/{uid}", s.handleRemoveGroupMember)
	pr.Get("/api/v1/groups/{groupID}/topics", s.handleListForumTopics)
	pr.Post("/api/v1/groups/{groupID}/topics", s.handleCreateForumTopic)
	pr.Patch("/api/v1/groups/{groupID}/topics/{topicID}", s.handleUpdateForumTopic)

	// Broadcast Channels Views & Post Comments
	pr.Post("/api/v1/channels/views", s.handleIncrementViews)
	pr.Get("/api/v1/channels/{channelID}/posts/{postMsgID}/comments", s.handleListChannelComments)
	pr.Post("/api/v1/channels/{channelID}/posts/{postMsgID}/comments", s.handleAddChannelComment)

	// WebRTC 1v1 Audio/Video Calls & Screen Share Signaling
	pr.Get("/api/v1/calls/ice-servers", s.handleGetICEServers)
	pr.Post("/api/v1/calls/signal", s.handleCallSignal)
}

// EnsureTestAccounts seeds two ordinary friend accounts (test01 & test02) plus
// a shared test group when SEED_TEST_ACCOUNTS=true so users can immediately test
// real-time two-device online chat out of the box.
func (s *Server) EnsureTestAccounts(ctx context.Context) error {
	if !s.cfg.SeedTestAccounts {
		return nil
	}
	pass := s.cfg.TestAccountPassword
	if len(pass) < 6 {
		pass = "Test123456!"
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	seeds := []struct {
		uid      string
		username string
		nickname string
		bio      string
	}{
		{"u_test01", "test01", "测试一号", "发电报测试账号 #1（普通用户）"},
		{"u_test02", "test02", "测试二号", "发电报测试账号 #2（普通用户）"},
	}

	var uids []string
	for _, seed := range seeds {
		ex, err := s.store.GetUserByUsernameOrPhone(ctx, seed.username)
		if err == nil {
			uids = append(uids, ex.UID)
			continue
		}
		u := &models.User{
			UID:           seed.uid,
			Username:      seed.username,
			Nickname:      seed.nickname,
			Bio:           seed.bio,
			PasswordHash:  string(hash),
			Role:          models.RoleMember,
			Status:        "active",
			OnlinePrivacy: "everyone",
		}
		if err := s.store.CreateUser(ctx, u); err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
		uids = append(uids, u.UID)
	}

	if len(uids) == 2 {
		_ = s.store.AddFriend(ctx, uids[0], uids[1], "")
		_ = s.store.AddFriend(ctx, uids[1], uids[0], "")

		const testGroupID = "g_fdb_test_room"
		if _, err := s.store.GetGroup(ctx, testGroupID); err != nil {
			g := &models.Group{
				GroupID:      testGroupID,
				Name:         "发电报在线测试群",
				Kind:         models.GroupKindGroup,
				Description:  "用于 test01 与 test02 体验在线群聊、高清原图、视频秒开与音视频通话",
				OwnerUID:     uids[0],
				Announcement: "欢迎使用发电报！支持高清原图、视频秒开、动态贴纸与音视频通话。",
				InviteSlug:   "fdb-test-room",
				MemberUIDs:   uids,
			}
			_ = s.store.CreateGroup(ctx, g)
			_ = s.hub.UpsertChannel(ctx, testGroupID, models.ChannelTypeGroup, uids)
			_ = s.store.CreateForumTopic(ctx, &models.ForumTopic{
				TopicID:    "t_general",
				GroupID:    testGroupID,
				Title:      "综合大厅",
				IconEmoji:  "💬",
				IconColor:  "#40A7E3",
				CreatorUID: uids[0],
				IsPinned:   true,
			})
			_ = s.store.CreateForumTopic(ctx, &models.ForumTopic{
				TopicID:    "t_media",
				GroupID:    testGroupID,
				Title:      "原图与文件联调",
				IconEmoji:  "🖼️",
				IconColor:  "#22C55E",
				CreatorUID: uids[0],
			})
		}
		log.Printf("Seeded 2 ready-to-chat ordinary accounts: test01 & test02 (mutual friends + group %s)", testGroupID)
	}
	return nil
}

// StartExpirySweeper periodically deletes auto-delete messages past their ExpiresAt
// as well as group/private messages older than the configured retention days,
// revokes stale 365-day sessions, prunes SMS maps, and notifies online clients via WebSocket.
func (s *Server) StartExpirySweeper(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	tickCount := 0
	nowInit := time.Now()
	s.runRetentionSweep(ctx, nowInit)
	_, _ = s.store.RevokeStaleSessions(ctx, nowInit.Add(-jwtSessionTTL))
	s.CleanupExpiredArchiveStories(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			tickCount++
			if expired, err := s.store.DeleteExpiredMessages(ctx, now); err == nil && len(expired) > 0 {
				s.broadcastDeletedMessages(ctx, expired, "auto_delete_expired")
			}
			// Run global group/private retention cleanup every 60 seconds.
			if tickCount%6 == 0 {
				s.runRetentionSweep(ctx, now)
			}
			// Revoke 365-day stale sessions and prune SMS memory maps every 10 minutes.
			if tickCount%60 == 0 {
				_, _ = s.store.RevokeStaleSessions(ctx, now.Add(-jwtSessionTTL))
				if s.sms != nil {
					s.sms.Prune()
				}
			}
			// D6: Clean up expired non-pinned archive stories (>30d) + OSS media once per hour.
			if tickCount%360 == 0 {
				s.CleanupExpiredArchiveStories(ctx)
			}
		}
	}
}

// StartHousekeepingLoop (SRV-21 Strategy 2A) runs a safe low-load background housekeeping job
// once 5 minutes after boot and daily thereafter, pruning ONLY:
// (a) expired temporary MTProto auth keys;
// (b) revoked or >30-day inactive user_sessions (never touching active sessions within 30 days);
// (c) watchdog_runs older than 14 days.
// NEVER touches messages, users, groups, or stories.
func (s *Server) StartHousekeepingLoop(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(15 * time.Second):
	}
	s.RunSafeHousekeeping(ctx, time.Now().UTC())

	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.RunSafeHousekeeping(ctx, now.UTC())
		}
	}
}

// RunSafeHousekeeping drains up to 20 bounded batches (500 rows/batch) of safe housekeeping deletions.
func (s *Server) RunSafeHousekeeping(ctx context.Context, now time.Time) models.HousekeepingResult {
	var total models.HousekeepingResult
	if s == nil || s.store == nil {
		return total
	}
	const batchLimit = 500
	for i := 0; i < 20; i++ {
		if ctx.Err() != nil {
			break
		}
		res, err := s.store.RunSafeHousekeepingBatch(ctx, now, batchLimit)
		if err != nil {
			log.Printf("[housekeeping] batch %d error: %v", i+1, err)
			break
		}
		total.PrunedTempAuthKeys += res.PrunedTempAuthKeys
		total.PrunedUserSessions += res.PrunedUserSessions
		total.PrunedWatchdogRuns += res.PrunedWatchdogRuns
		if res.PrunedTempAuthKeys < batchLimit && res.PrunedUserSessions < batchLimit && res.PrunedWatchdogRuns < batchLimit {
			break
		}
	}
	if total.PrunedTempAuthKeys > 0 || total.PrunedUserSessions > 0 || total.PrunedWatchdogRuns > 0 {
		log.Printf("[housekeeping] pruned temp_auth_keys=%d user_sessions=%d watchdog_runs=%d",
			total.PrunedTempAuthKeys, total.PrunedUserSessions, total.PrunedWatchdogRuns)
	}
	return total
}

// CleanupExpiredArchiveStories deletes non-pinned stories whose expires_at is older than
// story_archive_retention_days (default 30) and reclaims any unreferenced local + OSS media objects.
// Pinned profile stories (is_pinned = TRUE) are NEVER deleted.
func (s *Server) CleanupExpiredArchiveStories(ctx context.Context) int {
	if s == nil || s.store == nil {
		return 0
	}
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return 0
	}
	retentionDays := models.EffectiveStoryArchiveRetentionDays(settings)
	cutoff := time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	totalDeleted := 0
	for i := 0; i < 5; i++ {
		removed, delErr := s.store.DeleteExpiredNonPinnedStories(ctx, cutoff, 500)
		if delErr != nil || len(removed) == 0 {
			break
		}
		totalDeleted += len(removed)
		var cand []string
		for _, st := range removed {
			if st.MediaFileID != "" {
				cand = append(cand, st.MediaFileID)
			}
			if st.ThumbFileID != "" {
				cand = append(cand, st.ThumbFileID)
			}
			if fid := extractMediaFileIDFromURLAPI(st.MediaURL); fid != "" {
				cand = append(cand, fid)
			}
			if fid := extractMediaFileIDFromURLAPI(st.ThumbURL); fid != "" {
				cand = append(cand, fid)
			}
		}
		if len(cand) > 0 {
			s.cleanupUnreferencedMediaFileIDs(ctx, cand)
		}
		if len(removed) < 500 {
			break
		}
	}
	return totalDeleted
}

func (s *Server) runRetentionSweep(ctx context.Context, now time.Time) {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return
	}
	if settings.GroupMessageRetentionDays <= 0 && settings.PrivateMessageRetentionDays <= 0 {
		return
	}
	// Drain up to 5 batches (5,000 rows) per sweep cycle to stay responsive under heavy history.
	for i := 0; i < 5; i++ {
		deleted, err := s.store.DeleteMessagesByRetention(ctx, now, settings.GroupMessageRetentionDays, settings.PrivateMessageRetentionDays)
		if err != nil || len(deleted) == 0 {
			return
		}
		s.broadcastDeletedMessages(ctx, deleted, "retention_policy_expired")
		if len(deleted) < 1000 {
			return
		}
	}
}

var mediaFileIDRe = regexp.MustCompile(`/api/v1/media/([A-Za-z0-9_-]+)`)

func extractMediaFileIDsFromPayload(payloadJSON string) []string {
	if payloadJSON == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var ids []string
	add := func(fid string) {
		fid = strings.TrimSpace(fid)
		if fid == "" {
			return
		}
		if _, dup := seen[fid]; dup {
			return
		}
		seen[fid] = struct{}{}
		ids = append(ids, fid)
	}
	var obj map[string]any
	if json.Unmarshal([]byte(payloadJSON), &obj) == nil {
		extractObj := func(m map[string]any) {
			for _, k := range []string{"file_id", "media_file_id", "thumb_file_id"} {
				if v, ok := m[k].(string); ok {
					add(v)
				}
			}
		}
		extractObj(obj)
		if rawItems, ok := obj["items"].([]any); ok {
			for _, it := range rawItems {
				if itMap, ok := it.(map[string]any); ok {
					extractObj(itMap)
				}
			}
		}
	}
	for _, match := range mediaFileIDRe.FindAllStringSubmatch(payloadJSON, -1) {
		if len(match) >= 2 {
			add(match[1])
		}
	}
	return ids
}

func (s *Server) cleanupUnreferencedMediaForMessages(ctx context.Context, expired []models.AuditMessage) {
	if len(expired) == 0 {
		return
	}
	var candidateIDs []string
	for _, m := range expired {
		candidateIDs = append(candidateIDs, extractMediaFileIDsFromPayload(m.PayloadJSON)...)
	}
	s.cleanupUnreferencedMediaFileIDs(ctx, candidateIDs)
}

func (s *Server) cleanupUnreferencedMediaFileIDs(ctx context.Context, candidateIDs []string) {
	if len(candidateIDs) == 0 {
		return
	}
	deletedFiles, err := s.store.DeleteUnreferencedMediaFiles(ctx, candidateIDs)
	if err != nil || len(deletedFiles) == 0 {
		return
	}
	mediaDir := strings.TrimSpace(s.cfg.MediaDir)
	absMediaDir, absErr := filepath.Abs(mediaDir)
	absPrefix := ""
	if mediaDir != "" && absErr == nil {
		absPrefix = absMediaDir + string(os.PathSeparator)
	}
	for i := range deletedFiles {
		mf := deletedFiles[i]
		// Only remove physical blobs if no remaining media_files row still references the shared key.
		for _, rel := range []string{mf.StorageKey, mf.TranscodedKey, mf.ThumbKey, mf.PreviewKey, mf.PosterKey} {
			rel = filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
			if rel == "" || rel == "." || strings.HasPrefix(rel, "..") || strings.HasPrefix(rel, "/") {
				continue
			}
			if refs, rErr := s.store.CountMediaStorageKeyRefs(ctx, rel, mf.FileID); rErr == nil && refs > 0 {
				continue
			}
			if absPrefix != "" {
				full := filepath.Join(absMediaDir, filepath.FromSlash(rel))
				if absFull, err := filepath.Abs(full); err == nil && strings.HasPrefix(absFull, absPrefix) {
					_ = os.Remove(absFull)
				}
			}
			if ossStore := s.getMediaOSS(); ossStore != nil {
				_ = ossStore.DeleteObject(ctx, rel)
			}
		}
	}
}

func (s *Server) broadcastDeletedMessages(ctx context.Context, expired []models.AuditMessage, reason string) {
	if len(expired) == 0 {
		return
	}
	// Clean up unreferenced media records & disk files for deleted messages.
	s.cleanupUnreferencedMediaForMessages(ctx, expired)

	type batchKey struct {
		channelID   string
		channelType uint8
	}
	type batchData struct {
		msgIDs   []string
		tgMsgIDs []int
		fromUID  string
	}
	order := make([]batchKey, 0)
	batches := make(map[batchKey]*batchData)
	for _, m := range expired {
		k := batchKey{channelID: m.ChannelID, channelType: m.ChannelType}
		b, ok := batches[k]
		if !ok {
			b = &batchData{fromUID: m.FromUID}
			batches[k] = b
			order = append(order, k)
		}
		b.msgIDs = append(b.msgIDs, m.MessageID)
		if m.TGMsgID > 0 {
			b.tgMsgIDs = append(b.tgMsgIDs, m.TGMsgID)
		}
	}

	nowMS := time.Now().UnixMilli()
	for _, k := range order {
		b := batches[k]
		firstID := ""
		if len(b.msgIDs) > 0 {
			firstID = b.msgIDs[0]
		}
		payloadMap := map[string]any{
			"message_id":   firstID,
			"message_ids":  b.msgIDs,
			"channel_id":   k.channelID,
			"channel_type": k.channelType,
			"reason":       reason,
		}
		if len(b.tgMsgIDs) > 0 {
			payloadMap["tg_msg_ids"] = b.tgMsgIDs
		}
		payload, _ := json.Marshal(payloadMap)
		ev := wshub.Event{
			Type:        "message.deleted",
			ChannelID:   k.channelID,
			ChannelType: k.channelType,
			Payload:     payload,
			Timestamp:   nowMS,
		}
		var recipients []string
		if k.channelType == models.ChannelTypeGroup {
			recipients, _ = s.store.ListGroupMemberUIDs(ctx, k.channelID)
		} else if strings.HasPrefix(k.channelID, "p:") {
			parts := strings.Split(k.channelID, ":")
			if len(parts) == 3 {
				if parts[1] == parts[2] {
					recipients = []string{parts[1]}
				} else {
					recipients = []string{parts[1], parts[2]}
				}
			}
		} else if b.fromUID != "" {
			recipients = []string{b.fromUID}
		}
		if len(recipients) > 0 && s.hub != nil {
			s.hub.PushToUIDs(recipients, ev)
		}
	}
}

// handleWebSocket upgrades `/ws?token=<jwt>` to a live full-duplex IM & WebRTC signaling channel.
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.URL.Query().Get("token"))
	if rawToken == "" {
		hdr := r.Header.Get("Authorization")
		if strings.HasPrefix(hdr, "Bearer ") {
			rawToken = strings.TrimPrefix(hdr, "Bearer ")
		}
	}
	if rawToken == "" {
		writeErr(w, http.StatusUnauthorized, "missing ws token")
		return
	}
	claims, err := s.parseHS256Claims(rawToken)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid ws token")
		return
	}
	u, err := s.store.GetUserByUID(r.Context(), claims.UID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusServiceUnavailable, "service temporarily unavailable")
			return
		}
		writeErr(w, http.StatusUnauthorized, "account not found")
		return
	}
	if u == nil {
		writeErr(w, http.StatusUnauthorized, "account not found")
		return
	}
	if u.IsFrozen() {
		writeFrozenAccountError(w)
		return
	}
	if u.Status != "active" {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "账号已被管理员禁用",
			"code":  "ACCOUNT_BANNED",
		})
		return
	}
	if claims.SessionID != "" {
		revoked, revErr := s.store.IsSessionRevoked(r.Context(), claims.SessionID)
		if revErr != nil {
			writeErr(w, http.StatusServiceUnavailable, "service temporarily unavailable")
			return
		}
		if revoked {
			writeErr(w, http.StatusUnauthorized, "session revoked")
			return
		}
		s.touchSessionThrottled(r.Context(), claims.SessionID)
	}

	// Attach user's group IDs in O(G) without loading 50,000-member arrays!
	groupIDs, _ := s.store.ListGroupIDsForUser(r.Context(), claims.UID)

	sid := claims.SessionID
	if sid == "" {
		sid = "ws_" + randomHex(6)
	}
	platform := strings.TrimSpace(r.URL.Query().Get("platform"))
	if platform == "" {
		platform = "web"
	}

	s.hub.ServeWSConn(w, r, claims.UID, sid, platform, groupIDs, s.handleWSClientFrameConn)
}

func (s *Server) handleWSClientFrame(uid, sessionID string, raw []byte) {
	s.handleWSClientFrameConn(nil, uid, sessionID, raw)
}

func (s *Server) handleWSClientFrameConn(cc *wshub.ClientConn, uid, sessionID string, raw []byte) {
	var frame struct {
		Type        string          `json:"type"`
		ChannelID   string          `json:"channel_id"`
		ChannelType uint8           `json:"channel_type"`
		TargetUID   string          `json:"target_uid"`
		Action      string          `json:"action"`
		UIDs        []string        `json:"uids"`
		Payload     json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return
	}
	ctx := context.Background()
	switch frame.Type {
	case "ping":
		s.touchSessionThrottled(ctx, sessionID)
		pongEvt := wshub.Event{
			Type:      "pong",
			TargetUID: uid,
			Timestamp: time.Now().UnixMilli(),
		}
		if cc != nil {
			cc.SendEvent(pongEvt)
		} else {
			s.hub.PushToUIDs([]string{uid}, pongEvt)
		}
	case "presence.subscribe":
		wsClaims := s.claimsForUID(ctx, uid)
		if !s.checkFeature(ctx, wsClaims, "allow_online_presence") {
			return
		}
		// P0-D5: Deduplicate and hard-truncate BEFORE issuing any DB lookup!
		const maxPresenceSubscribeUIDs = 100
		deduped := make([]string, 0, min(len(frame.UIDs), maxPresenceSubscribeUIDs))
		seenTarget := make(map[string]struct{}, min(len(frame.UIDs), maxPresenceSubscribeUIDs))
		for _, rawTarget := range frame.UIDs {
			t := strings.TrimSpace(rawTarget)
			if t == "" {
				continue
			}
			if _, dup := seenTarget[t]; dup {
				continue
			}
			seenTarget[t] = struct{}{}
			deduped = append(deduped, t)
			if len(deduped) >= maxPresenceSubscribeUIDs {
				break
			}
		}
		viewer := s.viewerUser(ctx, wsClaims)
		isAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
		allowedTargets := make([]string, 0, len(deduped))
		for _, targetUID := range deduped {
			if isAdmin || targetUID == uid {
				allowedTargets = append(allowedTargets, targetUID)
				continue
			}
			if s.store.IsBlocked(ctx, targetUID, uid) {
				continue
			}
			if targetUser, err := s.store.GetUserByUID(ctx, targetUID); err == nil && targetUser != nil {
				if !s.canViewUserLastSeen(ctx, viewer, targetUser) {
					continue
				}
			}
			allowedTargets = append(allowedTargets, targetUID)
		}
		status := s.hub.SubscribePresence(uid, allowedTargets)
		if s.mtprotoUserOnlineFn != nil {
			for _, target := range allowedTargets {
				if target != "" && s.mtprotoUserOnlineFn(target) {
					status[target] = true
				}
			}
		}
		payload, _ := json.Marshal(map[string]any{"online": status})
		s.hub.PushToUIDs([]string{uid}, wshub.Event{
			Type:      "presence.snapshot",
			TargetUID: uid,
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	case "typing":
		if len(raw) > 16<<10 || (cc != nil && !cc.AllowSignalFrame(len(raw))) {
			return
		}
		wsClaims := s.claimsForUID(ctx, uid)
		if !s.checkFeature(ctx, wsClaims, "allow_typing_indicator") {
			return
		}
		if u, err := s.store.GetUserByUID(ctx, uid); err == nil && u != nil && u.IsMuted(time.Now()) {
			return
		}
		s.broadcastTyping(uid, frame.ChannelID, frame.ChannelType, frame.Action)
	case "call.signal":
		if len(raw) > 16<<10 || (cc != nil && !cc.AllowSignalFrame(len(raw))) {
			return
		}
		if frame.TargetUID != "" {
			wsClaims := s.claimsForUID(ctx, uid)
			if code, _ := s.validateCallPeerAccess(ctx, wsClaims, frame.TargetUID); code != 0 {
				return
			}
			var sigMeta struct {
				Kind       string `json:"kind"`
				Media      string `json:"media"`
				IsVideo    bool   `json:"is_video"`
				Screen     bool   `json:"screen"`
				SignalType string `json:"signal_type"`
			}
			_ = json.Unmarshal(frame.Payload, &sigMeta)
			isOffer := strings.EqualFold(sigMeta.Kind, "offer") || strings.EqualFold(sigMeta.SignalType, "offer") ||
				strings.EqualFold(sigMeta.Kind, "invite") || strings.EqualFold(sigMeta.SignalType, "invite")
			if isOffer {
				if sigMeta.Screen || strings.EqualFold(sigMeta.Media, "screen") {
					if !s.checkFeature(ctx, wsClaims, "allow_screen_share") {
						return
					}
				} else if sigMeta.IsVideo || strings.EqualFold(sigMeta.Media, "video") {
					if !s.checkFeature(ctx, wsClaims, "allow_video_call") {
						return
					}
				} else if !s.checkFeature(ctx, wsClaims, "allow_voice_call") {
					return
				}
			}
			s.hub.PushToUIDs([]string{frame.TargetUID}, wshub.Event{
				Type:      "call.signal",
				FromUID:   uid,
				TargetUID: frame.TargetUID,
				Payload:   frame.Payload,
				Timestamp: time.Now().UnixMilli(),
			})
		}
	}
}

func (s *Server) broadcastTyping(fromUID, channelID string, channelType uint8, action string) {
	if channelID == "" {
		return
	}
	ctx := context.Background()
	if channelType == models.ChannelTypePerson {
		if models.IsSystemUser(channelID, "") || s.store.IsBlocked(ctx, channelID, fromUID) || s.store.IsBlocked(ctx, fromUID, channelID) {
			return
		}
	} else if channelType == models.ChannelTypeGroup {
		if !s.store.IsGroupMember(ctx, channelID, fromUID) || s.store.IsGroupBanned(ctx, channelID, fromUID) {
			return
		}
	}
	if action == "" {
		action = "typing"
	}
	payload, _ := json.Marshal(map[string]any{
		"from_uid":     fromUID,
		"channel_id":   channelID,
		"channel_type": channelType,
		"action":       action,
	})
	evt := wshub.Event{
		Type:        "typing.update",
		ChannelID:   channelID,
		ChannelType: channelType,
		FromUID:     fromUID,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	}
	if channelType == models.ChannelTypePerson {
		s.hub.PushToUIDs([]string{channelID}, evt)
		return
	}
	// Zero-DB O(online) delivery for 50k+ mega-groups!
	s.hub.PushToGroupOnline(channelID, fromUID, evt)
}

func (s *Server) resolvedWSURL(r *http.Request) string {
	if s.cfg.PublicWSURL != "" {
		return s.cfg.PublicWSURL
	}
	scheme := "ws"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "wss"
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1:" + s.cfg.Port
	}
	return scheme + "://" + host + "/ws"
}

// --- Profile & Multi-Device Session Handlers ---

func (s *Server) broadcastUserUpdated(ctx context.Context, u *models.User) {
	if u == nil || s.hub == nil {
		return
	}
	avatarUpdated := strings.TrimSpace(u.AvatarURL) != "" || strings.TrimSpace(u.AvatarPhotoID) != "" || strings.TrimSpace(u.VideoFileID) != ""
	userPayload := map[string]any{
		"uid":            u.UID,
		"username":       u.Username,
		"nickname":       u.Nickname,
		"bio":            u.Bio,
		"avatar_updated": avatarUpdated,
	}
	payload, _ := json.Marshal(map[string]any{
		"user":           userPayload,
		"uid":            u.UID,
		"username":       u.Username,
		"nickname":       u.Nickname,
		"bio":            u.Bio,
		"avatar_updated": avatarUpdated,
	})
	evt := wshub.Event{
		Type:      "user.updated",
		FromUID:   u.UID,
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	}
	uid := u.UID
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		targets := []string{uid}
		if contacts, err := s.store.ListContacts(bgCtx, uid); err == nil {
			for _, c := range contacts {
				if c.UID != "" {
					targets = append(targets, c.UID)
				}
			}
		}
		if groupIDs, err := s.store.ListGroupIDsForUser(bgCtx, uid); err == nil {
			for _, gid := range groupIDs {
				if memberUIDs, mErr := s.store.ListGroupMemberUIDs(bgCtx, gid); mErr == nil {
					targets = append(targets, memberUIDs...)
				}
			}
		}
		deduped := dedupStrings(targets)
		// Only push user profile updates to currently online peers (WS or MTProto, plus self if online).
		onlinePeers := make([]string, 0, len(deduped))
		for _, t := range deduped {
			if t == "" {
				continue
			}
			if s.isUserOnline(t) {
				onlinePeers = append(onlinePeers, t)
			}
		}
		if len(onlinePeers) == 0 {
			return
		}
		// Single batched block lookup instead of O(N) sequential IsBlocked DB calls.
		blockedSet := make(map[string]struct{})
		if blockedUsers, bErr := s.store.ListBlockedUsers(bgCtx, uid); bErr == nil {
			for _, bu := range blockedUsers {
				if bu.UID != "" {
					blockedSet[bu.UID] = struct{}{}
				}
			}
		}
		filtered := make([]string, 0, len(onlinePeers))
		for _, t := range onlinePeers {
			if t != uid {
				if _, isBlocked := blockedSet[t]; isBlocked {
					continue
				}
			}
			filtered = append(filtered, t)
		}
		if len(filtered) > 0 {
			s.hub.PushToUIDs(filtered, evt)
		}
	}()
}

func (s *Server) broadcastGroupUpdated(ctx context.Context, g *models.Group) {
	s.broadcastGroupUpdatedForTarget(ctx, g, "")
}

func (s *Server) broadcastGroupUpdatedForTarget(_ context.Context, g *models.Group, targetUID string) {
	if g == nil || s.hub == nil {
		return
	}
	gCopy := *g
	gCopy.InviteSlug = ""
	gCopy.BannedUIDs = nil
	s.hydrateGroupMedia(&gCopy)
	body := map[string]any{
		"group": &gCopy,
	}
	if tid := strings.TrimSpace(targetUID); tid != "" {
		body["target_uid"] = tid
	}
	payload, _ := json.Marshal(body)
	s.hub.PushToGroupOnline(gCopy.GroupID, "", wshub.Event{
		Type:        "group.updated",
		ChannelID:   gCopy.GroupID,
		ChannelType: models.ChannelTypeGroup,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})
}

func (s *Server) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Nickname           *string  `json:"nickname"`
		Bio                *string  `json:"bio"`
		AvatarURL          *string  `json:"avatar_url"`
		VideoFileID        *string  `json:"video_file_id"`
		AvatarVideoURL     *string  `json:"avatar_video_url"`
		VideoStartTS       *float64 `json:"video_start_ts"`
		AvatarVideoStartTS *float64 `json:"avatar_video_start_ts"`
		VideoEmojiMarkup   *string  `json:"video_emoji_markup"`
		OnlinePrivacy      *string  `json:"online_privacy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if (req.Nickname != nil || req.Bio != nil) && !s.requireFeature(w, r, "allow_change_profile") {
		return
	}
	avatarChanged := req.AvatarURL != nil || req.VideoFileID != nil || req.AvatarVideoURL != nil
	if avatarChanged && !s.requireFeature(w, r, "allow_change_avatar") {
		return
	}
	if avatarChanged {
		var reqVideoFID, reqVideoURL string
		if req.VideoFileID != nil {
			reqVideoFID = strings.TrimSpace(*req.VideoFileID)
		}
		if req.AvatarVideoURL != nil {
			reqVideoURL = strings.TrimSpace(*req.AvatarVideoURL)
		}
		pairedVideoFID := reqVideoFID
		if pairedVideoFID == "" && reqVideoURL != "" {
			pairedVideoFID = extractMediaFileIDFromURLAPI(reqVideoURL)
		}
		if req.AvatarURL != nil && strings.TrimSpace(*req.AvatarURL) != "" {
			avMF, code, msg := s.authorizeMediaRef(r.Context(), claims, "", *req.AvatarURL)
			if code != 0 {
				writeErr(w, code, msg)
				return
			}
			if c2, m2 := validateAvatarMediaCompatibility(avMF, false, *req.AvatarURL, pairedVideoFID); c2 != 0 {
				writeErr(w, c2, m2)
				return
			}
		}
		if reqVideoFID != "" || reqVideoURL != "" {
			if !s.requireFeature(w, r, "allow_video_avatar") {
				return
			}
			vidMF, code, msg := s.authorizeMediaRef(r.Context(), claims, reqVideoFID, reqVideoURL)
			if code != 0 {
				writeErr(w, code, msg)
				return
			}
			if c2, m2 := validateAvatarMediaCompatibility(vidMF, true, reqVideoURL, pairedVideoFID); c2 != 0 {
				writeErr(w, c2, m2)
				return
			}
		}
	}
	u, err := s.store.UpdateUserProfile(r.Context(), claims.UID, req.Nickname, req.Bio, req.AvatarURL, req.OnlinePrivacy)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyAuthCacheInvalidateUser(claims.UID)
	if avatarChanged {
		var videoFileID string
		if req.VideoFileID != nil {
			videoFileID = strings.TrimSpace(*req.VideoFileID)
		}
		if videoFileID == "" && req.AvatarVideoURL != nil {
			videoFileID = extractMediaFileIDFromURLAPI(strings.TrimSpace(*req.AvatarVideoURL))
		}
		var videoStartTS float64
		if req.VideoStartTS != nil {
			videoStartTS = *req.VideoStartTS
		} else if req.AvatarVideoStartTS != nil {
			videoStartTS = *req.AvatarVideoStartTS
		}
		var videoEmojiMarkup string
		if req.VideoEmojiMarkup != nil {
			videoEmojiMarkup = strings.TrimSpace(*req.VideoEmojiMarkup)
		}
		avatarURL := strings.TrimSpace(u.AvatarURL)
		if avatarURL != "" || videoFileID != "" {
			if videoFileID != "" && (avatarURL == "" || s.isVideoAvatarOrigURL(r.Context(), avatarURL, videoFileID)) {
				if mf, mfErr := s.store.GetMediaFile(r.Context(), videoFileID); mfErr == nil && mf != nil && mf.PosterKey != "" {
					avatarURL = "/api/v1/media/" + videoFileID + "/poster"
					_, _ = s.store.UpdateUserProfile(r.Context(), claims.UID, nil, nil, &avatarURL, nil)
				} else if s.isVideoAvatarOrigURL(r.Context(), avatarURL, videoFileID) {
					// Never store an .mp4 video URL inside static AvatarURL.
					avatarURL = ""
					_, _ = s.store.UpdateUserProfile(r.Context(), claims.UID, nil, nil, &avatarURL, nil)
				}
			}
			_ = s.store.AddUserProfilePhoto(r.Context(), &models.UserProfilePhoto{
				PhotoID:          "av_" + randomHex(6),
				UserUID:          claims.UID,
				URL:              avatarURL,
				VideoFileID:      videoFileID,
				VideoStartTS:     videoStartTS,
				VideoEmojiMarkup: videoEmojiMarkup,
				IsPrimary:        true,
			})
			if freshU, fErr := s.store.GetUserByUID(r.Context(), claims.UID); fErr == nil && freshU != nil {
				u = freshU
			}
		} else if req.AvatarURL != nil && strings.TrimSpace(*req.AvatarURL) == "" {
			// Explicitly clearing avatar_url MUST also clear user_profile_photos.is_primary so old video avatars never resurrect.
			_ = s.store.ClearPrimaryProfilePhoto(r.Context(), claims.UID)
			if freshU, fErr := s.store.GetUserByUID(r.Context(), claims.UID); fErr == nil && freshU != nil {
				u = freshU
			}
		}
		s.notifyAuthCacheInvalidateUser(claims.UID)
	}
	s.hydrateUserMedia(r.Context(), u)
	s.broadcastUserUpdated(r.Context(), u)
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	rawSessions, err := s.store.ListSessions(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().UTC()
	staleCutoff := now.Add(-30 * 24 * time.Hour)
	unconfCutoff := now.Add(-24 * time.Hour)
	auxCutoff := now.Add(-1 * time.Hour)
	type sessionWithSettings struct {
		models.UserSession
		CallsEnabled       bool `json:"calls_enabled"`
		SecretChatsEnabled bool `json:"secret_chats_enabled"`
	}
	filtered := make([]sessionWithSettings, 0, len(rawSessions))
	var toRevoke []string
	for _, sess := range rawSessions {
		if sess.RevokedAt != nil {
			continue
		}
		lastAct := sess.LastActiveAt
		if lastAct.IsZero() {
			lastAct = sess.CreatedAt
		}
		if models.IsAuxiliarySession(sess) {
			if !lastAct.IsZero() && lastAct.Before(auxCutoff) {
				toRevoke = append(toRevoke, sess.SessionID)
			}
			continue
		}
		if models.IsHistoricalAuxiliarySession(sess) && !lastAct.IsZero() && lastAct.Before(auxCutoff) {
			toRevoke = append(toRevoke, sess.SessionID)
			continue
		}
		if (!lastAct.IsZero() && lastAct.Before(staleCutoff)) || (sess.Unconfirmed && !sess.CreatedAt.IsZero() && sess.CreatedAt.Before(unconfCutoff)) {
			toRevoke = append(toRevoke, sess.SessionID)
			continue
		}
		sess.IPAddr = maskedSessionIPDisplay
		st := s.loadSessionAuthSettings(r.Context(), claims.UID, sess.SessionID)
		filtered = append(filtered, sessionWithSettings{
			UserSession:        sess,
			CallsEnabled:       !st.CallRequestsDisabled,
			SecretChatsEnabled: !st.EncryptedRequestsDisabled,
		})
	}
	if len(toRevoke) > 0 {
		uidCopy := claims.UID
		go func(sids []string) {
			pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, sid := range sids {
				_ = s.store.RevokeSession(pctx, uidCopy, sid)
			}
		}(toRevoke)
	}
	ttlDays, ttlErr := s.store.GetSessionTTL(r.Context(), claims.UID)
	if ttlErr != nil || ttlDays <= 0 {
		ttlDays = 365
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"current_session_id": claims.SessionID,
		"ttl_days":           ttlDays,
		"sessions":           filtered,
	})
}

func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims == nil || strings.TrimSpace(claims.SessionID) == "" {
		writeErr(w, http.StatusForbidden, "当前登录令牌缺少会话绑定，请重新登录后操作")
		return
	}
	sid := strings.TrimSpace(chi.URLParam(r, "sessionID"))
	targetSess, tErr := s.store.GetSessionByID(r.Context(), sid)
	if tErr != nil || targetSess == nil || targetSess.UID != claims.UID || targetSess.RevokedAt != nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	// P0-6 + R25-SRV-09: Fail-closed — verify caller session exists and unconfirmed sessions NEVER kick confirmed/older devices.
	callerSess, cErr := s.store.GetSessionByID(r.Context(), claims.SessionID)
	if cErr != nil || callerSess == nil || callerSess.UID != claims.UID || callerSess.RevokedAt != nil {
		writeErr(w, http.StatusForbidden, "当前会话状态无效，无法注销设备")
		return
	}
	if sid != claims.SessionID && callerSess.Unconfirmed {
		if !targetSess.Unconfirmed || targetSess.ConfirmedAt != nil || targetSess.CreatedAt.Before(callerSess.CreatedAt) {
			writeErr(w, http.StatusForbidden, "未确认的新设备无权注销已确认或更早登录的设备")
			return
		}
	}
	permKeyID := targetSess.PermAuthKeyID
	if err := s.store.RevokeSession(r.Context(), claims.UID, sid); err != nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	s.notifyAuthCacheInvalidateSession(sid)
	if s.hub != nil {
		s.hub.KickSession(claims.UID, sid, "revoked_by_user")
	}
	if permKeyID != 0 {
		_ = s.store.DeleteMTProtoKeysByPermID(r.Context(), permKeyID, claims.UID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": sid})
}

func (s *Server) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	// P0-6 + R25-SRV-09: Fail-closed — require non-empty confirmed session before terminating all other devices.
	if _, code, errMsg := s.requireConfirmedActiveSession(r.Context(), claims, "未确认的新设备无权注销其他已登录设备，请先在旧设备确认"); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	if err := s.store.RevokeOtherSessions(r.Context(), claims.UID, claims.SessionID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyAuthCacheInvalidateUser(claims.UID)
	kicked := 0
	if s.hub != nil {
		kicked = s.hub.KickOtherSessions(claims.UID, claims.SessionID, "revoked_other_sessions")
	}
	keepPermID, _ := parseMTProtoPermKeyFromSessionID(claims.SessionID)
	_ = s.store.DeleteOtherMTProtoKeysByUser(r.Context(), claims.UID, keepPermID)
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "kicked_live": kicked})
}

// --- Presence & Typing Handlers ---

func (s *Server) handleGetPresence(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	viewer := s.viewerUser(r.Context(), claims)
	isAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	if !isAdmin && !s.checkFeature(r.Context(), claims, "allow_online_presence") {
		writeJSON(w, http.StatusOK, map[string]any{"presence": map[string]any{}})
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("uids"))
	if raw == "" {
		writeJSON(w, http.StatusOK, map[string]any{"presence": map[string]any{}})
		return
	}
	res := make(map[string]any)
	parts := strings.Split(raw, ",")
	if len(parts) > 100 {
		parts = parts[:100]
	}
	for _, uid := range parts {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			continue
		}
		u, err := s.store.GetUserByUID(r.Context(), uid)
		if err != nil {
			continue
		}
		visible := s.canViewUserLastSeen(r.Context(), viewer, u)
		online := false
		var lastSeen string
		if visible {
			online = s.isUserOnline(uid)
			if u.LastSeenAt != nil {
				lastSeen = u.LastSeenAt.UTC().Format(time.RFC3339)
			}
		}
		res[uid] = map[string]any{
			"online":       online,
			"last_seen_at": lastSeen,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"presence": res})
}

func (s *Server) handleTypingStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_typing_indicator") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
		Action      string `json:"action"` // typing | recording_voice | uploading_photo | cancel
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.ChannelID = strings.TrimSpace(req.ChannelID)
	if req.ChannelID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id required")
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupMember(w, r, req.ChannelID) {
			return
		}
		if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), req.ChannelID, claims.UID) {
			writeErr(w, http.StatusForbidden, "您已被移出或封禁于该群组")
			return
		}
	} else if req.ChannelID != claims.UID {
		if models.IsSystemUser(req.ChannelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道")
			return
		}
		if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "双方存在拉黑关系")
			return
		}
		if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "当前暂不支持向非好友发送输入状态")
			return
		}
	}
	s.broadcastTyping(claims.UID, req.ChannelID, req.ChannelType, req.Action)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Multi-Pins & Auto-Delete Timer Handlers ---

func (s *Server) handleListChannelPins(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	chID := r.URL.Query().Get("channel_id")
	chType := uint8(1)
	if v, err := strconv.Atoi(r.URL.Query().Get("channel_type")); err == nil && v > 0 {
		chType = uint8(v)
	}
	if chType == models.ChannelTypeGroup && !s.requireGroupMember(w, r, chID) {
		return
	}
	key := auditChannelKey(claims.UID, chID, chType)
	pins, err := s.store.ListChannelPins(r.Context(), key, chType)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	settings, _ := s.store.GetSettings(r.Context())
	filteredPins := make([]models.PinnedMessage, 0, len(pins))
	for i := range pins {
		msg, mErr := s.store.GetMessageByID(r.Context(), pins[i].MessageID)
		if mErr == nil && msg != nil {
			// P0-SRV-2: Secondary cross-channel filter ensures foreign messages can NEVER be hydrated via pins.
			if msg.ChannelID != key || msg.ChannelType != chType {
				continue
			}
			filtered := applyAntiRecallToMessages([]models.AuditMessage{*msg}, settings, claims.Role)
			if len(filtered) > 0 {
				m := filtered[0]
				s.hydrateAuditMessageMedia(r.Context(), &m)
				pins[i].Message = &m
			}
		}
		if tgID, err := s.store.LookupMTProtoMsgID(r.Context(), pins[i].MessageID); err == nil && tgID > 0 {
			pins[i].TGMsgID = tgID
		}
		filteredPins = append(filteredPins, pins[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"pins": filteredPins})
}

func (s *Server) handleAddChannelPin(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_pin_messages") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
		MessageID   string `json:"message_id"`
		PreviewText string `json:"preview_text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.ChannelID = strings.TrimSpace(req.ChannelID)
	req.MessageID = strings.TrimSpace(req.MessageID)
	if req.ChannelID == "" || req.MessageID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id and message_id required")
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupPinRights(w, r, req.ChannelID) {
			return
		}
	} else if req.ChannelID != "" && req.ChannelID != claims.UID {
		if models.IsSystemUser(req.ChannelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持置顶")
			return
		}
		if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "对方已屏蔽您的操作")
			return
		}
		if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "无权操作该私聊置顶")
			return
		}
	}
	key := auditChannelKey(claims.UID, req.ChannelID, req.ChannelType)
	// P0-SRV-2: Strictly verify message exists AND belongs to target channel (prevents cross-channel Pin IDOR).
	msg, err := s.store.GetMessageByID(r.Context(), req.MessageID)
	if err != nil || msg == nil {
		writeErr(w, http.StatusNotFound, "消息不存在")
		return
	}
	if msg.ChannelID != key || msg.ChannelType != req.ChannelType {
		writeErr(w, http.StatusForbidden, "消息不属于指定会话")
		return
	}
	pin := &models.PinnedMessage{
		ChannelID:   key,
		ChannelType: req.ChannelType,
		MessageID:   req.MessageID,
		PreviewText: req.PreviewText,
		PinnedBy:    claims.UID,
		PinnedAt:    time.Now(),
	}
	if err := s.store.AddChannelPin(r.Context(), pin); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cmd, _ := json.Marshal(map[string]any{
		"type":              models.MsgTypePin,
		"action":            "pin",
		"unpin":             false,
		"target_msg_id":     req.MessageID,
		"target_message_id": req.MessageID,
		"preview_text":      req.PreviewText,
		"operator_uid":      claims.UID,
	})
	if s.messenger != nil && req.ChannelID != "" {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, cmd)
	}
	pins, _ := s.store.ListChannelPins(r.Context(), key, req.ChannelType)
	writeJSON(w, http.StatusOK, map[string]any{"pin": pin, "pins": pins})
}

func (s *Server) handleRemoveChannelPin(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_pin_messages") {
		return
	}
	claims := getClaims(r.Context())
	msgID := chi.URLParam(r, "messageID")
	chID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	chType := uint8(1)
	if v, err := strconv.Atoi(r.URL.Query().Get("channel_type")); err == nil && v > 0 {
		chType = uint8(v)
	}
	if chType == models.ChannelTypeGroup {
		if !s.requireGroupPinRights(w, r, chID) {
			return
		}
	} else if chID != "" && chID != claims.UID {
		if models.IsSystemUser(chID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道")
			return
		}
		if s.store.IsBlocked(r.Context(), chID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, chID) {
			writeErr(w, http.StatusForbidden, "双方存在拉黑关系")
			return
		}
	}
	key := auditChannelKey(claims.UID, chID, chType)
	_ = s.store.RemoveChannelPin(r.Context(), key, chType, msgID)
	cmd, _ := json.Marshal(map[string]any{
		"type":              models.MsgTypePin,
		"action":            "unpin",
		"unpin":             true,
		"target_msg_id":     msgID,
		"target_message_id": msgID,
		"operator_uid":      claims.UID,
	})
	if s.messenger != nil && chID != "" {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, chID, chType, cmd)
	}
	pins, _ := s.store.ListChannelPins(r.Context(), key, chType)
	writeJSON(w, http.StatusOK, map[string]any{"pins": pins})
}

func (s *Server) handleSetAutoDelete(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		ChannelID        string `json:"channel_id"`
		ChannelType      uint8  `json:"channel_type"`
		AutoDeleteTTLSec *int   `json:"auto_delete_ttl_sec"`
		TTLSec           *int   `json:"ttl_sec"`
		ProtectContent   *bool  `json:"protect_content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	ttlVal := 0
	if req.AutoDeleteTTLSec != nil {
		ttlVal = *req.AutoDeleteTTLSec
	} else if req.TTLSec != nil {
		ttlVal = *req.TTLSec
	}
	if ttlVal > 0 && !s.requireFeature(w, r, "allow_auto_delete") {
		return
	}
	req.ChannelID = strings.TrimSpace(req.ChannelID)
	if req.ChannelID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id required")
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupAdminRight(w, r, req.ChannelID, "change_info", "仅群主或拥有修改群信息权限的管理员可修改群自毁设置") {
			return
		}
	} else {
		if models.IsSystemUser(req.ChannelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号不支持自动删除设置")
			return
		}
		if req.ChannelID != claims.UID {
			if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法修改会话设置")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
				writeErr(w, http.StatusForbidden, "无权修改该会话的自毁设置")
				return
			}
		}
	}
	if ttlVal < 0 {
		ttlVal = 0
	}
	// SRV-07: Use SetChannelThemeAndTTL so groups update groups.history_ttl_sec and 1v1 DMs atomically
	// update BOTH (me, peer) and (peer, me) rows with both history_ttl_sec & auto_delete_ttl_sec.
	if err := s.store.SetChannelThemeAndTTL(r.Context(), claims.UID, req.ChannelID, req.ChannelType, nil, &ttlVal); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.ChannelType == models.ChannelTypeGroup {
		if req.ProtectContent != nil {
			if updatedGrp, gErr := s.store.UpdateGroupExtra(r.Context(), req.ChannelID, nil, nil, req.ProtectContent); gErr == nil && updatedGrp != nil {
				s.hydrateGroupMedia(updatedGrp)
				s.broadcastGroupUpdated(r.Context(), updatedGrp)
			}
		}
	} else if req.ProtectContent != nil {
		pref := models.ChannelPref{
			UserUID:     claims.UID,
			ChannelID:   req.ChannelID,
			ChannelType: req.ChannelType,
		}
		if existing, ok, pErr := s.store.GetChannelPref(r.Context(), claims.UID, req.ChannelID, req.ChannelType); pErr == nil && ok {
			pref = existing
		}
		pref.AutoDeleteTTLSec = ttlVal
		pref.HistoryTTLSec = ttlVal
		pref.ProtectContent = *req.ProtectContent
		if err := s.store.UpsertChannelPref(r.Context(), pref); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.emitSetChatTTLServiceMessage(r.Context(), claims, req.ChannelID, req.ChannelType, ttlVal)
	pref, _, _ := s.store.GetChannelPref(r.Context(), claims.UID, req.ChannelID, req.ChannelType)
	pref.UserUID = claims.UID
	pref.ChannelID = req.ChannelID
	pref.ChannelType = req.ChannelType
	pref.AutoDeleteTTLSec = ttlVal
	pref.HistoryTTLSec = ttlVal
	if req.ProtectContent != nil {
		pref.ProtectContent = *req.ProtectContent
	}
	writeJSON(w, http.StatusOK, map[string]any{"pref": pref})
}

func (s *Server) emitSetChatTTLServiceMessage(ctx context.Context, claims *Claims, channelID string, channelType uint8, ttlSec int) {
	if s == nil || s.store == nil || claims == nil || channelID == "" {
		return
	}
	if channelType == models.ChannelTypePerson && (models.IsSystemUser(channelID, "") || channelID == claims.UID) {
		return
	}
	now := time.Now().UTC()
	svcMsgID := "svc_ttl_" + randomHex(8)
	tgMsgID, _ := s.store.GetOrCreateMTProtoMsgID(ctx, svcMsgID)
	actorName := claims.Username
	if u, err := s.store.GetUserByUID(ctx, claims.UID); err == nil && u != nil && u.Nickname != "" {
		actorName = u.Nickname
	}
	var text string
	if ttlSec <= 0 {
		text = "已关闭消息自动删除计时器"
	} else if ttlSec%86400 == 0 {
		text = fmt.Sprintf("已将消息自动删除设为 %d 天", ttlSec/86400)
	} else if ttlSec%3600 == 0 {
		text = fmt.Sprintf("已将消息自动删除设为 %d 小时", ttlSec/3600)
	} else {
		text = fmt.Sprintf("已将消息自动删除设为 %d 秒", ttlSec)
	}
	key := auditChannelKey(claims.UID, channelID, channelType)
	payloadMap := map[string]any{
		"type":           models.MsgTypeService,
		"message_id":     svcMsgID,
		"tg_msg_id":      tgMsgID,
		"from_uid":       claims.UID,
		"from_name":      actorName,
		"service_action": "set_chat_ttl",
		"period":         ttlSec,
		"text":           text,
		"sent_at":        now.Format(time.RFC3339),
	}
	payloadBytes, _ := json.Marshal(payloadMap)
	_ = s.store.SaveAuditMessage(ctx, &models.AuditMessage{
		MessageID:   svcMsgID,
		ChannelID:   key,
		ChannelType: channelType,
		FromUID:     claims.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(payloadBytes),
		TGMsgID:     tgMsgID,
		CreatedAt:   now,
	})
	if s.messenger != nil {
		_ = s.messenger.SendMessage(ctx, claims.UID, channelID, channelType, payloadBytes)
	}
}

// --- SSRF-Safe Link Rich Preview ---

var (
	rxTitle    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	rxMetaTag  = regexp.MustCompile(`(?is)<meta\s+[^>]*>`)
	rxMetaProp = regexp.MustCompile(`(?i)\b(?:property|name)\s*=\s*["']([^"']+)["']`)
	rxMetaCont = regexp.MustCompile(`(?i)\bcontent\s*=\s*["']([^"']*)["']`)

	linkPreviewTestClientMu     sync.RWMutex
	linkPreviewTestClient       *http.Client
	strictLinkPreviewClientOnce sync.Once
	strictLinkPreviewHTTPClient *http.Client
)

const (
	apiLinkPreviewMaxRedirects  = 3
	apiLinkPreviewMaxHTMLBytes  = 512 << 10 // 512 KB
	apiLinkPreviewMaxImageBytes = 2 << 20   // 2 MB
	apiLinkPreviewMaxImageDim   = 8192
)

func setLinkPreviewTestClientForTest(c *http.Client) {
	linkPreviewTestClientMu.Lock()
	linkPreviewTestClient = c
	linkPreviewTestClientMu.Unlock()
}

func isStrictBlockedLinkPreviewIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if isBlockedIP(ip) {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if (v4[0] == 192 && v4[1] == 0 && v4[2] == 2) ||
			(v4[0] == 198 && v4[1] == 51 && v4[2] == 100) ||
			(v4[0] == 203 && v4[1] == 0 && v4[2] == 113) {
			return true
		}
		return false
	}
	ip16 := ip.To16()
	if len(ip16) != 16 {
		return true
	}
	// IPv6 NAT64 64:ff9b::/96 & 64:ff9b:1::/48
	if ip16[0] == 0x00 && ip16[1] == 0x64 && ip16[2] == 0xff && ip16[3] == 0x9b {
		return true
	}
	// IPv6 discard 100::/64
	if ip16[0] == 0x01 && ip16[1] == 0x00 &&
		ip16[2] == 0 && ip16[3] == 0 && ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 {
		return true
	}
	// IPv6 6to4 2002::/16 — inspect embedded IPv4
	if ip16[0] == 0x20 && ip16[1] == 0x02 {
		return isStrictBlockedLinkPreviewIP(net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5]))
	}
	// IPv6 deprecated IPv4-compatible ::/96
	if ip16[0] == 0 && ip16[1] == 0 && ip16[2] == 0 && ip16[3] == 0 &&
		ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 &&
		ip16[8] == 0 && ip16[9] == 0 && ip16[10] == 0 && ip16[11] == 0 {
		return true
	}
	// IPv6 IPv4-translated ::ffff:0:0/96
	if ip16[0] == 0 && ip16[1] == 0 && ip16[2] == 0 && ip16[3] == 0 &&
		ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 &&
		ip16[8] == 0xff && ip16[9] == 0xff && ip16[10] == 0 && ip16[11] == 0 {
		return true
	}
	// IPv6 deprecated site-local fec0::/10
	if ip16[0] == 0xfe && (ip16[1]&0xc0) == 0xc0 {
		return true
	}
	// IPv6 Teredo 2001:0000::/32 & Documentation 2001:db8::/32
	if ip16[0] == 0x20 && ip16[1] == 0x01 && ((ip16[2] == 0x00 && ip16[3] == 0x00) || (ip16[2] == 0x0d && ip16[3] == 0xb8)) {
		return true
	}
	return false
}

func isPrivateOrBlockedHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(host, ".")))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".lan") || strings.HasSuffix(h, ".home.arpa") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return isStrictBlockedLinkPreviewIP(ip)
	}
	ips, err := net.LookupIP(h)
	if err != nil {
		return true
	}
	for _, ip := range ips {
		if isStrictBlockedLinkPreviewIP(ip) {
			return true
		}
	}
	return false
}

func newStrictLinkPreviewHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout: 3 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errors.New("ssrf invalid address")
			}
			ip := net.ParseIP(host)
			if ip == nil || isStrictBlockedLinkPreviewIP(ip) {
				return errors.New("ssrf blocked connect ip")
			}
			return nil
		},
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			low := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(host, ".")))
			if low == "" || low == "localhost" || strings.HasSuffix(low, ".localhost") ||
				strings.HasSuffix(low, ".local") || strings.HasSuffix(low, ".internal") ||
				strings.HasSuffix(low, ".lan") || strings.HasSuffix(low, ".home.arpa") {
				return nil, errors.New("blocked hostname")
			}
			if ip := net.ParseIP(host); ip != nil {
				if isStrictBlockedLinkPreviewIP(ip) {
					return nil, errors.New("blocked private ip")
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, errors.New("dns resolution failed")
			}
			for _, ipAddr := range ips {
				if isStrictBlockedLinkPreviewIP(ipAddr.IP) {
					return nil, errors.New("blocked private resolved ip")
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
		MaxIdleConns:          16,
		IdleConnTimeout:       15 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 4 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= apiLinkPreviewMaxRedirects {
				return errors.New("too many redirects")
			}
			if (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.User != nil {
				return errors.New("invalid redirect url")
			}
			if isPrivateOrBlockedHost(req.URL.Hostname()) {
				return errors.New("redirect to private host blocked")
			}
			return nil
		},
	}
}

func getStrictLinkPreviewHTTPClient() *http.Client {
	strictLinkPreviewClientOnce.Do(func() {
		strictLinkPreviewHTTPClient = newStrictLinkPreviewHTTPClient(5 * time.Second)
	})
	return strictLinkPreviewHTTPClient
}

func parseLinkPreviewOpenGraphHTML(rawHTML string) (title, desc, siteName, imageURL string) {
	if m := rxTitle.FindStringSubmatch(rawHTML); len(m) == 2 {
		title = strings.TrimSpace(html.UnescapeString(m[1]))
	}
	for _, tag := range rxMetaTag.FindAllString(rawHTML, 64) {
		pm := rxMetaProp.FindStringSubmatch(tag)
		cm := rxMetaCont.FindStringSubmatch(tag)
		if len(pm) < 2 || len(cm) < 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(pm[1]))
		val := strings.TrimSpace(html.UnescapeString(cm[1]))
		if val == "" {
			continue
		}
		switch key {
		case "og:title", "twitter:title":
			title = val
		case "og:description", "twitter:description":
			desc = val
		case "description":
			if desc == "" {
				desc = val
			}
		case "og:site_name":
			siteName = val
		case "og:image", "twitter:image":
			if imageURL == "" {
				imageURL = val
			}
		}
	}
	return
}

func decodeAPILinkPreviewWebPDims(raw []byte) (int, int, bool) {
	if len(raw) < 30 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(raw[12:16]) {
	case "VP8X":
		w := 1 + (int(raw[24]) | (int(raw[25]) << 8) | (int(raw[26]) << 16))
		h := 1 + (int(raw[27]) | (int(raw[28]) << 8) | (int(raw[29]) << 16))
		return w, h, w > 0 && h > 0
	case "VP8 ":
		if raw[23] != 0x9d || raw[24] != 0x01 || raw[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(raw[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(raw[28:30]) & 0x3fff)
		return w, h, w > 0 && h > 0
	case "VP8L":
		if len(raw) < 25 || raw[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(raw[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h, w > 0 && h > 0
	default:
		return 0, 0, false
	}
}

func (s *Server) cacheLinkPreviewImage(ctx context.Context, client *http.Client, allowTestLoopback bool, baseURL *url.URL, rawImgURL string) string {
	if s.store == nil || strings.TrimSpace(rawImgURL) == "" {
		return ""
	}
	rel, err := url.Parse(strings.TrimSpace(rawImgURL))
	if err != nil {
		return ""
	}
	resolved := rel
	if baseURL != nil {
		resolved = baseURL.ResolveReference(rel)
	}
	if (resolved.Scheme != "http" && resolved.Scheme != "https") || resolved.Hostname() == "" || resolved.User != nil {
		return ""
	}
	if !allowTestLoopback && isPrivateOrBlockedHost(resolved.Hostname()) {
		return ""
	}
	imgCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(imgCtx, http.MethodGet, resolved.String(), nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", fmt.Sprintf("FaDianBaoBot/4.6 (+https://%s)", s.cfg.LinkDomain()))
	req.Header.Set("Accept", "image/jpeg,image/png,image/webp,image/gif;q=0.9,*/*;q=0.1")

	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, apiLinkPreviewMaxImageBytes+1))
	if err != nil || len(rawBytes) == 0 || len(rawBytes) > apiLinkPreviewMaxImageBytes {
		return ""
	}
	if ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))); ct != "" {
		if med, _, mErr := mime.ParseMediaType(ct); mErr == nil {
			ct = strings.ToLower(strings.TrimSpace(med))
		}
		switch ct {
		case "image/jpeg", "image/jpg", "image/png", "image/webp", "image/gif":
		default:
			return ""
		}
	}
	var canonicalMime, ext string
	switch strings.ToLower(http.DetectContentType(rawBytes)) {
	case "image/jpeg":
		canonicalMime, ext = "image/jpeg", ".jpg"
	case "image/png":
		canonicalMime, ext = "image/png", ".png"
	case "image/gif":
		canonicalMime, ext = "image/gif", ".gif"
	case "image/webp":
		canonicalMime, ext = "image/webp", ".webp"
	default:
		return ""
	}
	var w, h int
	if canonicalMime == "image/webp" {
		var ok bool
		w, h, ok = decodeAPILinkPreviewWebPDims(rawBytes)
		if !ok || w <= 0 || h <= 0 || w > apiLinkPreviewMaxImageDim || h > apiLinkPreviewMaxImageDim {
			return ""
		}
	} else {
		cfg, _, decErr := image.DecodeConfig(bytes.NewReader(rawBytes))
		if decErr != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > apiLinkPreviewMaxImageDim || cfg.Height > apiLinkPreviewMaxImageDim {
			return ""
		}
		w, h = cfg.Width, cfg.Height
	}

	sum := sha256.Sum256(rawBytes)
	shaHex := hex.EncodeToString(sum[:])
	fileID := "wpt_" + shaHex[:16]
	storageKey := fmt.Sprintf("webpage_thumbs/%s/%s%s", shaHex[:2], fileID, ext)
	mediaDir := s.cfg.MediaDir
	if mediaDir == "" {
		mediaDir = "./media"
	}
	dstPath := filepath.Join(mediaDir, filepath.FromSlash(storageKey))

	if existing, gErr := s.store.GetMediaFile(ctx, fileID); gErr == nil && existing != nil &&
		strings.EqualFold(existing.Kind, "webpage_thumb") && strings.HasPrefix(existing.FileID, "wpt_") {
		if _, stErr := os.Stat(dstPath); stErr == nil || existing.OSSSynced {
			return s.SignMediaURLIfLocal("/api/v1/media/" + fileID)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return ""
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(dstPath), fileID+".*.tmp")
	if err != nil {
		return ""
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(rawBytes); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return ""
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return ""
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return ""
	}
	mf := &models.MediaFile{
		FileID:      fileID,
		UploaderUID: "sys_webpage_cache",
		Kind:        "webpage_thumb",
		FileName:    fileID + ext,
		MimeType:    canonicalMime,
		SizeBytes:   int64(len(rawBytes)),
		SHA256:      "",
		StorageKey:  storageKey,
		Width:       w,
		Height:      h,
		CreatedAt:   time.Now().UTC(),
	}
	if err := s.store.SaveMediaFile(ctx, mf); err != nil {
		if existing, gErr := s.store.GetMediaFile(ctx, fileID); gErr == nil && existing != nil &&
			strings.EqualFold(existing.Kind, "webpage_thumb") && strings.HasPrefix(existing.FileID, "wpt_") {
			if s.mediaCache != nil {
				s.mediaCache.Put(existing)
			}
			return s.SignMediaURLIfLocal("/api/v1/media/" + fileID)
		}
		return ""
	}
	if s.mediaCache != nil {
		s.mediaCache.Put(mf)
	}
	return s.SignMediaURLIfLocal("/api/v1/media/" + fileID)
}

// validateWebPushEndpoint validates a WebPush subscription endpoint against SSRF (P0-6).
func validateWebPushEndpoint(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.User != nil {
		return errors.New("webpush endpoint must be a valid https:// URL")
	}
	h := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".lan") || strings.HasSuffix(h, ".home.arpa") {
		return errors.New("webpush endpoint host is blocked")
	}
	if ip := net.ParseIP(h); ip != nil {
		if isStrictBlockedLinkPreviewIP(ip) {
			return errors.New("webpush endpoint private IP is blocked")
		}
		return nil
	}
	if !strings.Contains(h, ".") {
		return errors.New("webpush endpoint must use a public FQDN")
	}
	if ips, lookupErr := net.LookupIP(h); lookupErr == nil {
		for _, ip := range ips {
			if isStrictBlockedLinkPreviewIP(ip) {
				return errors.New("webpush endpoint resolves to a private IP")
			}
		}
	}
	return nil
}

func (s *Server) handleLinkPreview(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_link_preview") {
		return
	}
	claims := getClaims(r.Context())
	rateKey := s.clientIP(r)
	if claims != nil && strings.TrimSpace(claims.UID) != "" {
		rateKey = claims.UID
	}
	if !allowSlidingWindowRate(&s.linkPreviewRateMu, &s.linkPreviewRateMap, rateKey, 60, time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "链接预览请求过于频繁，请稍后再试")
		return
	}
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		writeErr(w, http.StatusBadRequest, "invalid url")
		return
	}
	linkPreviewTestClientMu.RLock()
	testClient := linkPreviewTestClient
	linkPreviewTestClientMu.RUnlock()
	allowTestLoopback := testClient != nil

	if !allowTestLoopback && isPrivateOrBlockedHost(u.Hostname()) {
		writeErr(w, http.StatusForbidden, "private or loopback host blocked")
		return
	}
	var client *http.Client
	if allowTestLoopback {
		cp := *testClient
		origCheck := testClient.CheckRedirect
		cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= apiLinkPreviewMaxRedirects {
				return errors.New("too many redirects")
			}
			if (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.User != nil {
				return errors.New("invalid redirect url")
			}
			if origCheck != nil {
				return origCheck(req, via)
			}
			return nil
		}
		if cp.Timeout <= 0 || cp.Timeout > 5*time.Second {
			cp.Timeout = 5 * time.Second
		}
		client = &cp
	} else {
		client = getStrictLinkPreviewHTTPClient()
	}

	fetchCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	req.Header.Set("User-Agent", fmt.Sprintf("FaDianBaoBot/4.6 (+https://%s)", s.cfg.LinkDomain()))
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")
	resp, err := client.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "fetch preview failed")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		writeErr(w, http.StatusBadGateway, "fetch preview failed")
		return
	}
	if rawCT := strings.TrimSpace(resp.Header.Get("Content-Type")); rawCT != "" {
		mediaType, _, parseErr := mime.ParseMediaType(rawCT)
		if parseErr != nil {
			writeErr(w, http.StatusBadGateway, "unsupported preview content type")
			return
		}
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
		if !strings.HasPrefix(mediaType, "text/") && mediaType != "application/xhtml+xml" && mediaType != "application/xml" {
			writeErr(w, http.StatusBadGateway, "unsupported preview content type")
			return
		}
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, apiLinkPreviewMaxHTMLBytes))
	title, desc, siteName, rawImgURL := parseLinkPreviewOpenGraphHTML(string(bodyBytes))
	finalURL := u
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL
	}
	if siteName == "" {
		siteName = finalURL.Hostname()
	}

	preview := models.LinkPreview{
		URL:         u.String(),
		Title:       models.TruncateRunes(title, 200),
		Description: models.TruncateRunes(desc, 500),
		SiteName:    models.TruncateRunes(siteName, 128),
	}
	if rawImgURL != "" {
		// Cache OG thumbnail into local media store (Kind: "webpage_thumb") — NEVER leak raw third-party URL!
		if cachedURL := s.cacheLinkPreviewImage(fetchCtx, client, allowTestLoopback, finalURL, rawImgURL); cachedURL != "" {
			preview.ImageURL = cachedURL
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"preview": preview})
}

// --- Groups, Invite Slugs, Slow Mode, Forum Topics & Channel Comments ---

type apiGranularBannedRights struct {
	ViewMessages    bool `json:"view_messages,omitempty"`
	SendMessages    bool `json:"send_messages,omitempty"`
	SendMedia       bool `json:"send_media,omitempty"`
	SendStickers    bool `json:"send_stickers,omitempty"`
	SendGifs        bool `json:"send_gifs,omitempty"`
	SendGames       bool `json:"send_games,omitempty"`
	SendInline      bool `json:"send_inline,omitempty"`
	EmbedLinks      bool `json:"embed_links,omitempty"`
	SendPolls       bool `json:"send_polls,omitempty"`
	ChangeInfo      bool `json:"change_info,omitempty"`
	InviteUsers     bool `json:"invite_users,omitempty"`
	PinMessages     bool `json:"pin_messages,omitempty"`
	ManageTopics    bool `json:"manage_topics,omitempty"`
	SendPhotos      bool `json:"send_photos,omitempty"`
	SendVideos      bool `json:"send_videos,omitempty"`
	SendRoundvideos bool `json:"send_roundvideos,omitempty"`
	SendAudios      bool `json:"send_audios,omitempty"`
	SendVoices      bool `json:"send_voices,omitempty"`
	SendDocs        bool `json:"send_docs,omitempty"`
	SendPlain       bool `json:"send_plain,omitempty"`
	EditRank        bool `json:"edit_rank,omitempty"`
	UntilDate       int  `json:"until_date,omitempty"`
}

func rawBannedRightsHasKey(raw json.RawMessage, rawStr *string, keys ...string) bool {
	var m map[string]any
	if len(raw) > 0 && string(raw) != "null" {
		_ = json.Unmarshal(raw, &m)
	}
	if m == nil && rawStr != nil && strings.TrimSpace(*rawStr) != "" {
		_ = json.Unmarshal([]byte(*rawStr), &m)
	}
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func normalizeGranularBannedRights(raw json.RawMessage, rawStr *string, untilUnix *int64) (string, bool, *time.Time) {
	var m map[string]any
	if len(raw) > 0 && string(raw) != "null" {
		_ = json.Unmarshal(raw, &m)
	}
	if m == nil && rawStr != nil && strings.TrimSpace(*rawStr) != "" {
		_ = json.Unmarshal([]byte(*rawStr), &m)
	}
	boolKey := func(keys ...string) bool {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				if b, ok := v.(bool); ok && b {
					return true
				}
			}
		}
		return false
	}
	s := apiGranularBannedRights{
		ViewMessages:    boolKey("view_messages", "viewMessages"),
		SendMessages:    boolKey("send_messages", "sendMessages"),
		SendMedia:       boolKey("send_media", "sendMedia"),
		SendStickers:    boolKey("send_stickers", "sendStickers"),
		SendGifs:        boolKey("send_gifs", "sendGifs"),
		SendGames:       boolKey("send_games", "sendGames"),
		SendInline:      boolKey("send_inline", "sendInline"),
		EmbedLinks:      boolKey("embed_links", "embedLinks"),
		SendPolls:       boolKey("send_polls", "sendPolls"),
		ChangeInfo:      boolKey("change_info", "changeInfo"),
		InviteUsers:     boolKey("invite_users", "inviteUsers"),
		PinMessages:     boolKey("pin_messages", "pinMessages"),
		ManageTopics:    boolKey("manage_topics", "manageTopics"),
		SendPhotos:      boolKey("send_photos", "sendPhotos"),
		SendVideos:      boolKey("send_videos", "sendVideos"),
		SendRoundvideos: boolKey("send_roundvideos", "sendRoundvideos"),
		SendAudios:      boolKey("send_audios", "sendAudios"),
		SendVoices:      boolKey("send_voices", "sendVoices"),
		SendDocs:        boolKey("send_docs", "sendDocs"),
		SendPlain:       boolKey("send_plain", "sendPlain"),
		EditRank:        boolKey("edit_rank", "editRank"),
	}
	var untilVal int64
	if untilUnix != nil && *untilUnix > 0 {
		untilVal = *untilUnix
	} else if m != nil {
		for _, k := range []string{"until_date", "untilDate"} {
			if v, ok := m[k]; ok {
				if f, ok := v.(float64); ok && f > 0 {
					untilVal = int64(f)
					break
				}
			}
		}
	}
	var untilTime *time.Time
	if untilVal > 0 && untilVal < 2147483600 {
		t := time.Unix(untilVal, 0)
		untilTime = &t
		s.UntilDate = int(untilVal)
	}
	hasAny := s.ViewMessages || s.SendMessages || s.SendMedia || s.SendStickers ||
		s.SendGifs || s.SendGames || s.SendInline || s.EmbedLinks || s.SendPolls ||
		s.ChangeInfo || s.InviteUsers || s.PinMessages || s.ManageTopics ||
		s.SendPhotos || s.SendVideos || s.SendRoundvideos || s.SendAudios ||
		s.SendVoices || s.SendDocs || s.SendPlain || s.EditRank
	if !hasAny {
		return "", false, nil
	}
	b, _ := json.Marshal(s)
	return string(b), s.SendMessages, untilTime
}

func (s *Server) handleUpdateGroupSettings(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	grp, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	if !isSysAdmin && (!s.store.IsGroupMember(r.Context(), gid, claims.UID) || s.store.IsGroupBanned(r.Context(), gid, claims.UID)) {
		writeErr(w, http.StatusForbidden, "only owner or admin can update group settings")
		return
	}
	isOwner := grp.IsActiveOwner(claims.UID)
	if !isOwner && !isSysAdmin {
		if !s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID) {
			writeErr(w, http.StatusForbidden, "only owner or admin can update group settings")
			return
		}
		if mi, mErr := s.store.GetGroupMemberInfo(r.Context(), gid, claims.UID); mErr == nil && mi != nil && len(mi.AdminRights) > 0 && !mi.AdminRights["change_info"] {
			writeErr(w, http.StatusForbidden, "您没有修改群组信息的管理员权限")
			return
		}
	}
	var req struct {
		Name                    *string         `json:"name"`
		Description             *string         `json:"description"`
		Announcement            *string         `json:"announcement"`
		InviteSlug              *string         `json:"invite_slug"`
		SlowModeSec             *int            `json:"slow_mode_sec"`
		SlowModeSeconds         *int            `json:"slow_mode_seconds"`
		IsMutedAll              *bool           `json:"is_muted_all"`
		DefaultBannedRights     json.RawMessage `json:"default_banned_rights"`
		DefaultBannedRightsJSON *string         `json:"default_banned_rights_json"`
		AvatarURL               *string         `json:"avatar_url"`
		VideoFileID             *string         `json:"video_file_id"`
		AvatarVideoURL          *string         `json:"avatar_video_url"`
		VideoStartTS            *float64        `json:"video_start_ts"`
		AvatarVideoStartTS      *float64        `json:"avatar_video_start_ts"`
		VideoEmojiMarkup        *string         `json:"video_emoji_markup"`
		Kind                    *string         `json:"kind"`
		ProtectContent          *bool           `json:"protect_content"`
		ParticipantsHidden      *bool           `json:"participants_hidden"`
		SignaturesEnabled       *bool           `json:"signatures_enabled"`
		JoinRequestRequired     *bool           `json:"join_request_required"`
		AllowMemberEditRank     *bool           `json:"allow_member_edit_rank"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.SlowModeSec == nil && req.SlowModeSeconds != nil {
		req.SlowModeSec = req.SlowModeSeconds
	}
	if req.SlowModeSec != nil {
		v := *req.SlowModeSec
		if v < 0 {
			v = 0
		} else if v > 3600 {
			v = 3600
		}
		req.SlowModeSec = &v
	}
	if req.VideoStartTS == nil && req.AvatarVideoStartTS != nil {
		req.VideoStartTS = req.AvatarVideoStartTS
	}
	if req.Kind != nil && strings.EqualFold(strings.TrimSpace(*req.Kind), models.GroupKindForum) {
		if !s.requireFeature(w, r, "allow_forum_topics") {
			return
		}
	}
	if req.JoinRequestRequired != nil && *req.JoinRequestRequired {
		if !s.requireFeature(w, r, "allow_group_join_requests") {
			return
		}
	}
	var reqVideoFID, reqVideoURL string
	if req.VideoFileID != nil {
		reqVideoFID = strings.TrimSpace(*req.VideoFileID)
	}
	if req.AvatarVideoURL != nil {
		reqVideoURL = strings.TrimSpace(*req.AvatarVideoURL)
	}
	pairedVideoFID := reqVideoFID
	if pairedVideoFID == "" && reqVideoURL != "" {
		pairedVideoFID = extractMediaFileIDFromURLAPI(reqVideoURL)
	}
	if req.AvatarURL != nil && strings.TrimSpace(*req.AvatarURL) != "" {
		avMF, code, msg := s.authorizeMediaRef(r.Context(), claims, "", *req.AvatarURL)
		if code != 0 {
			writeErr(w, code, msg)
			return
		}
		if c2, m2 := validateAvatarMediaCompatibility(avMF, false, *req.AvatarURL, pairedVideoFID); c2 != 0 {
			writeErr(w, c2, m2)
			return
		}
	}
	if reqVideoFID != "" || reqVideoURL != "" {
		if !s.requireFeature(w, r, "allow_video_avatar") {
			return
		}
		vidMF, code, msg := s.authorizeMediaRef(r.Context(), claims, reqVideoFID, reqVideoURL)
		if code != 0 {
			writeErr(w, code, msg)
			return
		}
		if c2, m2 := validateAvatarMediaCompatibility(vidMF, true, reqVideoURL, pairedVideoFID); c2 != 0 {
			writeErr(w, c2, m2)
			return
		}
	}
	updated, err := s.store.UpdateGroupSettings(r.Context(), gid, req.Name, req.Description, req.Announcement, req.InviteSlug, req.SlowModeSec, req.IsMutedAll)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	hasDefaultBannedPatch := (len(req.DefaultBannedRights) > 0 && string(req.DefaultBannedRights) != "null") || req.DefaultBannedRightsJSON != nil
	if hasDefaultBannedPatch {
		brJSON, mutedFromRights, _ := normalizeGranularBannedRights(req.DefaultBannedRights, req.DefaultBannedRightsJSON, nil)
		// Preserve allow_member_edit_rank=false when caller patches unrelated default_banned_rights without specifying edit_rank/editRank.
		if req.AllowMemberEditRank == nil && !grp.AllowMemberEditRank && !rawBannedRightsHasKey(req.DefaultBannedRights, req.DefaultBannedRightsJSON, "edit_rank", "editRank") {
			brMap := map[string]any{}
			if strings.TrimSpace(brJSON) != "" {
				_ = json.Unmarshal([]byte(brJSON), &brMap)
			}
			if brMap == nil {
				brMap = map[string]any{}
			}
			brMap["edit_rank"] = true
			if b, mErr := json.Marshal(brMap); mErr == nil {
				brJSON = string(b)
			}
		}
		isMutedAll := mutedFromRights
		if req.IsMutedAll != nil {
			isMutedAll = *req.IsMutedAll || mutedFromRights
		}
		if ex, bErr := s.store.UpdateGroupDefaultBannedRights(r.Context(), gid, isMutedAll, brJSON); bErr == nil && ex != nil {
			updated = ex
		}
		_ = s.store.AppendChannelAdminLog(r.Context(), &models.ChannelAdminLog{
			GroupID:  gid,
			ActorUID: claims.UID,
			Action:   "default_banned_rights",
			PrevValue: grp.DefaultBannedRightsJSON,
			NewValue: brJSON,
		})
	}
	if req.SlowModeSec != nil && *req.SlowModeSec != grp.SlowModeSec {
		_ = s.store.AppendChannelAdminLog(r.Context(), &models.ChannelAdminLog{
			GroupID:  gid,
			ActorUID: claims.UID,
			Action:   "slow_mode",
			PrevValue: strconv.Itoa(grp.SlowModeSec),
			NewValue: strconv.Itoa(*req.SlowModeSec),
		})
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" && strings.TrimSpace(*req.Name) != grp.Name {
		_ = s.store.AppendChannelAdminLog(r.Context(), &models.ChannelAdminLog{
			GroupID:  gid,
			ActorUID: claims.UID,
			Action:   "change_title",
			PrevValue: grp.Name,
			NewValue: strings.TrimSpace(*req.Name),
		})
	}
	if req.Description != nil && strings.TrimSpace(*req.Description) != grp.Description {
		_ = s.store.AppendChannelAdminLog(r.Context(), &models.ChannelAdminLog{
			GroupID:  gid,
			ActorUID: claims.UID,
			Action:   "change_about",
			PrevValue: grp.Description,
			NewValue: strings.TrimSpace(*req.Description),
		})
	}
	if req.AvatarURL != nil || req.Kind != nil || req.ProtectContent != nil {
		if ex, err := s.store.UpdateGroupExtra(r.Context(), gid, req.AvatarURL, req.Kind, req.ProtectContent); err == nil {
			updated = ex
		}
	}
	if req.VideoFileID != nil || req.AvatarVideoURL != nil || req.VideoStartTS != nil || req.VideoEmojiMarkup != nil {
		var vFileID string
		if req.VideoFileID != nil {
			vFileID = strings.TrimSpace(*req.VideoFileID)
		}
		if vFileID == "" && req.AvatarVideoURL != nil {
			vFileID = extractMediaFileIDFromURLAPI(strings.TrimSpace(*req.AvatarVideoURL))
		}
		var vStartTS float64
		if req.VideoStartTS != nil {
			vStartTS = *req.VideoStartTS
		}
		var vMarkup string
		if req.VideoEmojiMarkup != nil {
			vMarkup = strings.TrimSpace(*req.VideoEmojiMarkup)
		}
		avatarURL := updated.AvatarURL
		if req.AvatarURL != nil {
			avatarURL = strings.TrimSpace(*req.AvatarURL)
		}
		if vFileID != "" && (avatarURL == "" || s.isVideoAvatarOrigURL(r.Context(), avatarURL, vFileID)) {
			if mf, mfErr := s.store.GetMediaFile(r.Context(), vFileID); mfErr == nil && mf != nil && mf.PosterKey != "" {
				avatarURL = "/api/v1/media/" + vFileID + "/poster"
			} else if s.isVideoAvatarOrigURL(r.Context(), avatarURL, vFileID) {
				avatarURL = ""
			}
		}
		if ex, err := s.store.UpdateGroupAvatarVideo(r.Context(), gid, avatarURL, vFileID, vStartTS, vMarkup); err == nil && ex != nil {
			updated = ex
		}
	}
	if req.ParticipantsHidden != nil || req.SignaturesEnabled != nil || req.JoinRequestRequired != nil {
		if ex, err := s.store.UpdateGroupV33Flags(r.Context(), gid, req.ParticipantsHidden, req.SignaturesEnabled, req.JoinRequestRequired); err == nil {
			updated = ex
		}
	}
	if req.AllowMemberEditRank != nil {
		if ex, err := s.store.SetGroupAllowMemberEditRank(r.Context(), gid, *req.AllowMemberEditRank); err == nil && ex != nil {
			updated = ex
		}
	}
	s.hydrateGroupMedia(updated)
	s.broadcastGroupUpdated(r.Context(), updated)
	s.attachGroupViewerRights(r.Context(), updated, claims.UID)
	updated = s.sanitizeGroupForViewer(r.Context(), claims, updated)
	writeJSON(w, http.StatusOK, map[string]any{"group": updated})
}

func (s *Server) handleGetGroupAdminLog(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if _, err := s.store.GetGroup(r.Context(), gid); err != nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	if !s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群主或群管理员可查看管理日志")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	allEvents, err := s.store.ListChannelAdminLogs(r.Context(), gid, q, 0, 0, offset+limit+500)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	total := len(allEvents)
	var paged []models.ChannelAdminLog
	if offset < len(allEvents) {
		end := offset + limit
		if end > len(allEvents) {
			end = len(allEvents)
		}
		paged = allEvents[offset:end]
	} else {
		paged = []models.ChannelAdminLog{}
	}
	userCache := make(map[string]*models.User)
	lookupUser := func(uid string) *models.User {
		if uid == "" {
			return nil
		}
		if u, ok := userCache[uid]; ok {
			return u
		}
		u, _ := s.store.GetUserByUID(r.Context(), uid)
		userCache[uid] = u
		return u
	}
	for i := range paged {
		if u := lookupUser(paged[i].ActorUID); u != nil {
			paged[i].ActorNickname = u.Nickname
			paged[i].ActorUsername = u.Username
		}
		if u := lookupUser(paged[i].TargetUID); u != nil {
			paged[i].TargetNickname = u.Nickname
			paged[i].TargetUsername = u.Username
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events": paged,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

func (s *Server) handleJoinGroupByInvite(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	slug := chi.URLParam(r, "inviteSlug")
	var g *models.Group
	var multiInv *models.GroupInvite
	if inv, err := s.store.GetGroupInviteBySlug(r.Context(), slug); err == nil && inv != nil {
		if inv.IsRevoked {
			writeErr(w, http.StatusGone, "该邀请链接已被撤销")
			return
		}
		if inv.ExpiresAt != nil && time.Now().After(*inv.ExpiresAt) {
			writeErr(w, http.StatusGone, "该邀请链接已过期")
			return
		}
		if inv.UsageLimit > 0 && inv.UsageCount >= inv.UsageLimit {
			writeErr(w, http.StatusGone, "该邀请链接已达使用人数上限")
			return
		}
		grp, gErr := s.store.GetGroup(r.Context(), inv.GroupID)
		if gErr != nil {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		g = grp
		multiInv = inv
	} else {
		grp, gErr := s.store.GetGroupByInviteSlug(r.Context(), slug)
		if gErr != nil {
			writeErr(w, http.StatusNotFound, "邀请链接无效或已失效")
			return
		}
		g = grp
	}

	if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), g.GroupID, claims.UID) {
		writeErr(w, http.StatusForbidden, "您已被移出该群组，无法重新加入")
		return
	}

	// P2: If caller is already a member, return immediately without consuming multi-invite usage count or creating a join request.
	if s.store.IsGroupMember(r.Context(), g.GroupID, claims.UID) {
		sanitized := s.sanitizeGroupForViewer(r.Context(), claims, g)
		s.hydrateGroupMedia(sanitized)
		s.attachGroupViewerRights(r.Context(), sanitized, claims.UID)
		writeJSON(w, http.StatusOK, map[string]any{"group": sanitized, "already_member": true})
		return
	}

	needApproval := g.JoinRequestRequired || (multiInv != nil && multiInv.RequestNeeded)
	if needApproval && !g.IsActiveOwner(claims.UID) && !s.store.IsGroupAdminOrOwner(r.Context(), g.GroupID, claims.UID) {
		jr := &models.GroupJoinRequest{
			GroupID:    g.GroupID,
			UserUID:    claims.UID,
			InviteSlug: slug,
		}
		if err := s.store.CreateGroupJoinRequest(r.Context(), jr); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		sanitized := s.sanitizeGroupForViewer(r.Context(), claims, g)
		s.hydrateGroupMedia(sanitized)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"pending_approval": true,
			"group":            sanitized,
			"request":          jr,
			"message":          "已提交入群申请，等待管理员审批",
		})
		return
	}

	if multiInv != nil {
		if err := s.store.RecordGroupInviteUse(r.Context(), multiInv.Slug, g.GroupID, claims.UID); err != nil {
			writeErr(w, http.StatusGone, "该邀请链接已失效或已达使用人数上限")
			return
		}
	}
	if err := s.store.AddGroupMembers(r.Context(), g.GroupID, []string{claims.UID}); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.JoinGroupOnline(claims.UID, g.GroupID)
	_ = s.hub.AddSubscribers(r.Context(), g.GroupID, models.ChannelTypeGroup, []string{claims.UID})
	s.deliverGroupWelcomeMessages(r.Context(), g.GroupID, claims.UID)
	updated, _ := s.store.GetGroup(r.Context(), g.GroupID)
	sanitized := s.sanitizeGroupForViewer(r.Context(), claims, updated)
	s.hydrateGroupMedia(sanitized)
	s.attachGroupViewerRights(r.Context(), sanitized, claims.UID)
	writeJSON(w, http.StatusOK, map[string]any{"group": sanitized})
}

func (s *Server) handleRemoveGroupMember(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	targetUID := chi.URLParam(r, "uid")
	grp, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	isOwner := grp.IsActiveOwner(claims.UID)
	isGroupMgr := s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID)
	if !isGroupMgr && claims.UID != targetUID && !isSysAdmin {
		writeErr(w, http.StatusForbidden, "permission denied")
		return
	}
	// Round 12 (P1-S6): Prevent kicking group owner or equal/higher group admin unless sys admin or owner!
	if claims.UID != targetUID && !isSysAdmin {
		if grp.IsActiveOwner(targetUID) {
			writeErr(w, http.StatusForbidden, "无法移出群主")
			return
		}
		if !isOwner {
			if targetInfo, _ := s.store.GetGroupMemberInfo(r.Context(), gid, targetUID); targetInfo != nil && (targetInfo.Role == "owner" || targetInfo.Role == "admin") {
				writeErr(w, http.StatusForbidden, "普通管理员无法移出其他管理员或群主")
				return
			}
			if actorInfo, _ := s.store.GetGroupMemberInfo(r.Context(), gid, claims.UID); actorInfo != nil && len(actorInfo.AdminRights) > 0 && !actorInfo.AdminRights["ban_users"] {
				writeErr(w, http.StatusForbidden, "您没有移出成员的管理员权限")
				return
			}
		}
	}
	var newOwnerUID string
	var dissolved bool
	if targetUID == grp.OwnerUID || grp.PendingCreatorUID == targetUID {
		newOwnerUID, dissolved, err = s.store.LeaveGroupWithSuccession(r.Context(), gid, targetUID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !dissolved && newOwnerUID != "" && targetUID == grp.OwnerUID {
			s.emitGroupCreatorServiceMessage(r.Context(), gid, targetUID, newOwnerUID, "new_creator_pending")
		}
	} else {
		_ = s.store.RemoveGroupMember(r.Context(), gid, targetUID)
	}
	if claims.UID != targetUID && !dissolved {
		_ = s.store.AddGroupBan(r.Context(), gid, targetUID)
	}
	action := "left"
	if claims.UID != targetUID {
		action = "kicked"
	}
	var updatedGroup *models.Group
	if !dissolved {
		if updated, uErr := s.store.GetGroup(r.Context(), gid); uErr == nil && updated != nil {
			updatedGroup = updated
		}
	}
	s.notifyGroupMemberRemoved(r.Context(), gid, targetUID, action, newOwnerUID, dissolved, updatedGroup)
	s.hub.LeaveGroupOnline(targetUID, gid)
	s.hub.RemoveSubscriber(gid, models.ChannelTypeGroup, targetUID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"dissolved":     dissolved,
		"new_owner_uid": newOwnerUID,
	})
}

func (s *Server) notifyGroupMemberRemoved(ctx context.Context, gid, targetUID, action, newOwnerUID string, dissolved bool, updated *models.Group) {
	if s.hub == nil || gid == "" {
		return
	}
	if action == "" {
		action = "kicked"
	}
	nowMS := time.Now().UnixMilli()
	targetBody := map[string]any{
		"group_id":   gid,
		"action":     action,
		"target_uid": targetUID,
		"dissolved":  dissolved,
	}
	if newOwnerUID != "" {
		targetBody["new_owner_uid"] = newOwnerUID
	}
	if updated != nil {
		gCopy := *updated
		gCopy.InviteSlug = ""
		gCopy.BannedUIDs = nil
		gCopy.MemberUIDs = nil
		s.hydrateGroupMedia(&gCopy)
		targetBody["group"] = &gCopy
	}
	targetPayload, _ := json.Marshal(targetBody)
	if strings.TrimSpace(targetUID) != "" {
		s.hub.PushToUIDs([]string{targetUID}, wshub.Event{
			Type:        "group.updated",
			ChannelID:   gid,
			ChannelType: models.ChannelTypeGroup,
			TargetUID:   targetUID,
			Payload:     targetPayload,
			Timestamp:   nowMS,
		})
	}
	if !dissolved {
		if updated == nil {
			if g, err := s.store.GetGroup(ctx, gid); err == nil && g != nil {
				updated = g
			}
		}
		if updated != nil {
			gCopy := *updated
			gCopy.InviteSlug = ""
			gCopy.BannedUIDs = nil
			s.hydrateGroupMedia(&gCopy)
			remBody := map[string]any{
				"group":      &gCopy,
				"group_id":   gid,
				"action":     action,
				"target_uid": targetUID,
			}
			if newOwnerUID != "" {
				remBody["new_owner_uid"] = newOwnerUID
			}
			remPayload, _ := json.Marshal(remBody)
			s.hub.PushToGroupOnline(gid, targetUID, wshub.Event{
				Type:        "group.updated",
				ChannelID:   gid,
				ChannelType: models.ChannelTypeGroup,
				Payload:     remPayload,
				Timestamp:   nowMS,
			})
		}
	}
}

func (s *Server) handleListForumTopics(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_forum_topics") {
		return
	}
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupMember(w, r, gid) {
		return
	}
	topics, err := s.store.ListForumTopics(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"topics": topics})
}

func (s *Server) handleCreateForumTopic(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_forum_topics") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupMember(w, r, gid) {
		return
	}
	grp, gErr := s.store.GetGroup(r.Context(), gid)
	if gErr != nil || grp == nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, grp, models.MsgTypeText, false, false); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	var req struct {
		Title     string `json:"title"`
		IconEmoji string `json:"icon_emoji"`
		IconColor string `json:"icon_color"`
		IsPinned  bool   `json:"is_pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.IsPinned && !s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群主或管理员可置顶话题")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		writeErr(w, http.StatusBadRequest, "话题标题不能为空")
		return
	}
	if req.IconEmoji == "" {
		req.IconEmoji = "💬"
	}
	if req.IconColor == "" {
		req.IconColor = "#40A7E3"
	}
	topic := &models.ForumTopic{
		TopicID:    "t_" + randomHex(6),
		GroupID:    gid,
		Title:      req.Title,
		IconEmoji:  req.IconEmoji,
		IconColor:  req.IconColor,
		CreatorUID: claims.UID,
		IsPinned:   req.IsPinned,
	}
	if err := s.store.CreateForumTopic(r.Context(), topic); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	payload, _ := json.Marshal(topic)
	s.hub.PushToGroupOnline(gid, "", wshub.Event{
		Type:        "topic.updated",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusCreated, map[string]any{"topic": topic})
}

func (s *Server) handleUpdateForumTopic(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_forum_topics") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	tid := chi.URLParam(r, "topicID")
	if !s.requireGroupMember(w, r, gid) {
		return
	}
	var req struct {
		Title    *string `json:"title"`
		IsPinned *bool   `json:"is_pinned"`
		IsClosed *bool   `json:"is_closed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	isMgr := s.store.IsGroupAdminOrOwner(r.Context(), gid, claims.UID) || models.IsAdminRole(claims.Role)
	var existingTopic *models.ForumTopic
	if topics, err := s.store.ListForumTopics(r.Context(), gid); err == nil {
		for i := range topics {
			if topics[i].TopicID == tid {
				existingTopic = &topics[i]
				break
			}
		}
	}
	if existingTopic == nil {
		writeErr(w, http.StatusNotFound, "topic not found")
		return
	}
	if !isMgr {
		if existingTopic.CreatorUID != claims.UID {
			writeErr(w, http.StatusForbidden, "仅话题创建者或群管理员可编辑话题")
			return
		}
		if req.IsPinned != nil {
			writeErr(w, http.StatusForbidden, "仅群主或管理员可修改话题置顶状态")
			return
		}
	}
	updated, err := s.store.UpdateForumTopic(r.Context(), gid, tid, req.Title, req.IsPinned, req.IsClosed)
	if err != nil {
		writeErr(w, http.StatusNotFound, "topic not found")
		return
	}
	payload, _ := json.Marshal(updated)
	s.hub.PushToGroupOnline(gid, "", wshub.Event{
		Type:        "topic.updated",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, map[string]any{"topic": updated})
}

func (s *Server) handleIncrementViews(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims != nil && !models.IsAdminRole(claims.Role) {
		if !allowSlidingWindowRate(&s.viewsRateMu, &s.viewsRateMap, claims.UID, 120, time.Minute) {
			writeErr(w, http.StatusTooManyRequests, "浏览量请求过于频繁，请稍后再试")
			return
		}
	}
	var req struct {
		MessageIDs []string `json:"message_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if len(req.MessageIDs) > 100 {
		req.MessageIDs = req.MessageIDs[:100]
	}
	counts := make(map[string]int, len(req.MessageIDs))
	for _, id := range req.MessageIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		m, err := s.store.GetMessageByID(r.Context(), id)
		if err != nil || m == nil {
			continue
		}
		if !s.canAccessChannel(r.Context(), claims, m.ChannelID, m.ChannelType) {
			continue
		}
		if claims != nil && !s.allowViewIncrement(claims.UID, id) {
			counts[id] = m.ViewsCount
			continue
		}
		if v, incErr := s.store.IncrementMessageViews(r.Context(), id); incErr == nil {
			counts[id] = v
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"views": counts})
}

func (s *Server) handleListChannelComments(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_channel_comments") {
		return
	}
	chID := strings.TrimSpace(chi.URLParam(r, "channelID"))
	postID := chi.URLParam(r, "postMsgID")
	if chID != "" {
		if !s.requireGroupMember(w, r, chID) {
			return
		}
		postMsg, err := s.store.GetMessageByID(r.Context(), postID)
		if err != nil || postMsg == nil {
			writeErr(w, http.StatusNotFound, "帖子不存在")
			return
		}
		if postMsg.ChannelID != chID {
			writeErr(w, http.StatusForbidden, "帖子不属于指定频道")
			return
		}
	} else if _, ok := s.requireMessageAccess(w, r, postID); !ok {
		return
	}
	comments, err := s.store.ListChannelComments(r.Context(), postID, 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"comments": comments})
}

func (s *Server) handleAddChannelComment(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_channel_comments") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	chID := strings.TrimSpace(chi.URLParam(r, "channelID"))
	postID := chi.URLParam(r, "postMsgID")
	if !s.requireGroupMember(w, r, chID) {
		return
	}
	grp, gErr := s.store.GetGroup(r.Context(), chID)
	if gErr != nil || grp == nil {
		writeErr(w, http.StatusNotFound, "频道或群组不存在")
		return
	}
	discGrp := s.resolveValidLinkedDiscussionGroup(r.Context(), grp)
	if code, errMsg := s.checkGroupSendRestrictionsEx(r.Context(), claims, grp, models.MsgTypeText, false, true, true); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	if discGrp != nil {
		if code, errMsg := s.checkLinkedDiscussionGroupCommentRestrictions(r.Context(), claims, discGrp, false); code != 0 {
			writeErr(w, code, errMsg)
			return
		}
	}
	postMsg, err := s.store.GetMessageByID(r.Context(), postID)
	if err != nil || postMsg == nil {
		writeErr(w, http.StatusNotFound, "帖子不存在")
		return
	}
	if postMsg.ChannelID != chID {
		writeErr(w, http.StatusForbidden, "帖子不属于指定频道")
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
		writeErr(w, http.StatusBadRequest, "评论内容不能为空")
		return
	}
	if code, msg := ValidateMessageLength(req.Text, false); code != "" {
		writeValidationErr(w, code, msg)
		return
	}
	hasURL := textOrEntitiesContainURL(req.Text, nil)
	if code, errMsg := s.checkGroupStructuredMediaAndLinksAllowed(r.Context(), claims, grp, false, hasURL); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	if discGrp != nil {
		if code, errMsg := s.checkGroupStructuredMediaAndLinksAllowed(r.Context(), claims, discGrp, false, hasURL); code != 0 {
			writeErr(w, code, errMsg)
			return
		}
		if discGrp.SlowModeSec > 0 && !models.IsAdminRole(claims.Role) &&
			!discGrp.IsActiveOwner(claims.UID) && !s.store.IsGroupAdminOrOwner(r.Context(), discGrp.GroupID, claims.UID) {
			if ok, remain := s.CheckAndRecordSlowMode(discGrp.GroupID, claims.UID, discGrp.SlowModeSec); !ok {
				writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("群组慢速模式开启中，请 %d 秒后再发送", remain))
				return
			}
		}
	}
	u, _ := s.store.GetUserByUID(r.Context(), claims.UID)
	fromName := claims.Username
	if u != nil && u.Nickname != "" {
		fromName = u.Nickname
	}
	c := &models.ChannelComment{
		CommentID: "cmt_" + randomHex(6),
		ChannelID: chID,
		PostMsgID: postID,
		FromUID:   claims.UID,
		FromName:  fromName,
		Text:      strings.TrimSpace(req.Text),
	}
	if err := s.store.AddChannelComment(r.Context(), c); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"comment": c})
}

// --- WebRTC 1v1 Audio/Video Call & Screen Share Signaling ---

func (s *Server) handleGetICEServers(w http.ResponseWriter, r *http.Request) {
	var parsed []map[string]any
	if err := json.Unmarshal([]byte(s.cfg.ICEServersJSON), &parsed); err != nil {
		parsed = []map[string]any{
			{"urls": []string{"stun:stun.miwifi.com:3478", "stun:stun.qq.com:3478", "stun:stun.chat.bilibili.com:3478"}},
		}
	}
	uid := "fdb"
	if c := getClaims(r.Context()); c != nil && c.UID != "" {
		uid = c.UID
	}
	if tc := GenerateTURNCredentials(s.cfg.TURNHost, s.cfg.TURNPort, s.cfg.TURNSecret, uid, 3600); tc != nil {
		entry := map[string]any{
			"urls": []string{tc.STUNURL, tc.TURNURL},
		}
		if tc.Password != "" {
			entry["username"] = tc.Username
			entry["credential"] = tc.Password
		}
		parsed = append([]map[string]any{entry}, parsed...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ice_servers": parsed})
}

func (s *Server) handleCallSignal(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		CallID      string          `json:"call_id"`
		TargetUID   string          `json:"target_uid"`
		SignalType  string          `json:"signal_type"` // offer | invite | answer | ice | ringing | accept | reject | hangup
		IsVideo     bool            `json:"is_video"`
		ScreenShare bool            `json:"screen_share"`
		SDP         string          `json:"sdp,omitempty"`
		Candidate   json.RawMessage `json:"candidate,omitempty"`
		Reason      string          `json:"reason,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.TargetUID == "" || req.SignalType == "" {
		writeErr(w, http.StatusBadRequest, "target_uid and signal_type required")
		return
	}
	if code, msg := s.validateCallPeerAccess(r.Context(), claims, req.TargetUID); code != 0 {
		writeErr(w, code, msg)
		return
	}
	isCallInit := strings.EqualFold(req.SignalType, "offer") || strings.EqualFold(req.SignalType, "invite")
	if isCallInit {
		if req.ScreenShare {
			if !s.requireFeature(w, r, "allow_screen_share") {
				return
			}
		} else if req.IsVideo {
			if !s.requireFeature(w, r, "allow_video_call") {
				return
			}
		} else {
			if !s.requireFeature(w, r, "allow_voice_call") {
				return
			}
		}
	}
	if req.CallID == "" {
		req.CallID = "call_" + randomHex(6)
	}
	u, _ := s.store.GetUserByUID(r.Context(), claims.UID)
	callerName := claims.Username
	if u != nil && u.Nickname != "" {
		callerName = u.Nickname
	}
	payload, _ := json.Marshal(map[string]any{
		"call_id":      req.CallID,
		"from_uid":     claims.UID,
		"from_name":    callerName,
		"target_uid":   req.TargetUID,
		"signal_type":  req.SignalType,
		"is_video":     req.IsVideo,
		"screen_share": req.ScreenShare,
		"sdp":          req.SDP,
		"candidate":    req.Candidate,
		"reason":       req.Reason,
	})
	s.hub.PushToUIDs([]string{req.TargetUID}, wshub.Event{
		Type:      "call.signal",
		FromUID:   claims.UID,
		TargetUID: req.TargetUID,
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"call_id":     req.CallID,
		"peer_online": s.isUserOnline(req.TargetUID),
	})
}

func clientIP(r *http.Request) string {
	return extractClientIP(r, nil, false)
}

func formatAuditDetail(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}
