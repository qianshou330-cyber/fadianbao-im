package mtproto

import (
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/models"

	"github.com/google/uuid"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ==================== Sharded Bounded Rate Limiter (P1-D3 / P0-D3) ====================

const (
	mtRateShardCount = 32
)

type mtRateBucket struct {
	key        string
	timestamps []time.Time
	lastSeen   time.Time
	elem       *list.Element
}

type mtRateShard struct {
	mu      sync.Mutex
	buckets map[string]*mtRateBucket
	lru     *list.List
}

// shardedRateLimiter tracks sliding-window event counts per key across 32 lock shards
// with a hard LRU entry cap so distributed botnets cannot cause OOM or global mutex contention.
type shardedRateLimiter struct {
	maxPerShard int
	shards      [mtRateShardCount]mtRateShard
}

func newShardedRateLimiter(maxTotal int) *shardedRateLimiter {
	if maxTotal < mtRateShardCount {
		maxTotal = mtRateShardCount
	}
	r := &shardedRateLimiter{
		maxPerShard: (maxTotal + mtRateShardCount - 1) / mtRateShardCount,
	}
	for i := range r.shards {
		r.shards[i].buckets = make(map[string]*mtRateBucket, 32)
		r.shards[i].lru = list.New()
	}
	return r
}

func (r *shardedRateLimiter) shardFor(key string) *mtRateShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &r.shards[h.Sum32()%mtRateShardCount]
}

// Allow checks whether key has fewer than maxHits within window and, if allowed, records now.
func (r *shardedRateLimiter) Allow(key string, window time.Duration, maxHits int) bool {
	if r == nil || key == "" || maxHits <= 0 {
		return true
	}
	now := time.Now()
	cutoff := now.Add(-window)
	sh := r.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	b, ok := sh.buckets[key]
	if !ok {
		for len(sh.buckets) >= r.maxPerShard {
			oldest := sh.lru.Back()
			if oldest == nil {
				break
			}
			ev := oldest.Value.(*mtRateBucket)
			sh.lru.Remove(oldest)
			delete(sh.buckets, ev.key)
		}
		b = &mtRateBucket{
			key:        key,
			timestamps: []time.Time{now},
			lastSeen:   now,
		}
		b.elem = sh.lru.PushFront(b)
		sh.buckets[key] = b
		return true
	}

	kept := pruneTimestamps(b.timestamps, cutoff)
	b.lastSeen = now
	if b.elem != nil {
		sh.lru.MoveToFront(b.elem)
	}
	if len(kept) >= maxHits {
		b.timestamps = kept
		return false
	}
	b.timestamps = append(kept, now)
	return true
}

// Count returns current hits within window without recording a new hit.
func (r *shardedRateLimiter) Count(key string, window time.Duration) int {
	if r == nil || key == "" {
		return 0
	}
	cutoff := time.Now().Add(-window)
	sh := r.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	b, ok := sh.buckets[key]
	if !ok {
		return 0
	}
	b.timestamps = pruneTimestamps(b.timestamps, cutoff)
	if len(b.timestamps) == 0 {
		if b.elem != nil {
			sh.lru.Remove(b.elem)
		}
		delete(sh.buckets, key)
		return 0
	}
	return len(b.timestamps)
}

// Record adds a hit for key regardless of count (e.g., recording auth failure).
func (r *shardedRateLimiter) Record(key string, window time.Duration) {
	if r == nil || key == "" {
		return
	}
	now := time.Now()
	cutoff := now.Add(-window)
	sh := r.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	b, ok := sh.buckets[key]
	if !ok {
		for len(sh.buckets) >= r.maxPerShard {
			oldest := sh.lru.Back()
			if oldest == nil {
				break
			}
			ev := oldest.Value.(*mtRateBucket)
			sh.lru.Remove(oldest)
			delete(sh.buckets, ev.key)
		}
		b = &mtRateBucket{
			key:        key,
			timestamps: []time.Time{now},
			lastSeen:   now,
		}
		b.elem = sh.lru.PushFront(b)
		sh.buckets[key] = b
		return
	}
	b.timestamps = append(pruneTimestamps(b.timestamps, cutoff), now)
	b.lastSeen = now
	if b.elem != nil {
		sh.lru.MoveToFront(b.elem)
	}
}

// ==================== Unknown AuthKey Negative Cache (P0-D3: 20k / 30s TTL) ====================

type unknownAuthKeyEntry struct {
	keyID     int64
	expiresAt time.Time
	elem      *list.Element
}

type unknownAuthKeyNegCache struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	entries map[int64]*unknownAuthKeyEntry
	lru     *list.List
}

func newUnknownAuthKeyNegCache(maxSize int, ttl time.Duration) *unknownAuthKeyNegCache {
	return &unknownAuthKeyNegCache{
		maxSize: maxSize,
		ttl:     ttl,
		entries: make(map[int64]*unknownAuthKeyEntry, 256),
		lru:     list.New(),
	}
}

func (c *unknownAuthKeyNegCache) Has(keyID int64) bool {
	if c == nil || keyID == 0 {
		return false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[keyID]
	if !ok {
		return false
	}
	if now.After(e.expiresAt) {
		if e.elem != nil {
			c.lru.Remove(e.elem)
		}
		delete(c.entries, keyID)
		return false
	}
	if e.elem != nil {
		c.lru.MoveToFront(e.elem)
	}
	return true
}

func (c *unknownAuthKeyNegCache) Put(keyID int64) {
	if c == nil || keyID == 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[keyID]; ok {
		e.expiresAt = now.Add(c.ttl)
		if e.elem != nil {
			c.lru.MoveToFront(e.elem)
		}
		return
	}
	for len(c.entries) >= c.maxSize {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		ev := oldest.Value.(*unknownAuthKeyEntry)
		c.lru.Remove(oldest)
		delete(c.entries, ev.keyID)
	}
	e := &unknownAuthKeyEntry{
		keyID:     keyID,
		expiresAt: now.Add(c.ttl),
	}
	e.elem = c.lru.PushFront(e)
	c.entries[keyID] = e
}

func (c *unknownAuthKeyNegCache) Delete(keyID int64) {
	if c == nil || keyID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[keyID]; ok {
		if e.elem != nil {
			c.lru.Remove(e.elem)
		}
		delete(c.entries, keyID)
	}
}

// ==================== Unbound AuthKey Bounded LRU/TTL Cache (P0-D6: 20k / 10m TTL) ====================

type unboundAuthKeyNode struct {
	keyID     int64
	entry     *authKeyEntry
	expiresAt time.Time
	elem      *list.Element
}

type unboundAuthKeyCache struct {
	maxSize int
	ttl     time.Duration
	entries map[int64]*unboundAuthKeyNode
	lru     *list.List
}

func newUnboundAuthKeyCache(maxSize int, ttl time.Duration) *unboundAuthKeyCache {
	return &unboundAuthKeyCache{
		maxSize: maxSize,
		ttl:     ttl,
		entries: make(map[int64]*unboundAuthKeyNode, 256),
		lru:     list.New(),
	}
}

// All methods below must be called while holding g.mu (write lock for Put/Delete/Pop/Get-evict, or RLock/Lock).

func (c *unboundAuthKeyCache) PutLocked(entry *authKeyEntry) {
	if c == nil || entry == nil || entry.KeyID64 == 0 {
		return
	}
	now := time.Now()
	if node, ok := c.entries[entry.KeyID64]; ok {
		node.entry = entry
		node.expiresAt = now.Add(c.ttl)
		if node.elem != nil {
			c.lru.MoveToFront(node.elem)
		}
		return
	}
	// Evict expired tail nodes first
	for back := c.lru.Back(); back != nil; {
		prev := back.Prev()
		nd := back.Value.(*unboundAuthKeyNode)
		if now.After(nd.expiresAt) || len(c.entries) >= c.maxSize {
			c.lru.Remove(back)
			delete(c.entries, nd.keyID)
			back = prev
			if len(c.entries) < c.maxSize && !now.After(nd.expiresAt) {
				break
			}
		} else {
			break
		}
	}
	for len(c.entries) >= c.maxSize {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		nd := oldest.Value.(*unboundAuthKeyNode)
		c.lru.Remove(oldest)
		delete(c.entries, nd.keyID)
	}
	node := &unboundAuthKeyNode{
		keyID:     entry.KeyID64,
		entry:     entry,
		expiresAt: now.Add(c.ttl),
	}
	node.elem = c.lru.PushFront(node)
	c.entries[entry.KeyID64] = node
}

func (c *unboundAuthKeyCache) GetReadLocked(keyID int64) (*authKeyEntry, bool) {
	if c == nil || keyID == 0 {
		return nil, false
	}
	node, ok := c.entries[keyID]
	if !ok || node == nil || node.entry == nil {
		return nil, false
	}
	if time.Now().After(node.expiresAt) {
		return nil, false
	}
	return node.entry, true
}

func (c *unboundAuthKeyCache) TouchLocked(keyID int64) bool {
	if c == nil || keyID == 0 {
		return false
	}
	node, ok := c.entries[keyID]
	if !ok || node == nil || node.entry == nil {
		return false
	}
	now := time.Now()
	if now.After(node.expiresAt) {
		if node.elem != nil {
			c.lru.Remove(node.elem)
		}
		delete(c.entries, keyID)
		return false
	}
	node.expiresAt = now.Add(c.ttl)
	if node.elem != nil {
		c.lru.MoveToFront(node.elem)
	}
	return true
}

func (c *unboundAuthKeyCache) PopLocked(keyID int64) (*authKeyEntry, bool) {
	if c == nil || keyID == 0 {
		return nil, false
	}
	node, ok := c.entries[keyID]
	if !ok || node == nil {
		return nil, false
	}
	if node.elem != nil {
		c.lru.Remove(node.elem)
	}
	delete(c.entries, keyID)
	return node.entry, node.entry != nil
}

func (c *unboundAuthKeyCache) DeleteLocked(keyID int64) {
	if c == nil || keyID == 0 {
		return
	}
	if node, ok := c.entries[keyID]; ok {
		if node.elem != nil {
			c.lru.Remove(node.elem)
		}
		delete(c.entries, keyID)
	}
}

func (c *unboundAuthKeyCache) LenLocked() int {
	if c == nil {
		return 0
	}
	return len(c.entries)
}

// ==================== Per-User DM Push Serialization (64 Shards) ====================

const userPushShardCount = 64

func (g *Gateway) lockUserPush(uid string) func() {
	if uid == "" {
		return func() {}
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	mu := &g.userPushMu[h.Sum32()%userPushShardCount]
	mu.Lock()
	return mu.Unlock
}

func (g *Gateway) lockChannelPush(channelKey string) func() {
	if channelKey == "" {
		return func() {}
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(channelKey))
	mu := &g.channelPushMu[h.Sum32()%userPushShardCount]
	mu.Lock()
	return mu.Unlock
}

// ==================== Exported Privacy Cache Invalidation ====================

// InvalidatePrivacyCache immediately evicts uid's cached privacy rules (invoked by REST API on rule updates).
func (g *Gateway) InvalidatePrivacyCache(uid string) {
	if g == nil || uid == "" {
		return
	}
	g.invalidateUserPrivacyCache(uid)
}

// ==================== MsgTypeService Mapping (without changing mapAuditMessage signature) ====================

func (g *Gateway) mapAuditMessageClass(ctx context.Context, audit *models.AuditMessage, viewerUID string) (tg.MessageClass, []tg.UserClass, []tg.ChatClass) {
	return g.mapAuditMessageClassWithBatch(ctx, audit, viewerUID, nil)
}

func (g *Gateway) mapAuditMessageClassWithBatch(ctx context.Context, audit *models.AuditMessage, viewerUID string, bc *auditMessageBatchCtx) (tg.MessageClass, []tg.UserClass, []tg.ChatClass) {
	if audit != nil && audit.MsgType == models.MsgTypeService {
		return g.mapServiceAuditMessage(ctx, audit, viewerUID)
	}
	return g.mapAuditMessageWithBatch(ctx, audit, viewerUID, bc)
}

func (g *Gateway) mapServiceAuditMessage(ctx context.Context, audit *models.AuditMessage, viewerUID string) (*tg.MessageService, []tg.UserClass, []tg.ChatClass) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(audit.PayloadJSON), &payload); err != nil || payload == nil {
		payload = map[string]any{}
	}
	var users []tg.UserClass
	var chats []tg.ChatClass
	msgID := audit.TGMsgID
	if msgID <= 0 {
		msgID = g.idMap.MsgID(audit.MessageID)
	}
	var peerID tg.PeerClass
	var grpObj *models.Group
	if audit.ChannelType == models.ChannelTypeGroup {
		chID := g.idMap.GroupID(ctx, g.store, audit.ChannelID)
		peerID = &tg.PeerChannel{ChannelID: chID}
		if grp, err := g.store.GetGroup(ctx, audit.ChannelID); err == nil && grp != nil {
			grpObj = grp
			chats = append(chats, g.mapChannel(ctx, grp, viewerUID))
		}
	} else {
		otherUID := peerUIDFromAuditKey(viewerUID, audit.ChannelID)
		if otherUID == "" {
			otherUID = audit.FromUID
		}
		peerID = &tg.PeerUser{UserID: g.idMap.UserID(ctx, g.store, otherUID)}
		if otherUID != "" && otherUID != audit.FromUID {
			if u, err := g.store.GetUserByUID(ctx, otherUID); err == nil && u != nil {
				users = append(users, g.mapUser(ctx, u, viewerUID, u.UID == viewerUID))
			}
		}
	}

	isBroadcast := grpObj != nil && grpObj.Kind == models.GroupKindChannel
	var fromID int64
	if !isBroadcast {
		fromID = g.idMap.UserID(ctx, g.store, audit.FromUID)
		if audit.FromUID != "" {
			if u, err := g.store.GetUserByUID(ctx, audit.FromUID); err == nil && u != nil {
				users = append(users, g.mapUser(ctx, u, viewerUID, u.UID == viewerUID))
			}
		}
	}

	actionName, _ := payload["service_action"].(string)
	var action tg.MessageActionClass
	switch strings.TrimSpace(actionName) {
	case "channel_create":
		title, _ := payload["title"].(string)
		if strings.TrimSpace(title) == "" {
			if grpObj != nil {
				title = grpObj.Name
			} else if audit.ChannelType == models.ChannelTypeGroup {
				if grp, err := g.store.GetGroup(ctx, audit.ChannelID); err == nil && grp != nil {
					title = grp.Name
				}
			}
		}
		action = &tg.MessageActionChannelCreate{Title: title}
	case "chat_add_user":
		var addedIDs []int64
		if rawList, ok := payload["added_uids"].([]any); ok {
			for _, item := range rawList {
				if uid, ok := item.(string); ok && uid != "" {
					tgUID := g.idMap.UserID(ctx, g.store, uid)
					addedIDs = append(addedIDs, tgUID)
					if u, err := g.store.GetUserByUID(ctx, uid); err == nil && u != nil {
						users = append(users, g.mapUser(ctx, u, viewerUID, u.UID == viewerUID))
					}
				}
			}
		}
		action = &tg.MessageActionChatAddUser{Users: addedIDs}
	case "screenshot_taken":
		action = &tg.MessageActionScreenshotTaken{}
	case "set_chat_ttl":
		period := int(asFloat(payload["period"]))
		if period < 0 {
			period = 0
		}
		action = &tg.MessageActionSetMessagesTTL{Period: period}
	case "set_chat_theme":
		emo, _ := payload["theme_emoticon"].(string)
		action = &tg.MessageActionSetChatTheme{
			Theme: &tg.ChatTheme{Emoticon: strings.TrimSpace(emo)},
		}
	case "change_creator":
		newCreatorUID, _ := payload["new_creator_uid"].(string)
		newCreatorTGID := g.idMap.UserID(ctx, g.store, newCreatorUID)
		if newCreatorUID != "" {
			if u, err := g.store.GetUserByUID(ctx, newCreatorUID); err == nil && u != nil {
				users = append(users, g.mapUser(ctx, u, viewerUID, u.UID == viewerUID))
			}
		}
		action = &tg.MessageActionChangeCreator{NewCreatorID: newCreatorTGID}
	case "new_creator_pending":
		newCreatorUID, _ := payload["new_creator_uid"].(string)
		newCreatorTGID := g.idMap.UserID(ctx, g.store, newCreatorUID)
		if newCreatorUID != "" {
			if u, err := g.store.GetUserByUID(ctx, newCreatorUID); err == nil && u != nil {
				users = append(users, g.mapUser(ctx, u, viewerUID, u.UID == viewerUID))
			}
		}
		action = &tg.MessageActionNewCreatorPending{NewCreatorID: newCreatorTGID}
	case "suggest_birthday":
		bday := tg.Birthday{}
		if bm, ok := payload["birthday"].(map[string]any); ok {
			bday.Day = int(asFloat(bm["day"]))
			bday.Month = int(asFloat(bm["month"]))
			if y := int(asFloat(bm["year"])); y > 0 {
				bday.SetYear(y)
			}
		}
		action = &tg.MessageActionSuggestBirthday{Birthday: bday}
	case "topic_create":
		title, _ := payload["title"].(string)
		iconColor := int(asFloat(payload["icon_color"]))
		if iconColor == 0 {
			iconColor = 0x6FB9F0
		}
		act := &tg.MessageActionTopicCreate{
			Title:     title,
			IconColor: iconColor,
		}
		if eid := int64(asFloat(payload["icon_emoji_id"])); eid > 0 {
			act.SetIconEmojiID(eid)
		}
		action = act
	case "chat_edit_photo":
		var photo tg.PhotoClass = &tg.PhotoEmpty{ID: 0}
		avatarURLStr, _ := payload["avatar_url"].(string)
		videoFID, _ := payload["video_file_id"].(string)
		videoFID = strings.TrimSpace(videoFID)
		fid := firstNonEmptyString(payload["file_id"], extractMediaFileIDFromURL(avatarURLStr), videoFID)
		if fid != "" {
			w, h := int(asFloat(payload["width"])), int(asFloat(payload["height"]))
			if w <= 0 || h <= 0 {
				w, h = g.getMediaDims(fid)
			}
			ph := g.buildAvatarPhotoForDC(g.idMap.FileID(fid), audit.CreatedAt, w, h, int(asFloat(payload["size_bytes"])), g.dcFromCtx(ctx))
			if videoFID == "" {
				if mf, err := g.getMediaFileCached(ctx, fid); err == nil && mf != nil && strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") {
					videoFID = mf.FileID
				}
			}
			emojiMarkup, _ := payload["video_emoji_markup"].(string)
			if vs := g.buildAvatarVideoSizes(ctx, videoFID, asFloat(payload["video_start_ts"]), emojiMarkup); len(vs) > 0 {
				ph.SetVideoSizes(vs)
			}
			photo = ph
		}
		action = &tg.MessageActionChatEditPhoto{Photo: photo}
	case "chat_delete_photo":
		action = &tg.MessageActionChatDeletePhoto{}
	default:
		text := firstNonEmptyString(payload["text"], payload["title"])
		if text == "" {
			text = "群组已创建"
		}
		action = &tg.MessageActionCustomAction{Message: text}
	}

	svc := &tg.MessageService{
		ID:     msgID,
		Out:    viewerUID != "" && audit.FromUID == viewerUID,
		Post:   isBroadcast,
		PeerID: peerID,
		Date:   int(audit.CreatedAt.Unix()),
		Action: action,
	}
	if !isBroadcast && fromID > 0 {
		svc.SetFromID(&tg.PeerUser{UserID: fromID})
	}
	if replyTGID := int(asFloat(payload["reply_to_msg_id"])); replyTGID > 0 {
		rh := &tg.MessageReplyHeader{}
		rh.SetReplyToMsgID(replyTGID)
		svc.SetReplyTo(rh)
	}
	return svc, users, chats
}

func (g *Gateway) ensureMessageClassPeersPopulated(ctx context.Context, viewerUID string, mc tg.MessageClass, userMap map[int64]*tg.User, chatMap map[int64]*tg.Channel) {
	switch m := mc.(type) {
	case *tg.Message:
		g.ensureMessagePeersPopulated(ctx, viewerUID, m, userMap, chatMap)
	case *tg.MessageService:
		if m == nil {
			return
		}
		addPeer := func(p tg.PeerClass) {
			switch v := p.(type) {
			case *tg.PeerUser:
				if v.UserID > 0 {
					if _, ok := userMap[v.UserID]; !ok {
						if uid := g.idMap.ResolveUserUID(ctx, g.store, v.UserID); uid != "" {
							if u, err := g.store.GetUserByUID(ctx, uid); err == nil && u != nil {
								userMap[v.UserID] = g.mapUser(ctx, u, viewerUID, u.UID == viewerUID)
							}
						}
					}
				}
			case *tg.PeerChannel:
				if v.ChannelID > 0 {
					if _, ok := chatMap[v.ChannelID]; !ok {
						if gid := g.idMap.ResolveGroupID(ctx, g.store, v.ChannelID); gid != "" {
							if grp, err := g.store.GetGroup(ctx, gid); err == nil && grp != nil {
								chatMap[v.ChannelID] = g.mapChannel(ctx, grp, viewerUID)
							}
						}
					}
				}
			}
		}
		addPeer(m.PeerID)
		if m.FromID != nil {
			addPeer(m.FromID)
		}
	}
}

func msgClassIDAndDate(mc tg.MessageClass) (int, int) {
	switch m := mc.(type) {
	case *tg.Message:
		if m != nil {
			return m.ID, m.Date
		}
	case *tg.MessageService:
		if m != nil {
			return m.ID, m.Date
		}
	}
	return 0, 0
}

// ==================== Group Creation Idempotency & Service Message Finalization ====================

const groupCreateDedupWindow = 10 * time.Second

type groupCreateDedupEntry struct {
	GroupID    string
	SvcMsgID   string
	TGMsgID    int
	ChannelPts int
	CreatedAt  time.Time
}

func groupCreateDedupKey(ownerUID, kind, title string, memberUIDs []string) string {
	sorted := append([]string(nil), memberUIDs...)
	sort.Strings(sorted)
	return ownerUID + "|" + kind + "|" + strings.TrimSpace(title) + "|" + strings.Join(sorted, ",")
}

// finalizeGroupCreation creates a group/channel/forum with:
//   - 10-second idempotency dedup window (prevents triple-click duplicate blank groups on iOS/Android)
//   - Persistent initial MsgTypeService ("channel_create") audit message + tg_msg_id + channelPts (+1)
//   - Live hub registration (UpsertChannel + JoinGroupOnline)
//   - Real-time MTProto fanout (UpdateChannel + UpdateNewChannelMessage) to invited members & creator's other devices
//     rendering mapChannel per-viewer so invited members get Creator=false and non-nil DefaultBannedRights.
func (g *Gateway) finalizeGroupCreation(
	ctx context.Context,
	originSK sessionKey,
	me *models.User,
	kind, title, about string,
	memberUIDs []string,
) (*models.Group, tg.MessageClass, int, []tg.UserClass, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, nil, 0, nil, tgerr.New(400, "CHAT_TITLE_EMPTY")
	}
	if kind != models.GroupKindChannel && kind != models.GroupKindForum {
		kind = models.GroupKindGroup
	}
	// Ensure creator is first, deduplicate members, and enforce invite ACL (SRV-11)
	seen := map[string]struct{}{me.UID: {}}
	cleanMembers := []string{me.UID}
	for _, uid := range memberUIDs {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		if ok, _ := g.canInviteUserToGroup(ctx, me, uid); !ok {
			continue
		}
		seen[uid] = struct{}{}
		cleanMembers = append(cleanMembers, uid)
	}

	dedupKey := groupCreateDedupKey(me.UID, kind, title, cleanMembers)
	now := time.Now()

	// Check 10-second idempotency window
	g.groupCreateDedupMu.Lock()
	if g.groupCreateDedup != nil {
		if prev, ok := g.groupCreateDedup[dedupKey]; ok && now.Sub(prev.CreatedAt) <= groupCreateDedupWindow {
			g.groupCreateDedupMu.Unlock()
			if grp, err := g.store.GetGroup(ctx, prev.GroupID); err == nil && grp != nil {
				var svcMsg tg.MessageClass
				if audit, aErr := g.store.GetAuditMessage(ctx, prev.SvcMsgID); aErr == nil && audit != nil {
					svcMsg, _, _ = g.mapAuditMessageClass(ctx, audit, me.UID)
				}
				isBroadcast := grp.Kind == models.GroupKindChannel
				if svcMsg == nil {
					ch := g.mapChannel(ctx, grp, me.UID)
					ms := &tg.MessageService{
						ID:     prev.TGMsgID,
						Out:    true,
						Post:   isBroadcast,
						PeerID: &tg.PeerChannel{ChannelID: ch.ID},
						Date:   int(grp.CreatedAt.Unix()),
						Action: &tg.MessageActionChannelCreate{Title: grp.Name},
					}
					if !isBroadcast {
						meTG := g.mapUser(ctx, me, me.UID, true)
						ms.SetFromID(&tg.PeerUser{UserID: meTG.ID})
					}
					svcMsg = ms
				}
				var respUsers []tg.UserClass
				if !isBroadcast {
					respUsers = g.mapUsersListForViewer(ctx, cleanMembers, me.UID)
				}
				return grp, svcMsg, prev.ChannelPts, respUsers, nil
			}
			g.groupCreateDedupMu.Lock()
		}
	}
	g.groupCreateDedupMu.Unlock()

	grp := &models.Group{
		GroupID:     "g_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10],
		Name:        title,
		Description: strings.TrimSpace(about),
		Kind:        kind,
		OwnerUID:    me.UID,
		MemberUIDs:  cleanMembers,
		MemberCount: len(cleanMembers),
		CreatedAt:   now,
	}
	if err := g.store.CreateGroup(ctx, grp); err != nil {
		return nil, nil, 0, nil, tgerr.New(500, "GROUP_CREATE_FAILED")
	}
	if len(cleanMembers) > 1 {
		_ = g.store.AddGroupMembers(ctx, grp.GroupID, cleanMembers[1:])
	}
	if kind == models.GroupKindForum {
		_ = g.store.CreateForumTopic(ctx, &models.ForumTopic{
			TopicID:    "t_general_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:6],
			GroupID:    grp.GroupID,
			Title:      "综合讨论",
			IconEmoji:  "💬",
			IconColor:  "#40A7E3",
			CreatorUID: me.UID,
			IsPinned:   true,
		})
	}

	svcMsgID := uuid.NewString()
	tgMsgID := g.idMap.MsgID(svcMsgID)
	svcText := fmt.Sprintf("创建了群聊「%s」", grp.Name)
	if kind == models.GroupKindChannel {
		svcText = fmt.Sprintf("创建了频道「%s」", grp.Name)
	}
	payloadMap := map[string]any{
		"type":           models.MsgTypeService,
		"message_id":     svcMsgID,
		"tg_msg_id":      tgMsgID,
		"from_uid":       me.UID,
		"from_name":      me.Nickname,
		"from_username":  me.Username,
		"service_action": "channel_create",
		"title":          grp.Name,
		"member_uids":    cleanMembers,
		"text":           svcText,
		"sent_at":        now.UTC().Format(time.RFC3339),
	}
	payloadBytes, _ := json.Marshal(payloadMap)
	audit := &models.AuditMessage{
		MessageID:   svcMsgID,
		ChannelID:   grp.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     me.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(payloadBytes),
		TGMsgID:     tgMsgID,
		CreatedAt:   now,
	}
	_ = g.store.SaveAuditMessage(ctx, audit)
	chPts := g.logChannelPtsMessage(ctx, grp.GroupID, "new_message", audit)
	g.markOriginSession(svcMsgID, originSK, chPts)

	// Record in 10-second dedup cache
	g.groupCreateDedupMu.Lock()
	if g.groupCreateDedup == nil {
		g.groupCreateDedup = make(map[string]groupCreateDedupEntry)
	}
	if len(g.groupCreateDedup) > 4096 {
		cutoff := now.Add(-groupCreateDedupWindow)
		for k, v := range g.groupCreateDedup {
			if v.CreatedAt.Before(cutoff) {
				delete(g.groupCreateDedup, k)
			}
		}
	}
	g.groupCreateDedup[dedupKey] = groupCreateDedupEntry{
		GroupID:    grp.GroupID,
		SvcMsgID:   svcMsgID,
		TGMsgID:    tgMsgID,
		ChannelPts: chPts,
		CreatedAt:  now,
	}
	g.groupCreateDedupMu.Unlock()

	// Register group routing in live hub
	if g.hub != nil {
		_ = g.hub.UpsertChannel(ctx, grp.GroupID, models.ChannelTypeGroup, cleanMembers)
		for _, uid := range cleanMembers {
			g.hub.JoinGroupOnline(uid, grp.GroupID)
		}
	}

	isBroadcast := grp.Kind == models.GroupKindChannel
	// Real-time MTProto fanout to invited friends and creator's other devices (rendered per viewerUID!)
	g.pushUpdatesToUsers(cleanMembers, originSK, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		ch := g.mapChannel(sessCtx, grp, viewerUID)
		svcMsg, svcUsers, _ := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{ch.ID: ch}
		collectUsersAndChats(userMap, chatMap, svcUsers, nil)
		if !isBroadcast {
			for _, uObj := range g.mapUsersListForViewer(sessCtx, cleanMembers, viewerUID) {
				if u, ok := uObj.(*tg.User); ok && u != nil {
					userMap[u.ID] = u
				}
			}
		}
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateChannel{ChannelID: ch.ID},
				&tg.UpdateNewChannelMessage{
					Message:  svcMsg,
					Pts:      chPts,
					PtsCount: 1,
				},
			},
			Chats: mapValuesChats(chatMap),
			Users: mapValuesUsers(userMap),
			Date:  int(now.Unix()),
			Seq:   0,
		}
	})

	creatorSvcMsg, _, _ := g.mapAuditMessageClass(ctx, audit, me.UID)
	var respUsers []tg.UserClass
	if !isBroadcast {
		respUsers = g.mapUsersListForViewer(ctx, cleanMembers, me.UID)
	}
	return grp, creatorSvcMsg, chPts, respUsers, nil
}

func (g *Gateway) mapUsersListForViewer(ctx context.Context, uids []string, viewerUID string) []tg.UserClass {
	out := make([]tg.UserClass, 0, len(uids))
	seen := make(map[string]struct{}, len(uids))
	for _, uid := range uids {
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		if u, err := g.store.GetUserByUID(ctx, uid); err == nil && u != nil {
			out = append(out, g.mapUser(ctx, u, viewerUID, u.UID == viewerUID))
		}
	}
	return out
}

// ==================== AccountUpdateStatus Direct MTProto Online Friend Push (10s Throttle) ====================

type statusThrottleEntry struct {
	offline bool
	sentAt  time.Time
}

const statusBroadcastThrottleWindow = 10 * time.Second

func (g *Gateway) broadcastUserStatusToOnlineFriends(ctx context.Context, me *models.User, offline bool) {
	if g == nil || me == nil || me.UID == "" || g.store == nil {
		return
	}
	now := time.Now()
	g.statusPushMu.Lock()
	if g.statusLastPush == nil {
		g.statusLastPush = make(map[string]statusThrottleEntry)
	}
	if prev, ok := g.statusLastPush[me.UID]; ok && prev.offline == offline && now.Sub(prev.sentAt) < statusBroadcastThrottleWindow {
		g.statusPushMu.Unlock()
		return
	}
	if len(g.statusLastPush) > 20000 {
		cutoff := now.Add(-time.Minute)
		for k, v := range g.statusLastPush {
			if v.sentAt.Before(cutoff) {
				delete(g.statusLastPush, k)
			}
		}
	}
	g.statusLastPush[me.UID] = statusThrottleEntry{offline: offline, sentAt: now}
	g.statusPushMu.Unlock()

	contacts, err := g.store.ListContacts(ctx, me.UID)
	if err != nil || len(contacts) == 0 {
		return
	}
	var onlineTargets []string
	g.mu.RLock()
	for _, c := range contacts {
		if c.UID == "" || c.UID == me.UID {
			continue
		}
		if len(g.sessionsByUser[c.UID]) > 0 {
			onlineTargets = append(onlineTargets, c.UID)
		}
	}
	g.mu.RUnlock()
	if len(onlineTargets) == 0 {
		return
	}

	meTGID := g.idMap.UserID(ctx, g.store, me.UID)
	nowUnix := int(now.Unix())
	var onlineStatus tg.UserStatusClass
	if offline {
		onlineStatus = &tg.UserStatusOffline{WasOnline: nowUnix}
	} else {
		onlineStatus = &tg.UserStatusOnline{Expires: nowUnix + 300}
	}

	var lastSeenRule *models.PrivacyRule
	if rules := g.getUserPrivacyCached(ctx, me.UID); rules != nil {
		if r, ok := rules["lastSeen"]; ok {
			cp := r
			lastSeenRule = &cp
		}
	}

	g.pushUpdatesToUsers(onlineTargets, sessionKey{}, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		if !g.isOnlinePresenceAllowedForViewer(sessCtx, viewerUID) {
			return nil
		}
		if g.store.IsBlocked(sessCtx, me.UID, viewerUID) {
			return nil
		}
		viewer, _ := g.store.GetUserByUID(sessCtx, viewerUID)
		isContact := g.store.HasContact(sessCtx, me.UID, viewerUID)
		if !models.CanViewUserLastSeen(viewer, me, isContact, lastSeenRule) {
			return nil
		}
		return &tg.UpdateShort{
			Update: &tg.UpdateUserStatus{
				UserID: meTGID,
				Status: onlineStatus,
			},
			Date: nowUnix,
		}
	})
}

// queryMatchedOnlyByPhoneMT reports whether search query q matched u ONLY via u.Phone (and not username/nickname/exact ID).
func queryMatchedOnlyByPhoneMT(q string, u *models.User) bool {
	return models.QueryMatchedOnlyByPhone(q, u)
}

// handleChannelsInviteToChannel implements both Layer 236 channels.inviteToChannel#c9e33d54
// and Android legacy channels.inviteToChannel#199f3a6c, persisting a MsgTypeService chat_add_user
// message and pushing UpdateChannel + UpdateNewChannelMessage to newly invited friends & existing members.
func (g *Gateway) handleChannelsInviteToChannel(
	ctx context.Context,
	originSK sessionKey,
	me *models.User,
	channelIn tg.InputChannelClass,
	usersIn []tg.InputUserClass,
) (*tg.MessagesInvitedUsers, error) {
	ic, ok := channelIn.(*tg.InputChannel)
	if !ok {
		return nil, tgerr.New(400, "CHANNEL_INVALID")
	}
	gid := g.idMap.ResolveGroupID(ctx, g.store, ic.ChannelID)
	grp, err := g.store.GetGroup(ctx, gid)
	if err != nil || grp == nil {
		return nil, tgerr.New(400, "CHANNEL_INVALID")
	}
	if !g.hasGroupAdminRight(ctx, grp, me, "invite_users") {
		return nil, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
	}

	existingSet := make(map[string]struct{}, len(grp.MemberUIDs))
	for _, u := range g.groupMemberUIDs(ctx, gid, grp.MemberUIDs) {
		existingSet[u] = struct{}{}
	}
	canUnban := g.hasGroupAdminRight(ctx, grp, me, "ban_users")
	seenAdd := make(map[string]struct{}, len(usersIn))
	var addUIDs []string
	var unbanUIDs []string
	blockedCount := 0
	privacyCount := 0
	invalidCount := 0
	bannedDeniedCount := 0
	for _, in := range usersIn {
		uid, _, hashErr := g.checkUserAccessHash(ctx, me, in)
		if hashErr != nil || uid == "" {
			return nil, tgerr.New(400, "USER_ID_INVALID")
		}
		if _, already := existingSet[uid]; already {
			continue
		}
		if _, dup := seenAdd[uid]; dup {
			continue
		}
		if ok, reason := g.canInviteUserToGroup(ctx, me, uid); !ok {
			switch reason {
			case "USER_IS_BLOCKED":
				blockedCount++
			case "USER_PRIVACY_RESTRICTED":
				privacyCount++
			default:
				invalidCount++
			}
			continue
		}
		if g.store.IsGroupBanned(ctx, gid, uid) {
			if !canUnban {
				bannedDeniedCount++
				continue
			}
			unbanUIDs = append(unbanUIDs, uid)
		}
		seenAdd[uid] = struct{}{}
		addUIDs = append(addUIDs, uid)
	}
	if len(addUIDs) == 0 {
		if bannedDeniedCount > 0 {
			return nil, tgerr.New(403, "CHAT_ADMIN_REQUIRED")
		}
		if blockedCount > 0 {
			return nil, tgerr.New(403, "USER_IS_BLOCKED")
		}
		if privacyCount > 0 {
			return nil, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
		}
		if invalidCount > 0 {
			return nil, tgerr.New(400, "USER_ID_INVALID")
		}
	}

	now := time.Now()
	if len(addUIDs) == 0 {
		ch := g.mapChannel(ctx, grp, me.UID)
		return &tg.MessagesInvitedUsers{
			Updates: &tg.Updates{
				Updates: []tg.UpdateClass{&tg.UpdateChannel{ChannelID: ch.ID}},
				Chats:   []tg.ChatClass{ch},
				Users:   []tg.UserClass{g.mapUser(ctx, me, me.UID, true)},
				Date:    int(now.Unix()),
				Seq:     0,
			},
		}, nil
	}

	for _, u := range unbanUIDs {
		_ = g.store.RemoveGroupBan(ctx, gid, u)
	}
	_ = g.store.AddGroupMembers(ctx, gid, addUIDs)
	if refreshed, rErr := g.store.GetGroup(ctx, gid); rErr == nil && refreshed != nil {
		grp = refreshed
	}
	allMembers := g.groupMemberUIDs(ctx, gid, grp.MemberUIDs)
	if g.hub != nil {
		_ = g.hub.UpsertChannel(ctx, gid, models.ChannelTypeGroup, allMembers)
		for _, u := range addUIDs {
			g.hub.JoinGroupOnline(u, gid)
		}
	}
	for _, u := range addUIDs {
		g.deliverWelcomeMessagesOnJoin(ctx, gid, u)
	}

	svcMsgID := uuid.NewString()
	tgMsgID := g.idMap.MsgID(svcMsgID)
	payloadMap := map[string]any{
		"type":           models.MsgTypeService,
		"message_id":     svcMsgID,
		"tg_msg_id":      tgMsgID,
		"from_uid":       me.UID,
		"from_name":      me.Nickname,
		"from_username":  me.Username,
		"service_action": "chat_add_user",
		"added_uids":     addUIDs,
		"text":           fmt.Sprintf("%s 邀请了成员加入群聊", me.Nickname),
		"sent_at":        now.UTC().Format(time.RFC3339),
	}
	payloadBytes, _ := json.Marshal(payloadMap)
	audit := &models.AuditMessage{
		MessageID:   svcMsgID,
		ChannelID:   gid,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     me.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(payloadBytes),
		TGMsgID:     tgMsgID,
		CreatedAt:   now,
	}
	_ = g.store.SaveAuditMessage(ctx, audit)
	chPts := g.logChannelPtsMessage(ctx, gid, "new_message", audit)
	g.markOriginSession(svcMsgID, originSK, chPts)

	// Fanout UpdateChannel + UpdateNewChannelMessage to ALL online members (including newly invited friends!)
	pushUIDs := append(append([]string(nil), allMembers...), addUIDs...)
	g.pushUpdatesToUsers(pushUIDs, originSK, func(sessCtx context.Context, viewerUID string) tg.UpdatesClass {
		ch := g.mapChannel(sessCtx, grp, viewerUID)
		svcMsg, svcUsers, _ := g.mapAuditMessageClass(sessCtx, audit, viewerUID)
		userMap := map[int64]*tg.User{}
		chatMap := map[int64]*tg.Channel{ch.ID: ch}
		collectUsersAndChats(userMap, chatMap, svcUsers, nil)
		return &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateChannel{ChannelID: ch.ID},
				&tg.UpdateNewChannelMessage{
					Message:  svcMsg,
					Pts:      chPts,
					PtsCount: 1,
				},
			},
			Chats: mapValuesChats(chatMap),
			Users: mapValuesUsers(userMap),
			Date:  int(now.Unix()),
			Seq:   0,
		}
	})

	ch := g.mapChannel(ctx, grp, me.UID)
	creatorSvcMsg, svcUsers, _ := g.mapAuditMessageClass(ctx, audit, me.UID)
	userMap := map[int64]*tg.User{}
	chatMap := map[int64]*tg.Channel{ch.ID: ch}
	collectUsersAndChats(userMap, chatMap, svcUsers, nil)
	return &tg.MessagesInvitedUsers{
		Updates: &tg.Updates{
			Updates: []tg.UpdateClass{
				&tg.UpdateChannel{ChannelID: ch.ID},
				&tg.UpdateNewChannelMessage{
					Message:  creatorSvcMsg,
					Pts:      chPts,
					PtsCount: 1,
				},
			},
			Chats: mapValuesChats(chatMap),
			Users: mapValuesUsers(userMap),
			Date:  int(now.Unix()),
			Seq:   0,
		},
	}, nil
}

