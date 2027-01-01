package mtproto

import (
	"context"
	"strings"
	"time"

	"github.com/gotd/td/tg"

	"fadianbao/server/internal/models"
)

const (
	mediaACLCacheTTL        = 30 * time.Second
	mediaACLCacheMax        = 8192
	videoAvatarMissCacheTTL = 60 * time.Second
	videoAvatarMissCacheMax = 4096
)

// canUserAccessMediaCached wraps store.CanUserAccessMediaFile with a bounded 30s TTL cache
// keyed by (uid, fileID), avoiding redundant multi-table SQL scans on every 512KB download chunk (SRV-08).
func (g *Gateway) canUserAccessMediaCached(ctx context.Context, uid, fileID string) bool {
	if g == nil || g.store == nil || uid == "" || fileID == "" {
		return false
	}
	cacheKey := uid + "|" + fileID
	now := time.Now()
	g.mediaACLMu.RLock()
	if g.mediaACLCache != nil {
		if entry, ok := g.mediaACLCache[cacheKey]; ok && now.Before(entry.expiresAt) {
			g.mediaACLMu.RUnlock()
			return entry.allowed
		}
	}
	g.mediaACLMu.RUnlock()

	allowed, err := g.store.CanUserAccessMediaFile(ctx, uid, fileID)
	if err != nil || !allowed {
		// Never cache negative (allowed == false) ACL results: otherwise a non-member
		// who probes before joining/being invited (or before media is attached to a
		// welcome message / poll option) hits a stale 30s 403 CHAT_FORBIDDEN denial.
		return false
	}

	g.mediaACLMu.Lock()
	if g.mediaACLCache == nil {
		g.mediaACLCache = make(map[string]cachedMediaACLEntry, 256)
	}
	if len(g.mediaACLCache) >= mediaACLCacheMax {
		for k, v := range g.mediaACLCache {
			if !now.Before(v.expiresAt) {
				delete(g.mediaACLCache, k)
			}
		}
		if len(g.mediaACLCache) >= mediaACLCacheMax {
			g.mediaACLCache = make(map[string]cachedMediaACLEntry, 256)
		}
	}
	g.mediaACLCache[cacheKey] = cachedMediaACLEntry{
		allowed:   true,
		expiresAt: now.Add(mediaACLCacheTTL),
	}
	g.mediaACLMu.Unlock()
	return true
}

// invalidateMediaACLCache clears cached media ACL entries (called on recall/delete/kick/ban).
func (g *Gateway) invalidateMediaACLCache() {
	if g == nil {
		return
	}
	g.mediaACLMu.Lock()
	if len(g.mediaACLCache) > 0 {
		clear(g.mediaACLCache)
	}
	g.mediaACLMu.Unlock()
}

// invalidateMediaACLForUser evicts cached media ACL entries for a specific user (called on kick/ban/leave/clear).
func (g *Gateway) invalidateMediaACLForUser(uid string) {
	if g == nil || uid == "" {
		return
	}
	prefix := uid + "|"
	g.mediaACLMu.Lock()
	for k := range g.mediaACLCache {
		if strings.HasPrefix(k, prefix) {
			delete(g.mediaACLCache, k)
		}
	}
	g.mediaACLMu.Unlock()
}

func (g *Gateway) isVideoAvatarMissCached(staticFileID string) bool {
	if g == nil || staticFileID == "" {
		return false
	}
	now := time.Now()
	g.videoAvatarMissMu.RLock()
	exp, ok := g.videoAvatarMissCache[staticFileID]
	g.videoAvatarMissMu.RUnlock()
	return ok && now.Before(exp)
}

func (g *Gateway) markVideoAvatarMiss(staticFileID string) {
	if g == nil || staticFileID == "" {
		return
	}
	now := time.Now()
	g.videoAvatarMissMu.Lock()
	if g.videoAvatarMissCache == nil {
		g.videoAvatarMissCache = make(map[string]time.Time, 128)
	}
	if len(g.videoAvatarMissCache) >= videoAvatarMissCacheMax {
		for k, exp := range g.videoAvatarMissCache {
			if !now.Before(exp) {
				delete(g.videoAvatarMissCache, k)
			}
		}
		if len(g.videoAvatarMissCache) >= videoAvatarMissCacheMax {
			g.videoAvatarMissCache = make(map[string]time.Time, 128)
		}
	}
	g.videoAvatarMissCache[staticFileID] = now.Add(videoAvatarMissCacheTTL)
	g.videoAvatarMissMu.Unlock()
}

// canInviteUserToGroup (SRV-11) enforces non-system target, active/non-frozen account,
// !IsBlocked(target, actor), and target's chatInvite privacy rule across all MTProto create/invite paths.
func (g *Gateway) canInviteUserToGroup(ctx context.Context, actor *models.User, targetUID string) (bool, string) {
	targetUID = strings.TrimSpace(targetUID)
	if targetUID == "" || g == nil || g.store == nil {
		return false, "USER_ID_INVALID"
	}
	if models.IsSystemUser(targetUID, "") {
		return false, "USER_ID_INVALID"
	}
	target, err := g.store.GetUserByUID(ctx, targetUID)
	if err != nil || target == nil {
		return false, "USER_ID_INVALID"
	}
	if models.IsSystemUser(target.UID, target.Role) {
		return false, "USER_ID_INVALID"
	}
	if target.Status != "" && target.Status != "active" {
		return false, "USER_ID_INVALID"
	}
	if target.IsFrozen() {
		return false, "USER_ID_INVALID"
	}
	isSysAdmin := actor != nil && models.IsAdminRole(actor.Role)
	actorUID := ""
	if actor != nil {
		actorUID = actor.UID
	}
	if actorUID != "" && actorUID != target.UID && !isSysAdmin {
		if g.store.IsBlocked(ctx, target.UID, actorUID) {
			return false, "USER_IS_BLOCKED"
		}
		var rulePtr *models.PrivacyRule
		if rules := g.getUserPrivacyCached(ctx, target.UID); rules != nil {
			if r, ok := rules[models.PrivacyKeyChatInvite]; ok {
				cp := r
				rulePtr = &cp
			}
		}
		isContact := g.store.HasContact(ctx, target.UID, actorUID)
		if !models.CanInviteUserToGroup(actor, target, isContact, rulePtr) {
			return false, "USER_PRIVACY_RESTRICTED"
		}
	}
	return true, ""
}

// canReadChannel (SRV-12) allows read-only channel RPCs (getHistory, getFullChannel, getMessages)
// for public channels (PublicUsername != "") when the viewer is not banned, while keeping write RPCs
// strictly gated on membership via canAccessChannel.
func (g *Gateway) canReadChannel(ctx context.Context, uid, channelKey string, channelType uint8) bool {
	if g.canAccessChannel(ctx, uid, channelKey, channelType) {
		return true
	}
	if channelType != models.ChannelTypeGroup || uid == "" || channelKey == "" || g.store == nil {
		return false
	}
	grp, err := g.store.GetGroup(ctx, channelKey)
	if err != nil || grp == nil {
		return false
	}
	if strings.TrimSpace(grp.PublicUsername) == "" {
		return false
	}
	if g.store.IsGroupBanned(ctx, channelKey, uid) {
		return false
	}
	return true
}

// auditMessageBatchCtx hoists per-channel and per-batch queries (settings, group, pins, DM protect_content,
// users, channels) outside the per-message loop in getHistory & fetchMessagesByInputIDs (SRV-14).
type auditMessageBatchCtx struct {
	hasSettings    bool
	settings       models.SystemSettings
	retainRecalled bool
	globalProtect  bool
	groups         map[string]*models.Group
	channels       map[string]*tg.Channel
	pinnedByChan   map[string]map[string]struct{}
	dmProtect      map[string]bool
	usersByUID     map[string]*models.User
	tgUsersByUID   map[string]*tg.User
}

func (g *Gateway) newAuditMessageBatchCtx(ctx context.Context, viewerUID string) *auditMessageBatchCtx {
	bc := &auditMessageBatchCtx{
		groups:       make(map[string]*models.Group, 4),
		channels:     make(map[string]*tg.Channel, 4),
		pinnedByChan: make(map[string]map[string]struct{}, 4),
		dmProtect:    make(map[string]bool, 4),
		usersByUID:   make(map[string]*models.User, 16),
		tgUsersByUID: make(map[string]*tg.User, 16),
	}
	if g != nil && g.store != nil {
		if st, err := g.store.GetSettings(ctx); err == nil {
			bc.hasSettings = true
			bc.settings = st
			bc.retainRecalled = g.shouldRetainRecalledForViewer(ctx, st, viewerUID)
		}
		bc.globalProtect = g.isGlobalProtectContentActiveForViewer(ctx, viewerUID)
	}
	return bc
}

func (g *Gateway) batchGetUser(ctx context.Context, bc *auditMessageBatchCtx, uid, viewerUID string) *tg.User {
	if uid == "" {
		return nil
	}
	if bc != nil {
		if tu, ok := bc.tgUsersByUID[uid]; ok {
			return tu
		}
	}
	var u *models.User
	if bc != nil {
		var ok bool
		u, ok = bc.usersByUID[uid]
		if !ok && g.store != nil {
			u, _ = g.store.GetUserByUID(ctx, uid)
			bc.usersByUID[uid] = u
		}
	} else if g.store != nil {
		u, _ = g.store.GetUserByUID(ctx, uid)
	}
	if u == nil {
		return nil
	}
	tu := g.mapUser(ctx, u, viewerUID, false)
	if bc != nil {
		bc.tgUsersByUID[uid] = tu
	}
	return tu
}

func (g *Gateway) batchGetGroupAndChannel(ctx context.Context, bc *auditMessageBatchCtx, gid, viewerUID string) (*models.Group, *tg.Channel) {
	if gid == "" {
		return nil, nil
	}
	if bc != nil {
		if grp, ok := bc.groups[gid]; ok {
			return grp, bc.channels[gid]
		}
	}
	var grp *models.Group
	if g.store != nil {
		grp, _ = g.store.GetGroup(ctx, gid)
	}
	var ch *tg.Channel
	if grp != nil {
		ch = g.mapChannel(ctx, grp, viewerUID)
	}
	if bc != nil {
		bc.groups[gid] = grp
		bc.channels[gid] = ch
	}
	return grp, ch
}

func (g *Gateway) batchIsMessagePinned(ctx context.Context, bc *auditMessageBatchCtx, channelID string, channelType uint8, msgID string) bool {
	if g.store == nil || channelID == "" || msgID == "" {
		return false
	}
	key := channelID
	if channelType == models.ChannelTypeGroup {
		key = "2:" + channelID
	} else {
		key = "1:" + channelID
	}
	if bc != nil {
		if set, ok := bc.pinnedByChan[key]; ok {
			_, pinned := set[msgID]
			return pinned
		}
	}
	pins, err := g.store.ListChannelPins(ctx, channelID, channelType)
	if err != nil {
		if bc != nil {
			bc.pinnedByChan[key] = map[string]struct{}{}
		}
		return false
	}
	set := make(map[string]struct{}, len(pins))
	for _, p := range pins {
		set[p.MessageID] = struct{}{}
	}
	if bc != nil {
		bc.pinnedByChan[key] = set
	}
	_, pinned := set[msgID]
	return pinned
}

func (g *Gateway) batchIsDMProtectContent(ctx context.Context, bc *auditMessageBatchCtx, viewerUID, otherUID string) bool {
	if viewerUID == "" || otherUID == "" || viewerUID == otherUID {
		return false
	}
	if bc != nil {
		if v, ok := bc.dmProtect[otherUID]; ok {
			return v
		}
	}
	prot := g.loadChannelPref(ctx, viewerUID, otherUID, models.ChannelTypePerson).ProtectContent ||
		g.loadChannelPref(ctx, otherUID, viewerUID, models.ChannelTypePerson).ProtectContent
	if bc != nil {
		bc.dmProtect[otherUID] = prot
	}
	return prot
}

// paginateStoriesByOffsetID paginates newest-first stories honoring Telegram's OffsetID and Limit parameters (SRV-05).
func (g *Gateway) paginateStoriesByOffsetID(stories []models.UserStory, offsetID, limit int) []models.UserStory {
	if len(stories) == 0 {
		return nil
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	startIdx := 0
	if offsetID > 0 {
		found := false
		for i, st := range stories {
			sid := g.idMap.MsgID(st.StoryID)
			if sid == offsetID {
				startIdx = i + 1
				found = true
				break
			}
			if sid < offsetID {
				startIdx = i
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	if startIdx >= len(stories) {
		return nil
	}
	endIdx := startIdx + limit
	if endIdx > len(stories) {
		endIdx = len(stories)
	}
	return stories[startIdx:endIdx]
}
