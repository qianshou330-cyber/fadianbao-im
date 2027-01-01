package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"io"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

// mountPublicV33Routes mounts immutable zero-external-dependency GIF assets (cacheable by Nginx).
func (s *Server) mountPublicV33Routes(r chi.Router) {
	r.Get("/api/v1/gifs/builtin/{gifID}", s.handleServeBuiltinGIF)
	r.Head("/api/v1/gifs/builtin/{gifID}", s.handleServeBuiltinGIF)
}

func (s *Server) mountV33Routes(pr chi.Router) {
	// 1. Single-RTT Channel Bootstrap (cuts cross-border chat-open RTTs from 3-4 -> 1!)
	pr.Get("/api/v1/channels/bootstrap", s.handleChannelBootstrap)

	// 2. Group Multi-Admins & Owner Transfer
	pr.Put("/api/v1/groups/{groupID}/admins/{uid}", s.handleSetGroupAdmin)
	pr.Post("/api/v1/groups/{groupID}/transfer-owner", s.handleTransferGroupOwner)

	// 3. Group Join Approval Queue
	pr.Get("/api/v1/groups/{groupID}/join-requests", s.handleListJoinRequests)
	pr.Post("/api/v1/groups/{groupID}/join-requests/review", s.handleReviewJoinRequests)

	// 4. Multi-Link Group Invites & Importers
	pr.Get("/api/v1/groups/{groupID}/invites", s.handleListGroupInvites)
	pr.Post("/api/v1/groups/{groupID}/invites", s.handleCreateGroupInvite)
	pr.Patch("/api/v1/groups/{groupID}/invites/{slug}", s.handleUpdateGroupInvite)
	pr.Delete("/api/v1/groups/{groupID}/invites/revoked", s.handleDeleteRevokedGroupInvites)
	pr.Delete("/api/v1/groups/{groupID}/invites/{slug}", s.handleDeleteGroupInvite)
	pr.Get("/api/v1/groups/{groupID}/invites/{slug}/importers", s.handleListGroupInviteImporters)

	// 5. Zero-Wall Built-in + Saved GIFs
	pr.Get("/api/v1/gifs/search", s.handleSearchGIFs)
	pr.Get("/api/v1/gifs/saved", s.handleListSavedGIFs)
	pr.Post("/api/v1/gifs/saved", s.handleSaveGIF)
	pr.Delete("/api/v1/gifs/saved/{gifID}", s.handleDeleteSavedGIF)

	// 6. Cloud-Synced Sticker Search & Recent/Favorite Stickers
	pr.Get("/api/v1/stickers/search", s.handleSearchStickers)
	pr.Get("/api/v1/stickers/user", s.handleListUserStickers)
	pr.Post("/api/v1/stickers/user", s.handleSaveUserSticker)
	pr.Delete("/api/v1/stickers/user/{kind}", s.handleClearUserStickers)
	pr.Delete("/api/v1/stickers/user/{kind}/{stickerID}", s.handleDeleteUserSticker)

	// 7. Unread @Mentions & Reactions Jump + Mark Read
	pr.Get("/api/v1/channels/unread-mentions", s.handleListUnreadMentions)
	pr.Post("/api/v1/channels/read-mentions", s.handleReadAllMentions)
	pr.Get("/api/v1/channels/unread-reactions", s.handleListUnreadReactions)
	pr.Post("/api/v1/channels/read-reactions", s.handleReadAllReactions)

	// 8. Common Groups, Multi-Avatar Gallery, Phone Lookup, Top Peers & Contact Notes
	pr.Get("/api/v1/users/{uid}/common-chats", s.handleListCommonChats)
	pr.Get("/api/v1/users/{uid}/photos", s.handleListProfilePhotos)
	pr.Post("/api/v1/users/{uid}/photos", s.handleAddProfilePhoto)
	pr.Put("/api/v1/users/{uid}/photos/{photoID}/primary", s.handleSetPrimaryProfilePhoto)
	pr.Delete("/api/v1/users/{uid}/photos/{photoID}", s.handleDeleteProfilePhoto)
	pr.Get("/api/v1/users/by-phone", s.handleGetUserByPhone)
	pr.Get("/api/v1/top-peers", s.handleListTopPeers)
	pr.Delete("/api/v1/top-peers/{uid}", s.handleHideTopPeer)
	pr.Patch("/api/v1/contacts/{peerUID}/note", s.handleUpdateContactNote)

	// 9. Moderation Reports Submission
	pr.Post("/api/v1/reports", s.handleCreateReport)

	// 10. Message Translation & Voice-to-Text Transcription (Gemini + Geo-Fallback + Offline Dictionary)
	pr.Post("/api/v1/messages/translate", s.handleTranslateMessage)
	pr.Post("/api/v1/messages/{id}/transcribe", s.handleTranscribeMessage)

	// 11. Account Auto-Delete TTL & Channel Theme / History TTL
	pr.Get("/api/v1/account/ttl", s.handleGetAccountTTL)
	pr.Patch("/api/v1/account/ttl", s.handleSetAccountTTL)
	pr.Put("/api/v1/channels/theme", s.handleSetChannelTheme)
}

func (s *Server) mountAdminV33Routes(ar chi.Router) {
	ar.Get("/api/v1/admin/reports", s.handleAdminListReports)
	ar.Post("/api/v1/admin/reports/{reportID}/resolve", s.handleAdminResolveReport)
	ar.Post("/api/v1/admin/translate/test", s.handleAdminTestTranslate)
}

// ==================== 1. Single-RTT Channel Bootstrap ====================

func (s *Server) handleChannelBootstrap(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	targetID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	ctRaw, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if ctRaw != models.ChannelTypeGroup {
		ctRaw = models.ChannelTypePerson
	}
	chType := uint8(ctRaw)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 40
	}
	if targetID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id is required")
		return
	}
	if chType == models.ChannelTypeGroup {
		if !s.requireGroupMember(w, r, targetID) {
			return
		}
	} else if targetID != claims.UID && !s.canInteractWithUser(r.Context(), claims, targetID) {
		writeErr(w, http.StatusForbidden, "当前暂不支持查看非好友私聊记录")
		return
	}

	channelKey := auditChannelKey(claims.UID, targetID, chType)
	msgs, err := s.store.ListChannelMessagesKeysetForViewer(r.Context(), claims.UID, channelKey, chType, nil, nil, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	settings, _ := s.store.GetSettings(r.Context())
	msgs = applyAntiRecallToMessages(msgs, settings, claims.Role)
	s.hydrateAuditMessagesMedia(r.Context(), msgs)

	pins, _ := s.store.ListChannelPins(r.Context(), channelKey, chType)
	if pins == nil {
		pins = []models.PinnedMessage{}
	}

	allSched, _ := s.store.ListScheduledMessages(r.Context(), claims.UID)
	sched := make([]models.ScheduledMessage, 0)
	for _, sm := range allSched {
		if sm.Status == "pending" && sm.ChannelType == chType && (sm.ChannelID == targetID || sm.ChannelID == channelKey) {
			sched = append(sched, sm)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"messages":           msgs,
		"pins":               pins,
		"scheduled":          sched,
		"anti_recall_policy": settings.AntiRecallPolicy,
		"anti_recall_mode":   models.EffectiveAntiRecallMode(settings),
	})
}

// ==================== 2. Multi-Admin & Owner Transfer ====================

var camelToSnakeAdminRights = map[string]string{
	"changeInfo":            "change_info",
	"postMessages":          "post_messages",
	"editMessages":          "edit_messages",
	"deleteMessages":        "delete_messages",
	"banUsers":              "ban_users",
	"inviteUsers":           "invite_users",
	"pinMessages":           "pin_messages",
	"addAdmins":             "add_admins",
	"anonymous":             "anonymous",
	"other":                 "other",
	"manageCall":            "manage_call",
	"manageTopics":          "manage_topics",
	"postStories":           "post_stories",
	"editStories":           "edit_stories",
	"deleteStories":         "delete_stories",
	"manageDirectMessages":  "manage_direct_messages",
	"manageRanks":           "manage_ranks",
	"manageLinkedPeers":     "manage_linked_peers",
	"manageWelcomeMessages": "manage_welcome_messages",
}

func normalizeAdminRightsMap(raw map[string]bool) (map[string]bool, bool) {
	if len(raw) == 0 {
		return map[string]bool{}, false
	}
	out := make(map[string]bool, len(raw))
	anyTrue := false
	for k, v := range raw {
		canon := strings.TrimSpace(k)
		if canon == "" {
			continue
		}
		if mapped, ok := camelToSnakeAdminRights[canon]; ok {
			canon = mapped
		}
		if v {
			out[canon] = true
			anyTrue = true
		} else if _, exists := out[canon]; !exists {
			out[canon] = false
		}
	}
	return out, anyTrue
}

func (s *Server) handleSetGroupAdmin(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	targetUID := chi.URLParam(r, "uid")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	if !g.IsActiveOwner(claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群主或系统管理员可设置群管理员")
		return
	}
	var req struct {
		Role        string          `json:"role"` // admin | member
		AdminRights map[string]bool `json:"admin_rights"`
		CustomTitle *string         `json:"custom_title"`
		Rank        *string         `json:"rank"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	normRights, anyTrue := normalizeAdminRightsMap(req.AdminRights)
	role := strings.TrimSpace(req.Role)
	if role == "" {
		if anyTrue {
			role = "admin"
		} else {
			role = "member"
		}
	}
	var customTitle string
	switch {
	case req.CustomTitle != nil && strings.TrimSpace(*req.CustomTitle) != "":
		customTitle = strings.TrimSpace(*req.CustomTitle)
	case req.Rank != nil && strings.TrimSpace(*req.Rank) != "":
		customTitle = strings.TrimSpace(*req.Rank)
	case req.CustomTitle != nil || req.Rank != nil:
		// Explicit empty string clears the title.
		customTitle = ""
	default:
		// Neither custom_title nor rank was provided: preserve existing custom title when editing admin rights.
		if role != "member" {
			if prevInfo, pErr := s.store.GetGroupMemberInfo(r.Context(), gid, targetUID); pErr == nil && prevInfo != nil {
				customTitle = strings.TrimSpace(prevInfo.CustomTitle)
				if customTitle == "" {
					customTitle = strings.TrimSpace(prevInfo.CustomRank)
				}
			}
		}
	}
	if err := s.store.SetGroupAdmin(r.Context(), gid, targetUID, claims.UID, role, normRights, customTitle); err != nil {
		writeErr(w, http.StatusNotFound, "目标成员不在群组内")
		return
	}
	if updated, uErr := s.store.GetGroup(r.Context(), gid); uErr == nil && updated != nil {
		s.broadcastGroupUpdatedForTarget(r.Context(), updated, targetUID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "role": role, "admin_rights": normRights, "custom_title": customTitle})
}

func (s *Server) handleTransferGroupOwner(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	if !g.IsActiveOwner(claims.UID) {
		writeErr(w, http.StatusForbidden, "仅群主可转让群组所有权")
		return
	}
	if !models.IsAdminRole(claims.Role) && s.store.IsGroupBanned(r.Context(), gid, claims.UID) {
		writeErr(w, http.StatusForbidden, "您已被移出或封禁于该群组")
		return
	}
	var req struct {
		NewOwnerUID string `json:"new_owner_uid"`
		Password    string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil || strings.TrimSpace(req.NewOwnerUID) == "" {
		writeErr(w, http.StatusBadRequest, "new_owner_uid is required")
		return
	}
	newOwnerUID := strings.TrimSpace(req.NewOwnerUID)
	if g.IsActiveOwner(newOwnerUID) {
		writeErr(w, http.StatusBadRequest, "目标用户已是当前群主")
		return
	}
	if !s.store.IsGroupMember(r.Context(), gid, newOwnerUID) || s.store.IsGroupBanned(r.Context(), gid, newOwnerUID) {
		writeErr(w, http.StatusBadRequest, "新群主必须是群内活跃非封禁成员")
		return
	}
	// Round 29 (GAP-03 / Contract C): Strict 2FA verification matching MTProto editChatCreator.
	pwRec, pwErr := s.store.GetUser2FAPassword(r.Context(), claims.UID)
	if pwErr != nil && !errors.Is(pwErr, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, "failed to load 2fa state")
		return
	}
	if pwErr != nil || pwRec == nil || !pwRec.Enabled || len(pwRec.Verifier) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "PASSWORD_MISSING",
			"code":    "PASSWORD_MISSING",
			"message": "转让群主前必须先开启账号二步验证密码",
		})
		return
	}
	if strings.TrimSpace(req.Password) == "" || !models.VerifyTelegramSRPPlaintextPassword(pwRec, req.Password) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "PASSWORD_HASH_INVALID",
			"code":    "PASSWORD_HASH_INVALID",
			"message": "二步验证密码不正确",
		})
		return
	}
	oldOwnerUID := g.OwnerUID
	if err := s.store.TransferGroupOwner(r.Context(), gid, oldOwnerUID, newOwnerUID); err != nil {
		writeErr(w, http.StatusBadRequest, "新群主必须是群内成员")
		return
	}
	_ = s.store.AppendChannelAdminLog(r.Context(), &models.ChannelAdminLog{
		GroupID:   gid,
		ActorUID:  claims.UID,
		Action:    "change_creator",
		TargetUID: newOwnerUID,
		PrevValue: oldOwnerUID,
		NewValue:  newOwnerUID,
	})
	updated, _ := s.store.GetGroup(r.Context(), gid)
	if updated != nil {
		s.hydrateGroupMedia(updated)
		s.broadcastGroupUpdatedForTarget(r.Context(), updated, newOwnerUID)
		s.attachGroupViewerRights(r.Context(), updated, claims.UID)
	}
	s.emitGroupCreatorServiceMessage(r.Context(), gid, claims.UID, newOwnerUID, "change_creator")
	writeJSON(w, http.StatusOK, map[string]any{"group": updated})
}

// ==================== 3. Group Join Approval Queue ====================

func (s *Server) handleListJoinRequests(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_join_requests") {
		return
	}
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupAdminRight(w, r, gid, "invite_users", "仅群主或拥有邀请成员权限的管理员可查看入群审批") {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "" {
		status = "pending"
	}
	reqs, err := s.store.ListGroupJoinRequests(r.Context(), gid, status, 100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": reqs})
}

func (s *Server) handleReviewJoinRequests(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_join_requests") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupAdminRight(w, r, gid, "invite_users", "仅群主或拥有邀请成员权限的管理员可处理入群审批") {
		return
	}
	var req struct {
		UserUID string `json:"user_uid"` // empty + all=true => batch review all pending
		Approve bool   `json:"approve"`
		All     bool   `json:"all"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.All || strings.TrimSpace(req.UserUID) == "" {
		pending, _ := s.store.ListGroupJoinRequests(r.Context(), gid, "pending", 200)
		count, err := s.store.ReviewAllGroupJoinRequests(r.Context(), gid, claims.UID, req.Approve)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if req.Approve {
			uids := make([]string, 0, len(pending))
			for _, pr := range pending {
				s.hub.JoinGroupOnline(pr.UserUID, gid)
				uids = append(uids, pr.UserUID)
			}
			if len(uids) > 0 {
				_ = s.hub.AddSubscribers(r.Context(), gid, models.ChannelTypeGroup, uids)
				for _, uid := range uids {
					s.deliverGroupWelcomeMessages(r.Context(), gid, uid)
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "processed": count})
		return
	}

	targetUID := strings.TrimSpace(req.UserUID)
	if err := s.store.ReviewGroupJoinRequest(r.Context(), gid, targetUID, claims.UID, req.Approve); err != nil {
		writeErr(w, http.StatusNotFound, "未找到该入群申请")
		return
	}
	if req.Approve {
		s.hub.JoinGroupOnline(targetUID, gid)
		_ = s.hub.AddSubscribers(r.Context(), gid, models.ChannelTypeGroup, []string{targetUID})
		s.deliverGroupWelcomeMessages(r.Context(), gid, targetUID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "approved": req.Approve})
}

// ==================== 4. Multi-Link Group Invites ====================

func (s *Server) handleListGroupInvites(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupAdminRight(w, r, gid, "invite_users", "仅群主或拥有邀请成员权限的管理员可管理邀请链接") {
		return
	}
	incRevoked := strings.EqualFold(r.URL.Query().Get("revoked"), "true") || r.URL.Query().Get("revoked") == "1"
	list, err := s.store.ListGroupInvites(r.Context(), gid, incRevoked)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Include primary legacy invite_slug if not yet mirrored in group_invites
	if g, err := s.store.GetGroup(r.Context(), gid); err == nil && g.InviteSlug != "" {
		found := false
		for _, inv := range list {
			if inv.Slug == g.InviteSlug {
				found = true
				break
			}
		}
		if !found && !incRevoked {
			list = append([]models.GroupInvite{{
				Slug:        g.InviteSlug,
				GroupID:     gid,
				CreatorUID:  g.OwnerUID,
				Title:       "主邀请链接",
				IsPermanent: true,
				CreatedAt:   g.CreatedAt,
			}}, list...)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"invites": list})
}

func (s *Server) handleCreateGroupInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_multi_invites") || !s.requireFeature(w, r, "allow_group_invite_link") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupAdminRight(w, r, gid, "invite_users", "仅群主或拥有邀请成员权限的管理员可创建邀请链接") {
		return
	}
	var req struct {
		Title         string `json:"title"`
		UsageLimit    int    `json:"usage_limit"`
		ExpireDateSec int64  `json:"expire_date"`
		RequestNeeded bool   `json:"request_needed"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req)
	if req.RequestNeeded && !s.requireFeature(w, r, "allow_group_join_requests") {
		return
	}
	var exp *time.Time
	if req.ExpireDateSec > 0 {
		t := time.Unix(req.ExpireDateSec, 0)
		exp = &t
	}
	inv := &models.GroupInvite{
		Slug:          "inv_" + randomHex(6),
		GroupID:       gid,
		CreatorUID:    claims.UID,
		Title:         strings.TrimSpace(req.Title),
		UsageLimit:    req.UsageLimit,
		RequestNeeded: req.RequestNeeded,
		ExpiresAt:     exp,
	}
	if err := s.store.CreateGroupInvite(r.Context(), inv); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handleUpdateGroupInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_invite_link") {
		return
	}
	gid := chi.URLParam(r, "groupID")
	slug := chi.URLParam(r, "slug")
	if !s.requireGroupAdminRight(w, r, gid, "invite_users", "仅群主或拥有邀请成员权限的管理员可修改邀请链接") {
		return
	}
	var req struct {
		Title         *string `json:"title"`
		UsageLimit    *int    `json:"usage_limit"`
		ExpireDateSec *int64  `json:"expire_date"`
		RequestNeeded *bool   `json:"request_needed"`
		IsRevoked     *bool   `json:"is_revoked"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.RequestNeeded != nil && *req.RequestNeeded && !s.requireFeature(w, r, "allow_group_join_requests") {
		return
	}
	var exp *time.Time
	if req.ExpireDateSec != nil && *req.ExpireDateSec > 0 {
		t := time.Unix(*req.ExpireDateSec, 0)
		exp = &t
	}
	updated, err := s.store.UpdateGroupInvite(r.Context(), gid, slug, req.Title, req.UsageLimit, exp, req.RequestNeeded, req.IsRevoked)
	if err != nil {
		writeErr(w, http.StatusNotFound, "邀请链接不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invite": updated})
}

func (s *Server) handleDeleteGroupInvite(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	slug := chi.URLParam(r, "slug")
	if !s.requireGroupAdminRight(w, r, gid, "invite_users", "仅群主或拥有邀请成员权限的管理员可删除邀请链接") {
		return
	}
	if err := s.store.DeleteGroupInvite(r.Context(), gid, slug); err != nil {
		writeErr(w, http.StatusNotFound, "邀请链接不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteRevokedGroupInvites(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupAdminRight(w, r, gid, "invite_users", "仅群主或拥有邀请成员权限的管理员可清理已失效链接") {
		return
	}
	_ = s.store.DeleteRevokedGroupInvites(r.Context(), gid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListGroupInviteImporters(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	slug := chi.URLParam(r, "slug")
	if !s.requireGroupAdminRight(w, r, gid, "invite_users", "仅群主或拥有邀请成员权限的管理员可查看入群记录") {
		return
	}
	inv, err := s.store.GetGroupInviteBySlug(r.Context(), slug)
	if err != nil || inv == nil || inv.GroupID != gid {
		writeErr(w, http.StatusNotFound, "邀请链接不存在或不属于该群组")
		return
	}
	uses, err := s.store.ListGroupInviteUses(r.Context(), gid, slug, 100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"importers": uses})
}

// ==================== 5. Zero-Wall Built-in Animated GIFs & Saved GIFs ====================

type builtinGIFSpec struct {
	ID     string
	Title  string
	Tags   string
	Bg     color.RGBA
	Accent color.RGBA
	Ring   color.RGBA
	Style  string // pulse | orbit | wave | sparkle | heart | check
}

var builtinGIFCatalog = []builtinGIFSpec{
	{ID: "ok_pulse", Title: "收到点赞 OK", Tags: "ok 收到 好的 赞 thumbs up agree yes 没问题", Bg: color.RGBA{18, 28, 48, 255}, Accent: color.RGBA{56, 189, 248, 255}, Ring: color.RGBA{125, 211, 252, 255}, Style: "check"},
	{ID: "fire_boost", Title: "火力全开 666", Tags: "fire 火 热 666 牛 awesome hot lit 厉害", Bg: color.RGBA{38, 18, 16, 255}, Accent: color.RGBA{249, 115, 22, 255}, Ring: color.RGBA{250, 204, 21, 255}, Style: "sparkle"},
	{ID: "love_heart", Title: "比心喜欢", Tags: "love heart 爱 喜欢 比心 么么哒 感谢 thanks", Bg: color.RGBA{45, 16, 36, 255}, Accent: color.RGBA{244, 63, 94, 255}, Ring: color.RGBA{251, 113, 133, 255}, Style: "heart"},
	{ID: "party_celebrate", Title: "庆祝撒花", Tags: "party 庆祝 恭喜 撒花 congrats win 赢了 开心 happy", Bg: color.RGBA{24, 20, 48, 255}, Accent: color.RGBA{168, 85, 247, 255}, Ring: color.RGBA{52, 211, 153, 255}, Style: "orbit"},
	{ID: "laugh_wave", Title: "哈哈大笑", Tags: "haha lol 哈哈 笑死 开心 smile laugh funny 搞笑", Bg: color.RGBA{42, 34, 12, 255}, Accent: color.RGBA{250, 204, 21, 255}, Ring: color.RGBA{253, 224, 71, 255}, Style: "wave"},
	{ID: "rocket_go", Title: "起飞加速", Tags: "rocket 起飞 冲 加速 go fast speed 极速", Bg: color.RGBA{12, 30, 40, 255}, Accent: color.RGBA{16, 185, 129, 255}, Ring: color.RGBA{56, 189, 248, 255}, Style: "pulse"},
	{ID: "coffee_chill", Title: "喝杯咖啡摸鱼", Tags: "coffee 咖啡 休息 chill relax 午休 早安 morning", Bg: color.RGBA{35, 24, 18, 255}, Accent: color.RGBA{217, 119, 6, 255}, Ring: color.RGBA{251, 191, 36, 255}, Style: "wave"},
	{ID: "money_boom", Title: "恭喜发财暴富", Tags: "money 发财 暴富 红包 rich gold 财源滚滚", Bg: color.RGBA{56, 14, 14, 255}, Accent: color.RGBA{234, 179, 8, 255}, Ring: color.RGBA{239, 68, 68, 255}, Style: "sparkle"},
}

var (
	builtinGIFCacheMu sync.RWMutex
	builtinGIFCache   = make(map[string][]byte)
)

func renderBuiltinGIFBytes(spec builtinGIFSpec) []byte {
	builtinGIFCacheMu.RLock()
	if b, ok := builtinGIFCache[spec.ID]; ok {
		builtinGIFCacheMu.RUnlock()
		return b
	}
	builtinGIFCacheMu.RUnlock()

	const w, h = 160, 120
	const frames = 12
	pal := color.Palette{
		spec.Bg,
		spec.Accent,
		spec.Ring,
		color.RGBA{255, 255, 255, 255},
	}
	anim := &gif.GIF{LoopCount: 0}
	cx, cy := float64(w)/2, float64(h)/2
	for f := 0; f < frames; f++ {
		img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		phase := float64(f) / float64(frames) * 2 * math.Pi
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dx := float64(x) - cx
				dy := float64(y) - cy
				dist := math.Hypot(dx, dy)
				idx := uint8(0)
				switch spec.Style {
				case "heart":
					nx := dx / (24.0 + 3.0*math.Sin(phase))
					ny := -dy / (24.0 + 3.0*math.Sin(phase))
					val := math.Pow(nx*nx+ny*ny-1, 3) - nx*nx*ny*ny*ny
					if val <= 0 {
						idx = 1
					} else if math.Abs(dist-(40+5*math.Sin(phase))) < 2.2 {
						idx = 2
					}
				case "check":
					r := 32.0 + 4.0*math.Sin(phase)
					if dist < r {
						idx = 1
						// Simple crisp checkmark
						if (dx >= -14 && dx <= -2 && math.Abs(dy-(dx+10)) < 3.2) ||
							(dx >= -2 && dx <= 16 && math.Abs(dy-(-dx+6)) < 3.2) {
							idx = 3
						}
					} else if math.Abs(dist-(r+8)) < 2.0 {
						idx = 2
					}
				case "orbit":
					if dist < 16 {
						idx = 1
					}
					for k := 0; k < 4; k++ {
						ang := phase + float64(k)*math.Pi/2
						ox := cx + 34*math.Cos(ang)
						oy := cy + 28*math.Sin(ang)
						if math.Hypot(float64(x)-ox, float64(y)-oy) < 8 {
							idx = 2
						}
					}
				case "wave":
					wy := cy + 16*math.Sin(float64(x)/16.0+phase)
					if math.Abs(float64(y)-wy) < 6 {
						idx = 1
					} else if math.Abs(float64(y)-(wy+14)) < 3 {
						idx = 2
					}
				case "sparkle":
					r := 20.0 + 8.0*math.Sin(phase)
					if math.Abs(dx)+math.Abs(dy) < r*1.4 {
						idx = 1
					}
					if (math.Abs(dx) < 3 && math.Abs(dy) < r*1.7) || (math.Abs(dy) < 3 && math.Abs(dx) < r*1.7) {
						idx = 3
					}
					for k := 0; k < 6; k++ {
						ang := phase + float64(k)*math.Pi/3
						ox := cx + 42*math.Cos(ang)
						oy := cy + 32*math.Sin(ang)
						if math.Hypot(float64(x)-ox, float64(y)-oy) < 4 {
							idx = 2
						}
					}
				default: // pulse
					r1 := 14.0 + 18.0*math.Mod(float64(f)/float64(frames), 1.0)
					r2 := 14.0 + 18.0*math.Mod(float64(f)/float64(frames)+0.5, 1.0)
					if dist < 15 {
						idx = 1
					} else if math.Abs(dist-r1) < 3 || math.Abs(dist-r2) < 2.5 {
						idx = 2
					}
				}
				img.SetColorIndex(x, y, idx)
			}
		}
		anim.Image = append(anim.Image, img)
		anim.Delay = append(anim.Delay, 8)
	}
	var buf bytes.Buffer
	_ = gif.EncodeAll(&buf, anim)
	out := buf.Bytes()

	builtinGIFCacheMu.Lock()
	builtinGIFCache[spec.ID] = out
	builtinGIFCacheMu.Unlock()
	return out
}

func (s *Server) handleServeBuiltinGIF(w http.ResponseWriter, r *http.Request) {
	w.Header().Del("Vary")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	id := strings.TrimSuffix(chi.URLParam(r, "gifID"), ".gif")
	for _, spec := range builtinGIFCatalog {
		if spec.ID == id {
			data := renderBuiltinGIFBytes(spec)
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			w.Header().Set("ETag", fmt.Sprintf(`"fdb-gif-%s-v1"`, id))
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(data)
			}
			return
		}
	}
	writeErr(w, http.StatusNotFound, "gif not found")
}

func (s *Server) signSavedGIFMedia(g *models.SavedGIF) {
	if s == nil || g == nil {
		return
	}
	if g.URL != "" {
		g.URL = s.SignMediaURLIfLocal(g.URL)
	}
	if g.ThumbURL != "" {
		g.ThumbURL = s.SignMediaURLIfLocal(g.ThumbURL)
	}
}

func (s *Server) handleSearchGIFs(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_gif_search") {
		return
	}
	claims := getClaims(r.Context())
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))

	out := make([]models.SavedGIF, 0)
	seen := make(map[string]struct{})

	// 1. Match user's saved GIFs first
	saved, _ := s.store.ListUserGIFs(r.Context(), claims.UID, 100)
	for _, g := range saved {
		if q == "" || strings.Contains(strings.ToLower(g.Title+" "+g.Tags), q) {
			s.signSavedGIFMedia(&g)
			out = append(out, g)
			seen[g.GifID] = struct{}{}
		}
	}

	// 2. Match zero-wall built-in animated GIFs served directly by our backend
	for _, spec := range builtinGIFCatalog {
		gifID := "builtin_" + spec.ID
		if _, dup := seen[gifID]; dup {
			continue
		}
		if q == "" || strings.Contains(strings.ToLower(spec.Title+" "+spec.Tags+" "+spec.ID), q) {
			url := fmt.Sprintf("/api/v1/gifs/builtin/%s.gif", spec.ID)
			out = append(out, models.SavedGIF{
				GifID:     gifID,
				Title:     spec.Title,
				Tags:      spec.Tags,
				URL:       url,
				ThumbURL:  url,
				MimeType:  "image/gif",
				Width:     160,
				Height:    120,
				SizeBytes: int64(len(renderBuiltinGIFBytes(spec))),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"gifs": out})
}

func (s *Server) handleListSavedGIFs(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	list, err := s.store.ListUserGIFs(r.Context(), claims.UID, 100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range list {
		s.signSavedGIFMedia(&list[i])
	}
	// If user has no saved GIFs yet, include top 4 built-in GIFs so panel is never empty
	if len(list) == 0 {
		for i := 0; i < 4 && i < len(builtinGIFCatalog); i++ {
			spec := builtinGIFCatalog[i]
			url := fmt.Sprintf("/api/v1/gifs/builtin/%s.gif", spec.ID)
			list = append(list, models.SavedGIF{
				GifID:    "builtin_" + spec.ID,
				Title:    spec.Title,
				Tags:     spec.Tags,
				URL:      url,
				ThumbURL: url,
				MimeType: "image/gif",
				Width:    160,
				Height:   120,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"gifs": list})
}

func (s *Server) handleSaveGIF(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_gif_search") {
		return
	}
	claims := getClaims(r.Context())
	var req models.SavedGIF
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.GifID) == "" {
		req.GifID = "gif_" + randomHex(6)
	}
	if strings.TrimSpace(req.URL) == "" {
		writeErr(w, http.StatusBadRequest, "url is required")
		return
	}
	if _, code, msg := s.authorizeMediaRef(r.Context(), claims, "", req.URL); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if strings.TrimSpace(req.ThumbURL) != "" {
		if _, code, msg := s.authorizeMediaRef(r.Context(), claims, "", req.ThumbURL); code != 0 {
			writeErr(w, code, msg)
			return
		}
	}
	if mf, mErr := s.store.GetMediaFile(r.Context(), strings.TrimSpace(req.GifID)); mErr == nil && mf != nil {
		if _, code, msg := s.authorizeMediaRef(r.Context(), claims, req.GifID, ""); code != 0 {
			writeErr(w, code, msg)
			return
		}
	}
	if req.MimeType == "" {
		req.MimeType = "image/gif"
	}
	if req.Width <= 0 {
		req.Width = 240
	}
	if req.Height <= 0 {
		req.Height = 180
	}
	req.UserUID = claims.UID
	if err := s.store.SaveUserGIF(r.Context(), &req); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.hub != nil {
		payload, _ := json.Marshal(map[string]any{"action": "save", "gif_id": req.GifID})
		s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
			Type:      "saved_gifs.updated",
			TargetUID: claims.UID,
			FromUID:   claims.UID,
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"gif": req})
}

func (s *Server) handleDeleteSavedGIF(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gifID := chi.URLParam(r, "gifID")
	_ = s.store.DeleteUserGIF(r.Context(), claims.UID, gifID)
	if s.hub != nil {
		payload, _ := json.Marshal(map[string]any{"action": "delete", "gif_id": gifID})
		s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
			Type:      "saved_gifs.updated",
			TargetUID: claims.UID,
			FromUID:   claims.UID,
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ==================== 6. Sticker Search & Cloud Sync ====================

func (s *Server) handleSearchStickers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	packs, _ := s.store.ListStickerPacks(r.Context(), claims.UID)
	matchedPacks := make([]models.StickerPack, 0)
	for _, pk := range packs {
		if q == "" || strings.Contains(strings.ToLower(pk.Title), q) {
			matchedPacks = append(matchedPacks, pk)
			continue
		}
		for _, it := range pk.Items {
			if strings.Contains(strings.ToLower(it.Emoji+" "+it.FileName), q) {
				matchedPacks = append(matchedPacks, pk)
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"packs": matchedPacks})
}

func (s *Server) handleListUserStickers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	list, err := s.store.ListUserStickers(r.Context(), claims.UID, kind, 100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stickers": list})
}

func (s *Server) handleSaveUserSticker(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req models.UserSticker
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Kind != "recent" && req.Kind != "fave" {
		req.Kind = "recent"
	}
	if strings.TrimSpace(req.StickerID) == "" {
		writeErr(w, http.StatusBadRequest, "sticker_id is required")
		return
	}
	req.UserUID = claims.UID
	if err := s.store.UpsertUserSticker(r.Context(), &req); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sticker": req})
}

func (s *Server) handleClearUserStickers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	kind := chi.URLParam(r, "kind")
	_ = s.store.ClearUserStickers(r.Context(), claims.UID, kind)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteUserSticker(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	kind := chi.URLParam(r, "kind")
	stickerID := chi.URLParam(r, "stickerID")
	_ = s.store.DeleteUserSticker(r.Context(), claims.UID, kind, stickerID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ==================== 7. Unread @Mentions & Reactions ====================

func (s *Server) handleListUnreadMentions(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	targetID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	ctRaw, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if ctRaw != models.ChannelTypeGroup {
		ctRaw = models.ChannelTypePerson
	}
	chType := uint8(ctRaw)
	if chType == models.ChannelTypeGroup && !s.requireGroupMember(w, r, targetID) {
		return
	}
	channelKey := auditChannelKey(claims.UID, targetID, chType)
	msgs, err := s.store.ListUnreadMentions(r.Context(), claims.UID, claims.Username, channelKey, chType, 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	settings, _ := s.store.GetSettings(r.Context())
	msgs = applyAntiRecallToMessages(msgs, settings, claims.Role)
	s.hydrateAuditMessagesMedia(r.Context(), msgs)
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) handleReadAllMentions(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.ChannelType != models.ChannelTypeGroup {
		req.ChannelType = models.ChannelTypePerson
	}
	_ = s.store.MarkMentionsRead(r.Context(), claims.UID, auditChannelKey(claims.UID, req.ChannelID, req.ChannelType), req.ChannelType)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListUnreadReactions(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	targetID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	ctRaw, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if ctRaw != models.ChannelTypeGroup {
		ctRaw = models.ChannelTypePerson
	}
	chType := uint8(ctRaw)
	if chType == models.ChannelTypeGroup && !s.requireGroupMember(w, r, targetID) {
		return
	}
	channelKey := auditChannelKey(claims.UID, targetID, chType)
	msgs, err := s.store.ListUnreadReactions(r.Context(), claims.UID, channelKey, chType, 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	settings, _ := s.store.GetSettings(r.Context())
	msgs = applyAntiRecallToMessages(msgs, settings, claims.Role)
	s.hydrateAuditMessagesMedia(r.Context(), msgs)
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) handleReadAllReactions(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.ChannelType != models.ChannelTypeGroup {
		req.ChannelType = models.ChannelTypePerson
	}
	_ = s.store.MarkReactionsRead(r.Context(), claims.UID, auditChannelKey(claims.UID, req.ChannelID, req.ChannelType), req.ChannelType)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ==================== 8. Common Groups, Multi-Avatars, Phone, Top Peers, Note ====================

func (s *Server) handleListCommonChats(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	targetUID := chi.URLParam(r, "uid")
	groups, err := s.store.ListCommonGroups(r.Context(), claims.UID, targetUID, 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	sanitized := make([]*models.Group, 0, len(groups))
	for i := range groups {
		s.hydrateGroupMedia(&groups[i])
		sanitized = append(sanitized, s.sanitizeGroupForViewer(r.Context(), claims, &groups[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": sanitized})
}

func (s *Server) handleListProfilePhotos(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	uid := chi.URLParam(r, "uid")
	if claims != nil && claims.UID != uid && !models.IsAdminRole(claims.Role) {
		if s.store.IsBlocked(r.Context(), uid, claims.UID) {
			writeJSON(w, http.StatusOK, map[string]any{"photos": []models.UserProfilePhoto{}})
			return
		}
		target, _ := s.store.GetUserByUID(r.Context(), uid)
		viewer, _ := s.store.GetUserByUID(r.Context(), claims.UID)
		if viewer == nil {
			viewer = &models.User{UID: claims.UID, Role: claims.Role}
		}
		if target != nil {
			rules := s.loadUserPrivacyRules(r.Context(), uid)
			var rulePtr *models.PrivacyRule
			if pr, ok := rules[models.PrivacyKeyProfilePhoto]; ok {
				cp := pr
				rulePtr = &cp
			}
			isContact := s.store.HasContact(r.Context(), uid, claims.UID)
			if !models.CanViewUserProfilePhoto(viewer, target, isContact, rulePtr) {
				writeJSON(w, http.StatusOK, map[string]any{"photos": []models.UserProfilePhoto{}})
				return
			}
		}
	}
	photos, err := s.store.ListUserProfilePhotos(r.Context(), uid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range photos {
		if photos[i].URL != "" {
			photos[i].URL = s.SignMediaURLIfLocal(photos[i].URL)
		}
		if photos[i].VideoFileID != "" {
			photos[i].VideoURL = s.SignMediaURL(photos[i].VideoFileID, "")
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"photos": photos})
}

func (s *Server) handleAddProfilePhoto(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_change_avatar") {
		return
	}
	claims := getClaims(r.Context())
	uid := chi.URLParam(r, "uid")
	if uid != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "permission denied")
		return
	}
	var req struct {
		URL                string  `json:"url"`
		VideoFileID        string  `json:"video_file_id"`
		AvatarVideoURL     string  `json:"avatar_video_url"`
		VideoStartTS       float64 `json:"video_start_ts"`
		AvatarVideoStartTS float64 `json:"avatar_video_start_ts"`
		VideoEmojiMarkup   string  `json:"video_emoji_markup"`
		IsPrimary          *bool   `json:"is_primary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	videoFileID := strings.TrimSpace(req.VideoFileID)
	if videoFileID == "" && strings.TrimSpace(req.AvatarVideoURL) != "" {
		videoFileID = extractMediaFileIDFromURLAPI(strings.TrimSpace(req.AvatarVideoURL))
	}
	if strings.TrimSpace(req.URL) != "" {
		avMF, code, msg := s.authorizeMediaRef(r.Context(), claims, "", req.URL)
		if code != 0 {
			writeErr(w, code, msg)
			return
		}
		if c2, m2 := validateAvatarMediaCompatibility(avMF, false, req.URL, videoFileID); c2 != 0 {
			writeErr(w, c2, m2)
			return
		}
	}
	if strings.TrimSpace(req.VideoFileID) != "" || strings.TrimSpace(req.AvatarVideoURL) != "" {
		if !s.requireFeature(w, r, "allow_video_avatar") {
			return
		}
		vidMF, code, msg := s.authorizeMediaRef(r.Context(), claims, req.VideoFileID, req.AvatarVideoURL)
		if code != 0 {
			writeErr(w, code, msg)
			return
		}
		if c2, m2 := validateAvatarMediaCompatibility(vidMF, true, req.AvatarVideoURL, videoFileID); c2 != 0 {
			writeErr(w, c2, m2)
			return
		}
	}
	photoURL := strings.TrimSpace(req.URL)
	if photoURL == "" && videoFileID != "" {
		if mf, err := s.store.GetMediaFile(r.Context(), videoFileID); err == nil && mf != nil && mf.PosterKey != "" {
			photoURL = "/api/v1/media/" + videoFileID + "/poster"
		} else {
			photoURL = "/api/v1/media/" + videoFileID
		}
	}
	if photoURL == "" {
		writeErr(w, http.StatusBadRequest, "url is required")
		return
	}
	startTS := req.VideoStartTS
	if startTS == 0 && req.AvatarVideoStartTS > 0 {
		startTS = req.AvatarVideoStartTS
	}
	isPrimary := true
	if req.IsPrimary != nil {
		isPrimary = *req.IsPrimary
	}
	ph := &models.UserProfilePhoto{
		PhotoID:          "av_" + randomHex(6),
		UserUID:          uid,
		URL:              photoURL,
		VideoFileID:      videoFileID,
		VideoStartTS:     startTS,
		VideoEmojiMarkup: strings.TrimSpace(req.VideoEmojiMarkup),
		IsPrimary:        isPrimary,
	}
	if err := s.store.AddUserProfilePhoto(r.Context(), ph); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if isPrimary {
		s.notifyAuthCacheInvalidateUser(uid)
		if freshUser, err := s.store.GetUserByUID(r.Context(), uid); err == nil && freshUser != nil {
			s.hydrateUserMedia(r.Context(), freshUser)
			s.broadcastUserUpdated(r.Context(), freshUser)
		}
	}
	phOut := *ph
	phOut.URL = s.SignMediaURLIfLocal(phOut.URL)
	if phOut.VideoFileID != "" {
		phOut.VideoURL = s.SignMediaURL(phOut.VideoFileID, "")
	}
	writeJSON(w, http.StatusCreated, map[string]any{"photo": &phOut})
}

func (s *Server) handleSetPrimaryProfilePhoto(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_change_avatar") {
		return
	}
	claims := getClaims(r.Context())
	uid := chi.URLParam(r, "uid")
	photoID := chi.URLParam(r, "photoID")
	if uid != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "permission denied")
		return
	}
	url, err := s.store.SetPrimaryProfilePhoto(r.Context(), uid, photoID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "头像不存在")
		return
	}
	s.notifyAuthCacheInvalidateUser(uid)
	var freshUser *models.User
	if u, err := s.store.GetUserByUID(r.Context(), uid); err == nil && u != nil {
		s.hydrateUserMedia(r.Context(), u)
		freshUser = u
		s.broadcastUserUpdated(r.Context(), freshUser)
	}
	resp := map[string]any{"ok": true, "avatar_url": s.SignMediaURLIfLocal(url)}
	if freshUser != nil {
		resp["user"] = freshUser
		if resp["avatar_url"] == "" && freshUser.AvatarURL != "" {
			resp["avatar_url"] = freshUser.AvatarURL
		}
		resp["avatar_photo_id"] = freshUser.AvatarPhotoID
		resp["video_file_id"] = freshUser.VideoFileID
		resp["avatar_video_url"] = freshUser.AvatarVideoURL
		resp["video_start_ts"] = freshUser.VideoStartTS
		resp["has_video_avatar"] = freshUser.HasVideoAvatar
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteProfilePhoto(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_change_avatar") {
		return
	}
	claims := getClaims(r.Context())
	uid := chi.URLParam(r, "uid")
	photoID := chi.URLParam(r, "photoID")
	if uid != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "permission denied")
		return
	}
	nextAvatar, err := s.store.DeleteUserProfilePhoto(r.Context(), uid, photoID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyAuthCacheInvalidateUser(uid)
	var freshUser *models.User
	if u, err := s.store.GetUserByUID(r.Context(), uid); err == nil && u != nil {
		s.hydrateUserMedia(r.Context(), u)
		freshUser = u
		s.broadcastUserUpdated(r.Context(), freshUser)
	}
	resp := map[string]any{"ok": true, "avatar_url": s.SignMediaURLIfLocal(nextAvatar)}
	if freshUser != nil {
		resp["user"] = freshUser
		if resp["avatar_url"] == "" && freshUser.AvatarURL != "" {
			resp["avatar_url"] = freshUser.AvatarURL
		}
		resp["avatar_photo_id"] = freshUser.AvatarPhotoID
		resp["video_file_id"] = freshUser.VideoFileID
		resp["avatar_video_url"] = freshUser.AvatarVideoURL
		resp["video_start_ts"] = freshUser.VideoStartTS
		resp["has_video_avatar"] = freshUser.HasVideoAvatar
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetUserByPhone(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	phone := strings.TrimSpace(r.URL.Query().Get("phone"))
	if phone == "" {
		writeErr(w, http.StatusBadRequest, "phone is required")
		return
	}
	u, err := s.store.GetUserByPhone(r.Context(), phone)
	if err != nil || u == nil {
		writeErr(w, http.StatusNotFound, "未找到该手机号对应的用户")
		return
	}
	isAdmin := claims != nil && models.IsAdminRole(claims.Role)
	if !isAdmin && (models.IsSystemUser(u.UID, u.Role) || u.Status != "active" || u.IsFrozen()) {
		writeErr(w, http.StatusNotFound, "未找到该手机号对应的用户")
		return
	}
	viewer := s.viewerUser(r.Context(), claims)
	if !s.canDiscoverUserByPhone(r.Context(), viewer, u) {
		writeErr(w, http.StatusNotFound, "未找到该手机号对应的用户")
		return
	}
	if !s.canInteractWithUser(r.Context(), claims, u.UID) {
		writeErr(w, http.StatusForbidden, "当前暂不支持通过手机号查找陌生人")
		return
	}
	s.sanitizeUserForViewer(r.Context(), viewer, u)
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (s *Server) handleListTopPeers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	peers, err := s.store.ListTopPeers(r.Context(), claims.UID, 15)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	viewer := s.viewerUser(r.Context(), claims)
	showPresence := (viewer != nil && models.IsAdminRole(viewer.Role)) || s.checkFeature(r.Context(), claims, "allow_online_presence")
	for i := range peers {
		s.sanitizeContactForViewer(r.Context(), viewer, &peers[i].User, showPresence)
	}
	writeJSON(w, http.StatusOK, map[string]any{"peers": peers})
}

func (s *Server) handleHideTopPeer(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	peerUID := chi.URLParam(r, "uid")
	_ = s.store.HideTopPeer(r.Context(), claims.UID, peerUID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUpdateContactNote(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	peerUID := chi.URLParam(r, "peerUID")
	var req struct {
		Note string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	note := models.TruncateRunes(req.Note, models.ContactNoteMaxRunes)
	if err := s.store.UpdateContactNote(r.Context(), claims.UID, peerUID, note); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peer_uid": peerUID, "note": note})
}

// ==================== 9. Moderation Reports Queue ====================

func (s *Server) handleCreateReport(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_user_reports") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		TargetType  string `json:"target_type"`
		TargetID    string `json:"target_id"`
		StoryID     string `json:"story_id"`
		TargetUID   string `json:"target_uid"`
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
		MessageID   string `json:"message_id"`
		Reason      string `json:"reason"`
		Comment     string `json:"comment"`
		Detail      string `json:"detail"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		req.Reason = "spam"
	}
	comment := strings.TrimSpace(req.Comment)
	if comment == "" {
		comment = strings.TrimSpace(req.Detail)
	}
	if req.ChannelType != models.ChannelTypeGroup {
		req.ChannelType = models.ChannelTypePerson
	}
	snippet := ""
	targetUID := strings.TrimSpace(req.TargetUID)
	msgID := strings.TrimSpace(req.MessageID)
	storyID := strings.TrimSpace(req.StoryID)
	if storyID == "" && strings.EqualFold(strings.TrimSpace(req.TargetType), "story") {
		storyID = strings.TrimSpace(req.TargetID)
	}
	if storyID == "" && strings.HasPrefix(msgID, "story:") {
		storyID = strings.TrimSpace(strings.TrimPrefix(msgID, "story:"))
	}
	if storyID != "" || strings.EqualFold(strings.TrimSpace(req.TargetType), "story") {
		if storyID == "" {
			writeErr(w, http.StatusBadRequest, "story_id is required")
			return
		}
		st, sErr := s.store.GetStory(r.Context(), storyID)
		if sErr != nil || st == nil {
			writeErr(w, http.StatusNotFound, "动态不存在")
			return
		}
		if !s.canViewerSeeStoryREST(r.Context(), st, claims) {
			writeErr(w, http.StatusForbidden, "无权举报不可见的动态")
			return
		}
		msgID = "story:" + st.StoryID
		targetUID = st.UserUID
		if st.Caption != "" {
			snippet = "[动态] " + st.Caption
		} else {
			snippet = "[动态] " + st.StoryID
		}
		if len([]rune(snippet)) > 200 {
			snippet = string([]rune(snippet)[:200]) + "..."
		}
	}
	if msgID != "" && !strings.HasPrefix(msgID, "story:") {
		if msg, err := s.store.GetMessageByID(r.Context(), msgID); err == nil && msg != nil {
			if !s.canAccessChannel(r.Context(), claims, msg.ChannelID, msg.ChannelType) {
				writeErr(w, http.StatusForbidden, "无权举报非本会话消息")
				return
			}
			if msg.FromUID != "" {
				targetUID = msg.FromUID
			}
			var pm map[string]any
			if json.Unmarshal([]byte(msg.PayloadJSON), &pm) == nil {
				if txt, ok := pm["text"].(string); ok && txt != "" {
					snippet = txt
				}
			}
			if snippet == "" {
				snippet = msg.PayloadJSON
			}
			if len([]rune(snippet)) > 200 {
				snippet = string([]rune(snippet)[:200]) + "..."
			}
		}
	}
	rep := &models.ModerationReport{
		ReportID:       "rep_" + randomHex(6),
		ReporterUID:    claims.UID,
		TargetUID:      targetUID,
		ChannelID:      strings.TrimSpace(req.ChannelID),
		ChannelType:    req.ChannelType,
		MessageID:      msgID,
		Reason:         strings.TrimSpace(req.Reason),
		Comment:        comment,
		MessageSnippet: snippet,
	}
	if err := s.store.CreateModerationReport(r.Context(), rep); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"report": rep})
}

func (s *Server) handleAdminListReports(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "" {
		status = "all"
	}
	list, err := s.store.ListModerationReports(r.Context(), status, 150)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reports": list})
}

func (s *Server) handleAdminResolveReport(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	reportID := chi.URLParam(r, "reportID")
	var req struct {
		Action string `json:"action"` // dismiss | delete_message | ban_user | delete_and_ban
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	rep, err := s.store.GetModerationReport(r.Context(), reportID)
	if err != nil {
		if errorsIsNotFound(err) {
			writeErr(w, http.StatusNotFound, "举报记录不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = "dismiss"
	}
	finalStatus := "resolved"
	if action == "dismiss" {
		finalStatus = "dismissed"
	}

	if (action == "ban_user" || action == "delete_and_ban") && rep.TargetUID != "" && rep.TargetUID != claims.UID {
		targetUser, uErr := s.store.GetUserByUID(r.Context(), rep.TargetUID)
		if uErr == nil && targetUser != nil {
			if models.IsSystemUser(targetUser.UID, targetUser.Role) {
				writeErr(w, http.StatusForbidden, "不能封禁官方系统服务通知账号")
				return
			}
			if models.IsAdminRole(targetUser.Role) && claims.Role != models.RoleSuperAdmin {
				writeErr(w, http.StatusForbidden, "普通管理员无权封禁管理员或超级管理员")
				return
			}
		}
	}

	if (action == "delete_message" || action == "delete_and_ban") && rep.MessageID != "" {
		if strings.HasPrefix(rep.MessageID, "story:") {
			sid := strings.TrimSpace(strings.TrimPrefix(rep.MessageID, "story:"))
			if sid != "" {
				st, _ := s.store.GetStory(r.Context(), sid)
				if delErr := s.store.DeleteStory(r.Context(), "", sid); delErr == nil && st != nil {
					s.broadcastStoryUpdate(r.Context(), st.UserUID, "deleted", st)
				}
			}
		} else if deleted, err := s.store.HardDeleteAuditMessage(r.Context(), rep.MessageID); err == nil && deleted != nil {
			s.broadcastDeletedMessages(r.Context(), []models.AuditMessage{*deleted}, "moderation_report_delete")
		}
	}

	if (action == "ban_user" || action == "delete_and_ban") && rep.TargetUID != "" && rep.TargetUID != claims.UID {
		disabled := "disabled"
		banReason := strings.TrimSpace(req.Reason)
		if banReason == "" {
			banReason = "因违规举报被管理员封禁 (" + rep.Reason + ")"
		}
		_, _ = s.store.AdminUpdateUser(r.Context(), rep.TargetUID, nil, nil, &disabled, &banReason, nil)
		_ = s.store.RevokeAllUserSessions(r.Context(), rep.TargetUID)
		s.notifyAuthCacheInvalidateUser(rep.TargetUID)
		if s.hub != nil {
			s.hub.KickUser(rep.TargetUID, "account_disabled_by_admin")
		}
		_ = s.store.DeleteMTProtoKeysByUser(r.Context(), rep.TargetUID)
	}

	updated, err := s.store.ResolveModerationReport(r.Context(), reportID, finalStatus, action, claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.AppendAdminAuditLog(r.Context(), &models.AdminAuditLog{
		AdminUID:      claims.UID,
		AdminUsername: claims.Username,
		Action:        "report." + action,
		TargetType:    "report",
		TargetID:      reportID,
		Detail:        fmt.Sprintf("target=%s msg=%s reason=%s", rep.TargetUID, rep.MessageID, rep.Reason),
		IPAddr:        r.RemoteAddr,
	})
	writeJSON(w, http.StatusOK, map[string]any{"report": updated})
}

func errorsIsNotFound(err error) bool {
	return err == store.ErrNotFound
}

// ==================== 10. Message Translation Engine ====================

var builtinEnToZh = map[string]string{
	"hello": "你好", "hi": "你好", "hey": "嗨", "good morning": "早上好",
	"good afternoon": "下午好", "good evening": "晚上好", "good night": "晚安",
	"thank you": "谢谢你", "thanks": "谢谢", "sorry": "抱歉", "please": "请",
	"yes": "是的", "no": "不是", "ok": "好的", "okay": "好的",
	"welcome": "欢迎", "how are you": "你好吗", "see you": "再见", "bye": "再见",
	"great": "太棒了", "awesome": "太厉害了", "congratulations": "恭喜",
	"meeting": "会议", "tomorrow": "明天", "today": "今天", "now": "现在",
	"done": "已完成", "confirmed": "已确认", "received": "已收到",
	"please check": "请查收", "wait a moment": "请稍等", "got it": "明白了",
}

var builtinZhToEn = map[string]string{
	"你好": "Hello", "您好": "Hello", "早上好": "Good morning", "下午好": "Good afternoon",
	"晚上好": "Good evening", "晚安": "Good night", "谢谢": "Thank you", "感谢": "Thank you",
	"对不起": "Sorry", "抱歉": "Sorry", "好的": "OK", "收到": "Received", "没问题": "No problem",
	"欢迎": "Welcome", "再见": "Goodbye", "恭喜": "Congratulations", "太棒了": "Awesome",
	"今天": "Today", "明天": "Tomorrow", "已完成": "Done", "已确认": "Confirmed", "请查收": "Please check",
	"稍等": "Wait a moment", "明白了": "Got it",
}

func isMostlyChinese(s string) bool {
	zh, total := 0, 0
	for _, r := range s {
		if r <= 32 {
			continue
		}
		total++
		if r >= 0x4E00 && r <= 0x9FFF {
			zh++
		}
	}
	return total > 0 && zh*2 >= total
}

func translateWithBuiltin(text, targetLang string) (string, string) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", "builtin"
	}
	tl := strings.ToLower(strings.TrimSpace(targetLang))
	if tl == "" {
		if isMostlyChinese(trimmed) {
			tl = "en"
		} else {
			tl = "zh-cn"
		}
	}
	wantZh := strings.HasPrefix(tl, "zh")

	if wantZh {
		lower := strings.ToLower(trimmed)
		if hit, ok := builtinEnToZh[lower]; ok {
			return hit, "builtin"
		}
		// Phrase-level replacement
		out := trimmed
		replaced := false
		for en, zh := range builtinEnToZh {
			if len(en) >= 3 && strings.Contains(strings.ToLower(out), en) {
				idx := strings.Index(strings.ToLower(out), en)
				if idx >= 0 {
					out = out[:idx] + zh + out[idx+len(en):]
					replaced = true
				}
			}
		}
		if replaced {
			return out, "builtin"
		}
		if isMostlyChinese(trimmed) {
			return trimmed, "builtin"
		}
		return fmt.Sprintf("[译·中] %s", trimmed), "builtin"
	}

	if hit, ok := builtinZhToEn[trimmed]; ok {
		return hit, "builtin"
	}
	out := trimmed
	replaced := false
	for zh, en := range builtinZhToEn {
		if strings.Contains(out, zh) {
			out = strings.ReplaceAll(out, zh, en+" ")
			replaced = true
		}
	}
	if replaced {
		return strings.TrimSpace(out), "builtin"
	}
	return fmt.Sprintf("[EN] %s", trimmed), "builtin"
}

// TranslateText translates text into targetLang using configured upstream LLM/API translator
// (native Google Gemini, OpenAI/DeepSeek, LibreTranslate), with transparent geo-block fallback
// to MyMemory and built-in offline bilingual dictionary.
func (s *Server) TranslateText(ctx context.Context, text, targetLang string) (string, string) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", "builtin"
	}
	settings, err := s.store.GetSettings(ctx)
	if err == nil {
		out, prov := translateTextChunkedWithDialer(ctx, settings.TranslateAPIURL, settings.TranslateAPIKey, settings.TranslateModel, trimmed, targetLang, s.proxyDialContext)
		if strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out), prov
		}
	}
	return translateWithBuiltin(trimmed, targetLang)
}

// SearchBuiltinGIFs returns built-in animated GIF items matching query (or all items if query is empty).
func SearchBuiltinGIFs(query string) []models.SavedGIF {
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]models.SavedGIF, 0, len(builtinGIFCatalog))
	for _, spec := range builtinGIFCatalog {
		if q != "" && !strings.Contains(strings.ToLower(spec.Title+" "+spec.Tags+" "+spec.ID), q) {
			continue
		}
		data := renderBuiltinGIFBytes(spec)
		out = append(out, models.SavedGIF{
			GifID:     "builtin_" + spec.ID,
			Title:     spec.Title,
			Tags:      spec.Tags,
			URL:       "/api/v1/gifs/builtin/" + spec.ID + ".gif",
			ThumbURL:  "/api/v1/gifs/builtin/" + spec.ID + ".gif",
			MimeType:  "image/gif",
			Width:     160,
			Height:    120,
			SizeBytes: int64(len(data)),
		})
	}
	return out
}

// RenderBuiltinGIFBytes returns the rendered animated GIF bytes for a built-in GIF ID (with or without "builtin_" prefix).
func RenderBuiltinGIFBytes(id string) ([]byte, bool) {
	clean := strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(id), ".gif"), "builtin_")
	for _, spec := range builtinGIFCatalog {
		if spec.ID == clean {
			return renderBuiltinGIFBytes(spec), true
		}
	}
	return nil, false
}

const defaultGeminiBaseURL = "https://generativelanguage.googleapis.com"
const defaultGeminiModel = "gemini-flash-lite-latest"

var (
	errGeminiGeoBlocked      = errors.New("gemini user location is not supported")
	myMemoryTranslateBaseURL = "https://api.mymemory.translated.net/get"
)

func isGeminiProvider(apiURL, apiKey string) bool {
	lowURL := strings.ToLower(strings.TrimSpace(apiURL))
	key := strings.TrimSpace(apiKey)
	return strings.Contains(lowURL, "generativelanguage.googleapis.com") ||
		strings.Contains(lowURL, "gemini") ||
		strings.HasPrefix(key, "AQ.") ||
		strings.HasPrefix(key, "AIza")
}

func buildGeminiEndpoint(apiURL, model, apiKey string) string {
	base := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if base == "" {
		base = defaultGeminiBaseURL
	}
	mdl := strings.TrimSpace(model)
	mdl = strings.TrimPrefix(mdl, "models/")
	if mdl == "" {
		mdl = defaultGeminiModel
	}
	var endpoint string
	switch {
	case strings.Contains(base, ":generateContent"):
		endpoint = base
	case strings.Contains(base, "/v1beta/models/") || strings.Contains(base, "/v1/models/"):
		endpoint = base + ":generateContent"
	case strings.HasSuffix(base, "/v1beta") || strings.HasSuffix(base, "/v1"):
		endpoint = fmt.Sprintf("%s/models/%s:generateContent", base, url.PathEscape(mdl))
	default:
		endpoint = fmt.Sprintf("%s/v1beta/models/%s:generateContent", base, url.PathEscape(mdl))
	}
	if key := strings.TrimSpace(apiKey); key != "" && !strings.Contains(endpoint, "key=") {
		sep := "?"
		if strings.Contains(endpoint, "?") {
			sep = "&"
		}
		endpoint += sep + "key=" + url.QueryEscape(key)
	}
	return endpoint
}

func parseGeminiTextResponse(raw []byte) (string, error) {
	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("invalid gemini json response")
	}
	if len(parsed.Candidates) == 0 {
		return "", fmt.Errorf("empty gemini candidates")
	}
	var parts []string
	for _, p := range parsed.Candidates[0].Content.Parts {
		if t := strings.TrimSpace(p.Text); t != "" {
			parts = append(parts, t)
		}
	}
	out := strings.TrimSpace(strings.Join(parts, "\n"))
	if out == "" {
		return "", fmt.Errorf("empty gemini text")
	}
	return out, nil
}

type translateDialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func defaultSafeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if isSSRFBlockedHostname(host) {
		return nil, errProxySSRFBlocked
	}
	if ip := net.ParseIP(host); ip != nil {
		if isSSRFBlockedIP(ip) {
			return nil, errProxySSRFBlocked
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("resolve upstream host %q: %w", host, err)
	}
	for _, ipAddr := range ips {
		if isSSRFBlockedIP(ipAddr.IP) {
			return nil, errProxySSRFBlocked
		}
	}
	var lastErr error
	for _, ipAddr := range ips {
		conn, dErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
		if dErr == nil {
			return conn, nil
		}
		lastErr = dErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("upstream dial failed")
}

func newTranslateHTTPClient(timeout time.Duration, dialFn translateDialFunc) *http.Client {
	effectiveDial := dialFn
	if effectiveDial == nil {
		effectiveDial = defaultSafeDialContext
	}
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           effectiveDial,
			ResponseHeaderTimeout: timeout,
			DisableKeepAlives:     true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			scheme := strings.ToLower(strings.TrimSpace(req.URL.Scheme))
			if scheme != "http" && scheme != "https" {
				return errors.New("disallowed redirect scheme")
			}
			if dialFn == nil && isSSRFBlockedHostname(req.URL.Hostname()) {
				return errProxySSRFBlocked
			}
			return nil
		},
	}
	return client
}

func sameURLOrigin(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	schemeA := strings.ToLower(ua.Scheme)
	schemeB := strings.ToLower(ub.Scheme)
	if schemeA != schemeB {
		return false
	}
	normHost := func(u *url.URL) string {
		h := strings.ToLower(u.Hostname())
		p := u.Port()
		if p == "" {
			if strings.EqualFold(u.Scheme, "https") {
				p = "443"
			} else if strings.EqualFold(u.Scheme, "http") {
				p = "80"
			}
		}
		return net.JoinHostPort(h, p)
	}
	return normHost(ua) == normHost(ub)
}

func callGeminiGenerateContent(ctx context.Context, timeout time.Duration, apiURL, apiKey, model string, parts []map[string]any, temperature float64) (string, error) {
	return callGeminiGenerateContentWithDialer(ctx, timeout, apiURL, apiKey, model, parts, temperature, nil)
}

func callGeminiGenerateContentWithDialer(ctx context.Context, timeout time.Duration, apiURL, apiKey, model string, parts []map[string]any, temperature float64, dialFn translateDialFunc) (string, error) {
	endpoint := buildGeminiEndpoint(apiURL, model, apiKey)
	reqBody, _ := json.Marshal(map[string]any{
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": parts,
			},
		},
		"generationConfig": map[string]any{
			"temperature": temperature,
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return "", fmt.Errorf("gemini request build failed")
	}
	req.Header.Set("Content-Type", "application/json")
	client := newTranslateHTTPClient(timeout, dialFn)
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errProxySSRFBlocked) {
			return "", errProxySSRFBlocked
		}
		// Never leak URL query string (which carries ?key=...) in error messages or logs!
		return "", fmt.Errorf("gemini request transport error")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 300 {
		bodyLower := strings.ToLower(string(raw))
		if resp.StatusCode == http.StatusBadRequest && (strings.Contains(bodyLower, "failed_precondition") || strings.Contains(bodyLower, "user location is not supported")) {
			log.Printf("[translate] gemini geo-blocked (HTTP %d FAILED_PRECONDITION), falling back to mymemory/builtin", resp.StatusCode)
			return "", errGeminiGeoBlocked
		}
		if resp.StatusCode == http.StatusForbidden && strings.Contains(bodyLower, "location") {
			log.Printf("[translate] gemini geo-blocked (HTTP %d), falling back to mymemory/builtin", resp.StatusCode)
			return "", errGeminiGeoBlocked
		}
		return "", fmt.Errorf("gemini upstream status %d", resp.StatusCode)
	}
	return parseGeminiTextResponse(raw)
}

func normalizeMyMemoryLang(lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	switch {
	case l == "" || l == "zh" || l == "zh-cn" || l == "zh-hans":
		return "zh-CN"
	case l == "zh-tw" || l == "zh-hant":
		return "zh-TW"
	case strings.HasPrefix(l, "en"):
		return "en"
	default:
		return l
	}
}

func translateWithMyMemory(ctx context.Context, text, targetLang string) (string, error) {
	dst := normalizeMyMemoryLang(targetLang)
	src := "en"
	if isMostlyChinese(text) {
		src = "zh-CN"
		if strings.HasPrefix(strings.ToLower(dst), "zh") {
			dst = "en"
		}
	} else if strings.EqualFold(src, dst) {
		src = "autodetect"
	}
	u := fmt.Sprintf("%s?q=%s&langpair=%s", myMemoryTranslateBaseURL, url.QueryEscape(text), url.QueryEscape(src+"|"+dst))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("mymemory status %d", resp.StatusCode)
	}
	var parsed struct {
		ResponseStatus int `json:"responseStatus"`
		ResponseData   struct {
			TranslatedText string `json:"translatedText"`
		} `json:"responseData"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	res := strings.TrimSpace(parsed.ResponseData.TranslatedText)
	if parsed.ResponseStatus != 200 || res == "" || strings.Contains(strings.ToUpper(res), "MYMEMORY WARNING") {
		return "", fmt.Errorf("mymemory invalid response")
	}
	return res, nil
}

func translateWithUpstream(ctx context.Context, apiURL, apiKey, model, text, targetLang string) (string, error) {
	return translateWithUpstreamWithDialer(ctx, apiURL, apiKey, model, text, targetLang, nil)
}

func translateWithUpstreamWithDialer(ctx context.Context, apiURL, apiKey, model, text, targetLang string, dialFn translateDialFunc) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if targetLang == "" {
		targetLang = "zh-CN"
	}

	// 1. Native Google Gemini provider (official API or custom Cloudflare Worker / SG / JP reverse proxy)
	if isGeminiProvider(u, apiKey) {
		tagHint := ""
		if strings.Contains(text, "<e") || strings.Contains(text, "⟦E") {
			tagHint = " Preserve all inline tags like <e0>...</e0> and placeholders like ⟦E0⟧ verbatim."
		}
		prompt := fmt.Sprintf("Translate the following text into %s.%s Output ONLY the translated text without quotes or explanations.\n\n%s", targetLang, tagHint, text)
		return callGeminiGenerateContentWithDialer(ctx, 10*time.Second, u, apiKey, model, []map[string]any{
			{"text": prompt},
		}, 0.1, dialFn)
	}

	if u == "" {
		return "", fmt.Errorf("upstream translate url not configured")
	}

	client := newTranslateHTTPClient(8*time.Second, dialFn)

	// 2. OpenAI / DeepSeek Chat Completions compatible endpoint
	if strings.Contains(u, "/chat/completions") || strings.Contains(u, "deepseek") || strings.Contains(u, "openai") {
		if !strings.HasSuffix(u, "/chat/completions") {
			u += "/chat/completions"
		}
		if model == "" {
			model = "deepseek-chat"
		}
		sysPrompt := fmt.Sprintf("You are a concise translator. Translate the user text directly into %s. Return ONLY the translated text.", targetLang)
		if strings.Contains(text, "<e") || strings.Contains(text, "⟦E") {
			sysPrompt += " Preserve all inline tags like <e0>...</e0> and placeholders like ⟦E0⟧ verbatim."
		}
		reqBody, _ := json.Marshal(map[string]any{
			"model": model,
			"messages": []map[string]string{
				{"role": "system", "content": sysPrompt},
				{"role": "user", "content": text},
			},
			"temperature": 0.1,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(reqBody))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 300 {
			return "", fmt.Errorf("upstream status %d", resp.StatusCode)
		}
		var parsed struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(raw, &parsed); err == nil && len(parsed.Choices) > 0 && strings.TrimSpace(parsed.Choices[0].Message.Content) != "" {
			return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
		}
		return "", fmt.Errorf("empty openai response")
	}

	// 3. Generic / LibreTranslate compatible JSON endpoint
	reqBody, _ := json.Marshal(map[string]any{
		"q":       text,
		"source":  "auto",
		"target":  targetLang,
		"format":  "text",
		"api_key": apiKey,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	var parsed struct {
		TranslatedText string `json:"translatedText"`
		Translation    string `json:"translation"`
		Text           string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil {
		for _, cand := range []string{parsed.TranslatedText, parsed.Translation, parsed.Text} {
			if strings.TrimSpace(cand) != "" {
				return strings.TrimSpace(cand), nil
			}
		}
	}
	return "", fmt.Errorf("empty translate response")
}

func detectTranslateProviderName(apiURL, apiKey string) string {
	u := strings.ToLower(strings.TrimSpace(apiURL))
	if isGeminiProvider(apiURL, apiKey) {
		return "gemini"
	}
	if strings.Contains(u, "/chat/completions") || strings.Contains(u, "deepseek") || strings.Contains(u, "openai") {
		return "openai"
	}
	if u != "" {
		return "custom_upstream"
	}
	return "builtin"
}

func translateWithPipeline(ctx context.Context, apiURL, apiKey, model, text, targetLang string) (translated, provider string, fallbackUsed bool, detail string) {
	translated, provider, fallbackUsed, detail, _ = translateWithPipelineWithDialer(ctx, apiURL, apiKey, model, text, targetLang, nil)
	return
}

func translateWithPipelineWithDialer(ctx context.Context, apiURL, apiKey, model, text, targetLang string, dialFn translateDialFunc) (translated, provider string, fallbackUsed bool, detail string, ssrfBlocked bool) {
	wantUpstream := strings.TrimSpace(apiURL) != "" || isGeminiProvider(apiURL, apiKey)
	if wantUpstream {
		prov := detectTranslateProviderName(apiURL, apiKey)
		res, err := translateWithUpstreamWithDialer(ctx, apiURL, apiKey, model, text, targetLang, dialFn)
		if err == nil && strings.TrimSpace(res) != "" {
			return strings.TrimSpace(res), prov, false, "ok", false
		}
		if errors.Is(err, errProxySSRFBlocked) {
			return "", prov, false, "禁止访问内网或受限地址", true
		}
		if errors.Is(err, errGeminiGeoBlocked) {
			if mm, ok := translateMyMemoryChunked(ctx, text, targetLang); ok && strings.TrimSpace(mm) != "" {
				return strings.TrimSpace(mm), "mymemory", true, "Gemini 当前节点区域受限，已自动切换至公共翻译通道", false
			}
			fb, _ := translateWithBuiltin(text, targetLang)
			return fb, "builtin", true, "Gemini 当前节点区域受限，已自动回退至内置离线翻译", false
		}
		if err != nil {
			detail = err.Error()
		}
		fb, _ := translateWithBuiltin(text, targetLang)
		return fb, "builtin", true, detail, false
	}
	fb, _ := translateWithBuiltin(text, targetLang)
	return fb, "builtin", false, "未配置外部翻译引擎，使用内置离线翻译", false
}

func (s *Server) handleTranslateMessage(w http.ResponseWriter, r *http.Request) {
	s.handleTranslateMessageV41(w, r)
}

func (s *Server) handleAdminTestTranslate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text            string `json:"text"`
		TargetLang      string `json:"target_lang"`
		TranslateAPIURL string `json:"translate_api_url"`
		TranslateAPIKey string `json:"translate_api_key"`
		TranslateModel  string `json:"translate_model"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	reqURL := strings.TrimSpace(req.TranslateAPIURL)
	savedURL := strings.TrimSpace(settings.TranslateAPIURL)
	apiURL := reqURL
	if apiURL == "" {
		apiURL = savedURL
	}
	if apiURL != "" {
		parsed, pErr := url.Parse(apiURL)
		if pErr != nil || parsed.Host == "" {
			writeErr(w, http.StatusBadRequest, "无效的翻译接口地址")
			return
		}
		scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
		if scheme != "http" && scheme != "https" {
			writeErr(w, http.StatusBadRequest, "翻译接口地址仅支持 http:// 或 https://")
			return
		}
		if !s.allowLocalProxyTargetsForTest.Load() && isSSRFBlockedHostname(parsed.Hostname()) {
			writeErr(w, http.StatusBadRequest, "禁止访问内网或受限地址")
			return
		}
	}
	// P1-API-3: Never autofill stored TranslateAPIKey when testing a different custom origin!
	apiKey := strings.TrimSpace(req.TranslateAPIKey)
	if apiKey == "" || apiKey == "********" {
		if reqURL == "" || (savedURL != "" && sameURLOrigin(reqURL, savedURL)) {
			apiKey = strings.TrimSpace(settings.TranslateAPIKey)
		} else {
			apiKey = ""
		}
	}
	model := strings.TrimSpace(req.TranslateModel)
	if model == "" {
		model = strings.TrimSpace(settings.TranslateModel)
	}
	sample := strings.TrimSpace(req.Text)
	if sample == "" {
		sample = "Hello, welcome to FaDianBao!"
	}
	targetLang := strings.TrimSpace(req.TargetLang)
	if targetLang == "" {
		targetLang = "zh-CN"
	}

	translated, provider, fallbackUsed, detail, ssrfBlocked := translateWithPipelineWithDialer(r.Context(), apiURL, apiKey, model, sample, targetLang, s.proxyDialContext)
	if ssrfBlocked {
		writeErr(w, http.StatusBadRequest, "禁止访问内网或受限地址")
		return
	}
	// Ensure API key is NEVER echoed in detail or any response field.
	if apiKey != "" && strings.Contains(detail, apiKey) {
		detail = strings.ReplaceAll(detail, apiKey, "[REDACTED]")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            strings.TrimSpace(translated) != "",
		"provider":      provider,
		"translated":    translated,
		"fallback_used": fallbackUsed,
		"detail":        detail,
	})
}

// ErrTTLMediaBurned is returned when attempting to transcribe a burned view-once voice/video-note message.
var ErrTTLMediaBurned = errors.New("ttl_media_burned")

func normalizeTranscriptionMimeType(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "audio/ogg"
	}
	base, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		if idx := strings.IndexByte(trimmed, ';'); idx >= 0 {
			base = trimmed[:idx]
		} else {
			base = trimmed
		}
	}
	base = strings.ToLower(strings.TrimSpace(base))
	if strings.HasPrefix(base, "audio/") || base == "video/mp4" || base == "video/webm" || base == "video/quicktime" {
		return base
	}
	return "audio/ogg"
}

// TranscribeAudio uses the configured Google Gemini multimodal API to transcribe audio bytes into text.
func (s *Server) TranscribeAudio(ctx context.Context, oggBytes []byte, mimeType string) (string, error) {
	if len(oggBytes) == 0 {
		return "", fmt.Errorf("empty audio payload")
	}
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return "", err
	}
	apiURL := strings.TrimSpace(settings.TranslateAPIURL)
	apiKey := strings.TrimSpace(settings.TranslateAPIKey)
	model := strings.TrimSpace(settings.TranslateModel)
	if !isGeminiProvider(apiURL, apiKey) || (apiKey == "" && apiURL == "") {
		return "", fmt.Errorf("语音转文字服务暂未配置，请在管理后台配置翻译接口")
	}
	mt := normalizeTranscriptionMimeType(mimeType)
	parts := []map[string]any{
		{
			"inline_data": map[string]any{
				"mime_type": mt,
				"data":      base64.StdEncoding.EncodeToString(oggBytes),
			},
		},
		{
			"text": "Transcribe this voice message accurately in its original spoken language. Output ONLY the transcription text.",
		},
	}
	text, err := callGeminiGenerateContentWithDialer(ctx, 25*time.Second, apiURL, apiKey, model, parts, 0.0, s.proxyDialContext)
	if err != nil {
		if errors.Is(err, errProxySSRFBlocked) {
			return "", fmt.Errorf("翻译/语音接口地址被安全策略拦截")
		}
		if errors.Is(err, errGeminiGeoBlocked) {
			return "", fmt.Errorf("当前服务器区域受限，请在后台配置翻译中转代理地址以使用语音转文字")
		}
		return "", err
	}
	return strings.TrimSpace(text), nil
}

// TranscribeMessageByID locates a voice/audio message, returns cached transcription if present,
// or loads the audio bytes from disk, transcribes via Gemini, and caches the result in payload_json.
func (s *Server) TranscribeMessageByID(ctx context.Context, msgID string) (string, bool, error) {
	msg, err := s.store.GetAuditMessage(ctx, msgID)
	if err != nil || msg == nil {
		return "", false, store.ErrNotFound
	}
	payload := map[string]any{}
	if err := json.Unmarshal([]byte(msg.PayloadJSON), &payload); err != nil {
		return "", false, fmt.Errorf("invalid message payload")
	}
	if ttlRead, _ := payload["ttl_read"].(bool); ttlRead {
		return "", false, ErrTTLMediaBurned
	}
	if intFromAny(payload["ttl_seconds"]) > 0 || intFromAny(payload["media_ttl"]) > 0 {
		return "", false, ErrTTLMediaBurned
	}
	fileID, _ := payload["file_id"].(string)
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		if uStr, _ := payload["url"].(string); strings.TrimSpace(uStr) != "" {
			if extracted := extractMediaFileIDFromURLAPI(uStr); extracted != "" {
				fileID = extracted
			} else if idx := strings.LastIndex(uStr, "/"); idx >= 0 {
				fileID = strings.TrimSpace(uStr[idx+1:])
				if qIdx := strings.IndexByte(fileID, '?'); qIdx >= 0 {
					fileID = fileID[:qIdx]
				}
			}
		}
	}
	if fileID != "" {
		if burned, bErr := s.store.IsTTLMediaBurned(ctx, fileID); bErr != nil || burned {
			return "", false, ErrTTLMediaBurned
		}
	}
	if cached, _ := payload["transcription"].(string); strings.TrimSpace(cached) != "" {
		return strings.TrimSpace(cached), true, nil
	}
	if fileID == "" {
		return "", false, fmt.Errorf("message has no audio attachment")
	}
	mf, err := s.store.GetMediaFile(ctx, fileID)
	if err != nil || mf == nil {
		return "", false, fmt.Errorf("audio file metadata not found")
	}
	const maxTranscribeAudioBytes = 20 << 20
	if mf.SizeBytes > maxTranscribeAudioBytes {
		return "", false, fmt.Errorf("语音文件过大（超过 20MB），暂不支持转文字")
	}
	mediaDir := s.cfg.MediaDir
	if mediaDir == "" {
		mediaDir = "./media"
	}
	absBase, err := filepath.Abs(mediaDir)
	if err != nil {
		return "", false, err
	}
	absFull, err := filepath.Abs(filepath.Join(absBase, filepath.FromSlash(mf.StorageKey)))
	if err != nil {
		return "", false, err
	}
	if rel, relErr := filepath.Rel(absBase, absFull); relErr != nil || strings.HasPrefix(rel, "..") {
		return "", false, fmt.Errorf("invalid audio storage path")
	}
	audioBytes, err := os.ReadFile(absFull)
	if err != nil && os.IsNotExist(err) {
		if ossStore := s.getMediaOSS(); ossStore != nil {
			if data, oErr := ossStore.ReadRange(ctx, mf.StorageKey, 0, maxTranscribeAudioBytes); oErr == nil && len(data) > 0 {
				audioBytes = data
				err = nil
			}
		}
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to read audio file")
	}
	if len(audioBytes) > maxTranscribeAudioBytes {
		return "", false, fmt.Errorf("语音文件过大（超过 20MB），暂不支持转文字")
	}
	mimeType := normalizeTranscriptionMimeType(mf.MimeType)
	text, err := s.TranscribeAudio(ctx, audioBytes, mimeType)
	if err != nil {
		return "", false, err
	}
	payload["transcription"] = text
	if updatedBytes, mErr := json.Marshal(payload); mErr == nil {
		_ = s.store.UpdateAuditMessagePayload(ctx, msgID, string(updatedBytes))
	}
	return text, false, nil
}

func (s *Server) handleTranscribeMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_voice_transcription") {
		return
	}
	claims := getClaims(r.Context())
	if claims != nil && !models.IsAdminRole(claims.Role) {
		if !allowSlidingWindowRate(&s.transcribeRateMu, &s.transcribeRateMap, claims.UID, 20, time.Minute) {
			writeErr(w, http.StatusTooManyRequests, "语音转文字请求过于频繁，请稍后再试")
			return
		}
	}
	msgID := strings.TrimSpace(chi.URLParam(r, "id"))
	if msgID == "" {
		writeErr(w, http.StatusBadRequest, "message id is required")
		return
	}
	msg, err := s.store.GetAuditMessage(r.Context(), msgID)
	if err != nil || msg == nil {
		writeErr(w, http.StatusNotFound, "消息不存在")
		return
	}
	isSysAdmin := claims != nil && models.IsAdminRole(claims.Role)
	if msg.IsRecalled && !isSysAdmin {
		writeErr(w, http.StatusNotFound, "消息已撤回，无法转文字")
		return
	}
	if msg.ExpiresAt != nil && !msg.ExpiresAt.IsZero() && !msg.ExpiresAt.After(time.Now().UTC()) && !isSysAdmin {
		writeErr(w, http.StatusNotFound, "消息已过期自毁，无法转文字")
		return
	}
	// Channel ACL verification
	if msg.ChannelType == models.ChannelTypeGroup {
		if !isSysAdmin {
			if !s.store.IsGroupMember(r.Context(), msg.ChannelID, claims.UID) || s.store.IsGroupBanned(r.Context(), msg.ChannelID, claims.UID) {
				writeErr(w, http.StatusForbidden, "无权访问该群消息")
				return
			}
			if grp, gErr := s.store.GetGroup(r.Context(), msg.ChannelID); gErr == nil && grp != nil && grp.PreHistoryHidden && !grp.IsActiveOwner(claims.UID) {
				if mi, miErr := s.store.GetGroupMemberInfo(r.Context(), msg.ChannelID, claims.UID); miErr == nil && mi != nil && !mi.JoinedAt.IsZero() && msg.CreatedAt.Before(mi.JoinedAt) {
					writeErr(w, http.StatusForbidden, "无权转写入群前的历史语音消息")
					return
				}
			}
		}
	} else {
		// Person channel key is "p:<uidA>:<uidB>"
		parts := strings.Split(msg.ChannelID, ":")
		allowed := isSysAdmin || msg.FromUID == claims.UID
		if !allowed && len(parts) == 3 && parts[0] == "p" && (parts[1] == claims.UID || parts[2] == claims.UID) {
			allowed = true
		}
		if !allowed {
			writeErr(w, http.StatusForbidden, "无权访问该私聊消息")
			return
		}
	}
	text, cached, err := s.TranscribeMessageByID(r.Context(), msgID)
	if err != nil {
		if errors.Is(err, ErrTTLMediaBurned) {
			writeErr(w, http.StatusGone, "该阅后即焚语音已销毁")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"text":   text,
		"cached": cached,
	})
}

// ==================== 11. Account Auto-Delete TTL & Channel Theme ====================

func (s *Server) handleGetAccountTTL(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	days, err := s.store.GetAccountTTL(r.Context(), claims.UID)
	if err != nil {
		days = 365
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days})
}

func (s *Server) handleSetAccountTTL(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Days int `json:"days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.SetAccountTTL(r.Context(), claims.UID, req.Days); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	days, _ := s.store.GetAccountTTL(r.Context(), claims.UID)
	writeJSON(w, http.StatusOK, map[string]any{"days": days})
}

func (s *Server) handleSetChannelTheme(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		ChannelID     string  `json:"channel_id"`
		ChannelType   uint8   `json:"channel_type"`
		ThemeEmoticon *string `json:"theme_emoticon"`
		HistoryTTLSec *int    `json:"history_ttl_sec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ChannelID) == "" {
		writeErr(w, http.StatusBadRequest, "channel_id is required")
		return
	}
	if req.ThemeEmoticon != nil {
		if !s.requireFeature(w, r, "allow_chat_themes") {
			return
		}
	}
	if req.ChannelType != models.ChannelTypeGroup {
		req.ChannelType = models.ChannelTypePerson
	}
	channelID := strings.TrimSpace(req.ChannelID)
	if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupAdminRight(w, r, channelID, "change_info", "仅群主或拥有修改群信息权限的管理员可修改群主题或自动删除设置") {
			return
		}
	} else {
		if models.IsSystemUser(channelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号不支持修改会话主题或自动删除设置")
			return
		}
		if channelID != claims.UID {
			if s.store.IsBlocked(r.Context(), channelID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, channelID) {
				writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法修改会话设置")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, channelID) {
				writeErr(w, http.StatusForbidden, "无权修改该会话的主题或自动删除设置")
				return
			}
		}
	}
	if req.HistoryTTLSec != nil && *req.HistoryTTLSec > 0 {
		if !s.requireFeature(w, r, "allow_auto_delete") {
			return
		}
	}
	if req.HistoryTTLSec != nil && *req.HistoryTTLSec < 0 {
		zero := 0
		req.HistoryTTLSec = &zero
	}
	if err := s.store.SetChannelThemeAndTTL(r.Context(), claims.UID, channelID, req.ChannelType, req.ThemeEmoticon, req.HistoryTTLSec); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.ThemeEmoticon != nil && req.ChannelType == models.ChannelTypeGroup {
		_ = s.store.SetGroupTheme(r.Context(), channelID, strings.TrimSpace(*req.ThemeEmoticon))
	}
	if req.HistoryTTLSec != nil {
		s.emitSetChatTTLServiceMessage(r.Context(), claims, channelID, req.ChannelType, *req.HistoryTTLSec)
	}
	// Broadcast theme change to all participants (group members or both DM peers)
	if req.ThemeEmoticon != nil && s.hub != nil {
		emo := strings.TrimSpace(*req.ThemeEmoticon)
		targets := []string{claims.UID}
		if req.ChannelType == models.ChannelTypeGroup {
			if members := s.groupMemberUIDs(r.Context(), channelID); len(members) > 0 {
				targets = members
			}
		} else if channelID != "" && channelID != claims.UID {
			targets = append(targets, channelID)
		}
		evPayload, _ := json.Marshal(map[string]any{
			"channel_id":     channelID,
			"channel_type":   req.ChannelType,
			"actor_uid":      claims.UID,
			"theme_emoticon": emo,
		})
		s.hub.PushToUIDs(dedupStrings(targets), wshub.Event{
			Type:        "channel.theme_updated",
			ChannelID:   channelID,
			ChannelType: req.ChannelType,
			FromUID:     claims.UID,
			Payload:     evPayload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
