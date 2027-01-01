package api

import (
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"

	"github.com/go-chi/chi/v5"
)

// verifyHS256Signature verifies an HS256 JWT signature segment using the server's JWTSecret
// without checking exp or session revocation (used to identify & strip even expired/revoked FDB JWTs
// before proxying to untrusted Mini-App upstreams).
func (s *Server) verifyHS256Signature(signingInput, sigB64 string) bool {
	if s == nil || signingInput == "" || sigB64 == "" {
		return false
	}
	got, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || len(got) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(s.cfg.JWTSecret))
	_, _ = mac.Write([]byte(signingInput))
	expected := mac.Sum(nil)
	return hmac.Equal(got, expected)
}

// normalizeMessageTextPayload ensures payload["text"] is always populated when legacy REST callers
// submit payload["content"] or payload["caption"], preventing blank bubbles on Windows/Android/iOS.
func normalizeMessageTextPayload(payload map[string]any) {
	if payload == nil {
		return
	}
	curText, _ := payload["text"].(string)
	if strings.TrimSpace(curText) != "" {
		return
	}
	for _, k := range []string{"content", "caption"} {
		if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
			payload["text"] = v
			return
		}
	}
}

// isPublicMediaKind returns true for media kinds intentionally accessible to any authenticated
// user (stickers, wallpapers, miniapp assets, branding). Avatars and GIFs go through CanUserAccessMediaFile.
func isPublicMediaKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "sticker", "wallpaper", "miniapp", "brand", "branding", "webpage_thumb":
		return true
	default:
		return false
	}
}

// isTTLMediaDisallowedForSender returns true when mf MUST NOT be locked or burned by a view-once (TTL)
// message authored by senderUID (other user's file, public media kind, profile avatar, or story media).
func isTTLMediaDisallowedForSender(mf *models.MediaFile, senderUID string) bool {
	if mf == nil {
		return false
	}
	senderUID = strings.TrimSpace(senderUID)
	if senderUID == "" || mf.UploaderUID != senderUID {
		return true
	}
	if isPublicMediaKind(mf.Kind) || strings.EqualFold(mf.Kind, "avatar") || strings.EqualFold(mf.Kind, "story") {
		return true
	}
	return false
}

// HydrateUserMedia is exported for cross-package callers (e.g., MTProto avatar broadcast).
func (s *Server) HydrateUserMedia(ctx context.Context, u *models.User) {
	s.hydrateUserMedia(ctx, u)
}

// HydrateGroupMedia is exported for cross-package callers (e.g., MTProto group avatar broadcast).
func (s *Server) HydrateGroupMedia(g *models.Group) {
	s.hydrateGroupMedia(g)
}

func (s *Server) isVideoAvatarOrigURL(ctx context.Context, rawURL, videoFileID string) bool {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return false
	}
	low := strings.ToLower(u)
	if strings.Contains(low, ".mp4") || strings.Contains(low, ".mov") || strings.Contains(low, ".webm") {
		if !strings.Contains(low, "/poster") && !strings.Contains(low, "/m") && !strings.Contains(low, "/x") {
			return true
		}
	}
	if videoFileID != "" && strings.Contains(u, "/api/v1/media/"+videoFileID) &&
		!strings.Contains(u, "/poster") && !strings.Contains(u, "/m") && !strings.Contains(u, "/x") {
		return true
	}
	return false
}

// hydrateUserMedia signs local avatar URLs onto the configured CDN and hydrates primary
// dynamic video avatar metadata (avatar_photo_id, avatar_video_url, video_file_id, video_start_ts, has_video_avatar).
func (s *Server) hydrateUserMedia(ctx context.Context, u *models.User) {
	if s == nil || u == nil {
		return
	}
	rawAvatarURL := strings.TrimSpace(u.AvatarURL)
	if u.AvatarURL != "" {
		u.AvatarURL = s.SignMediaURLIfLocal(u.AvatarURL)
	}
	if s.store == nil || u.UID == "" {
		return
	}
	photos, err := s.store.ListUserProfilePhotos(ctx, u.UID)
	if err != nil || len(photos) == 0 {
		return
	}
	var primary *models.UserProfilePhoto
	for i := range photos {
		if photos[i].IsPrimary {
			primary = &photos[i]
			break
		}
	}
	// Only fall back to non-primary rows if user still has a non-empty AvatarURL;
	// if AvatarURL was explicitly cleared and is_primary was cleared, NEVER resurrect an old avatar!
	if primary == nil && rawAvatarURL != "" {
		rawFID := extractMediaFileIDFromURLAPI(rawAvatarURL)
		for i := range photos {
			if (rawFID != "" && extractMediaFileIDFromURLAPI(photos[i].URL) == rawFID) || strings.TrimSpace(photos[i].URL) == rawAvatarURL {
				primary = &photos[i]
				break
			}
		}
		if primary == nil {
			primary = &photos[0]
		}
	}
	if primary == nil {
		u.AvatarPhotoID = ""
		u.VideoFileID = ""
		u.VideoStartTS = 0
		u.AvatarVideoURL = ""
		u.HasVideoAvatar = false
		return
	}
	u.AvatarPhotoID = primary.PhotoID
	if primary.VideoFileID != "" {
		u.VideoFileID = primary.VideoFileID
		u.VideoStartTS = primary.VideoStartTS
		u.AvatarVideoURL = s.SignMediaURL(primary.VideoFileID, "")
		u.HasVideoAvatar = true
		if u.AvatarURL == "" || s.isVideoAvatarOrigURL(ctx, u.AvatarURL, primary.VideoFileID) {
			if mf, mErr := s.store.GetMediaFile(ctx, primary.VideoFileID); mErr == nil && mf != nil && mf.PosterKey != "" {
				u.AvatarURL = s.SignMediaURL(primary.VideoFileID, "poster")
			} else if s.isVideoAvatarOrigURL(ctx, u.AvatarURL, primary.VideoFileID) {
				u.AvatarURL = ""
			}
		}
	}
}

// hydrateContactMedia signs a Contact's AvatarURL onto the configured CDN and hydrates dynamic video avatar fields.
func (s *Server) hydrateContactMedia(ctx context.Context, c *models.Contact) {
	if s == nil || c == nil {
		return
	}
	rawAvatarURL := strings.TrimSpace(c.AvatarURL)
	if c.AvatarURL != "" {
		c.AvatarURL = s.SignMediaURLIfLocal(c.AvatarURL)
	}
	if s.store == nil || c.UID == "" {
		return
	}
	photos, err := s.store.ListUserProfilePhotos(ctx, c.UID)
	if err != nil || len(photos) == 0 {
		return
	}
	var primary *models.UserProfilePhoto
	for i := range photos {
		if photos[i].IsPrimary {
			primary = &photos[i]
			break
		}
	}
	if primary == nil && rawAvatarURL != "" {
		rawFID := extractMediaFileIDFromURLAPI(rawAvatarURL)
		for i := range photos {
			if (rawFID != "" && extractMediaFileIDFromURLAPI(photos[i].URL) == rawFID) || strings.TrimSpace(photos[i].URL) == rawAvatarURL {
				primary = &photos[i]
				break
			}
		}
		if primary == nil {
			primary = &photos[0]
		}
	}
	if primary == nil {
		c.VideoFileID = ""
		c.VideoStartTS = 0
		c.AvatarVideoURL = ""
		c.HasVideoAvatar = false
		return
	}
	if primary.VideoFileID != "" {
		c.VideoFileID = primary.VideoFileID
		c.VideoStartTS = primary.VideoStartTS
		c.AvatarVideoURL = s.SignMediaURL(primary.VideoFileID, "")
		c.HasVideoAvatar = true
		if c.AvatarURL == "" || s.isVideoAvatarOrigURL(ctx, c.AvatarURL, primary.VideoFileID) {
			if mf, mErr := s.store.GetMediaFile(ctx, primary.VideoFileID); mErr == nil && mf != nil && mf.PosterKey != "" {
				c.AvatarURL = s.SignMediaURL(primary.VideoFileID, "poster")
			} else if s.isVideoAvatarOrigURL(ctx, c.AvatarURL, primary.VideoFileID) {
				c.AvatarURL = ""
			}
		}
	}
}

// authorizeMediaRef closes REST HMAC media signing oracles and unauthorized media references (P0-SEC-1 / P0-SEC-2):
// Any caller-supplied local file_id, /api/v1/media/<id>, or /oss-media/<key> reference MUST resolve to a
// MediaFile that the caller uploaded, is an admin for, is a non-protected public media kind, or is authorized
// to access via CanUserAccessMediaFile (strictly rejecting protect_content / noforwards media owned by others).
func (s *Server) authorizeMediaRef(ctx context.Context, claims *Claims, explicitFileID, rawURL string) (*models.MediaFile, int, string) {
	return s.authorizeMediaRefForScheduled(ctx, claims, explicitFileID, rawURL, "", false)
}

func (s *Server) authorizeMediaRefForScheduled(
	ctx context.Context,
	claims *Claims,
	explicitFileID, rawURL string,
	allowedScheduledID string,
	payloadHasTTL bool,
) (*models.MediaFile, int, string) {
	fidExplicit := strings.TrimSpace(explicitFileID)
	uTrim := strings.TrimSpace(rawURL)
	hasMediaMarker, hasOSSMarker, malformedPath := models.DetectLocalMediaURLMarkers(uTrim)
	fidFromURL, _ := extractSignedPathMediaFileID(uTrim)
	if fidFromURL == "" {
		fidFromURL = extractMediaFileIDFromURLAPI(uTrim)
	}
	ossKey := extractOSSStorageKeyFromCleanURLAPI(uTrim)
	hasMediaMarker = hasMediaMarker || fidFromURL != ""
	hasOSSMarker = hasOSSMarker || ossKey != ""

	// Fail-closed admission guard: reject dual-marker URLs (/oss-media/... + /api/v1/media/...),
	// unanchored/malformed/percent-encoded /api/v1/media/ URLs (e.g. in ?query/#fragment/prefix/traversal
	// or with ?x=%ZZ query poisoning), and malformed/traversal /oss-media/ URLs before ACL or signing.
	if hasMediaMarker && hasOSSMarker {
		return nil, http.StatusForbidden, "无权访问或引用该媒体文件"
	}
	if hasMediaMarker && (fidFromURL == "" || malformedPath) {
		return nil, http.StatusForbidden, "无权访问或引用该媒体文件"
	}
	if hasOSSMarker && (ossKey == "" || malformedPath) {
		return nil, http.StatusForbidden, "无权访问或引用该媒体文件"
	}
	hasLocalPath := hasMediaMarker || hasOSSMarker

	if fidExplicit != "" && fidFromURL != "" && fidExplicit != fidFromURL {
		return nil, http.StatusForbidden, "媒体文件标识与链接不一致"
	}
	isLocalRef := fidExplicit != "" || fidFromURL != "" || hasLocalPath
	if !isLocalRef {
		return nil, 0, ""
	}
	isAdmin := claims != nil && models.IsAdminRole(claims.Role)
	if fidExplicit != "" && ossKey != "" {
		mfByKey, kErr := s.store.GetMediaFileByStorageKey(ctx, ossKey)
		if kErr != nil || mfByKey == nil {
			if !isAdmin {
				return nil, http.StatusForbidden, "无权使用未知或无权限的对象存储链接"
			}
		} else if mfByKey.FileID != fidExplicit {
			return nil, http.StatusForbidden, "媒体文件标识与对象存储链接不一致"
		}
	}
	mf := s.resolveStoryMediaFile(ctx, fidExplicit, uTrim)
	if mf == nil {
		if !isAdmin {
			return nil, http.StatusForbidden, "无权使用未知或无权限的媒体文件"
		}
		return nil, 0, ""
	}
	if s.store != nil {
		if burned, bErr := s.store.IsTTLMediaBurned(ctx, mf.FileID); bErr != nil || burned {
			if bErr != nil {
				return nil, http.StatusInternalServerError, "媒体状态校验失败"
			}
			return nil, http.StatusGone, "该阅后即焚媒体已销毁，无法使用"
		}
		kvVal, kvErr := s.store.GetSystemKV(ctx, "ttl_media_file:"+mf.FileID)
		if kvErr != nil && !errors.Is(kvErr, store.ErrNotFound) {
			return nil, http.StatusInternalServerError, "媒体状态校验失败"
		}
		if kvTrim := strings.TrimSpace(kvVal); kvTrim != "" {
			schedID := strings.TrimSpace(allowedScheduledID)
			allowOwnScheduled := schedID != "" &&
				payloadHasTTL &&
				claims != nil &&
				mf.UploaderUID == claims.UID &&
				(kvTrim == "sched:"+schedID+":"+claims.UID ||
					(strings.HasPrefix(schedID, "sched_") && kvTrim == claims.UID))
			if !allowOwnScheduled {
				return nil, http.StatusForbidden, "阅后即焚媒体禁止转发或复用"
			}
		}
	}
	if payloadHasTTL {
		// R28-Iter9 (SRV-P0-03): View-once (TTL) messages may ONLY bind non-public, non-avatar, non-story
		// media uploaded by the sender themselves — prevents cross-user global 410 Gone burn IDOR.
		if claims == nil || isTTLMediaDisallowedForSender(mf, claims.UID) {
			return nil, http.StatusForbidden, "阅后即焚仅支持引用本人上传的非公开媒体"
		}
	}
	if isAdmin || (claims != nil && mf.UploaderUID == claims.UID) {
		return mf, 0, ""
	}
	if claims == nil || claims.UID == "" {
		return nil, http.StatusForbidden, "无权使用该媒体文件"
	}
	if protected, _ := s.store.IsMediaFileProtectedForUser(ctx, claims.UID, mf.FileID); protected {
		return nil, http.StatusForbidden, "受保护会话或禁止转发的媒体不可复用"
	}
	if isPublicMediaKind(mf.Kind) {
		return mf, 0, ""
	}
	okAccess, _ := s.store.CanUserAccessMediaFile(ctx, claims.UID, mf.FileID)
	if !okAccess {
		return nil, http.StatusForbidden, "无权使用该媒体文件"
	}
	if settings, sErr := s.store.GetSettings(ctx); sErr == nil && settings.Features.GlobalProtectContent {
		return nil, http.StatusForbidden, "全局防转发模式下禁止复用他人媒体"
	}
	return mf, 0, ""
}

// authorizePayloadMediaRefs validates all caller-supplied local media references inside a REST message payload
// (including nested album items/attachments, case-folded keys, and inline polls) before persisting or signing.
// Covers a strict superset of every key inspected by store.mediaMapReferencesFileID (14 keys + containers).
func (s *Server) authorizePayloadMediaRefs(ctx context.Context, claims *Claims, payload map[string]any) (int, string) {
	return s.authorizePayloadMediaRefsForScheduled(ctx, claims, payload, "")
}

func (s *Server) authorizePayloadMapDirect(
	ctx context.Context,
	claims *Claims,
	m map[string]any,
	allowedScheduledID string,
	payloadHasTTL bool,
) (int, string) {
	if m == nil {
		return 0, ""
	}
	checkOptionalMediaTokenOrURL := func(raw string) (int, string) {
		v := strings.TrimSpace(raw)
		if v == "" {
			return 0, ""
		}
		hasMediaMarker, hasOSSMarker, _ := models.DetectLocalMediaURLMarkers(v)
		signedFID, _ := extractSignedPathMediaFileID(v)
		if hasMediaMarker || hasOSSMarker ||
			signedFID != "" ||
			extractMediaFileIDFromURLAPI(v) != "" ||
			extractOSSStorageKeyFromCleanURLAPI(v) != "" ||
			extractOSSStorageKeyFromURL(v) != "" {
			if _, code, msg := s.authorizeMediaRefForScheduled(ctx, claims, "", v, allowedScheduledID, payloadHasTTL); code != 0 {
				return code, msg
			}
			return 0, ""
		}
		// Match bare file_id tokens ONLY when they resolve to an actual MediaFile in the store
		// (so builtin sticker/gif IDs still pass while preventing bare-token injection in URL fields).
		if !strings.Contains(v, "/") && !strings.ContainsAny(v, " \t\r\n") && s.store != nil {
			if mf, err := s.store.GetMediaFile(ctx, v); err == nil && mf != nil {
				if _, code, msg := s.authorizeMediaRefForScheduled(ctx, claims, v, "", allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			}
		}
		return 0, ""
	}

	var fileIDs, mediaFIDs, videoFIDs, thumbFIDs, optTokens []string
	var rawURLs, mediaURLs, thumbURLs, otherURLs []string
	var linkPreviews []map[string]any

	for k, val := range m {
		if val == nil {
			continue
		}
		folded := models.FoldJSONKeyASCII(k)
		if folded == "link_preview" {
			if lpMap, ok := val.(map[string]any); ok && lpMap != nil {
				linkPreviews = append(linkPreviews, lpMap)
			}
			continue
		}
		strVal, ok := val.(string)
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(strVal)
		if trimmed == "" {
			continue
		}
		switch folded {
		case "file_id":
			fileIDs = append(fileIDs, trimmed)
		case "media_file_id":
			mediaFIDs = append(mediaFIDs, trimmed)
		case "video_file_id":
			videoFIDs = append(videoFIDs, trimmed)
		case "thumb_file_id":
			thumbFIDs = append(thumbFIDs, trimmed)
		case "sticker_id", "gif_id":
			optTokens = append(optTokens, trimmed)
		case "url":
			rawURLs = append(rawURLs, trimmed)
		case "media_url":
			mediaURLs = append(mediaURLs, trimmed)
		case "thumb_url":
			thumbURLs = append(thumbURLs, trimmed)
		case "preview_url", "display_url", "poster_url", "avatar_url", "avatar_video_url":
			otherURLs = append(otherURLs, trimmed)
		}
	}

	checkPaired := func(fids, urls []string) (int, string) {
		if len(fids) > 0 && len(urls) > 0 {
			for _, fid := range fids {
				for _, u := range urls {
					if _, code, msg := s.authorizeMediaRefForScheduled(ctx, claims, fid, u, allowedScheduledID, payloadHasTTL); code != 0 {
						return code, msg
					}
					if code, msg := checkOptionalMediaTokenOrURL(u); code != 0 {
						return code, msg
					}
				}
			}
			return 0, ""
		}
		for _, fid := range fids {
			if _, code, msg := s.authorizeMediaRefForScheduled(ctx, claims, fid, "", allowedScheduledID, payloadHasTTL); code != 0 {
				return code, msg
			}
		}
		for _, u := range urls {
			if _, code, msg := s.authorizeMediaRefForScheduled(ctx, claims, "", u, allowedScheduledID, payloadHasTTL); code != 0 {
				return code, msg
			}
			if code, msg := checkOptionalMediaTokenOrURL(u); code != 0 {
				return code, msg
			}
		}
		return 0, ""
	}

	if code, msg := checkPaired(fileIDs, rawURLs); code != 0 {
		return code, msg
	}
	if code, msg := checkPaired(mediaFIDs, mediaURLs); code != 0 {
		return code, msg
	}
	for _, fid := range videoFIDs {
		if _, code, msg := s.authorizeMediaRefForScheduled(ctx, claims, fid, "", allowedScheduledID, payloadHasTTL); code != 0 {
			return code, msg
		}
	}
	if code, msg := checkPaired(thumbFIDs, thumbURLs); code != 0 {
		return code, msg
	}
	for _, tok := range optTokens {
		if code, msg := checkOptionalMediaTokenOrURL(tok); code != 0 {
			return code, msg
		}
	}
	for _, u := range otherURLs {
		if _, code, msg := s.authorizeMediaRefForScheduled(ctx, claims, "", u, allowedScheduledID, payloadHasTTL); code != 0 {
			return code, msg
		}
		if code, msg := checkOptionalMediaTokenOrURL(u); code != 0 {
			return code, msg
		}
	}
	for _, lpMap := range linkPreviews {
		var lpFIDs, lpImgs []string
		for lk, lv := range lpMap {
			sv, ok := lv.(string)
			if !ok {
				continue
			}
			trimmed := strings.TrimSpace(sv)
			if trimmed == "" {
				continue
			}
			switch models.FoldJSONKeyASCII(lk) {
			case "image_file_id":
				lpFIDs = append(lpFIDs, trimmed)
			case "image_url":
				lpImgs = append(lpImgs, trimmed)
			}
		}
		validateLP := func(rawFID, rawImg string) (int, string) {
			urlFID, _ := extractSignedPathMediaFileID(rawImg)
			if urlFID == "" {
				urlFID = extractMediaFileIDFromURLAPI(rawImg)
			}
			hasMediaMarker, hasOSSMarker, malformedPath := models.DetectLocalMediaURLMarkers(rawImg)
			hasLocalImg := hasMediaMarker || hasOSSMarker ||
				extractOSSStorageKeyFromCleanURLAPI(rawImg) != "" ||
				extractOSSStorageKeyFromURL(rawImg) != ""
			if rawFID != "" || urlFID != "" || hasLocalImg {
				if malformedPath || (hasMediaMarker && hasOSSMarker) {
					return http.StatusForbidden, "无权引用该链接预览缩略图"
				}
				if rawFID != "" && urlFID != "" && rawFID != urlFID {
					return http.StatusForbidden, "无权引用该链接预览缩略图"
				}
				candFID := urlFID
				if candFID == "" {
					candFID = rawFID
				}
				if !strings.HasPrefix(candFID, "wpt_") || s.store == nil {
					return http.StatusForbidden, "无权引用该链接预览缩略图"
				}
				mf, err := s.store.GetMediaFile(ctx, candFID)
				if err != nil || mf == nil || !strings.EqualFold(mf.Kind, "webpage_thumb") || !strings.HasPrefix(mf.FileID, "wpt_") {
					return http.StatusForbidden, "无权引用该链接预览缩略图"
				}
			}
			return 0, ""
		}
		if len(lpFIDs) > 0 && len(lpImgs) > 0 {
			for _, rf := range lpFIDs {
				for _, ri := range lpImgs {
					if code, msg := validateLP(rf, ri); code != 0 {
						return code, msg
					}
				}
			}
		} else {
			for _, rf := range lpFIDs {
				if code, msg := validateLP(rf, ""); code != 0 {
					return code, msg
				}
			}
			for _, ri := range lpImgs {
				if code, msg := validateLP("", ri); code != 0 {
					return code, msg
				}
			}
		}
	}
	return 0, ""
}

func (s *Server) authorizePayloadMediaRefsForScheduled(ctx context.Context, claims *Claims, payload map[string]any, allowedScheduledID string) (int, string) {
	if payload == nil {
		return 0, ""
	}
	payloadHasTTL := false
	for k, val := range payload {
		folded := models.FoldJSONKeyASCII(k)
		if (folded == "ttl_seconds" || folded == "media_ttl") && intFromAny(val) > 0 {
			payloadHasTTL = true
			break
		}
	}
	if code, msg := s.authorizePayloadMapDirect(ctx, claims, payload, allowedScheduledID, payloadHasTTL); code != 0 {
		return code, msg
	}
	for k, val := range payload {
		if val == nil {
			continue
		}
		switch models.FoldJSONKeyASCII(k) {
		case "items", "media", "attachments":
			if code, msg := s.authorizeNestedMediaValueForScheduled(ctx, claims, val, 1, allowedScheduledID, payloadHasTTL); code != 0 {
				return code, msg
			}
		case "media_json":
			rawMJ, ok := val.(string)
			if !ok {
				return http.StatusBadRequest, "无效的选项媒体元数据"
			}
			if strings.TrimSpace(rawMJ) != "" {
				if code, msg := s.authorizePollOptionMediaJSONDepthForScheduled(ctx, claims, rawMJ, 1, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			}
		case "option_meta_json":
			rawOM, ok := val.(string)
			if !ok {
				return http.StatusBadRequest, "无效的选项扩展元数据"
			}
			if trimmed := strings.TrimSpace(rawOM); trimmed != "" && trimmed != "{}" {
				if code, msg := s.authorizePollOptionMetaJSONDepthForScheduled(ctx, claims, trimmed, 1, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			}
		case "poll":
			switch typed := val.(type) {
			case map[string]any:
				if code, msg := s.authorizeInlinePollPayloadMediaDepthForScheduled(ctx, claims, typed, 0, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			case *models.Poll:
				if code, msg := s.authorizeInlinePollMedia(ctx, claims, typed); code != 0 {
					return code, msg
				}
			default:
				return http.StatusBadRequest, "无效的投票数据"
			}
		}
	}
	return 0, ""
}

const maxMediaNestDepth = 6

// authorizeNestedMediaValue recursively validates every map/slice and nested media_json/option_meta_json string
// case-insensitively against authorizePayloadMapDirect (SRV-R31-02: welcome messages, poll options, scheduled inline polls).
// Fails CLOSED with HTTP 400 whenever nesting depth exceeds maxMediaNestDepth or container/string types are malformed.
func (s *Server) authorizeNestedMediaValue(ctx context.Context, claims *Claims, v any, depth int) (int, string) {
	return s.authorizeNestedMediaValueForScheduled(ctx, claims, v, depth, "", false)
}

func (s *Server) authorizeNestedMediaValueForScheduled(
	ctx context.Context,
	claims *Claims,
	v any,
	depth int,
	allowedScheduledID string,
	payloadHasTTL bool,
) (int, string) {
	if v == nil {
		return 0, ""
	}
	if depth > maxMediaNestDepth {
		return http.StatusBadRequest, "媒体元数据嵌套过深"
	}
	switch typed := v.(type) {
	case map[string]any:
		if code, msg := s.authorizePayloadMapDirect(ctx, claims, typed, allowedScheduledID, payloadHasTTL); code != 0 {
			return code, msg
		}
		for k, val := range typed {
			if val == nil {
				continue
			}
			switch models.FoldJSONKeyASCII(k) {
			case "media_json":
				rawMJ, ok := val.(string)
				if !ok {
					return http.StatusBadRequest, "无效的选项媒体元数据"
				}
				if strings.TrimSpace(rawMJ) != "" {
					if code, msg := s.authorizePollOptionMediaJSONDepthForScheduled(ctx, claims, rawMJ, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
						return code, msg
					}
				}
			case "option_meta_json":
				rawOM, ok := val.(string)
				if !ok {
					return http.StatusBadRequest, "无效的选项扩展元数据"
				}
				if trimmed := strings.TrimSpace(rawOM); trimmed != "" && trimmed != "{}" {
					if code, msg := s.authorizePollOptionMetaJSONDepthForScheduled(ctx, claims, trimmed, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
						return code, msg
					}
				}
			case "options":
				rawOpts, ok := val.([]any)
				if !ok {
					return http.StatusBadRequest, "无效的投票选项"
				}
				if code, msg := s.authorizeNestedMediaValueForScheduled(ctx, claims, rawOpts, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			case "poll":
				switch pVal := val.(type) {
				case map[string]any:
					if code, msg := s.authorizeInlinePollPayloadMediaDepthForScheduled(ctx, claims, pVal, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
						return code, msg
					}
				case *models.Poll:
					if code, msg := s.authorizeInlinePollMedia(ctx, claims, pVal); code != 0 {
						return code, msg
					}
				default:
					return http.StatusBadRequest, "无效的投票数据"
				}
			case "items", "media", "attachments":
				if code, msg := s.authorizeNestedMediaValueForScheduled(ctx, claims, val, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			}
		}
	case []any:
		for _, elem := range typed {
			if code, msg := s.authorizeNestedMediaValueForScheduled(ctx, claims, elem, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
				return code, msg
			}
		}
	}
	return 0, ""
}

func (s *Server) authorizePollOptionMediaJSON(ctx context.Context, claims *Claims, rawMediaJSON string) (int, string) {
	return s.authorizePollOptionMediaJSONDepth(ctx, claims, rawMediaJSON, 0)
}

func (s *Server) authorizePollOptionMediaJSONDepth(ctx context.Context, claims *Claims, rawMediaJSON string, depth int) (int, string) {
	return s.authorizePollOptionMediaJSONDepthForScheduled(ctx, claims, rawMediaJSON, depth, "", false)
}

func (s *Server) authorizePollOptionMediaJSONDepthForScheduled(
	ctx context.Context,
	claims *Claims,
	rawMediaJSON string,
	depth int,
	allowedScheduledID string,
	payloadHasTTL bool,
) (int, string) {
	trimmed := strings.TrimSpace(rawMediaJSON)
	if trimmed == "" {
		return 0, ""
	}
	if depth > maxMediaNestDepth {
		return http.StatusBadRequest, "媒体元数据嵌套过深"
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || parsed == nil {
		return http.StatusBadRequest, "无效的选项媒体元数据"
	}
	return s.authorizeNestedMediaValueForScheduled(ctx, claims, parsed, depth, allowedScheduledID, payloadHasTTL)
}

func (s *Server) authorizePollOptionMetaJSON(ctx context.Context, claims *Claims, optionMetaJSON string) (int, string) {
	return s.authorizePollOptionMetaJSONDepthForScheduled(ctx, claims, optionMetaJSON, 0, "", false)
}

func (s *Server) authorizePollOptionMetaJSONDepthForScheduled(
	ctx context.Context,
	claims *Claims,
	optionMetaJSON string,
	depth int,
	allowedScheduledID string,
	payloadHasTTL bool,
) (int, string) {
	trimmed := strings.TrimSpace(optionMetaJSON)
	if trimmed == "" || trimmed == "{}" {
		return 0, ""
	}
	if depth > maxMediaNestDepth {
		return http.StatusBadRequest, "媒体元数据嵌套过深"
	}
	var metaMap map[string]map[string]any
	if err := json.Unmarshal([]byte(trimmed), &metaMap); err != nil || metaMap == nil {
		return http.StatusBadRequest, "无效的选项扩展元数据"
	}
	for _, entry := range metaMap {
		if entry == nil {
			return http.StatusBadRequest, "无效的选项扩展元数据"
		}
		if code, msg := s.authorizeNestedMediaValueForScheduled(ctx, claims, entry, depth, allowedScheduledID, payloadHasTTL); code != 0 {
			return code, msg
		}
	}
	return 0, ""
}

func (s *Server) authorizeInlinePollMedia(ctx context.Context, claims *Claims, p *models.Poll) (int, string) {
	if p == nil {
		return 0, ""
	}
	if code, msg := s.authorizePollOptionMetaJSON(ctx, claims, p.OptionMetaJSON); code != 0 {
		return code, msg
	}
	for _, opt := range p.Options {
		if strings.TrimSpace(opt.MediaJSON) != "" {
			if code, msg := s.authorizePollOptionMediaJSON(ctx, claims, opt.MediaJSON); code != 0 {
				return code, msg
			}
		}
	}
	return 0, ""
}

func (s *Server) authorizeInlinePollPayloadMedia(ctx context.Context, claims *Claims, pollMap map[string]any) (int, string) {
	return s.authorizeInlinePollPayloadMediaDepthForScheduled(ctx, claims, pollMap, 0, "", false)
}

func (s *Server) authorizeInlinePollPayloadMediaDepthForScheduled(
	ctx context.Context,
	claims *Claims,
	pollMap map[string]any,
	depth int,
	allowedScheduledID string,
	payloadHasTTL bool,
) (int, string) {
	if pollMap == nil {
		return 0, ""
	}
	if depth > maxMediaNestDepth {
		return http.StatusBadRequest, "媒体元数据嵌套过深"
	}
	if code, msg := s.authorizePayloadMapDirect(ctx, claims, pollMap, allowedScheduledID, payloadHasTTL); code != 0 {
		return code, msg
	}
	for k, val := range pollMap {
		if val == nil {
			continue
		}
		switch models.FoldJSONKeyASCII(k) {
		case "option_meta_json":
			rawOptMeta, ok := val.(string)
			if !ok {
				return http.StatusBadRequest, "无效的选项扩展元数据"
			}
			if trimmed := strings.TrimSpace(rawOptMeta); trimmed != "" && trimmed != "{}" {
				if code, msg := s.authorizePollOptionMetaJSONDepthForScheduled(ctx, claims, trimmed, depth, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			}
		case "options":
			rawOpts, ok := val.([]any)
			if !ok {
				return http.StatusBadRequest, "无效的投票选项"
			}
			for _, elem := range rawOpts {
				if code, msg := s.authorizeNestedMediaValueForScheduled(ctx, claims, elem, depth, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			}
		case "media_json":
			rawMJ, ok := val.(string)
			if !ok {
				return http.StatusBadRequest, "无效的选项媒体元数据"
			}
			if strings.TrimSpace(rawMJ) != "" {
				if code, msg := s.authorizePollOptionMediaJSONDepthForScheduled(ctx, claims, rawMJ, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			}
		case "items", "media", "attachments":
			if code, msg := s.authorizeNestedMediaValueForScheduled(ctx, claims, val, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
				return code, msg
			}
		case "poll":
			switch pVal := val.(type) {
			case map[string]any:
				if code, msg := s.authorizeInlinePollPayloadMediaDepthForScheduled(ctx, claims, pVal, depth+1, allowedScheduledID, payloadHasTTL); code != 0 {
					return code, msg
				}
			case *models.Poll:
				if code, msg := s.authorizeInlinePollMedia(ctx, claims, pVal); code != 0 {
					return code, msg
				}
			default:
				return http.StatusBadRequest, "无效的投票数据"
			}
		}
	}
	return 0, ""
}

// hydrateGroupMedia signs a Group's AvatarURL onto the configured CDN and populates AvatarVideoURL/HasVideoAvatar.
func (s *Server) hydrateGroupMedia(g *models.Group) {
	if s == nil || g == nil {
		return
	}
	if g.AvatarURL != "" {
		g.AvatarURL = s.SignMediaURLIfLocal(g.AvatarURL)
	}
	if g.VideoFileID != "" {
		g.AvatarVideoURL = s.SignMediaURL(g.VideoFileID, "")
		g.HasVideoAvatar = true
		if g.AvatarURL == "" || s.isVideoAvatarOrigURL(context.Background(), g.AvatarURL, g.VideoFileID) {
			if s.store != nil {
				if mf, mErr := s.store.GetMediaFile(context.Background(), g.VideoFileID); mErr == nil && mf != nil && mf.PosterKey != "" {
					g.AvatarURL = s.SignMediaURL(g.VideoFileID, "poster")
				} else if s.isVideoAvatarOrigURL(context.Background(), g.AvatarURL, g.VideoFileID) {
					g.AvatarURL = ""
				}
			}
		}
	}
}

// allowSlidingWindowRate checks a per-key sliding-window rate limit (maxCount events within window).
func allowSlidingWindowRate(mu *sync.Mutex, table *map[string][]time.Time, key string, maxCount int, window time.Duration) bool {
	if key == "" || maxCount <= 0 || window <= 0 {
		return true
	}
	now := time.Now()
	cutoff := now.Add(-window)
	mu.Lock()
	defer mu.Unlock()
	if *table == nil {
		*table = make(map[string][]time.Time)
	}
	if len(*table) > 10000 {
		for k, ts := range *table {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(*table, k)
			}
		}
	}
	prev := (*table)[key]
	kept := prev[:0]
	for _, t := range prev {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= maxCount {
		(*table)[key] = kept
		return false
	}
	kept = append(kept, now)
	(*table)[key] = kept
	return true
}

// allowViewIncrement deduplicates view increments per (uid, messageID) for 10 minutes.
func (s *Server) allowViewIncrement(uid, msgID string) bool {
	if uid == "" || msgID == "" {
		return false
	}
	key := uid + "|" + msgID
	now := time.Now()
	s.viewsDedupMu.Lock()
	defer s.viewsDedupMu.Unlock()
	if s.viewsDedupMap == nil {
		s.viewsDedupMap = make(map[string]time.Time)
	}
	if len(s.viewsDedupMap) > 50000 {
		cutoff := now.Add(-10 * time.Minute)
		for k, ts := range s.viewsDedupMap {
			if ts.Before(cutoff) {
				delete(s.viewsDedupMap, k)
			}
		}
	}
	if last, ok := s.viewsDedupMap[key]; ok && now.Sub(last) < 10*time.Minute {
		return false
	}
	s.viewsDedupMap[key] = now
	return true
}

// AllowViewIncrement exposes per-(uid, msgID) view increment dedup for MTProto handlers.
func (s *Server) AllowViewIncrement(uid, msgID string) bool {
	return s.allowViewIncrement(uid, msgID)
}

// handleDeepLinkRedirect serves unified branded deep-link landing/redirect pages for:
//   - GET /u/{username}
//   - GET /join/{slug}
//   - GET /contact/{token}
//   - GET /+{phone}
// Attempts to open native client via fdb:// URI scheme and provides a direct fallback to Download center (and Web when hosted on Web origin).
func (s *Server) handleDeepLinkRedirect(w http.ResponseWriter, r *http.Request) {
	var schemeURI, webHash, title, subtitle string
	switch {
	case strings.HasPrefix(r.URL.Path, "/u/"):
		u := strings.TrimPrefix(strings.TrimSpace(chi.URLParam(r, "username")), "@")
		if u == "" {
			http.Redirect(w, r, "https://dl.aiwl2027.com/", http.StatusFound)
			return
		}
		if storyID := strings.TrimSpace(chi.URLParam(r, "storyID")); storyID != "" {
			schemeURI = "fdb://resolve?domain=" + url.QueryEscape(u) + "&story=" + url.QueryEscape(storyID)
			webHash = "/#/u/" + url.PathEscape(u) + "/s/" + url.PathEscape(storyID)
			title = "@" + u + " 的动态 · 发电报"
			subtitle = "点击下方按钮在发电报客户端中查看 @" + u + " 的动态"
		} else {
			schemeURI = "fdb://resolve?domain=" + url.QueryEscape(u)
			webHash = "/#/u/" + url.PathEscape(u)
			title = "@" + u + " · 发电报"
			subtitle = "点击下方按钮在发电报客户端中打开 @" + u
		}
	case strings.HasPrefix(r.URL.Path, "/join/"):
		slug := strings.TrimSpace(chi.URLParam(r, "slug"))
		if slug == "" {
			http.Redirect(w, r, "https://dl.aiwl2027.com/", http.StatusFound)
			return
		}
		schemeURI = "fdb://join?invite=" + url.QueryEscape(slug)
		webHash = "/#/join/" + url.PathEscape(slug)
		title = "受邀加入发电报群聊"
		subtitle = "点击下方按钮在发电报客户端中查看或加入群组"
	case strings.HasPrefix(r.URL.Path, "/contact/"):
		tok := strings.TrimSpace(chi.URLParam(r, "token"))
		if tok == "" {
			http.Redirect(w, r, "https://dl.aiwl2027.com/", http.StatusFound)
			return
		}
		schemeURI = "fdb://contact?token=" + url.QueryEscape(tok)
		webHash = "/#/contact/" + url.PathEscape(tok)
		title = "添加发电报好友"
		subtitle = "点击下方按钮在发电报客户端中查看名片并添加好友"
	case strings.HasPrefix(r.URL.Path, "/+"):
		rawPhone := strings.TrimPrefix(strings.TrimSpace(r.URL.Path), "/+")
		digits := strings.Map(func(ch rune) rune {
			if ch >= '0' && ch <= '9' {
				return ch
			}
			return -1
		}, rawPhone)
		if len(digits) < 6 {
			http.Redirect(w, r, "https://dl.aiwl2027.com/", http.StatusFound)
			return
		}
		schemeURI = "fdb://resolve?phone=" + url.QueryEscape(digits)
		webHash = "/#/+" + url.PathEscape(digits)
		title = "+" + digits + " · 发电报"
		subtitle = "点击下方按钮在发电报客户端中通过手机号联系对方"
	default:
		http.Redirect(w, r, "https://dl.aiwl2027.com/", http.StatusFound)
		return
	}

	escTitle := html.EscapeString(title)
	escSub := html.EscapeString(subtitle)
	escScheme := html.EscapeString(schemeURI)
	escWeb := html.EscapeString(webHash)

	hostOnly := strings.ToLower(strings.TrimSpace(r.Host))
	if idx := strings.IndexByte(hostOnly, ':'); idx >= 0 {
		hostOnly = hostOnly[:idx]
	}
	isPublicLandingDomain := hostOnly == "aiwl2027.com" || hostOnly == "www.aiwl2027.com" || hostOnly == "dl.aiwl2027.com"

	secondaryActions := `<a class="btn btn-secondary" href="` + escWeb + `">在网页版中继续</a>
  <a class="dl" href="https://dl.aiwl2027.com/">还没有客户端？前往官方下载中心</a>`
	if isPublicLandingDomain {
		secondaryActions = `<a class="btn btn-secondary" href="https://dl.aiwl2027.com/">前往官方下载中心</a>`
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' https: data:; frame-ancestors 'none'")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8"/>
<meta name="viewport" content="width=device-width,initial-scale=1"/>
<title>` + escTitle + `</title>
<style>
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:linear-gradient(135deg,#0f172a,#1e293b);font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;color:#f8fafc;padding:24px;box-sizing:border-box}
.card{max-width:420px;width:100%;background:rgba(30,41,59,.92);border:1px solid rgba(148,163,184,.22);border-radius:20px;padding:32px 24px;text-align:center;box-shadow:0 24px 60px rgba(0,0,0,.45)}
.logo{width:64px;height:64px;margin:0 auto 16px;border-radius:18px;background:linear-gradient(135deg,#2563eb,#06b6d4);display:flex;align-items:center;justify-content:center;font-size:28px;font-weight:700}
h1{margin:0 0 10px;font-size:22px;font-weight:700}
p{margin:0 0 24px;font-size:14px;line-height:1.6;color:#cbd5e1}
.btn{display:block;width:100%;padding:13px 16px;border-radius:12px;text-decoration:none;font-weight:600;font-size:15px;box-sizing:border-box;margin-bottom:12px}
.btn-primary{background:#2563eb;color:#fff}
.btn-secondary{background:rgba(148,163,184,.16);color:#e2e8f0}
.dl{font-size:13px;color:#93c5fd;text-decoration:none;display:inline-block;margin-top:8px}
</style>
</head>
<body>
<div class="card">
  <div class="logo">电</div>
  <h1>` + escTitle + `</h1>
  <p>` + escSub + `</p>
  <a class="btn btn-primary" href="` + escScheme + `">在发电报客户端中打开</a>
  ` + secondaryActions + `
</div>
<script>setTimeout(function(){window.location.href=` + `"` + escScheme + `"` + `;},150);</script>
</body>
</html>`))
}

// QRLoginBridge connects REST Web QR Login (/api/v1/auth/qr/*) with MTProto auth.acceptLoginToken.
type QRLoginBridge interface {
	RegisterWebQRLoginToken(rawTok []byte, ttl time.Duration) error
	ConsumeWebQRLoginToken(rawTok []byte) (uid string, status string)
	AcceptWebQRLoginToken(rawTok []byte, uid string) error
}

type localQRTokenEntry struct {
	AcceptedUID string
	DeviceName  string
	Platform    string
	ExpiresAt   time.Time
}

func (s *Server) SetQRLoginBridge(bridge QRLoginBridge) {
	s.qrBridgeMu.Lock()
	s.qrBridge = bridge
	s.qrBridgeMu.Unlock()
}

func (s *Server) getQRLoginBridge() QRLoginBridge {
	s.qrBridgeMu.RLock()
	b := s.qrBridge
	s.qrBridgeMu.RUnlock()
	return b
}

func (s *Server) handleQRLoginCreate(w http.ResponseWriter, r *http.Request) {
	if settings, err := s.store.GetSettings(r.Context()); err == nil && !settings.Features.AllowQRLogin {
		writeErr(w, http.StatusForbidden, "管理员已关闭扫码登录功能")
		return
	}
	var req struct {
		DeviceName string `json:"device_name"`
		Platform   string `json:"platform"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	rawTok := make([]byte, 32)
	if _, err := crand.Read(rawTok); err != nil {
		writeErr(w, http.StatusInternalServerError, "二维码生成失败")
		return
	}
	ttl := 60 * time.Second
	expiresAt := time.Now().Add(ttl)
	tokB64 := base64.RawURLEncoding.EncodeToString(rawTok)

	if bridge := s.getQRLoginBridge(); bridge != nil {
		if err := bridge.RegisterWebQRLoginToken(rawTok, ttl); err != nil {
			writeErr(w, http.StatusTooManyRequests, "当前扫码登录请求过多，请稍后再试")
			return
		}
	}
	s.qrLocalMu.Lock()
	if s.qrLocalTokens == nil {
		s.qrLocalTokens = make(map[string]*localQRTokenEntry)
	}
	now := time.Now()
	for k, v := range s.qrLocalTokens {
		if v == nil || now.After(v.ExpiresAt) {
			delete(s.qrLocalTokens, k)
		}
	}
	s.qrLocalTokens[tokB64] = &localQRTokenEntry{
		DeviceName: strings.TrimSpace(req.DeviceName),
		Platform:   strings.TrimSpace(req.Platform),
		ExpiresAt:  expiresAt,
	}
	s.qrLocalMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"token":      tokB64,
		"qr_url":     "tg://login?token=" + tokB64,
		"expires_at": expiresAt.Unix(),
		"expires_in": int(ttl.Seconds()),
	})
}

func (s *Server) handleQRLoginStatus(w http.ResponseWriter, r *http.Request) {
	if settings, err := s.store.GetSettings(r.Context()); err == nil && !settings.Features.AllowQRLogin {
		writeErr(w, http.StatusForbidden, "管理员已关闭扫码登录功能")
		return
	}
	tokB64 := strings.TrimSpace(r.URL.Query().Get("token"))
	if tokB64 == "" {
		tokB64 = strings.TrimSpace(chi.URLParam(r, "token"))
	}
	rawTok, err := base64.RawURLEncoding.DecodeString(tokB64)
	if err != nil || len(rawTok) < 16 || len(rawTok) > 64 {
		writeJSON(w, http.StatusOK, map[string]any{"status": "expired"})
		return
	}

	now := time.Now()
	var acceptedUID, status, devName, platform string
	s.qrLocalMu.Lock()
	meta := s.qrLocalTokens[tokB64]
	if meta != nil && now.After(meta.ExpiresAt) {
		delete(s.qrLocalTokens, tokB64)
		meta = nil
	}
	if meta != nil {
		devName = meta.DeviceName
		platform = meta.Platform
	}
	s.qrLocalMu.Unlock()

	// SRV-R31-03: Require a live REST-origin local meta entry before touching the MTProto bridge!
	if meta == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "expired"})
		return
	}

	if bridge := s.getQRLoginBridge(); bridge != nil {
		acceptedUID, status = bridge.ConsumeWebQRLoginToken(rawTok)
	} else {
		s.qrLocalMu.Lock()
		cur := s.qrLocalTokens[tokB64]
		if cur == nil || now.After(cur.ExpiresAt) {
			delete(s.qrLocalTokens, tokB64)
			status = "expired"
		} else if cur.AcceptedUID == "" {
			status = "pending"
		} else {
			acceptedUID = cur.AcceptedUID
			delete(s.qrLocalTokens, tokB64)
			status = "authorized"
		}
		s.qrLocalMu.Unlock()
	}

	if status != "authorized" || acceptedUID == "" {
		if status == "expired" {
			s.qrLocalMu.Lock()
			delete(s.qrLocalTokens, tokB64)
			s.qrLocalMu.Unlock()
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": status})
		return
	}

	s.qrLocalMu.Lock()
	delete(s.qrLocalTokens, tokB64)
	s.qrLocalMu.Unlock()

	u, err := s.store.GetUserByUID(r.Context(), acceptedUID)
	if err != nil || u == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "expired"})
		return
	}
	if u.IsFrozen() {
		writeFrozenAccountError(w)
		return
	}
	if u.Status != "active" {
		writeErr(w, http.StatusForbidden, "账号已被管理员禁用")
		return
	}
	if devName == "" {
		devName = "发电报网页端"
	}
	if platform == "" {
		platform = "web"
	}
	extra := map[string]any{"status": "authorized"}
	if s.checkLogin2FAChallenge(w, r, u, 0, devName, platform, extra) {
		return
	}
	s.finishAuthResponseWithExtra(w, r, u, 0, devName, platform, extra)
}

func (s *Server) handleQRLoginAccept(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_qr_login") {
		return
	}
	claims := getClaims(r.Context())
	if claims == nil || claims.UID == "" {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if _, code, errMsg := s.requireConfirmedActiveSession(r.Context(), claims, "新设备未确认前无法批准扫码登录"); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	tokB64 := strings.TrimSpace(req.Token)
	if idx := strings.Index(tokB64, "token="); idx >= 0 {
		tokB64 = strings.TrimSpace(tokB64[idx+len("token="):])
		if amp := strings.IndexByte(tokB64, '&'); amp >= 0 {
			tokB64 = tokB64[:amp]
		}
	}
	rawTok, err := base64.RawURLEncoding.DecodeString(tokB64)
	if err != nil || len(rawTok) < 16 || len(rawTok) > 64 {
		writeErr(w, http.StatusBadRequest, "登录二维码已过期或无效")
		return
	}
	if bridge := s.getQRLoginBridge(); bridge != nil {
		if err := bridge.AcceptWebQRLoginToken(rawTok, claims.UID); err != nil {
			writeErr(w, http.StatusBadRequest, "登录二维码已过期或已被使用")
			return
		}
	} else {
		now := time.Now()
		s.qrLocalMu.Lock()
		entry, ok := s.qrLocalTokens[tokB64]
		if !ok || entry == nil || now.After(entry.ExpiresAt) {
			delete(s.qrLocalTokens, tokB64)
			s.qrLocalMu.Unlock()
			writeErr(w, http.StatusBadRequest, "登录二维码已过期或无效")
			return
		}
		if entry.AcceptedUID != "" && entry.AcceptedUID != claims.UID {
			s.qrLocalMu.Unlock()
			writeErr(w, http.StatusBadRequest, "登录二维码已被其他账号使用")
			return
		}
		entry.AcceptedUID = claims.UID
		s.qrLocalMu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ensureMTProtoFileIDMapped immediately persists the deterministic MTProto int64 file ID for a REST-uploaded
// MediaFile so native iOS/Android/Windows clients and the 7x24 avatar_integrity probe always find it mapped.
func (s *Server) ensureMTProtoFileIDMapped(ctx context.Context, fileID string) {
	if s == nil || s.store == nil || strings.TrimSpace(fileID) == "" {
		return
	}
	s.inspectorMu.RLock()
	detFn := s.inspectorHooks.DeterministicFileID
	s.inspectorMu.RUnlock()
	var tgFID int64
	if detFn != nil {
		tgFID = detFn(fileID)
	} else {
		tgFID = deterministicFileIDForInspector(fileID)
	}
	if tgFID != 0 {
		_ = s.store.UpsertMTProtoFileID(ctx, tgFID, fileID)
	}
}


