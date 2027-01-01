package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

	"github.com/go-chi/chi/v5"
)

func (s *Server) mountV31Routes(pr chi.Router) {
	// 50K Scale Paginated Dialogs
	pr.Get("/api/v1/dialogs", s.handleListDialogs)

	// Contact Remark & Deletion
	pr.Patch("/api/v1/contacts/{peerUID}", s.handleUpdateContact)
	pr.Delete("/api/v1/contacts/{peerUID}", s.handleDeleteContact)

	// 50K Scale Paginated Group Members, Ranks/Mutes, Invite Preview/Reset & Disband
	pr.Get("/api/v1/groups/{groupID}/members", s.handleListGroupMembers)
	pr.Patch("/api/v1/groups/{groupID}/members/{uid}", s.handleUpdateGroupMember)
	pr.Get("/api/v1/groups/invite/{inviteSlug}", s.handlePreviewGroupInvite)
	pr.Post("/api/v1/groups/{groupID}/invite/reset", s.handleResetGroupInvite)
	pr.Delete("/api/v1/groups/{groupID}/topics/{topicID}", s.handleDeleteForumTopic)

	// Message Capabilities: Calendar Date Jump, Seen-By, Clear History, Unpin All
	pr.Get("/api/v1/messages/by-date", s.handleFindMessageByDate)
	pr.Get("/api/v1/messages/{messageID}/seen-by", s.handleGetMessageSeenBy)
	pr.Post("/api/v1/messages/clear-history", s.handleClearHistory)
	pr.Delete("/api/v1/channels/pins", s.handleClearAllChannelPins)

	// Cloud Drafts Sync
	pr.Get("/api/v1/drafts", s.handleListDrafts)
	pr.Put("/api/v1/drafts", s.handleSaveDraft)

	// User Blocklist
	pr.Get("/api/v1/blocks", s.handleListBlockedUsers)
	pr.Post("/api/v1/blocks/{targetUID}", s.handleBlockUser)
	pr.Delete("/api/v1/blocks/{targetUID}", s.handleUnblockUser)

	// Username Check & Update
	pr.Get("/api/v1/account/username/check", s.handleCheckUsername)
	pr.Patch("/api/v1/account/username", s.handleUpdateUsername)

	// Scheduled Message Reschedule
	pr.Patch("/api/v1/scheduled/{id}", s.handleRescheduleMessage)
}

// checkFeature returns true if flagKey is permitted for claims (honoring AdminBypassFlags,
// except for globally non-bypassable call feature flags, and routing allow_voice_call via voice_call_policy).
func (s *Server) checkFeature(ctx context.Context, claims *Claims, flagKey string) bool {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return true
	}
	if flagKey == "allow_voice_call" {
		role := models.RoleMember
		if claims != nil && claims.Role != "" {
			role = claims.Role
		}
		return models.CanInitiateVoiceCall(settings, role)
	}
	if !models.IsGlobalNonBypassFlag(flagKey) && settings.AdminBypassFlags && claims != nil && models.IsAdminRole(claims.Role) {
		return true
	}
	return settings.Features.IsEnabled(flagKey)
}

// requireFeature enforces a feature flag and writes 403 if disabled.
func (s *Server) requireFeature(w http.ResponseWriter, r *http.Request, flagKey string) bool {
	if s.checkFeature(r.Context(), getClaims(r.Context()), flagKey) {
		return true
	}
	writeErr(w, http.StatusForbidden, "管理员已关闭此功能")
	return false
}

// isGlobalProtectContentActive checks if global_protect_content restricts forwarding/saving for this user.
func (s *Server) isGlobalProtectContentActive(ctx context.Context, claims *Claims) bool {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return true
	}
	if settings.AdminBypassFlags && claims != nil && models.IsAdminRole(claims.Role) {
		return false
	}
	return settings.Features.GlobalProtectContent
}

// canInteractWithUser returns true if claims may DM/lookup/call targetUID under allow_add_contact policy.
// Always allows: self (Saved Messages), admins/exempt users when allow_add_contact is enabled or bypassed,
// existing friends, system administrators (customer support), and canonical service account sys_777000 (read-only).
func (s *Server) canInteractWithUser(ctx context.Context, claims *Claims, targetUID string) bool {
	if claims == nil || targetUID == "" {
		return true
	}
	if targetUID == claims.UID {
		return s.checkFeature(ctx, claims, "allow_saved_messages")
	}
	if models.IsSystemUser(targetUID, "") {
		return true
	}
	if s.checkFeature(ctx, claims, "allow_stranger_dm") {
		return true
	}
	if s.store.HasContact(ctx, targetUID, claims.UID) || s.store.HasConversationHistory(ctx, claims.UID, targetUID) {
		return true
	}
	if target, err := s.store.GetUserByUID(ctx, targetUID); err == nil && target != nil && (models.IsAdminRole(target.Role) || models.IsSystemUser(target.UID, target.Role)) {
		return true
	}
	return false
}

// --- 50K Scale Paginated Dialogs ---

func (s *Server) handleListDialogs(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	archived := strings.EqualFold(r.URL.Query().Get("archived"), "true") || r.URL.Query().Get("archived") == "1"
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 30
	} else if limit > 500 {
		limit = 500
	}

	dialogs, nextCursor, err := s.store.ListDialogs(r.Context(), claims.UID, archived, cursor, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	settings, _ := s.store.GetSettings(r.Context())
	viewer := s.viewerUser(r.Context(), claims)
	isAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	showPresence := isAdmin || settings.Features.AllowOnlinePresence
	allowOriginal, hideRecalled := antiRecallVisibility(settings, claims.Role)
	allowDrafts := s.checkFeature(r.Context(), claims, "allow_cloud_drafts")
	var aiStylesMap map[string]string
	if models.EffectiveFeatureFlagsForRole(settings, claims.Role).AllowAITools {
		aiStylesMap, _ = s.store.ListUserAIChatStyles(r.Context(), claims.UID)
	}
	lastMsgs := make([]*models.AuditMessage, 0, len(dialogs))

	for i := range dialogs {
		if dialogs[i].Group != nil {
			s.hydrateGroupMedia(dialogs[i].Group)
			s.attachGroupViewerRights(r.Context(), dialogs[i].Group, claims.UID)
			dialogs[i].Group = s.sanitizeGroupForViewer(r.Context(), claims, dialogs[i].Group)
		}
		if dialogs[i].PeerUser != nil {
			s.sanitizeContactForViewer(r.Context(), viewer, dialogs[i].PeerUser, showPresence)
			if dialogs[i].ChannelType == models.ChannelTypePerson && dialogs[i].ChannelID != claims.UID {
				_, peerProt := s.get1v1ProtectContentFlags(r.Context(), claims.UID, dialogs[i].ChannelID)
				if peerProt {
					dialogs[i].ProtectContent = true
				}
			}
		}
		if dialogs[i].LastMessage != nil {
			if dialogs[i].LastMessage.IsRecalled {
				if hideRecalled {
					dialogs[i].LastMessage = nil
				} else if !allowOriginal {
					redacted, _ := json.Marshal(map[string]any{
						"type":       models.MsgTypeText,
						"message_id": dialogs[i].LastMessage.MessageID,
						"text":       "[对方已撤回一条消息]",
						"redacted":   true,
					})
					dialogs[i].LastMessage.PayloadJSON = string(redacted)
				}
			}
			if dialogs[i].LastMessage != nil {
				s.hydrateAuditMessageMediaOnly(r.Context(), dialogs[i].LastMessage)
				lastMsgs = append(lastMsgs, dialogs[i].LastMessage)
			}
		}
		auditKey := auditChannelKey(claims.UID, dialogs[i].ChannelID, dialogs[i].ChannelType)
		if viewer != nil && viewer.Username != "" {
			if mentions, mErr := s.store.ListUnreadMentions(r.Context(), claims.UID, viewer.Username, auditKey, dialogs[i].ChannelType, 100); mErr == nil {
				dialogs[i].UnreadMentionsCount = len(mentions)
			}
		}
		if reacts, rErr := s.store.ListUnreadReactions(r.Context(), claims.UID, auditKey, dialogs[i].ChannelType, 100); rErr == nil {
			dialogs[i].UnreadReactionsCount = len(reacts)
		}
		if !allowDrafts {
			dialogs[i].DraftText = ""
			dialogs[i].DraftReplyTo = ""
		}
		if settings.Features.GlobalProtectContent && !(settings.AdminBypassFlags && isAdmin) {
			dialogs[i].ProtectContent = true
		}
		if len(aiStylesMap) > 0 {
			styleKey := fmt.Sprintf("%d:%s", dialogs[i].ChannelType, dialogs[i].ChannelID)
			rawStyle := strings.TrimSpace(aiStylesMap[styleKey])
			if rawStyle == "" {
				if dialogs[i].ChannelType == models.ChannelTypeGroup {
					rawStyle = strings.TrimSpace(aiStylesMap["g:"+dialogs[i].ChannelID])
				} else {
					rawStyle = strings.TrimSpace(aiStylesMap["u:"+dialogs[i].ChannelID])
				}
			}
			if rawStyle == "" {
				rawStyle = strings.TrimSpace(aiStylesMap[dialogs[i].ChannelID])
			}
			if rawStyle != "" && rawStyle != "{}" {
				var parsed map[string]any
				if json.Unmarshal([]byte(rawStyle), &parsed) == nil && len(parsed) > 0 {
					if _, hasTrans := parsed["translate_to_lang"]; !hasTrans {
						if toLang, ok := parsed["to_lang"].(string); ok && strings.TrimSpace(toLang) != "" {
							parsed["translate_to_lang"] = strings.TrimSpace(toLang)
						}
					}
					dialogs[i].AIStyle = parsed
				}
			}
		}
	}
	s.backfillAuditMessagePtrsReactions(r.Context(), lastMsgs)

	writeJSON(w, http.StatusOK, map[string]any{
		"dialogs":     dialogs,
		"next_cursor": nextCursor,
		"has_more":    nextCursor != "",
	})
}

// --- Contacts Update & Delete ---

func (s *Server) handleUpdateContact(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	peerUID := chi.URLParam(r, "peerUID")
	var req struct {
		Remark *string `json:"remark"`
		Note   *string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	var savedRemark string
	if req.Remark != nil {
		savedRemark = models.TruncateRunes(*req.Remark, models.ContactRemarkMaxRunes)
		if err := s.store.UpdateContactRemark(r.Context(), claims.UID, peerUID, savedRemark); err != nil {
			if errors.Is(err, store.ErrNotFound) && models.IsAdminRole(claims.Role) {
				if _, uErr := s.store.GetUserByUID(r.Context(), peerUID); uErr == nil {
					if addErr := s.store.AddFriend(r.Context(), claims.UID, peerUID, savedRemark); addErr != nil {
						writeErr(w, http.StatusInternalServerError, addErr.Error())
						return
					}
				} else {
					writeErr(w, http.StatusNotFound, "联系人不存在")
					return
				}
			} else {
				writeErr(w, http.StatusNotFound, "联系人不存在")
				return
			}
		}
	}
	var savedNote string
	if req.Note != nil {
		savedNote = models.TruncateRunes(*req.Note, models.ContactNoteMaxRunes)
		if err := s.store.UpdateContactNote(r.Context(), claims.UID, peerUID, savedNote); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.broadcastContactChanged(r.Context(), claims.UID, peerUID, "update")
	resp := map[string]any{"ok": true, "peer_uid": peerUID}
	if req.Remark != nil {
		resp["remark"] = savedRemark
	}
	if req.Note != nil {
		resp["note"] = savedNote
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteContact(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	peerUID := chi.URLParam(r, "peerUID")
	if err := s.store.DeleteContact(r.Context(), claims.UID, peerUID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastContactChanged(r.Context(), claims.UID, peerUID, "delete")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peer_uid": peerUID})
}

// --- 50K Scale Paginated Group Members & Governance ---

func (s *Server) handleListGroupMembers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	groupID := chi.URLParam(r, "groupID")
	if !s.requireGroupMember(w, r, groupID) {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	members, nextCursor, total, err := s.store.ListGroupMembersPaginated(r.Context(), groupID, q, cursor, limit)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	viewer := s.viewerUser(r.Context(), claims)
	isAdmin := viewer != nil && models.IsAdminRole(viewer.Role)
	showPresence := isAdmin || s.checkFeature(r.Context(), claims, "allow_online_presence")
	allowAddContact := isAdmin || s.checkFeature(r.Context(), claims, "allow_add_contact")
	isGroupMgr := s.store.IsGroupAdminOrOwner(r.Context(), groupID, claims.UID)
	allowViewMembers := isAdmin || isGroupMgr || s.checkFeature(r.Context(), claims, "allow_view_group_members")
	if !isAdmin && !isGroupMgr {
		if grp, gErr := s.store.GetGroup(r.Context(), groupID); gErr == nil && grp != nil && grp.ParticipantsHidden {
			allowViewMembers = false
		}
	}
	filtered := make([]models.GroupMemberInfo, 0, len(members))
	for i := range members {
		if !allowViewMembers && members[i].UID != claims.UID && members[i].Role != "owner" && members[i].Role != "admin" {
			continue
		}
		s.sanitizeGroupMemberForViewer(r.Context(), viewer, &members[i], showPresence)
		if !isAdmin && !allowAddContact && !s.canInteractWithUser(r.Context(), claims, members[i].UID) {
			members[i].Username = ""
		}
		filtered = append(filtered, members[i])
	}
	members = filtered

	writeJSON(w, http.StatusOK, map[string]any{
		"members":     members,
		"next_cursor": nextCursor,
		"has_more":    nextCursor != "",
		"total":       total,
	})
}

func (s *Server) handleUpdateGroupMember(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	targetUID := chi.URLParam(r, "uid")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	var req struct {
		CustomTitle      *string         `json:"custom_title"`
		CustomRank       *string         `json:"custom_rank"`
		IsMuted          *bool           `json:"is_muted"`
		BannedRights     json.RawMessage `json:"banned_rights"`
		BannedRightsJSON *string         `json:"banned_rights_json"`
		UntilDate        *int64          `json:"until_date"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	// Unify custom_rank and custom_title patch fields
	rankPatch := req.CustomRank
	if rankPatch == nil {
		rankPatch = req.CustomTitle
	}
	hasBannedPatch := (len(req.BannedRights) > 0 && string(req.BannedRights) != "null") || req.BannedRightsJSON != nil || req.UntilDate != nil
	rankOnlyPatch := rankPatch != nil && req.IsMuted == nil && !hasBannedPatch

	isSysAdmin := models.IsAdminRole(claims.Role)
	if !isSysAdmin && (!s.store.IsGroupMember(r.Context(), gid, claims.UID) || s.store.IsGroupBanned(r.Context(), gid, claims.UID)) {
		writeErr(w, http.StatusForbidden, "您不是该群组活跃成员")
		return
	}
	isOwner := g.IsActiveOwner(claims.UID)
	canManageBan := isOwner || isSysAdmin
	canManageRanks := isOwner || isSysAdmin
	if !canManageBan || !canManageRanks {
		if mi, mErr := s.store.GetGroupMemberInfo(r.Context(), gid, claims.UID); mErr == nil && mi != nil {
			if mi.Role == "owner" {
				canManageBan = true
				canManageRanks = true
			} else if mi.Role == "admin" {
				if len(mi.AdminRights) == 0 || mi.AdminRights["ban_users"] {
					canManageBan = true
				}
				if len(mi.AdminRights) == 0 || mi.AdminRights["manage_ranks"] || mi.AdminRights["change_info"] || mi.AdminRights["add_admins"] {
					canManageRanks = true
				}
			}
		}
	}

	if rankOnlyPatch {
		if !s.requireFeature(w, r, "allow_member_tags") {
			return
		}
		isSelf := targetUID == claims.UID
		if isSelf {
			if !canManageRanks {
				if !g.AllowMemberEditRank {
					writeErr(w, http.StatusForbidden, "群管理员已禁止普通成员自定义标签")
					return
				}
				if mi, mErr := s.store.GetGroupMemberInfo(r.Context(), gid, claims.UID); mErr == nil && mi != nil && isMemberEditRankRestricted(mi) {
					writeErr(w, http.StatusForbidden, "您当前已被限制修改群标签")
					return
				}
			}
		} else {
			if !canManageRanks {
				writeErr(w, http.StatusForbidden, "仅群主或具标签管理权限的管理员可修改他人标签")
				return
			}
			if !isOwner && !isSysAdmin && g.IsActiveOwner(targetUID) {
				writeErr(w, http.StatusForbidden, "普通管理员无权修改群主标签")
				return
			}
		}
		cleanRank, rErr := SanitizeMemberRank(*rankPatch)
		if rErr != nil {
			writeErr(w, http.StatusBadRequest, rErr.Error())
			return
		}
		if err := s.store.SetGroupMemberRank(r.Context(), gid, targetUID, cleanRank); err != nil {
			writeErr(w, http.StatusNotFound, "成员不存在")
			return
		}
		s.broadcastGroupMemberRankUpdated(r.Context(), g, claims.UID, targetUID, cleanRank)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"uid":          targetUID,
			"custom_title": cleanRank,
			"custom_rank":  cleanRank,
		})
		return
	}

	if !canManageBan {
		writeErr(w, http.StatusForbidden, "仅群主或具封禁权限的管理员可操作")
		return
	}
	if !isOwner && !isSysAdmin {
		if g.IsActiveOwner(targetUID) {
			writeErr(w, http.StatusForbidden, "普通管理员无权限制或修改群主权限")
			return
		}
		if targetInfo, _ := s.store.GetGroupMemberInfo(r.Context(), gid, targetUID); targetInfo != nil && (targetInfo.Role == "owner" || targetInfo.Role == "admin") {
			writeErr(w, http.StatusForbidden, "普通管理员无权限制或修改其他管理员权限")
			return
		}
	}
	var cleanRankPtr *string
	if rankPatch != nil {
		if targetUID != claims.UID {
			if !canManageRanks {
				writeErr(w, http.StatusForbidden, "仅群主或具标签管理权限的管理员可修改他人标签")
				return
			}
		} else if !canManageRanks {
			if !g.AllowMemberEditRank {
				writeErr(w, http.StatusForbidden, "群管理员已禁止普通成员自定义标签")
				return
			}
			if mi, mErr := s.store.GetGroupMemberInfo(r.Context(), gid, claims.UID); mErr == nil && mi != nil && isMemberEditRankRestricted(mi) {
				writeErr(w, http.StatusForbidden, "您当前已被限制修改群标签")
				return
			}
		}
		if !s.requireFeature(w, r, "allow_member_tags") {
			return
		}
		cleanRank, rErr := SanitizeMemberRank(*rankPatch)
		if rErr != nil {
			writeErr(w, http.StatusBadRequest, rErr.Error())
			return
		}
		cleanRankPtr = &cleanRank
	}
	if cleanRankPtr != nil || req.IsMuted != nil {
		if err := s.store.UpdateGroupMember(r.Context(), gid, targetUID, cleanRankPtr, req.IsMuted); err != nil {
			writeErr(w, http.StatusNotFound, "成员不存在")
			return
		}
	}
	if hasBannedPatch {
		brJSON, mutedFromRights, untilTime := normalizeGranularBannedRights(req.BannedRights, req.BannedRightsJSON, req.UntilDate)
		isMuted := mutedFromRights
		if req.IsMuted != nil {
			isMuted = *req.IsMuted || mutedFromRights
		}
		if err := s.store.UpdateGroupMemberBannedRights(r.Context(), gid, targetUID, isMuted, brJSON, untilTime); err != nil {
			writeErr(w, http.StatusNotFound, "成员不存在")
			return
		}
		_ = s.store.AppendChannelAdminLog(r.Context(), &models.ChannelAdminLog{
			GroupID:   gid,
			ActorUID:  claims.UID,
			Action:    "ban",
			TargetUID: targetUID,
			NewValue:  brJSON,
		})
	}
	if updated, gErr := s.store.GetGroup(r.Context(), gid); gErr == nil && updated != nil {
		if cleanRankPtr != nil {
			s.broadcastGroupMemberRankUpdated(r.Context(), updated, claims.UID, targetUID, *cleanRankPtr)
		}
		s.broadcastGroupUpdatedForTarget(r.Context(), updated, targetUID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteGroupByOwner(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	if !g.IsActiveOwner(claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群主或管理员可解散群组")
		return
	}
	if err := s.store.DeleteGroup(r.Context(), gid); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.hub != nil {
		s.hub.RemoveGroup(gid)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group_id": gid})
}

func (s *Server) handlePreviewGroupInvite(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSpace(chi.URLParam(r, "inviteSlug"))
	var g *models.Group
	var requestNeeded bool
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
		if gErr != nil || grp == nil {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		g = grp
		requestNeeded = inv.RequestNeeded || grp.JoinRequestRequired
	} else {
		grp, gErr := s.store.GetGroupByInviteSlug(r.Context(), slug)
		if gErr != nil || grp == nil {
			writeErr(w, http.StatusNotFound, "邀请链接无效或已失效")
			return
		}
		g = grp
		requestNeeded = grp.JoinRequestRequired
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"group": map[string]any{
			"group_id":       g.GroupID,
			"name":           g.Name,
			"kind":           g.Kind,
			"description":    g.Description,
			"avatar_url":     s.SignMediaURLIfLocal(g.AvatarURL),
			"member_count":   g.MemberCount,
			"invite_slug":    slug,
			"request_needed": requestNeeded,
		},
	})
}

func (s *Server) handleResetGroupInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_invite_link") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	if !g.IsActiveOwner(claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群主或管理员可重置邀请链接")
		return
	}
	newSlug := "join-" + randomHex(5)
	updated, err := s.store.UpdateGroupSettings(r.Context(), gid, nil, nil, nil, &newSlug, nil, nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invite_slug": newSlug, "group": updated})
}

func (s *Server) handleDeleteForumTopic(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	tid := chi.URLParam(r, "topicID")
	g, err := s.store.GetGroup(r.Context(), gid)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群组不存在")
		return
	}
	if !g.IsActiveOwner(claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群主或管理员可删除话题")
		return
	}
	if err := s.store.DeleteForumTopic(r.Context(), gid, tid); err != nil {
		writeErr(w, http.StatusNotFound, "话题不存在")
		return
	}
	payload, _ := json.Marshal(map[string]any{"group_id": gid, "topic_id": tid, "deleted": true})
	s.hub.PushToGroupOnline(gid, "", wshub.Event{
		Type:        "topic.updated",
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "topic_id": tid})
}

// --- Message Capabilities: By-Date, Seen-By, Reactions List, Clear History, Unpin All ---

func (s *Server) handleFindMessageByDate(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	chID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	chTypeInt, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if chTypeInt == 0 {
		chTypeInt = models.ChannelTypePerson
	}
	if uint8(chTypeInt) == models.ChannelTypeGroup && !s.requireGroupMember(w, r, chID) {
		return
	}
	tsRaw := strings.TrimSpace(r.URL.Query().Get("after_ts"))
	var after time.Time
	if unixSec, err := strconv.ParseInt(tsRaw, 10, 64); err == nil {
		if unixSec > 1e12 {
			after = time.UnixMilli(unixSec)
		} else {
			after = time.Unix(unixSec, 0)
		}
	} else if parsed, err := time.Parse(time.RFC3339, tsRaw); err == nil {
		after = parsed
	} else {
		writeErr(w, http.StatusBadRequest, "invalid after_ts")
		return
	}

	key := auditChannelKey(claims.UID, chID, uint8(chTypeInt))
	msg, err := s.store.FindFirstMessageAfterDateForViewer(r.Context(), claims.UID, key, uint8(chTypeInt), after)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"message": nil})
		return
	}
	if msg != nil && msg.IsRecalled {
		settings, _ := s.store.GetSettings(r.Context())
		allowOriginal, hideRecalled := antiRecallVisibility(settings, claims.Role)
		if hideRecalled {
			msg = nil
		} else if !allowOriginal {
			msg.PayloadJSON = `{"type":1,"text":"[此消息已撤回]","redacted":true}`
		}
	}
	if msg != nil {
		s.hydrateAuditMessageMedia(r.Context(), msg)
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": msg})
}

func (s *Server) handleGetMessageSeenBy(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_read_receipts") {
		return
	}
	msgID := chi.URLParam(r, "messageID")
	if _, ok := s.requireMessageAccess(w, r, msgID); !ok {
		return
	}
	seenBy, err := s.store.ListMessageSeenBy(r.Context(), msgID, 100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seen_by": seenBy})
}

func (s *Server) handleGetMessageReactions(w http.ResponseWriter, r *http.Request) {
	msgID := chi.URLParam(r, "messageID")
	if _, ok := s.requireMessageAccess(w, r, msgID); !ok {
		return
	}
	rx, err := s.store.GetReactions(r.Context(), msgID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reactions": rx})
}

func (s *Server) handleClearHistory(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_clear_history") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
		ForEveryone *bool  `json:"for_everyone"`
		Scope       string `json:"scope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	req.ChannelID = strings.TrimSpace(req.ChannelID)
	if req.ChannelID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id required")
		return
	}
	key := auditChannelKey(claims.UID, req.ChannelID, req.ChannelType)
	now := time.Now().UTC()
	if req.ChannelType == models.ChannelTypePerson {
		isAdmin := models.IsAdminRole(claims.Role)
		var delIDs []string
		if msgs, err := s.store.ListChannelMessages(r.Context(), key, req.ChannelType, 5000); err == nil {
			delIDs = make([]string, 0, len(msgs))
			for i := range msgs {
				if !isAdmin && models.IsScreenshotTakenServiceMessage(&msgs[i]) {
					continue
				}
				delIDs = append(delIDs, msgs[i].MessageID)
			}
		}
		if err := s.store.SetUserChannelClearWatermark(r.Context(), claims.UID, key, now); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if s.hub != nil {
			evPayload, _ := json.Marshal(map[string]any{
				"channel_id":       req.ChannelID,
				"audit_channel_id": key,
				"channel_type":     req.ChannelType,
				"scope":            "self",
				"clear_all":        true,
				"message_ids":      delIDs,
				"operator_uid":     claims.UID,
			})
			s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
				Type:        "history.cleared",
				ChannelID:   req.ChannelID,
				ChannelType: req.ChannelType,
				FromUID:     claims.UID,
				TargetUID:   claims.UID,
				Payload:     evPayload,
				Timestamp:   now.UnixMilli(),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scope": "self"})
		return
	}
	if req.ChannelType == models.ChannelTypeGroup {
		g, err := s.store.GetGroup(r.Context(), req.ChannelID)
		if err != nil || g == nil {
			writeErr(w, http.StatusNotFound, "群组不存在")
			return
		}
		// Self-only group clear: never delete group history; only advance caller's watermark (R25-SRV-02).
		if strings.EqualFold(strings.TrimSpace(req.Scope), "self") || (req.ForEveryone != nil && !*req.ForEveryone) {
			if !s.requireGroupMember(w, r, req.ChannelID) {
				return
			}
			var delIDs []string
			if msgs, mErr := s.store.ListChannelMessages(r.Context(), key, req.ChannelType, 5000); mErr == nil {
				delIDs = make([]string, 0, len(msgs))
				for i := range msgs {
					delIDs = append(delIDs, msgs[i].MessageID)
				}
			}
			if err := s.store.SetUserChannelClearWatermark(r.Context(), claims.UID, key, now); err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			if s.hub != nil {
				evPayload, _ := json.Marshal(map[string]any{
					"channel_id":   req.ChannelID,
					"channel_type": req.ChannelType,
					"scope":        "self",
					"clear_all":    true,
					"message_ids":  delIDs,
					"operator_uid": claims.UID,
				})
				s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
					Type:        "history.cleared",
					ChannelID:   req.ChannelID,
					ChannelType: req.ChannelType,
					FromUID:     claims.UID,
					TargetUID:   claims.UID,
					Payload:     evPayload,
					Timestamp:   now.UnixMilli(),
				})
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scope": "self"})
			return
		}
		if !s.requireGroupAdminRight(w, r, req.ChannelID, "delete_messages", "仅群主或拥有删除消息权限的管理员可清空群历史消息") {
			return
		}
		settings, _ := s.store.GetSettings(r.Context())
		antiRecallActive := models.EffectiveAntiRecallMode(settings) != models.AntiRecallModeAllowNormal ||
			strings.EqualFold(strings.TrimSpace(settings.AntiRecallPolicy), models.PolicyAllUsers) ||
			strings.EqualFold(strings.TrimSpace(settings.AntiRecallPolicy), models.PolicyAdminsOnly)
		isSysAdminBypass := models.IsAdminRole(claims.Role) && settings.AdminBypassFlags

		var delIDs []string
		softClear := false
		if antiRecallActive && !isSysAdminBypass {
			// Decision 3A (R25-SRV-02): Preserve message_audit_logs & admin audit history; soft-mark recalled
			// and advance clear watermarks for non-admin members.
			softClear = true
			var sErr error
			delIDs, sErr = s.store.SoftRecallChannelHistory(r.Context(), key, req.ChannelType, claims.UID, nil)
			if sErr != nil {
				writeErr(w, http.StatusInternalServerError, sErr.Error())
				return
			}
			memberUIDs := s.groupMemberUIDs(r.Context(), req.ChannelID)
			var nonAdminUIDs []string
			for _, muid := range memberUIDs {
				if u, uErr := s.store.GetUserByUID(r.Context(), muid); uErr == nil && u != nil && models.IsAdminRole(u.Role) {
					continue
				}
				_ = s.store.SetUserChannelClearWatermark(r.Context(), muid, key, now)
				nonAdminUIDs = append(nonAdminUIDs, muid)
			}
			if s.hub != nil && len(nonAdminUIDs) > 0 {
				evPayload, _ := json.Marshal(map[string]any{
					"channel_id":   req.ChannelID,
					"channel_type": req.ChannelType,
					"scope":        "all",
					"soft_clear":   true,
					"clear_all":    true,
					"message_ids":  delIDs,
					"operator_uid": claims.UID,
				})
				s.hub.PushToUIDs(nonAdminUIDs, wshub.Event{
					Type:        "history.cleared",
					ChannelID:   req.ChannelID,
					ChannelType: req.ChannelType,
					FromUID:     claims.UID,
					Payload:     evPayload,
					Timestamp:   now.UnixMilli(),
				})
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "soft_clear": softClear})
			return
		}
		var cErr error
		delIDs, cErr = s.store.ClearChannelHistoryBefore(r.Context(), key, req.ChannelType, nil)
		if cErr != nil {
			writeErr(w, http.StatusInternalServerError, cErr.Error())
			return
		}
		if s.hub != nil {
			evPayload, _ := json.Marshal(map[string]any{
				"channel_id":   req.ChannelID,
				"channel_type": req.ChannelType,
				"scope":        "all",
				"clear_all":    true,
				"message_ids":  delIDs,
				"operator_uid": claims.UID,
			})
			s.hub.PushToGroupOnline(req.ChannelID, "", wshub.Event{
				Type:        "history.cleared",
				ChannelID:   req.ChannelID,
				ChannelType: req.ChannelType,
				FromUID:     claims.UID,
				Payload:     evPayload,
				Timestamp:   now.UnixMilli(),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if err := s.store.ClearChannelHistory(r.Context(), key, req.ChannelType); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleClearAllChannelPins(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_pin_messages") {
		return
	}
	claims := getClaims(r.Context())
	chID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	if chID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id required")
		return
	}
	chTypeInt, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if chTypeInt == 0 {
		chTypeInt = models.ChannelTypePerson
	}
	chType := uint8(chTypeInt)
	if chType == models.ChannelTypeGroup {
		if !s.requireGroupPinRights(w, r, chID) {
			return
		}
	} else {
		if models.IsSystemUser(chID, "") && !models.IsAdminRole(claims.Role) {
			writeErr(w, http.StatusForbidden, "官方服务通知不支持取消置顶")
			return
		}
		if chID != claims.UID {
			if s.store.IsBlocked(r.Context(), chID, claims.UID) || s.store.IsBlocked(r.Context(), claims.UID, chID) {
				writeErr(w, http.StatusForbidden, "双方存在拉黑关系，无法取消置顶")
				return
			}
			if !s.canInteractWithUser(r.Context(), claims, chID) {
				writeErr(w, http.StatusForbidden, "无权操作该会话的置顶消息")
				return
			}
		}
	}
	key := auditChannelKey(claims.UID, chID, chType)
	var unpinnedIDs []string
	if existingPins, pErr := s.store.ListChannelPins(r.Context(), key, chType); pErr == nil {
		for _, pm := range existingPins {
			if pm.MessageID != "" {
				unpinnedIDs = append(unpinnedIDs, pm.MessageID)
			}
		}
	}
	if err := s.store.ClearAllChannelPins(r.Context(), key, chType); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.ClearPinnedMessage(r.Context(), key, chType)
	if s.hub != nil {
		payload, _ := json.Marshal(map[string]any{
			"action":       "unpin_all",
			"channel_id":   chID,
			"channel_type": chType,
			"message_ids":  unpinnedIDs,
			"actor_uid":    claims.UID,
		})
		ev := wshub.Event{
			Type:        "pin.updated",
			ChannelID:   key,
			ChannelType: chType,
			FromUID:     claims.UID,
			Payload:     payload,
			Timestamp:   time.Now().UnixMilli(),
		}
		var targets []string
		if chType == models.ChannelTypeGroup {
			targets = s.groupMemberUIDs(r.Context(), chID)
		} else {
			targets = []string{claims.UID}
			if chID != claims.UID {
				targets = append(targets, chID)
			}
		}
		s.hub.PushToUIDs(targets, ev)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Cloud Drafts ---

func (s *Server) handleListDrafts(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if !s.checkFeature(r.Context(), claims, "allow_cloud_drafts") {
		writeJSON(w, http.StatusOK, map[string]any{"drafts": []models.UserDraft{}})
		return
	}
	drafts, err := s.store.ListDrafts(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"drafts": drafts})
}

func (s *Server) handleSaveDraft(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_cloud_drafts") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		ChannelID    string `json:"channel_id"`
		ChannelType  uint8  `json:"channel_type"`
		Text         string `json:"text"`
		ReplyToMsgID string `json:"reply_to_msg_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.ChannelID == "" {
		writeErr(w, http.StatusBadRequest, "channel_id required")
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	d := models.UserDraft{
		UserUID:      claims.UID,
		ChannelID:    req.ChannelID,
		ChannelType:  req.ChannelType,
		Text:         req.Text,
		ReplyToMsgID: req.ReplyToMsgID,
	}
	if err := s.store.UpsertDraft(r.Context(), d); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Sync draft across user's own other devices via WS
	payload, _ := json.Marshal(d)
	s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
		Type:        "draft.updated",
		ChannelID:   req.ChannelID,
		ChannelType: req.ChannelType,
		TargetUID:   claims.UID,
		Payload:     payload,
		Timestamp:   time.Now().UnixMilli(),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "draft": d})
}

// --- User Blocklist ---

func (s *Server) handleListBlockedUsers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	users, err := s.store.ListBlockedUsers(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	viewer := s.viewerUser(r.Context(), claims)
	for i := range users {
		s.sanitizeUserForViewer(r.Context(), viewer, &users[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"blocked_users": users})
}

func (s *Server) handleBlockUser(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	targetUID := chi.URLParam(r, "targetUID")
	if targetUID == "" || targetUID == claims.UID {
		writeErr(w, http.StatusBadRequest, "invalid target user")
		return
	}
	if err := s.store.BlockUser(r.Context(), claims.UID, targetUID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastBlockChanged(claims.UID, targetUID, true)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "blocked": targetUID})
}

func (s *Server) handleUnblockUser(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	targetUID := chi.URLParam(r, "targetUID")
	if err := s.store.UnblockUser(r.Context(), claims.UID, targetUID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastBlockChanged(claims.UID, targetUID, false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unblocked": targetUID})
}

// --- Username Check & Update ---

func (s *Server) handleCheckUsername(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	me := s.viewerUser(r.Context(), claims)
	locked := me != nil && !models.IsAdminRole(me.Role) && me.UsernameLocked
	if locked {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"locked":    true,
			"reason":    "用户名仅支持设置一次，已锁定不可修改；如需变更请联系管理员",
		})
		return
	}
	username := models.NormalizeSearchQuery(r.URL.Query().Get("username"))
	if !models.IsValidUsername(username) {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"locked":    false,
			"reason":    "USERNAME_INVALID",
			"message":   "用户名需为 5-32 位字母开头，可含字母、数字或下划线",
		})
		return
	}
	if me != nil && strings.EqualFold(username, me.Username) {
		writeJSON(w, http.StatusOK, map[string]any{"available": true, "locked": false})
		return
	}
	ok, err := s.store.IsUsernameAvailable(r.Context(), username)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{"available": ok, "locked": false}
	if !ok {
		resp["reason"] = "USERNAME_OCCUPIED"
		resp["message"] = "该用户名已被占用"
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpdateUsername(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_change_username") {
		return
	}
	claims := getClaims(r.Context())
	me, err := s.store.GetUserByUID(r.Context(), claims.UID)
	if err != nil || me == nil {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	isAdmin := models.IsAdminRole(me.Role)
	if !isAdmin && me.UsernameLocked {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"code":  "USERNAME_CHANGE_LOCKED",
			"error": "用户名仅支持设置一次，已锁定不可修改；如需变更请联系管理员",
		})
		return
	}
	var req struct {
		Username string `json:"username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Username = models.NormalizeSearchQuery(req.Username)
	if !models.IsValidUsername(req.Username) {
		writeErr(w, http.StatusBadRequest, "用户名需为 5-32 位字母开头，可含字母、数字或下划线")
		return
	}
	u, err := s.store.UpdateUsernameWithLock(r.Context(), claims.UID, req.Username, !isAdmin)
	if err != nil {
		if errors.Is(err, store.ErrUsernameLocked) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"code":  "USERNAME_CHANGE_LOCKED",
				"error": "用户名仅支持设置一次，已锁定不可修改；如需变更请联系管理员",
			})
			return
		}
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, http.StatusConflict, "该用户名已被占用")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyAuthCacheInvalidateUser(u.UID)
	s.broadcastUserUpdated(r.Context(), u)
	if !isAdmin {
		s.notifyUsersConfigChanged([]string{u.UID})
		_, _ = s.SendServiceNotification(
			r.Context(),
			u.UID,
			"用户名已锁定",
			fmt.Sprintf("您已成功设置用户名 @%s。根据系统安全策略，用户名仅支持设置一次并已自动锁定；如需后续修改，请联系管理员解锁。", u.Username),
			false,
		)
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// --- Reschedule Message ---

func (s *Server) handleRescheduleMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_scheduled_messages") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	var req struct {
		SendAt               string         `json:"send_at"`
		Payload              map[string]any `json:"payload"`
		RepeatPeriodSec      *int           `json:"repeat_period_sec"`
		ScheduleRepeatPeriod *int           `json:"schedule_repeat_period"`
		Silent               *bool          `json:"silent"`
		IsSilent             *bool          `json:"is_silent"`
		SendWhenOnline       *bool          `json:"send_when_online"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Payload != nil {
		if !s.requireFeature(w, r, "allow_message_edit") {
			return
		}
	}
	sm, err := s.lookupScheduledForEdit(r.Context(), id, id)
	if err != nil || sm == nil {
		writeErr(w, http.StatusNotFound, "定时消息不存在")
		return
	}
	if sm.OwnerUID != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅可编辑自己的定时消息")
		return
	}
	if sm.Status != "pending" {
		writeErr(w, http.StatusBadRequest, "仅待发送的定时消息可修改")
		return
	}

	repeatPtr := req.RepeatPeriodSec
	if repeatPtr == nil {
		repeatPtr = req.ScheduleRepeatPeriod
	}
	silentPtr := req.Silent
	if silentPtr == nil {
		silentPtr = req.IsSilent
	}
	if repeatPtr != nil && *repeatPtr != 0 {
		if !s.requireFeature(w, r, "allow_repeat_scheduled") {
			return
		}
		if !models.IsAllowedRepeatPeriod(*repeatPtr) {
			writeErr(w, http.StatusBadRequest, "周期重复定时仅支持每天/每周/每两周/每月/每年（>=24小时）")
			return
		}
		if sm.RepeatPeriodSec == 0 {
			cnt, cErr := s.store.CountActiveRepeatingScheduledMessages(r.Context(), sm.OwnerUID)
			if cErr != nil {
				writeErr(w, http.StatusInternalServerError, cErr.Error())
				return
			}
			if cnt >= models.MaxActiveRepeatSchedulesPerUser {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("每人最多同时拥有 %d 个周期重复定时消息", models.MaxActiveRepeatSchedulesPerUser))
				return
			}
		}
	}

	var newSendAt *time.Time
	if strings.TrimSpace(req.SendAt) != "" {
		ts, pErr := time.Parse(time.RFC3339, strings.TrimSpace(req.SendAt))
		if pErr != nil {
			writeErr(w, http.StatusBadRequest, "invalid send_at")
			return
		}
		newSendAt = &ts
	}
	if req.Payload == nil && newSendAt == nil && repeatPtr == nil && silentPtr == nil {
		writeErr(w, http.StatusBadRequest, "invalid send_at")
		return
	}

	if req.Payload != nil {
		var existing map[string]any
		_ = json.Unmarshal([]byte(sm.PayloadJSON), &existing)
		if existing == nil {
			existing = map[string]any{"type": models.MsgTypeText}
		}
		normalizeMessageTextPayload(req.Payload)
		effMsgType := intFromAny(existing["type"])
		if effMsgType == 0 {
			effMsgType = models.MsgTypeText
		}
		isGIF := false
		hasBuiltinGIFRef := false
		fid, _ := req.Payload["file_id"].(string)
		rawURL, _ := req.Payload["url"].(string)
		if strings.TrimSpace(fid) != "" || strings.TrimSpace(rawURL) != "" {
			mt := intFromAny(req.Payload["type"])
			if mt == 0 {
				mt = intFromAny(req.Payload["msg_type"])
			}
			var hasSpoilerPtr *bool
			if hs, okHS := req.Payload["has_spoiler"].(bool); okHS {
				hasSpoilerPtr = &hs
			}
			patch := restEditMediaPatch{
				FileID:       fid,
				URL:          rawURL,
				MimeType:     firstStringField(req.Payload, "mime_type"),
				FileName:     firstStringField(req.Payload, "file_name"),
				SizeBytes:    int64(intFromAny(req.Payload["size_bytes"])),
				Width:        intFromAny(req.Payload["width"]),
				Height:       intFromAny(req.Payload["height"]),
				MsgType:      mt,
				Kind:         firstStringField(req.Payload, "kind"),
				IsGIF:        req.Payload["is_gif"] == true,
				IsAnimated:   req.Payload["is_animated"] == true,
				IsRound:      req.Payload["is_round"] == true || req.Payload["round_message"] == true,
				IsOriginal:   req.Payload["is_original"] == true,
				NoSound:      req.Payload["no_sound"] == true,
				ThumbURL:     firstStringField(req.Payload, "thumb_url"),
				PreviewURL:   firstStringField(req.Payload, "preview_url"),
				DisplayURL:   firstStringField(req.Payload, "display_url"),
				PosterURL:    firstStringField(req.Payload, "poster_url"),
				ThumbDataURI: firstStringField(req.Payload, "thumb_data_uri"),
				HasSpoiler:   hasSpoilerPtr,
			}
			var ok bool
			effMsgType, isGIF, hasBuiltinGIFRef, ok = s.validateAndApplyReplacementMediaWithGIFRef(w, r, claims, existing, patch)
			if !ok {
				return
			}
		} else {
			hasBuiltinGIFRef = hasPayloadBuiltinGIFRef(existing)
			existingMF, _ := s.resolvePayloadMapMediaFile(r.Context(), existing)
			isGIF = s.isAuthoritativeGIFMedia(
				r.Context(),
				effMsgType,
				existingMF,
				existing["is_gif"] == true || existing["is_animated"] == true,
				firstStringField(existing, "kind"),
				firstStringField(existing, "mime_type"),
				firstStringField(existing, "builtin_gif_id"),
				firstStringField(existing, "url"),
				firstStringField(existing, "media_url"),
				existing,
			)
		}
		if txt, hasTxt := req.Payload["text"].(string); hasTxt {
			existing["text"] = txt
		}
		if ents, hasEnts := req.Payload["entities"]; hasEnts {
			if entsSlice, okSlice := ents.([]any); okSlice && len(entsSlice) > 0 {
				existing["entities"] = entsSlice
			} else {
				delete(existing, "entities")
			}
		}
		if silentPtr != nil {
			if *silentPtr {
				existing["silent"] = true
				existing["is_silent"] = true
			} else {
				delete(existing, "silent")
				delete(existing, "is_silent")
			}
		}
		if code, errMsg := s.authorizePayloadMediaRefsForScheduled(r.Context(), claims, existing, sm.ID); code != 0 {
			writeErr(w, code, errMsg)
			return
		}
		if code, detail := ValidatePayloadAntiBomb(existing, effMsgType); code != "" {
			writeValidationErr(w, code, detail)
			return
		}
		if sm.ChannelType == models.ChannelTypeGroup {
			if g, gErr := s.store.GetGroup(r.Context(), sm.ChannelID); gErr == nil && g != nil {
				hasLink := existing["link_preview"] != nil || textOrEntitiesContainURL(firstStringField(existing, "text"), existing["entities"])
				if code, errMsg := s.checkGroupStructuredMediaAndLinksAllowed(r.Context(), claims, g, false, hasLink); code != 0 {
					writeErr(w, code, errMsg)
					return
				}
				if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, g, effMsgType, isGIF, false); code != 0 {
					writeErr(w, code, errMsg)
					return
				}
				reschedMF, _ := s.resolvePayloadMapMediaFile(r.Context(), existing)
				if code, errMsg := s.checkGroupPayloadMediaRestrictions(r.Context(), claims, g, existing, reschedMF, hasBuiltinGIFRef); code != 0 {
					writeErr(w, code, errMsg)
					return
				}
			}
		}
		newBytes, _ := json.Marshal(existing)
		updated, uErr := s.store.UpdateScheduledMessageOptions(r.Context(), sm.ID, sm.OwnerUID, string(newBytes), newSendAt, repeatPtr, silentPtr)
		if uErr != nil {
			if errors.Is(uErr, store.ErrNotFound) {
				writeErr(w, http.StatusBadRequest, "仅待发送的定时消息可修改")
				return
			}
			writeErr(w, http.StatusInternalServerError, uErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"scheduled": updated})
		return
	}

	newPayloadJSON := ""
	if silentPtr != nil {
		var existing map[string]any
		_ = json.Unmarshal([]byte(sm.PayloadJSON), &existing)
		if existing == nil {
			existing = map[string]any{"type": models.MsgTypeText}
		}
		if *silentPtr {
			existing["silent"] = true
			existing["is_silent"] = true
		} else {
			delete(existing, "silent")
			delete(existing, "is_silent")
		}
		if b, mErr := json.Marshal(existing); mErr == nil {
			newPayloadJSON = string(b)
		}
	}
	updated, err := s.store.UpdateScheduledMessageOptions(r.Context(), sm.ID, sm.OwnerUID, newPayloadJSON, newSendAt, repeatPtr, silentPtr)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusBadRequest, "仅待发送的定时消息可修改")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scheduled": updated})
}
