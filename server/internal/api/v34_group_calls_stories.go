package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

func (s *Server) mountV34StoriesAndCallsRoutes(pr chi.Router) {
	// 24h Dynamic Stories (Moments)
	pr.Get("/api/v1/stories/feed", s.handleListStoriesFeed)
	pr.Get("/api/v1/stories/peer/{peerID}", s.handleListPeerStories)
	pr.Get("/api/v1/stories/archive", s.handleListMyStoriesArchive)
	pr.Get("/api/v1/stories/views", s.handleGetStoriesViews)
	pr.Get("/api/v1/stories/max-ids", s.handleGetStoriesMaxIDs)
	pr.Get("/api/v1/stories/close-friends", s.handleGetStoryCloseFriends)
	pr.Put("/api/v1/stories/close-friends", s.handlePutStoryCloseFriends)
	pr.Get("/api/v1/stories/blocklist", s.handleGetStoryBlocklist)
	pr.Put("/api/v1/stories/blocklist", s.handlePutStoryBlocklist)
	pr.Post("/api/v1/stories/peers/{uid}/hidden", s.handleToggleStoryPeerHidden)
	pr.Post("/api/v1/stories", s.handleCreateStory)
	pr.Patch("/api/v1/stories/{storyID}", s.handleUpdateStory)
	pr.Delete("/api/v1/stories/{storyID}", s.handleDeleteStory)
	pr.Post("/api/v1/stories/{storyID}/view", s.handleViewStory)
	pr.Post("/api/v1/stories/{storyID}/react", s.handleReactStory)
	pr.Get("/api/v1/stories/{storyID}/viewers", s.handleListStoryViewers)

	// Multi-Person Group Voice/Video Calls (Go Pion Native Telegram-SFU + WebRTC Mesh fallback)
	pr.Post("/api/v1/groups/{groupID}/call", s.handleStartGroupCall)
	pr.Get("/api/v1/groups/{groupID}/call", s.handleGetGroupActiveCall)
	pr.Post("/api/v1/groups/{groupID}/call/sfu-join", s.handleGroupCallSFUJoin)
	pr.Post("/api/v1/groups/{groupID}/call/sfu-renegotiate", s.handleGroupCallSFURenegotiate)
	pr.Get("/api/v1/calls/group/{callID}", s.handleGetGroupCallByID)
	pr.Post("/api/v1/calls/group/{callID}/join", s.handleJoinGroupCall)
	pr.Post("/api/v1/calls/group/{callID}/leave", s.handleLeaveGroupCall)
	pr.Patch("/api/v1/calls/group/{callID}/participants/{uid}", s.handleUpdateGroupCallParticipant)
	pr.Post("/api/v1/calls/group/{callID}/signal", s.handleGroupCallSignal)
	pr.Delete("/api/v1/calls/group/{callID}", s.handleDiscardGroupCall)
}

// ==================== 24h Dynamic Stories (Moments) ====================

// sanitizeStoryForViewer strips private AllowUserIDs and BlockUserIDs for non-owner/non-admin viewers (P1-SRV-2).
func sanitizeStoryForViewer(st *models.UserStory, viewerUID, viewerRole string) {
	if st == nil {
		return
	}
	if viewerUID != st.UserUID && !models.IsAdminRole(viewerRole) {
		st.AllowUserIDs = nil
		st.BlockUserIDs = nil
	}
}

// extractOSSStorageKeyFromURL parses a direct-OSS /oss-media/<storageKey> URL path.
func extractOSSStorageKeyFromURL(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	idx := strings.Index(u, "/oss-media/")
	if idx < 0 {
		return ""
	}
	rest := u[idx+len("/oss-media/"):]
	if q := strings.IndexAny(rest, "?#"); q >= 0 {
		rest = rest[:q]
	}
	return strings.TrimPrefix(strings.TrimSpace(rest), "/")
}

func (s *Server) resolveStoryMediaFile(ctx context.Context, mediaFileID, mediaURL string) *models.MediaFile {
	if s == nil || s.store == nil {
		return nil
	}
	fid := strings.TrimSpace(mediaFileID)
	if fid == "" {
		fid = extractMediaFileIDFromURLAPI(mediaURL)
	}
	if fid != "" {
		if mf, err := s.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
			return mf
		}
	}
	if key := extractOSSStorageKeyFromURL(mediaURL); key != "" {
		if mf, err := s.store.GetMediaFileByStorageKey(ctx, key); err == nil && mf != nil {
			return mf
		}
	}
	return nil
}

func (s *Server) hydrateStoryForAPI(ctx context.Context, st *models.UserStory, settings models.SystemSettings) {
	if s == nil || st == nil {
		return
	}
	if st.StoryIntID <= 0 && st.StoryID != "" && s.store != nil {
		if sid, err := s.store.GetOrCreateMTProtoMsgID(ctx, st.StoryID); err == nil && sid > 0 {
			st.StoryIntID = sid
		}
	}
	if st.MediaFileID == "" || st.PosterURL == "" || st.DurationMS == 0 || st.Width == 0 || st.Height == 0 {
		if mf := s.resolveStoryMediaFile(ctx, st.MediaFileID, st.MediaURL); mf != nil {
			if st.MediaFileID == "" {
				st.MediaFileID = mf.FileID
			}
			if st.DurationMS <= 0 && mf.DurationMS > 0 {
				st.DurationMS = mf.DurationMS
			}
			if st.Width <= 0 && mf.Width > 0 {
				st.Width = mf.Width
			}
			if st.Height <= 0 && mf.Height > 0 {
				st.Height = mf.Height
			}
			if st.PosterURL == "" {
				if mf.PosterKey != "" {
					st.PosterURL = "/api/v1/media/" + mf.FileID + "/poster"
				} else if mf.ThumbKey != "" {
					st.PosterURL = "/api/v1/media/" + mf.FileID + "/m"
				}
			}
		}
	}
	if st.PosterURL == "" && st.ThumbURL != "" {
		st.PosterURL = st.ThumbURL
	}
	if settings.Features.GlobalProtectContent || !settings.Features.AllowMediaDownload {
		st.NoForwards = true
	}
	st.IsExpired = !st.ExpiresAt.After(time.Now().UTC())
	s.signStoryMedia(st)
}

func (s *Server) signStoryMedia(st *models.UserStory) {
	if s == nil || st == nil {
		return
	}
	st.MediaURL = s.SignMediaURLIfLocal(st.MediaURL)
	st.ThumbURL = s.SignMediaURLIfLocal(st.ThumbURL)
	st.PosterURL = s.SignMediaURLIfLocal(st.PosterURL)
	st.AvatarURL = s.SignMediaURLIfLocal(st.AvatarURL)
}

func extractSignedPathMediaFileID(rawURL string) (string, string) {
	return parseStrictMediaURLAPI(rawURL)
}

// authorizeStoryMediaRef closes the Story REST HMAC media signing oracle (P0-GATE-1):
// any caller-supplied media_file_id, thumb_file_id, or local /api/v1/media/... & /oss-media/... URL
// MUST resolve to a media_file the caller uploaded or is authorized to access AND is not protected
// by protect_content / noforwards.
func (s *Server) authorizeStoryMediaRef(
	ctx context.Context,
	claims *Claims,
	settings models.SystemSettings,
	explicitFileID, rawURL string,
	isThumb bool,
) (*models.MediaFile, string, string, int, string) {
	fidExplicit := strings.TrimSpace(explicitFileID)
	uTrim := strings.TrimSpace(rawURL)
	fidFromURL, variant := extractSignedPathMediaFileID(uTrim)
	ossKey := extractOSSStorageKeyFromURL(uTrim)
	hasLocalPath := strings.Contains(uTrim, "/api/v1/media/") || ossKey != ""

	if fidExplicit != "" && fidFromURL != "" && fidExplicit != fidFromURL {
		return nil, "", "", http.StatusForbidden, "媒体文件标识与链接不一致"
	}
	isLocalRef := fidExplicit != "" || fidFromURL != "" || hasLocalPath
	if !isLocalRef {
		if uTrim != "" && !isSafeHTTPOrRelativeURL(uTrim) {
			return nil, "", "", http.StatusBadRequest, "不支持的媒体链接协议"
		}
		return nil, "", uTrim, 0, ""
	}

	mf := s.resolveStoryMediaFile(ctx, fidExplicit, uTrim)
	isAdmin := models.IsAdminRole(claims.Role)
	if mf == nil {
		if !isAdmin {
			return nil, "", "", http.StatusForbidden, "无权使用未知或无权限的媒体文件"
		}
		fid := fidExplicit
		if fid == "" {
			fid = fidFromURL
		}
		return nil, fid, uTrim, 0, ""
	}
	if s.store != nil {
		if burned, bErr := s.store.IsTTLMediaBurned(ctx, mf.FileID); bErr != nil || burned {
			if bErr != nil {
				return nil, "", "", http.StatusInternalServerError, "媒体状态校验失败"
			}
			return nil, "", "", http.StatusGone, "该阅后即焚媒体已销毁，无法使用"
		}
		if s.isActiveTTLMediaFile(ctx, mf.FileID) {
			return nil, "", "", http.StatusForbidden, "阅后即焚媒体禁止转发或复用"
		}
	}
	if mf.UploaderUID != claims.UID && !isAdmin {
		okAccess, _ := s.store.CanUserAccessMediaFile(ctx, claims.UID, mf.FileID)
		if !okAccess {
			return nil, "", "", http.StatusForbidden, "无权使用该媒体文件"
		}
		if settings.Features.GlobalProtectContent {
			return nil, "", "", http.StatusForbidden, "全局防转发模式下禁止复用他人媒体"
		}
		if protected, _ := s.store.IsMediaFileProtectedForUser(ctx, claims.UID, mf.FileID); protected {
			return nil, "", "", http.StatusForbidden, "受保护会话或禁止转发动态的媒体不可复用"
		}
	}
	canonURL := "/api/v1/media/" + mf.FileID
	if isThumb && variant != "" && variant != "orig" {
		canonURL = "/api/v1/media/" + mf.FileID + "/" + variant
	}
	return mf, mf.FileID, canonURL, 0, ""
}

func (s *Server) handleListStoriesFeed(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	settings, _ := s.store.GetSettings(r.Context())
	stories, err := s.store.ListActiveStories(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	prefs, _ := s.store.GetUserStoryPreferences(r.Context(), claims.UID)
	hiddenOwnerUIDs := prefs.HiddenOwnerUIDs
	if hiddenOwnerUIDs == nil {
		hiddenOwnerUIDs = []string{}
	}
	hiddenSet := make(map[string]bool, len(hiddenOwnerUIDs))
	for _, h := range hiddenOwnerUIDs {
		if h != "" && h != claims.UID {
			hiddenSet[h] = true
		}
	}
	hiddenOnly := r.URL.Query().Get("hidden") == "true" || r.URL.Query().Get("hidden") == "1"
	includeHidden := r.URL.Query().Get("include_hidden") == "true" || r.URL.Query().Get("include_hidden") == "1"

	viewer := s.viewerUser(r.Context(), claims)
	avatarAllowedCache := make(map[string]bool)
	canSeeAvatar := func(targetUID string) bool {
		if targetUID == "" || targetUID == claims.UID || models.IsAdminRole(claims.Role) {
			return true
		}
		if ok, cached := avatarAllowedCache[targetUID]; cached {
			return ok
		}
		targetU, uErr := s.store.GetUserByUID(r.Context(), targetUID)
		allowed := uErr == nil && targetU != nil && s.canViewUserProfilePhoto(r.Context(), viewer, targetU)
		avatarAllowedCache[targetUID] = allowed
		return allowed
	}

	filtered := make([]models.UserStory, 0, len(stories))
	for i := range stories {
		st := stories[i]
		isHidden := st.UserUID != claims.UID && hiddenSet[st.UserUID]
		if hiddenOnly {
			if !isHidden {
				continue
			}
		} else if !includeHidden && isHidden {
			continue
		}
		s.hydrateStoryForAPI(r.Context(), &st, settings)
		sanitizeStoryForViewer(&st, claims.UID, claims.Role)
		if !canSeeAvatar(st.UserUID) {
			st.AvatarURL = ""
		}
		filtered = append(filtered, st)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stories":           filtered,
		"hidden_owner_uids": hiddenOwnerUIDs,
		"hidden_peer_uids":  hiddenOwnerUIDs,
	})
}

func (s *Server) handleListPeerStories(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	peerID := chi.URLParam(r, "peerID")
	settings, _ := s.store.GetSettings(r.Context())
	var (
		stories []models.UserStory
		err     error
	)
	if r.URL.Query().Get("pinned") == "1" {
		stories, err = s.store.ListPinnedUserStories(r.Context(), peerID, claims.UID)
	} else {
		includeExpired := r.URL.Query().Get("include_expired") == "1" && (peerID == claims.UID || models.IsAdminRole(claims.Role))
		stories, err = s.store.ListUserStories(r.Context(), peerID, claims.UID, includeExpired)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	canSeePeerAvatar := true
	if peerID != claims.UID && !models.IsAdminRole(claims.Role) {
		viewer := s.viewerUser(r.Context(), claims)
		targetU, uErr := s.store.GetUserByUID(r.Context(), peerID)
		canSeePeerAvatar = uErr == nil && targetU != nil && s.canViewUserProfilePhoto(r.Context(), viewer, targetU)
	}
	for i := range stories {
		s.hydrateStoryForAPI(r.Context(), &stories[i], settings)
		sanitizeStoryForViewer(&stories[i], claims.UID, claims.Role)
		if !canSeePeerAvatar {
			stories[i].AvatarURL = ""
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"stories": stories})
}

func (s *Server) handleListMyStoriesArchive(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	settings, _ := s.store.GetSettings(r.Context())
	stories, err := s.store.ListUserStories(r.Context(), claims.UID, claims.UID, true)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range stories {
		s.hydrateStoryForAPI(r.Context(), &stories[i], settings)
	}
	writeJSON(w, http.StatusOK, map[string]any{"stories": stories})
}

func (s *Server) canViewerUIDSeeStory(ctx context.Context, st *models.UserStory, viewerUID string) bool {
	if st == nil || viewerUID == "" {
		return false
	}
	if st.UserUID == viewerUID {
		return true
	}
	if u, err := s.store.GetUserByUID(ctx, viewerUID); err == nil && u != nil && models.IsAdminRole(u.Role) {
		return true
	}
	if !st.IsPinned && !st.ExpiresAt.After(time.Now().UTC()) {
		return false
	}
	if s.store.IsBlocked(ctx, st.UserUID, viewerUID) {
		return false
	}
	for _, b := range st.BlockUserIDs {
		if b == viewerUID {
			return false
		}
	}
	ownerPrefs, _ := s.store.GetUserStoryPreferences(ctx, st.UserUID)
	for _, b := range ownerPrefs.BlocklistUIDs {
		if b == viewerUID {
			return false
		}
	}
	inAllow := false
	for _, a := range st.AllowUserIDs {
		if a == viewerUID {
			inAllow = true
			break
		}
	}
	inCloseFriends := false
	for _, cf := range ownerPrefs.CloseFriendUIDs {
		if cf == viewerUID {
			inCloseFriends = true
			break
		}
	}
	switch strings.ToLower(strings.TrimSpace(st.Privacy)) {
	case "", "everybody", "everyone":
		return true
	case "contacts":
		return s.store.HasContact(ctx, st.UserUID, viewerUID) || inAllow
	case "close_friends":
		return inAllow || inCloseFriends
	case "selected":
		return inAllow
	default:
		return false
	}
}

func (s *Server) broadcastStoryUpdate(ctx context.Context, ownerUID string, action string, story *models.UserStory, extraActorUID ...string) {
	if s.hub == nil {
		return
	}
	var storyID string
	var storyIntID int
	if story != nil {
		storyID = story.StoryID
		storyIntID = story.StoryIntID
		if storyIntID <= 0 && storyID != "" && s.store != nil {
			if sid, err := s.store.GetOrCreateMTProtoMsgID(ctx, storyID); err == nil && sid > 0 {
				storyIntID = sid
			}
		}
	}
	// Privacy-safe lightweight WS signal: NEVER embed raw story or pre-signed media URLs
	// in shared fanout; Web clients pull privacy-checked stories via /api/v1/stories/peer/{ownerUID}.
	payload, _ := json.Marshal(map[string]any{
		"action":       action,
		"owner_uid":    ownerUID,
		"story_id":     storyID,
		"story_int_id": storyIntID,
		"origin":       "rest",
	})
	ev := wshub.Event{Type: "story.updated", Payload: payload, Timestamp: time.Now().UnixMilli()}
	if action == "reacted" {
		targets := []string{ownerUID}
		for _, a := range extraActorUID {
			if a = strings.TrimSpace(a); a != "" {
				targets = append(targets, a)
			}
		}
		s.hub.PushToUIDs(dedupStrings(targets), ev)
		return
	}
	candidates := append([]string{ownerUID}, s.userFriendUIDs(ctx, ownerUID)...)
	if story != nil && len(story.AllowUserIDs) > 0 {
		candidates = append(candidates, story.AllowUserIDs...)
	}
	candidates = dedupStrings(candidates)
	if action == "deleted" || story == nil {
		s.hub.PushToUIDs(candidates, ev)
		return
	}
	allowed := make([]string, 0, len(candidates))
	for _, uid := range candidates {
		if s.canViewerUIDSeeStory(ctx, story, uid) {
			allowed = append(allowed, uid)
		}
	}
	if len(allowed) > 0 {
		s.hub.PushToUIDs(allowed, ev)
	}
}

func (s *Server) handleCreateStory(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	settings, _ := s.store.GetSettings(r.Context())

	var req struct {
		RepostStoryID string   `json:"repost_story_id"`
		MediaURL      string   `json:"media_url"`
		MediaFileID   string   `json:"media_file_id"`
		MediaType     string   `json:"media_type"` // photo | video
		ThumbURL      string   `json:"thumb_url"`
		ThumbFileID   string   `json:"thumb_file_id"`
		Duration      float64  `json:"duration"` // optional seconds fallback
		DurationMS    int      `json:"duration_ms"`
		Width         int      `json:"width"`
		Height        int      `json:"height"`
		NoForwards    *bool    `json:"noforwards"`
		Caption       string   `json:"caption"`
		EntitiesJSON  string   `json:"entities_json"`
		Privacy       string   `json:"privacy"` // everybody | contacts | close_friends | selected
		AllowUserIDs  []string `json:"allow_user_ids"`
		BlockUserIDs  []string `json:"block_user_ids"`
		TTLHours      int      `json:"ttl_hours"`
		Period        int      `json:"period"`
		IsPinned      bool     `json:"is_pinned"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	isAdminBypass := models.IsAdminRole(claims.Role) && settings.AdminBypassFlags
	req.RepostStoryID = strings.TrimSpace(req.RepostStoryID)
	req.MediaURL = strings.TrimSpace(req.MediaURL)
	req.MediaFileID = strings.TrimSpace(req.MediaFileID)
	if req.DurationMS <= 0 && req.Duration > 0 {
		req.DurationMS = int(math.Round(req.Duration * 1000))
	}

	// Round 17 (P1-WEB-3): Support reposting an eligible visible non-protected story via repost_story_id.
	if req.RepostStoryID != "" {
		src, sErr := s.store.GetStory(r.Context(), req.RepostStoryID)
		if sErr != nil || src == nil {
			writeErr(w, http.StatusNotFound, "来源动态不存在")
			return
		}
		if !s.canViewerSeeStoryREST(r.Context(), src, claims) {
			writeErr(w, http.StatusForbidden, "无权转发该动态")
			return
		}
		if !isAdminBypass && (src.NoForwards || settings.Features.GlobalProtectContent || !settings.Features.AllowMediaDownload || !settings.Features.AllowForwardMessages) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": "STORY_FORWARDS_RESTRICTED",
				"code":  "STORY_FORWARDS_RESTRICTED",
			})
			return
		}
		// Always bind repost media & thumb strictly to the authorized source story (prevent smuggling arbitrary URLs).
		req.MediaURL = src.MediaURL
		req.MediaFileID = src.MediaFileID
		req.MediaType = src.MediaType
		req.ThumbURL = src.ThumbURL
		req.ThumbFileID = src.ThumbFileID
		if req.DurationMS <= 0 {
			req.DurationMS = src.DurationMS
		}
		if req.Width <= 0 {
			req.Width = src.Width
		}
		if req.Height <= 0 {
			req.Height = src.Height
		}
	}

	if req.MediaURL == "" && req.MediaFileID != "" {
		req.MediaURL = "/api/v1/media/" + req.MediaFileID
	}
	if req.MediaURL == "" {
		writeErr(w, http.StatusBadRequest, "media_url or media_file_id is required")
		return
	}
	caption := strings.TrimSpace(req.Caption)
	if len([]rune(caption)) > models.MaxStoryCaptionRunes {
		writeErr(w, http.StatusBadRequest, "动态文案不能超过 2048 字")
		return
	}

	// D6: Daily story quota enforcement (last 24h UTC; honors AdminBypassFlags matching MTProto)
	dailyLimit := models.EffectiveStoryDailyLimit(settings)
	if !isAdminBypass {
		if cnt, cErr := s.store.CountUserStoriesSince(r.Context(), claims.UID, time.Now().UTC().Add(-24*time.Hour)); cErr == nil && cnt >= dailyLimit {
			writeErr(w, http.StatusTooManyRequests, "今日发布动态已达上限（每日最多 "+strconv.Itoa(dailyLimit)+" 条）")
			return
		}
	}

	// Resolve & authorize MediaFile / Thumb (P0-GATE-1: closes Story REST media signing oracle & protect_content bypass)
	var mf *models.MediaFile
	mediaFileID := req.MediaFileID
	thumbFileID := strings.TrimSpace(req.ThumbFileID)
	thumbURL := strings.TrimSpace(req.ThumbURL)
	if req.RepostStoryID != "" {
		mf = s.resolveStoryMediaFile(r.Context(), req.MediaFileID, req.MediaURL)
	} else {
		var canonMediaURL string
		var httpCode int
		var errMsg string
		mf, mediaFileID, canonMediaURL, httpCode, errMsg = s.authorizeStoryMediaRef(r.Context(), claims, settings, req.MediaFileID, req.MediaURL, false)
		if httpCode != 0 {
			writeErr(w, httpCode, errMsg)
			return
		}
		if canonMediaURL != "" {
			req.MediaURL = canonMediaURL
		}
		if thumbFileID != "" || thumbURL != "" {
			_, canonThumbFID, canonThumbURL, tCode, tErr := s.authorizeStoryMediaRef(r.Context(), claims, settings, thumbFileID, thumbURL, true)
			if tCode != 0 {
				writeErr(w, tCode, tErr)
				return
			}
			thumbFileID = canonThumbFID
			thumbURL = canonThumbURL
		}
	}
	durationMS := req.DurationMS
	width := req.Width
	height := req.Height
	mt := strings.ToLower(strings.TrimSpace(req.MediaType))
	if mf != nil {
		if mediaFileID == "" {
			mediaFileID = mf.FileID
		}
		if mt == "" {
			if strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") || strings.EqualFold(mf.Kind, "video") {
				mt = "video"
			} else {
				mt = "photo"
			}
		}
		if durationMS <= 0 && mf.DurationMS > 0 {
			durationMS = mf.DurationMS
		}
		if width <= 0 && mf.Width > 0 {
			width = mf.Width
		}
		if height <= 0 && mf.Height > 0 {
			height = mf.Height
		}
		if thumbURL == "" {
			if mf.PosterKey != "" {
				thumbURL = "/api/v1/media/" + mf.FileID + "/poster"
			} else if mf.ThumbKey != "" {
				thumbURL = "/api/v1/media/" + mf.FileID + "/m"
			}
		}
	}
	if thumbFileID == "" && thumbURL != "" {
		thumbFileID = extractMediaFileIDFromURLAPI(thumbURL)
	}
	if mt != "video" {
		mt = "photo"
	}

	// D6: Video duration enforcement (default 30s, clamped 5..120s, +999ms rounding tolerance)
	maxVideoSec := models.EffectiveStoryMaxVideoSec(settings)
	if mt == "video" && durationMS > maxVideoSec*1000+999 {
		writeErr(w, http.StatusBadRequest, "动态视频时长不能超过 "+strconv.Itoa(maxVideoSec)+" 秒")
		return
	}

	ttlSec := 86400
	if req.Period > 0 && req.Period <= 168*3600 {
		ttlSec = req.Period
	} else if req.TTLHours > 0 && req.TTLHours <= 168 {
		ttlSec = req.TTLHours * 3600
	}
	privacy := strings.ToLower(strings.TrimSpace(req.Privacy))
	switch privacy {
	case "contacts", "close_friends", "selected":
	default:
		privacy = "everybody"
	}

	// D5: Default noforwards = true (unless explicitly set false AND global protection/download allows)
	noForwards := settings.StoryDefaultNoForwards
	if req.NoForwards != nil {
		noForwards = *req.NoForwards
	}
	if settings.Features.GlobalProtectContent || !settings.Features.AllowMediaDownload {
		noForwards = true
	}

	cleanEntitiesJSON, entErr := validateStoryEntitiesJSON(strings.TrimSpace(req.EntitiesJSON))
	if entErr != "" {
		writeErr(w, http.StatusBadRequest, entErr)
		return
	}
	st := &models.UserStory{
		UserUID:      claims.UID,
		MediaURL:     req.MediaURL,
		MediaFileID:  mediaFileID,
		MediaType:    mt,
		ThumbURL:     thumbURL,
		ThumbFileID:  thumbFileID,
		DurationMS:   durationMS,
		Width:        width,
		Height:       height,
		NoForwards:   noForwards,
		Caption:      caption,
		EntitiesJSON: cleanEntitiesJSON,
		Privacy:      privacy,
		AllowUserIDs: req.AllowUserIDs,
		BlockUserIDs: req.BlockUserIDs,
		IsPinned:     req.IsPinned,
		ExpiresAt:    time.Now().UTC().Add(time.Duration(ttlSec) * time.Second),
	}
	if err := s.store.CreateStory(r.Context(), st); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if u, err := s.store.GetUserByUID(r.Context(), claims.UID); err == nil && u != nil {
		st.Username = u.Username
		st.Nickname = u.Nickname
		st.AvatarURL = u.AvatarURL
	}
	s.hydrateStoryForAPI(r.Context(), st, settings)
	s.broadcastStoryUpdate(r.Context(), claims.UID, "created", st)
	writeJSON(w, http.StatusCreated, map[string]any{"story": st})
}

func validateStoryEntitiesJSON(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	var ents []map[string]any
	if err := json.Unmarshal([]byte(raw), &ents); err != nil {
		return "", "entities_json 格式错误"
	}
	if len(ents) > MaxMessageEntities {
		return "", fmt.Sprintf("动态格式实体超过上限（最多 %d 个）", MaxMessageEntities)
	}
	for _, m := range ents {
		if m == nil {
			continue
		}
		rawType := m["type"]
		if rawType == nil {
			rawType = m["t"]
		}
		et := strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", rawType)))
		if et == "text_url" || et == "texturl" || et == "messageentitytexturl" || et == "url" || et == "messageentityurl" {
			if rawURL, ok := m["url"].(string); ok && strings.TrimSpace(rawURL) != "" {
				if !ValidateTextURLScheme(rawURL) {
					return "", "链接协议不受支持（仅允许 http/https/fdb/mailto）"
				}
			} else if et == "text_url" || et == "texturl" || et == "messageentitytexturl" {
				return "", "text_url 实体缺少合法链接"
			}
		}
	}
	return raw, ""
}

func (s *Server) handleUpdateStory(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	storyID := chi.URLParam(r, "storyID")
	st, err := s.store.GetStory(r.Context(), storyID)
	if err != nil || st == nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	if st.UserUID != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅发布者可编辑动态")
		return
	}
	prevStory := *st
	var req struct {
		Caption      *string   `json:"caption"`
		EntitiesJSON *string   `json:"entities_json"`
		Privacy      *string   `json:"privacy"`
		AllowUserIDs *[]string `json:"allow_user_ids"`
		BlockUserIDs *[]string `json:"block_user_ids"`
		IsPinned     *bool     `json:"is_pinned"`
		NoForwards   *bool     `json:"noforwards"`
		MediaFileID  *string   `json:"media_file_id"`
		MediaURL     *string   `json:"media_url"`
		MediaType    *string   `json:"media_type"` // photo | video
		ThumbFileID  *string   `json:"thumb_file_id"`
		ThumbURL     *string   `json:"thumb_url"`
		Duration     *float64  `json:"duration"`    // seconds
		DurationMS   *int      `json:"duration_ms"` // milliseconds
		Width        *int      `json:"width"`
		Height       *int      `json:"height"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	settings, _ := s.store.GetSettings(r.Context())
	if req.Caption != nil {
		capTrim := strings.TrimSpace(*req.Caption)
		if len([]rune(capTrim)) > models.MaxStoryCaptionRunes {
			writeErr(w, http.StatusBadRequest, "动态文案不能超过 2048 字")
			return
		}
		st.Caption = capTrim
	}
	if req.EntitiesJSON != nil {
		cleanEnts, entErr := validateStoryEntitiesJSON(*req.EntitiesJSON)
		if entErr != "" {
			writeErr(w, http.StatusBadRequest, entErr)
			return
		}
		st.EntitiesJSON = cleanEnts
	}
	if req.Privacy != nil {
		p := strings.ToLower(strings.TrimSpace(*req.Privacy))
		switch p {
		case "contacts", "close_friends", "selected":
			st.Privacy = p
		default:
			st.Privacy = "everybody"
		}
	}
	if req.AllowUserIDs != nil {
		st.AllowUserIDs = *req.AllowUserIDs
	}
	if req.BlockUserIDs != nil {
		st.BlockUserIDs = *req.BlockUserIDs
	}
	if req.IsPinned != nil {
		st.IsPinned = *req.IsPinned
	}
	if req.NoForwards != nil {
		st.NoForwards = *req.NoForwards
	}
	if settings.Features.GlobalProtectContent || !settings.Features.AllowMediaDownload {
		st.NoForwards = true
	}

	// Round 17 (P1-WEB-3 + P0-GATE-1): Optional media & thumb replacement with full authorization & protect_content checks.
	mediaEdited := false
	reqMediaFID := ""
	if req.MediaFileID != nil {
		reqMediaFID = strings.TrimSpace(*req.MediaFileID)
	}
	reqMediaURL := ""
	if req.MediaURL != nil {
		reqMediaURL = strings.TrimSpace(*req.MediaURL)
	}
	if reqMediaFID != "" || reqMediaURL != "" {
		mf, canonFID, canonURL, httpCode, errMsg := s.authorizeStoryMediaRef(r.Context(), claims, settings, reqMediaFID, reqMediaURL, false)
		if httpCode != 0 {
			writeErr(w, httpCode, errMsg)
			return
		}
		if canonFID != "" {
			st.MediaFileID = canonFID
		}
		if canonURL != "" {
			st.MediaURL = canonURL
		}
		if mf != nil {
			if req.MediaType == nil || strings.TrimSpace(*req.MediaType) == "" {
				if strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") || strings.EqualFold(mf.Kind, "video") {
					st.MediaType = "video"
				} else {
					st.MediaType = "photo"
				}
			}
			if mf.Width > 0 {
				st.Width = mf.Width
			}
			if mf.Height > 0 {
				st.Height = mf.Height
			}
			if mf.DurationMS > 0 {
				st.DurationMS = mf.DurationMS
			} else if st.MediaType == "photo" {
				st.DurationMS = 0
			}
			if mf.PosterKey != "" {
				st.ThumbFileID = mf.FileID
				st.ThumbURL = "/api/v1/media/" + mf.FileID + "/poster"
			} else if mf.ThumbKey != "" {
				st.ThumbFileID = mf.FileID
				st.ThumbURL = "/api/v1/media/" + mf.FileID + "/m"
			}
		}
		mediaEdited = true
	}
	if req.MediaType != nil && strings.TrimSpace(*req.MediaType) != "" {
		mt := strings.ToLower(strings.TrimSpace(*req.MediaType))
		if mt != "video" && mt != "photo" {
			writeErr(w, http.StatusBadRequest, "media_type must be photo or video")
			return
		}
		st.MediaType = mt
		if mt == "photo" {
			st.DurationMS = 0
		}
		mediaEdited = true
	}
	reqThumbFID := ""
	if req.ThumbFileID != nil {
		reqThumbFID = strings.TrimSpace(*req.ThumbFileID)
	}
	reqThumbURL := ""
	if req.ThumbURL != nil {
		reqThumbURL = strings.TrimSpace(*req.ThumbURL)
	}
	if reqThumbFID != "" || reqThumbURL != "" {
		_, canonThumbFID, canonThumbURL, tCode, tErr := s.authorizeStoryMediaRef(r.Context(), claims, settings, reqThumbFID, reqThumbURL, true)
		if tCode != 0 {
			writeErr(w, tCode, tErr)
			return
		}
		if canonThumbFID != "" {
			st.ThumbFileID = canonThumbFID
		}
		if canonThumbURL != "" {
			st.ThumbURL = canonThumbURL
		}
	}
	if req.DurationMS != nil {
		if *req.DurationMS >= 0 {
			st.DurationMS = *req.DurationMS
			mediaEdited = true
		}
	} else if req.Duration != nil {
		if *req.Duration >= 0 {
			st.DurationMS = int(math.Round(*req.Duration * 1000))
			mediaEdited = true
		}
	}
	if req.Width != nil && *req.Width > 0 {
		st.Width = *req.Width
	}
	if req.Height != nil && *req.Height > 0 {
		st.Height = *req.Height
	}
	if mediaEdited && st.MediaType == "video" {
		maxVideoSec := models.EffectiveStoryMaxVideoSec(settings)
		if st.DurationMS > maxVideoSec*1000+999 {
			writeErr(w, http.StatusBadRequest, "动态视频时长不能超过 "+strconv.Itoa(maxVideoSec)+" 秒")
			return
		}
	}

	updated, err := s.store.UpdateStory(r.Context(), st)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hydrateStoryForAPI(r.Context(), updated, settings)
	s.broadcastStoryUpdate(r.Context(), updated.UserUID, "updated", updated)
	// If privacy narrowed, instruct newly excluded viewers to drop the story from UI immediately.
	if s.hub != nil {
		prevCandidates := dedupStrings(append(s.userFriendUIDs(r.Context(), updated.UserUID), prevStory.AllowUserIDs...))
		revoked := make([]string, 0)
		for _, uid := range prevCandidates {
			if uid == updated.UserUID {
				continue
			}
			if s.canViewerUIDSeeStory(r.Context(), &prevStory, uid) && !s.canViewerUIDSeeStory(r.Context(), updated, uid) {
				revoked = append(revoked, uid)
			}
		}
		if len(revoked) > 0 {
			delPayload, _ := json.Marshal(map[string]any{
				"action":       "deleted",
				"owner_uid":    updated.UserUID,
				"story_id":     updated.StoryID,
				"story_int_id": updated.StoryIntID,
				"origin":       "rest",
			})
			s.hub.PushToUIDs(revoked, wshub.Event{Type: "story.updated", Payload: delPayload, Timestamp: time.Now().UnixMilli()})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"story": updated})
}

func (s *Server) handleDeleteStory(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	storyID := chi.URLParam(r, "storyID")
	st, err := s.store.GetStory(r.Context(), storyID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	if st.UserUID != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅发布者可删除动态")
		return
	}
	if sid, idErr := s.store.GetOrCreateMTProtoMsgID(r.Context(), st.StoryID); idErr == nil && sid > 0 {
		st.StoryIntID = sid
	}
	owner := claims.UID
	if models.IsAdminRole(claims.Role) {
		owner = ""
	}
	_ = s.store.DeleteStory(r.Context(), owner, storyID)
	s.broadcastStoryUpdate(r.Context(), st.UserUID, "deleted", st)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "story_id": storyID})
}

func (s *Server) canViewerSeeStoryREST(ctx context.Context, st *models.UserStory, claims *Claims) bool {
	if st == nil || claims == nil {
		return false
	}
	if st.UserUID == claims.UID || models.IsAdminRole(claims.Role) {
		return true
	}
	if !st.IsPinned && !st.ExpiresAt.After(time.Now().UTC()) {
		return false
	}
	isBlocked := s.store.IsBlocked(ctx, st.UserUID, claims.UID)
	if isBlocked {
		return false
	}
	for _, b := range st.BlockUserIDs {
		if b == claims.UID {
			return false
		}
	}
	ownerPrefs, _ := s.store.GetUserStoryPreferences(ctx, st.UserUID)
	for _, b := range ownerPrefs.BlocklistUIDs {
		if b == claims.UID {
			return false
		}
	}
	inAllow := false
	for _, a := range st.AllowUserIDs {
		if a == claims.UID {
			inAllow = true
			break
		}
	}
	inCloseFriends := false
	for _, cf := range ownerPrefs.CloseFriendUIDs {
		if cf == claims.UID {
			inCloseFriends = true
			break
		}
	}
	switch strings.ToLower(strings.TrimSpace(st.Privacy)) {
	case "", "everybody", "everyone":
		return true
	case "contacts":
		return s.store.HasContact(ctx, st.UserUID, claims.UID) || inAllow
	case "close_friends":
		return inAllow || inCloseFriends
	case "selected":
		return inAllow
	default:
		return false
	}
}

func (s *Server) handleViewStory(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	storyID := chi.URLParam(r, "storyID")
	st, err := s.store.GetStory(r.Context(), storyID)
	if err != nil || st == nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	if !s.canViewerSeeStoryREST(r.Context(), st, claims) {
		writeErr(w, http.StatusForbidden, "无权查看该动态")
		return
	}
	if err := s.store.MarkStoryViewed(r.Context(), storyID, claims.UID); err != nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"viewed": true})
}

func (s *Server) handleReactStory(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	if !s.requireFeature(w, r, "allow_reactions") {
		return
	}
	claims := getClaims(r.Context())
	storyID := chi.URLParam(r, "storyID")
	st, err := s.store.GetStory(r.Context(), storyID)
	if err != nil || st == nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	if !s.canViewerSeeStoryREST(r.Context(), st, claims) {
		writeErr(w, http.StatusForbidden, "无权回应该动态")
		return
	}
	var req struct {
		Reaction string `json:"reaction"`
		Emoji    string `json:"emoji"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	reaction := strings.TrimSpace(req.Reaction)
	if reaction == "" {
		reaction = strings.TrimSpace(req.Emoji)
	}
	if err := s.store.ReactStory(r.Context(), storyID, claims.UID, reaction); err != nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	if updated, uErr := s.store.GetStory(r.Context(), storyID); uErr == nil && updated != nil {
		settings, _ := s.store.GetSettings(r.Context())
		s.hydrateStoryForAPI(r.Context(), updated, settings)
		s.broadcastStoryUpdate(r.Context(), updated.UserUID, "reacted", updated, claims.UID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reaction": reaction})
}

func (s *Server) handleListStoryViewers(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	storyID := chi.URLParam(r, "storyID")
	st, err := s.store.GetStory(r.Context(), storyID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	if st.UserUID != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅发布者可查看动态访客列表")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	viewers, err := s.store.ListStoryViewers(r.Context(), storyID, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	viewer := s.viewerUser(r.Context(), claims)
	isSysAdmin := models.IsAdminRole(claims.Role)
	for i := range viewers {
		if !isSysAdmin && viewers[i].UID != claims.UID {
			targetU, uErr := s.store.GetUserByUID(r.Context(), viewers[i].UID)
			if uErr != nil || targetU == nil || !s.canViewUserProfilePhoto(r.Context(), viewer, targetU) {
				viewers[i].AvatarURL = ""
				continue
			}
		}
		viewers[i].AvatarURL = s.SignMediaURLIfLocal(viewers[i].AvatarURL)
	}
	writeJSON(w, http.StatusOK, map[string]any{"viewers": viewers, "count": len(viewers)})
}

func (s *Server) handleGetStoriesViews(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	rawIDs := strings.TrimSpace(r.URL.Query().Get("ids"))
	if rawIDs == "" {
		writeJSON(w, http.StatusOK, map[string]any{"views": []any{}})
		return
	}
	parts := strings.Split(rawIDs, ",")
	if len(parts) > 200 {
		parts = parts[:200]
	}
	type storyViewSummary struct {
		StoryID        string               `json:"story_id"`
		StoryIntID     int                  `json:"story_int_id,omitempty"`
		ViewsCount     int                  `json:"views_count"`
		ReactionsCount int                  `json:"reactions_count"`
		RecentViewers  []models.StoryViewer `json:"recent_viewers,omitempty"`
	}
	viewer := s.viewerUser(r.Context(), claims)
	isSysAdmin := models.IsAdminRole(claims.Role)
	avatarCache := make(map[string]bool)
	canSeeViewerAvatar := func(targetUID string) bool {
		if isSysAdmin || targetUID == "" || targetUID == claims.UID {
			return true
		}
		if ok, cached := avatarCache[targetUID]; cached {
			return ok
		}
		targetU, uErr := s.store.GetUserByUID(r.Context(), targetUID)
		allowed := uErr == nil && targetU != nil && s.canViewUserProfilePhoto(r.Context(), viewer, targetU)
		avatarCache[targetUID] = allowed
		return allowed
	}
	out := make([]storyViewSummary, 0, len(parts))
	for _, raw := range parts {
		idStr := strings.TrimSpace(raw)
		if idStr == "" {
			continue
		}
		goID := idStr
		if numID, err := strconv.Atoi(idStr); err == nil && numID > 0 {
			if resolved, rErr := s.store.ResolveMTProtoMsgID(r.Context(), numID); rErr == nil && resolved != "" {
				goID = resolved
			}
		}
		st, err := s.store.GetStory(r.Context(), goID)
		if err != nil || st == nil {
			continue
		}
		if !s.canViewerSeeStoryREST(r.Context(), st, claims) {
			continue
		}
		intID, _ := s.store.GetOrCreateMTProtoMsgID(r.Context(), st.StoryID)
		item := storyViewSummary{
			StoryID:        st.StoryID,
			StoryIntID:     intID,
			ViewsCount:     st.ViewsCount,
			ReactionsCount: st.ReactionsCount,
		}
		if st.UserUID == claims.UID || isSysAdmin {
			if viewers, vErr := s.store.ListStoryViewers(r.Context(), st.StoryID, 3); vErr == nil {
				for i := range viewers {
					if !canSeeViewerAvatar(viewers[i].UID) {
						viewers[i].AvatarURL = ""
						continue
					}
					viewers[i].AvatarURL = s.SignMediaURLIfLocal(viewers[i].AvatarURL)
				}
				item.RecentViewers = viewers
			}
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"views": out})
}

func (s *Server) handleGetStoriesMaxIDs(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	rawPeers := strings.TrimSpace(r.URL.Query().Get("peer_ids"))
	var peerUIDs []string
	if rawPeers != "" {
		for _, p := range strings.Split(rawPeers, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				peerUIDs = append(peerUIDs, p)
				if len(peerUIDs) >= 200 {
					break
				}
			}
		}
	}
	activeMap, err := s.store.ListUsersWithActiveStories(r.Context(), claims.UID, peerUIDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	maxIDs := make(map[string]int, len(activeMap))
	for uid, st := range activeMap {
		if sid, idErr := s.store.GetOrCreateMTProtoMsgID(r.Context(), st.StoryID); idErr == nil && sid > 0 {
			maxIDs[uid] = sid
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"max_ids": maxIDs})
}

// ==================== Story Preferences: Close Friends, Blocklist, Hidden Owners (Round 17) ====================

func (s *Server) handleGetStoryCloseFriends(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	prefs, err := s.store.GetUserStoryPreferences(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ids := prefs.CloseFriendUIDs
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"user_ids": ids})
}

func (s *Server) handlePutStoryCloseFriends(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	prefs, err := s.store.SetUserStoryCloseFriends(r.Context(), claims.UID, req.UserIDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ids := prefs.CloseFriendUIDs
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"user_ids": ids})
}

func (s *Server) handleGetStoryBlocklist(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	prefs, err := s.store.GetUserStoryPreferences(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ids := prefs.BlocklistUIDs
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"user_ids": ids})
}

func (s *Server) handlePutStoryBlocklist(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	prefs, err := s.store.SetUserStoryBlocklist(r.Context(), claims.UID, req.UserIDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ids := prefs.BlocklistUIDs
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"user_ids": ids})
}

func (s *Server) handleToggleStoryPeerHidden(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	targetUID := strings.TrimSpace(chi.URLParam(r, "uid"))
	if targetUID == "" || targetUID == claims.UID {
		writeErr(w, http.StatusBadRequest, "invalid peer uid")
		return
	}
	var req struct {
		Hidden bool `json:"hidden"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	prefs, err := s.store.SetUserStoryPeerHidden(r.Context(), claims.UID, targetUID, req.Hidden)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	hiddenIDs := prefs.HiddenOwnerUIDs
	if hiddenIDs == nil {
		hiddenIDs = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"peer_uid":          targetUID,
		"hidden":            req.Hidden,
		"hidden_owner_uids": hiddenIDs,
	})
}

// ==================== Admin Story Content Moderation (D8) ====================

func (s *Server) handleAdminListStories(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	settings, _ := s.store.GetSettings(r.Context())
	stories, total, err := s.store.ListAllStoriesAdmin(r.Context(), q, status, limit, offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range stories {
		s.hydrateStoryForAPI(r.Context(), &stories[i], settings)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stories": stories,
		"total":   total,
		"limit":   limit,
		"offset":  offset,
	})
}

func (s *Server) handleAdminDeleteStory(w http.ResponseWriter, r *http.Request) {
	storyID := chi.URLParam(r, "storyID")
	st, err := s.store.GetStory(r.Context(), storyID)
	if err != nil || st == nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	if sid, idErr := s.store.GetOrCreateMTProtoMsgID(r.Context(), st.StoryID); idErr == nil && sid > 0 {
		st.StoryIntID = sid
	}
	if err := s.store.DeleteStory(r.Context(), "", storyID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Trigger unreferenced media cleanup for removed story media
	var cand []string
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
	if len(cand) > 0 {
		s.cleanupUnreferencedMediaFileIDs(r.Context(), cand)
	}
	s.recordAdminAction(r, "delete_story", "story", storyID, map[string]any{
		"owner_uid": st.UserUID,
		"username":  st.Username,
		"caption":   st.Caption,
	})
	// P1-SRV-2: Privacy-safe deletion broadcast — strip full story object (caption/media/allow/block lists)!
	if s.hub != nil {
		payload, _ := json.Marshal(map[string]any{
			"action":         "deleted",
			"owner_uid":      st.UserUID,
			"story_id":       st.StoryID,
			"story_int_id":   st.StoryIntID,
			"reason":         "admin_deleted",
			"admin_takedown": true,
			"origin":         "admin",
		})
		s.hub.BroadcastAll(wshub.Event{
			Type:      "story.updated",
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "story_id": storyID})
}

// ==================== Multi-Person Group Voice/Video Calls ====================

func (s *Server) broadcastGroupCallEvent(ctx context.Context, eventType string, gc *models.GroupCall) {
	if s.hub == nil || gc == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{"call": gc, "origin": "rest"})
	ev := wshub.Event{
		Type:        eventType,
		ChannelID:   gc.GroupID,
		ChannelType: models.ChannelTypeGroup,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	}
	if uids := s.groupMemberUIDs(ctx, gc.GroupID); len(uids) > 0 {
		s.hub.PushToUIDs(uids, ev)
	}
}

func (s *Server) handleStartGroupCall(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	isSysAdmin := models.IsAdminRole(claims.Role)
	if !isSysAdmin {
		if !s.isUserInGroup(r.Context(), gid, claims.UID) || s.store.IsGroupBanned(r.Context(), gid, claims.UID) {
			writeErr(w, http.StatusForbidden, "仅群成员可发起群通话")
			return
		}
	}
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
	var req struct {
		Title   string `json:"title"`
		IsVideo bool   `json:"is_video"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req)
	if req.IsVideo && !s.requireFeature(w, r, "allow_video_call") {
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = g.Name + " 语音房"
	}
	gc, err := s.store.CreateOrGetGroupCall(r.Context(), gid, claims.UID, title, req.IsVideo)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.syncSFURoomCreate(r.Context(), gc)
	s.broadcastGroupCallEvent(r.Context(), "group_call.updated", gc)
	mode := "webrtc_mesh"
	maxVoice, maxVideo := 8, 8
	sfuEnabled := s.isSFUEnabled()
	if sfuEnabled {
		mode = "pion_sfu"
		maxVoice, maxVideo = 30, 9
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"call":            gc,
		"mode":            mode,
		"sfu_enabled":     sfuEnabled,
		"max_mesh_peers":  maxVoice,
		"max_voice_peers": maxVoice,
		"max_video_peers": maxVideo,
	})
}

func (s *Server) handleGetGroupActiveCall(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupMember(w, r, gid) {
		return
	}
	claims := getClaims(r.Context())
	if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), gid, claims.UID) {
		writeErr(w, http.StatusForbidden, "您已被封禁，无法访问群通话")
		return
	}
	gc, err := s.store.GetActiveGroupCallByGroup(r.Context(), gid)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"call": nil, "sfu_enabled": s.isSFUEnabled()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"call": gc, "sfu_enabled": s.isSFUEnabled()})
}

func (s *Server) handleGetGroupCallByID(w http.ResponseWriter, r *http.Request) {
	callID := chi.URLParam(r, "callID")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil || gc == nil {
		writeErr(w, http.StatusNotFound, "群通话房间不存在")
		return
	}
	if !s.requireGroupMember(w, r, gc.GroupID) {
		return
	}
	claims := getClaims(r.Context())
	if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), gc.GroupID, claims.UID) {
		writeErr(w, http.StatusForbidden, "您已被封禁，无法访问群通话")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"call": gc, "sfu_enabled": s.isSFUEnabled()})
}

func (s *Server) handleJoinGroupCall(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil || !gc.IsActive {
		writeErr(w, http.StatusNotFound, "群通话已结束或不存在")
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	if !isSysAdmin && (!s.isUserInGroup(r.Context(), gc.GroupID, claims.UID) || s.store.IsGroupBanned(r.Context(), gc.GroupID, claims.UID)) {
		writeErr(w, http.StatusForbidden, "仅群成员可加入群通话")
		return
	}
	var req struct {
		IsMuted   bool `json:"is_muted"`
		IsVideoOn bool `json:"is_video_on"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req)
	if req.IsVideoOn && !s.requireFeature(w, r, "allow_video_call") {
		return
	}
	isMgrOrAdmin := isSysAdmin || s.store.IsGroupAdminOrOwner(r.Context(), gc.GroupID, claims.UID)
	prevP, wasInCall := findGroupCallParticipant(gc, claims.UID)
	effectiveMuted := req.IsMuted
	canSelfUnmute := true
	if !isMgrOrAdmin && ((wasInCall && !prevP.CanSelfUnmute) || gc.JoinMuted) {
		effectiveMuted = true
		canSelfUnmute = false
	}
	updated, err := s.store.JoinGroupCall(r.Context(), callID, claims.UID, effectiveMuted, req.IsVideoOn)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if curP, ok := findGroupCallParticipant(updated, claims.UID); ok {
		curP.IsMuted = effectiveMuted
		curP.CanSelfUnmute = canSelfUnmute
		if curP.Volume <= 0 {
			curP.Volume = 10000
		}
		_ = s.store.UpsertGroupCallParticipantMeta(r.Context(), &curP)
		if refreshed, rErr := s.store.GetGroupCall(r.Context(), callID); rErr == nil && refreshed != nil {
			updated = refreshed
		}
	}
	s.syncSFUPeerMute(r.Context(), callID, claims.UID, effectiveMuted)
	s.broadcastGroupCallEvent(r.Context(), "group_call.updated", updated)
	writeJSON(w, http.StatusOK, map[string]any{"call": updated, "sfu_enabled": s.isSFUEnabled()})
}

func (s *Server) handleLeaveGroupCall(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil || gc == nil {
		writeJSON(w, http.StatusOK, map[string]any{"left": true})
		return
	}
	_, inCall := findGroupCallParticipant(gc, claims.UID)
	if !inCall {
		if !models.IsAdminRole(claims.Role) && (!s.isUserInGroup(r.Context(), gc.GroupID, claims.UID) || s.store.IsGroupBanned(r.Context(), gc.GroupID, claims.UID)) {
			writeErr(w, http.StatusForbidden, "无权操作此群通话")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"left": true})
		return
	}
	s.syncSFUPeerLeave(r.Context(), callID, claims.UID)
	updated, err := s.store.LeaveGroupCall(r.Context(), callID, claims.UID)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"left": true})
		return
	}
	evType := "group_call.updated"
	if !updated.IsActive {
		evType = "group_call.ended"
		s.syncSFURoomDelete(r.Context(), callID)
	}
	s.broadcastGroupCallEvent(r.Context(), evType, updated)
	writeJSON(w, http.StatusOK, map[string]any{"call": updated, "left": true})
}

func (s *Server) handleUpdateGroupCallParticipant(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	targetUID := chi.URLParam(r, "uid")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil || !gc.IsActive {
		writeErr(w, http.StatusNotFound, "群通话不存在")
		return
	}
	if !s.requireGroupMember(w, r, gc.GroupID) {
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	if !isSysAdmin && s.store.IsGroupBanned(r.Context(), gc.GroupID, claims.UID) {
		writeErr(w, http.StatusForbidden, "您已被封禁，无法操作群通话")
		return
	}
	isMgrOrAdmin := isSysAdmin || s.store.IsGroupAdminOrOwner(r.Context(), gc.GroupID, claims.UID)
	if targetUID != claims.UID && !isMgrOrAdmin {
		writeErr(w, http.StatusForbidden, "无权控制其他成员麦位")
		return
	}
	existing, found := findGroupCallParticipant(gc, targetUID)
	if !found {
		writeErr(w, http.StatusNotFound, "成员不在通话房间内")
		return
	}
	var req struct {
		IsMuted      *bool `json:"is_muted"`
		IsHandRaised *bool `json:"is_hand_raised"`
		IsPresenting *bool `json:"is_presenting"`
		IsVideoOn    *bool `json:"is_video_on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if targetUID == claims.UID && req.IsMuted != nil && !*req.IsMuted && !existing.CanSelfUnmute && !isMgrOrAdmin {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "管理员已将您静音，无法自行开麦",
			"code":  "CHAT_ADMIN_REQUIRED",
		})
		return
	}
	if req.IsPresenting != nil && *req.IsPresenting && !s.requireFeature(w, r, "allow_screen_share") {
		return
	}
	if req.IsVideoOn != nil && *req.IsVideoOn && !s.requireFeature(w, r, "allow_video_call") {
		return
	}
	if req.IsVideoOn != nil || req.IsPresenting != nil {
		targetClaims := claims
		if targetUID != claims.UID {
			if targetU, uErr := s.store.GetUserByUID(r.Context(), targetUID); uErr == nil && targetU != nil {
				targetClaims = &Claims{UID: targetU.UID, Role: targetU.Role}
			}
		}
		disallowVideo := !s.checkFeature(r.Context(), targetClaims, "allow_video_call")
		disallowScreen := !s.checkFeature(r.Context(), targetClaims, "allow_screen_share")
		if err := s.syncSFUPeerMedia(r.Context(), callID, targetUID, req.IsVideoOn, req.IsPresenting, &disallowVideo, &disallowScreen); err != nil {
			writeSFUError(w, err)
			return
		}
	}
	updated, err := s.store.UpdateGroupCallParticipant(r.Context(), callID, targetUID, req.IsMuted, req.IsHandRaised, req.IsPresenting, req.IsVideoOn)
	if err != nil {
		writeErr(w, http.StatusNotFound, "成员不在通话房间内")
		return
	}
	canSelfUnmute := existing.CanSelfUnmute
	if req.IsMuted != nil {
		if targetUID != claims.UID && *req.IsMuted {
			canSelfUnmute = false
		} else if targetUID != claims.UID && !*req.IsMuted {
			canSelfUnmute = true
		} else if isMgrOrAdmin {
			canSelfUnmute = true
		}
	}
	needMetaUpsert := canSelfUnmute != existing.CanSelfUnmute ||
		(req.IsVideoOn != nil && !*req.IsVideoOn && existing.VideoPaused) ||
		(req.IsPresenting != nil && !*req.IsPresenting && (existing.PresentationPaused || existing.PresentationSource != 0))
	if needMetaUpsert {
		if curP, ok := findGroupCallParticipant(updated, targetUID); ok {
			curP.CanSelfUnmute = canSelfUnmute
			if req.IsVideoOn != nil && !*req.IsVideoOn {
				curP.VideoPaused = false
			}
			if req.IsPresenting != nil && !*req.IsPresenting {
				curP.PresentationPaused = false
				curP.PresentationSource = 0
			}
			if curP.Volume <= 0 {
				curP.Volume = 10000
			}
			_ = s.store.UpsertGroupCallParticipantMeta(r.Context(), &curP)
			if refreshed, rErr := s.store.GetGroupCall(r.Context(), callID); rErr == nil && refreshed != nil {
				updated = refreshed
			}
		}
	}
	if req.IsMuted != nil {
		s.syncSFUPeerMute(r.Context(), callID, targetUID, *req.IsMuted)
	}
	s.broadcastGroupCallEvent(r.Context(), "group_call.updated", updated)
	writeJSON(w, http.StatusOK, map[string]any{"call": updated})
}

func (s *Server) handleGroupCallSignal(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil || !gc.IsActive {
		writeErr(w, http.StatusNotFound, "群通话不存在")
		return
	}
	if !s.requireGroupMember(w, r, gc.GroupID) {
		return
	}
	if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), gc.GroupID, claims.UID) {
		writeErr(w, http.StatusForbidden, "您已被封禁，无法发送群通话信令")
		return
	}
	var req struct {
		ToUID      string          `json:"to_uid"`
		SignalType string          `json:"signal_type"` // offer | answer | ice | speaking
		Payload    json.RawMessage `json:"payload"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || strings.TrimSpace(req.ToUID) == "" {
		writeErr(w, http.StatusBadRequest, "to_uid and signal_type are required")
		return
	}
	req.ToUID = strings.TrimSpace(req.ToUID)
	senderInCall := false
	targetInCall := false
	for _, p := range gc.Participants {
		if p.UID == claims.UID {
			senderInCall = true
		}
		if p.UID == req.ToUID {
			targetInCall = true
		}
	}
	if !senderInCall || !targetInCall {
		writeErr(w, http.StatusForbidden, "仅通话房间内的双方成员可互发群通话信令")
		return
	}
	evBytes, _ := json.Marshal(map[string]any{
		"call_id":     callID,
		"from_uid":    claims.UID,
		"to_uid":      req.ToUID,
		"signal_type": req.SignalType,
		"payload":     req.Payload,
	})
	s.hub.PushToUIDs([]string{req.ToUID}, wshub.Event{
		Type:      "group_call.signal",
		Payload:   evBytes,
		Timestamp: time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, map[string]any{"relayed": true})
}

func (s *Server) handleDiscardGroupCall(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ended": true})
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	if !isSysAdmin {
		if !s.isUserInGroup(r.Context(), gc.GroupID, claims.UID) || s.store.IsGroupBanned(r.Context(), gc.GroupID, claims.UID) {
			writeErr(w, http.StatusForbidden, "仅群内未封禁成员可操作群通话")
			return
		}
		if gc.CreatorUID != claims.UID && !s.store.IsGroupAdminOrOwner(r.Context(), gc.GroupID, claims.UID) {
			writeErr(w, http.StatusForbidden, "仅主持人或群管理员可结束群通话")
			return
		}
	}
	s.syncSFURoomDelete(r.Context(), callID)
	_ = s.store.EndGroupCall(r.Context(), callID)
	gc.IsActive = false
	s.broadcastGroupCallEvent(r.Context(), "group_call.ended", gc)
	writeJSON(w, http.StatusOK, map[string]any{"ended": true})
}
