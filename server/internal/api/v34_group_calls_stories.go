package api

import (
	"context"
	"encoding/json"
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
	pr.Post("/api/v1/stories", s.handleCreateStory)
	pr.Delete("/api/v1/stories/{storyID}", s.handleDeleteStory)
	pr.Post("/api/v1/stories/{storyID}/view", s.handleViewStory)
	pr.Post("/api/v1/stories/{storyID}/react", s.handleReactStory)
	pr.Get("/api/v1/stories/{storyID}/viewers", s.handleListStoryViewers)

	// Multi-Person Group Voice/Video Calls (Built-in WebRTC Mesh + LiveKit SFU Ready)
	pr.Post("/api/v1/groups/{groupID}/call", s.handleStartGroupCall)
	pr.Get("/api/v1/groups/{groupID}/call", s.handleGetGroupActiveCall)
	pr.Get("/api/v1/calls/group/{callID}", s.handleGetGroupCallByID)
	pr.Post("/api/v1/calls/group/{callID}/join", s.handleJoinGroupCall)
	pr.Post("/api/v1/calls/group/{callID}/leave", s.handleLeaveGroupCall)
	pr.Patch("/api/v1/calls/group/{callID}/participants/{uid}", s.handleUpdateGroupCallParticipant)
	pr.Post("/api/v1/calls/group/{callID}/signal", s.handleGroupCallSignal)
	pr.Delete("/api/v1/calls/group/{callID}", s.handleDiscardGroupCall)
}

// ==================== 24h Dynamic Stories (Moments) ====================

func (s *Server) signStoryMedia(st *models.UserStory) {
	if s == nil || st == nil {
		return
	}
	st.MediaURL = s.SignMediaURLIfLocal(st.MediaURL)
	st.ThumbURL = s.SignMediaURLIfLocal(st.ThumbURL)
	st.AvatarURL = s.SignMediaURLIfLocal(st.AvatarURL)
}

func (s *Server) handleListStoriesFeed(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	stories, err := s.store.ListActiveStories(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range stories {
		s.signStoryMedia(&stories[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"stories": stories})
}

func (s *Server) handleListPeerStories(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	peerID := chi.URLParam(r, "peerID")
	stories, err := s.store.ListUserStories(r.Context(), peerID, claims.UID, peerID == claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range stories {
		s.signStoryMedia(&stories[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"stories": stories})
}

func (s *Server) handleListMyStoriesArchive(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	stories, err := s.store.ListUserStories(r.Context(), claims.UID, claims.UID, true)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range stories {
		s.signStoryMedia(&stories[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"stories": stories})
}

func (s *Server) broadcastStoryUpdate(ctx context.Context, ownerUID string, action string, story *models.UserStory) {
	if story != nil {
		cp := *story
		s.signStoryMedia(&cp)
		story = &cp
	}
	payload, _ := json.Marshal(map[string]any{
		"action":    action,
		"owner_uid": ownerUID,
		"story":     story,
	})
	ev := wshub.Event{Type: "story.updated", Payload: payload, Timestamp: time.Now().UnixMilli()}
	uids := append([]string{ownerUID}, s.userFriendUIDs(ctx, ownerUID)...)
	s.hub.PushToUIDs(uids, ev)
}

func (s *Server) handleCreateStory(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_stories") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		MediaURL  string `json:"media_url"`
		MediaType string `json:"media_type"` // photo | video
		ThumbURL  string `json:"thumb_url"`
		Caption   string `json:"caption"`
		Privacy   string `json:"privacy"` // everybody | contacts | close_friends
		TTLHours  int    `json:"ttl_hours"`
		IsPinned  bool   `json:"is_pinned"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || strings.TrimSpace(req.MediaURL) == "" {
		writeErr(w, http.StatusBadRequest, "media_url is required")
		return
	}
	mt := strings.ToLower(strings.TrimSpace(req.MediaType))
	if mt != "video" {
		mt = "photo"
	}
	ttl := req.TTLHours
	if ttl <= 0 || ttl > 168 {
		ttl = 24
	}
	privacy := strings.TrimSpace(req.Privacy)
	if privacy != "contacts" && privacy != "close_friends" {
		privacy = "everybody"
	}
	st := &models.UserStory{
		UserUID:   claims.UID,
		MediaURL:  strings.TrimSpace(req.MediaURL),
		MediaType: mt,
		ThumbURL:  strings.TrimSpace(req.ThumbURL),
		Caption:   strings.TrimSpace(req.Caption),
		Privacy:   privacy,
		IsPinned:  req.IsPinned,
		ExpiresAt: time.Now().UTC().Add(time.Duration(ttl) * time.Hour),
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
	s.signStoryMedia(st)
	s.broadcastStoryUpdate(r.Context(), claims.UID, "created", st)
	writeJSON(w, http.StatusCreated, map[string]any{"story": st})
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
	owner := claims.UID
	if models.IsAdminRole(claims.Role) {
		owner = ""
	}
	_ = s.store.DeleteStory(r.Context(), owner, storyID)
	s.broadcastStoryUpdate(r.Context(), st.UserUID, "deleted", st)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "story_id": storyID})
}

func (s *Server) handleViewStory(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	storyID := chi.URLParam(r, "storyID")
	if err := s.store.MarkStoryViewed(r.Context(), storyID, claims.UID); err != nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"viewed": true})
}

func (s *Server) handleReactStory(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	storyID := chi.URLParam(r, "storyID")
	var req struct {
		Reaction string `json:"reaction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.ReactStory(r.Context(), storyID, claims.UID, strings.TrimSpace(req.Reaction)); err != nil {
		writeErr(w, http.StatusNotFound, "动态不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reaction": strings.TrimSpace(req.Reaction)})
}

func (s *Server) handleListStoryViewers(w http.ResponseWriter, r *http.Request) {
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
	for i := range viewers {
		viewers[i].AvatarURL = s.SignMediaURLIfLocal(viewers[i].AvatarURL)
	}
	writeJSON(w, http.StatusOK, map[string]any{"viewers": viewers, "count": len(viewers)})
}

// ==================== Multi-Person Group Voice/Video Calls ====================

func (s *Server) broadcastGroupCallEvent(ctx context.Context, eventType string, gc *models.GroupCall) {
	payload, _ := json.Marshal(map[string]any{"call": gc})
	ev := wshub.Event{Type: eventType, Payload: payload, Timestamp: time.Now().UnixMilli()}
	if uids := s.groupMemberUIDs(ctx, gc.GroupID); len(uids) > 0 {
		s.hub.PushToUIDs(uids, ev)
	}
}

func (s *Server) handleStartGroupCall(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_group_call") {
		return
	}
	claims := getClaims(r.Context())
	gid := chi.URLParam(r, "groupID")
	if !s.isUserInGroup(r.Context(), gid, claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群成员可发起群通话")
		return
	}
	var req struct {
		Title   string `json:"title"`
		IsVideo bool   `json:"is_video"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		if g, err := s.store.GetGroup(r.Context(), gid); err == nil {
			title = g.Name + " 语音房"
		} else {
			title = "群组语音通话"
		}
	}
	gc, err := s.store.CreateOrGetGroupCall(r.Context(), gid, claims.UID, title, req.IsVideo)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastGroupCallEvent(r.Context(), "group_call.updated", gc)
	writeJSON(w, http.StatusOK, map[string]any{"call": gc, "mode": "webrtc_mesh", "max_mesh_peers": 8})
}

func (s *Server) handleGetGroupActiveCall(w http.ResponseWriter, r *http.Request) {
	gid := chi.URLParam(r, "groupID")
	if !s.requireGroupMember(w, r, gid) {
		return
	}
	gc, err := s.store.GetActiveGroupCallByGroup(r.Context(), gid)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"call": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"call": gc})
}

func (s *Server) handleGetGroupCallByID(w http.ResponseWriter, r *http.Request) {
	callID := chi.URLParam(r, "callID")
	gc, err := s.store.GetGroupCall(r.Context(), callID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "群通话房间不存在")
		return
	}
	if !s.requireGroupMember(w, r, gc.GroupID) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"call": gc})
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
	if !s.isUserInGroup(r.Context(), gc.GroupID, claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅群成员可加入群通话")
		return
	}
	var req struct {
		IsMuted   bool `json:"is_muted"`
		IsVideoOn bool `json:"is_video_on"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.IsVideoOn && !s.requireFeature(w, r, "allow_video_call") {
		return
	}
	updated, err := s.store.JoinGroupCall(r.Context(), callID, claims.UID, req.IsMuted, req.IsVideoOn)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.broadcastGroupCallEvent(r.Context(), "group_call.updated", updated)
	writeJSON(w, http.StatusOK, map[string]any{"call": updated})
}

func (s *Server) handleLeaveGroupCall(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	callID := chi.URLParam(r, "callID")
	updated, err := s.store.LeaveGroupCall(r.Context(), callID, claims.UID)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"left": true})
		return
	}
	evType := "group_call.updated"
	if !updated.IsActive {
		evType = "group_call.ended"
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
	if targetUID != claims.UID && !s.store.IsGroupAdminOrOwner(r.Context(), gc.GroupID, claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "无权控制其他成员麦位")
		return
	}
	var req struct {
		IsMuted      *bool `json:"is_muted"`
		IsHandRaised *bool `json:"is_hand_raised"`
		IsPresenting *bool `json:"is_presenting"`
		IsVideoOn    *bool `json:"is_video_on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.IsPresenting != nil && *req.IsPresenting && !s.requireFeature(w, r, "allow_screen_share") {
		return
	}
	if req.IsVideoOn != nil && *req.IsVideoOn && !s.requireFeature(w, r, "allow_video_call") {
		return
	}
	updated, err := s.store.UpdateGroupCallParticipant(r.Context(), callID, targetUID, req.IsMuted, req.IsHandRaised, req.IsPresenting, req.IsVideoOn)
	if err != nil {
		writeErr(w, http.StatusNotFound, "成员不在通话房间内")
		return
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
	var req struct {
		ToUID      string          `json:"to_uid"`
		SignalType string          `json:"signal_type"` // offer | answer | ice | speaking
		Payload    json.RawMessage `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ToUID) == "" {
		writeErr(w, http.StatusBadRequest, "to_uid and signal_type are required")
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
	if gc.CreatorUID != claims.UID && !s.store.IsGroupAdminOrOwner(r.Context(), gc.GroupID, claims.UID) && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅主持人或群管理员可结束群通话")
		return
	}
	_ = s.store.EndGroupCall(r.Context(), callID)
	gc.IsActive = false
	s.broadcastGroupCallEvent(r.Context(), "group_call.ended", gc)
	writeJSON(w, http.StatusOK, map[string]any{"ended": true})
}
