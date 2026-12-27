package mtproto

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/models"

	"github.com/google/uuid"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
)

const (
	mtMediaCacheCapacity    = 50000
	connMediaWorkerPoolSize = 16
	uploadSweepIntervalSec  = 60
	uploadStaleMaxAge       = 60 * time.Minute
)

// mtMediaMetaCache is a 50,000-entry O(1) LRU cache for MediaFile metadata so
// multi-part upload.getFile downloads never hit PostgreSQL on every 512 KB part.
type mtMediaMetaCache struct {
	mu     sync.Mutex
	cap    int
	items  map[string]*list.Element
	order  *list.List
	hits   atomic.Int64
	misses atomic.Int64
}

type mtMediaCacheEntry struct {
	key string
	val models.MediaFile
}

func newMTMediaMetaCache(capacity int) *mtMediaMetaCache {
	if capacity <= 0 {
		capacity = mtMediaCacheCapacity
	}
	return &mtMediaMetaCache{
		cap:   capacity,
		items: make(map[string]*list.Element, 1024),
		order: list.New(),
	}
}

func (c *mtMediaMetaCache) Get(fileID string) (*models.MediaFile, bool) {
	if c == nil || fileID == "" {
		return nil, false
	}
	c.mu.Lock()
	el, ok := c.items[fileID]
	if !ok {
		c.mu.Unlock()
		c.misses.Add(1)
		return nil, false
	}
	c.order.MoveToFront(el)
	cp := el.Value.(*mtMediaCacheEntry).val
	c.mu.Unlock()
	c.hits.Add(1)
	return &cp, true
}

func (c *mtMediaMetaCache) Put(mf *models.MediaFile) {
	if c == nil || mf == nil || mf.FileID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[mf.FileID]; ok {
		el.Value.(*mtMediaCacheEntry).val = *mf
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&mtMediaCacheEntry{key: mf.FileID, val: *mf})
	c.items[mf.FileID] = el
	for c.order.Len() > c.cap {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.order.Remove(back)
		delete(c.items, back.Value.(*mtMediaCacheEntry).key)
	}
}

func (c *mtMediaMetaCache) Delete(fileID string) {
	if c == nil || fileID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[fileID]; ok {
		c.order.Remove(el)
		delete(c.items, fileID)
	}
}

func (c *mtMediaMetaCache) Stats() (hits, misses int64) {
	if c == nil {
		return 0, 0
	}
	return c.hits.Load(), c.misses.Load()
}

// InvalidateOrUpdateMediaCache keeps MTProto upload.getFile metadata cache in sync
// when REST uploads or async video faststart/transcode workers update StorageKey/SizeBytes.
func (g *Gateway) InvalidateOrUpdateMediaCache(mf *models.MediaFile) {
	if g == nil || g.mediaMetaCache == nil || mf == nil || mf.FileID == "" {
		return
	}
	g.mediaMetaCache.Put(mf)
}

func (g *Gateway) getMediaFileCached(ctx context.Context, goFileID string) (*models.MediaFile, error) {
	if goFileID == "" {
		return nil, nil
	}
	if mf, ok := g.mediaMetaCache.Get(goFileID); ok {
		return mf, nil
	}
	if g.store == nil {
		return nil, nil
	}
	mf, err := g.store.GetMediaFile(ctx, goFileID)
	if err != nil || mf == nil {
		return nil, err
	}
	g.mediaMetaCache.Put(mf)
	return mf, nil
}

func (g *Gateway) putMediaFileCache(mf *models.MediaFile) {
	if mf != nil {
		g.mediaMetaCache.Put(mf)
	}
}

// MediaCacheStats exposes LRU hit/miss counters for diagnostics & tests.
func (g *Gateway) MediaCacheStats() (hits, misses int64) {
	return g.mediaMetaCache.Stats()
}

// isIdempotentMediaPayload peeks at a raw TL request body and reports whether it
// is a pure idempotent media RPC (upload.saveFilePart, upload.saveBigFilePart,
// or upload.getFile), optionally wrapped in invokeWithoutUpdates.
// Calls wrapped in invokeAfterMsg/invokeAfterMsgs intentionally return false so
// explicit client ordering dependencies are strictly respected.
func isIdempotentMediaPayload(raw []byte) bool {
	if len(raw) < 4 {
		return false
	}
	b := &bin.Buffer{Buf: raw}
	for depth := 0; depth < 3; depth++ {
		id, err := b.PeekID()
		if err != nil {
			return false
		}
		switch id {
		case tg.UploadSaveFilePartRequestTypeID,
			tg.UploadSaveBigFilePartRequestTypeID,
			tg.UploadGetFileRequestTypeID:
			return true
		case tg.InvokeWithoutUpdatesRequestTypeID:
			if _, err := b.ID(); err != nil {
				return false
			}
			continue
		default:
			return false
		}
	}
	return false
}

const (
	legacyMessagesUploadMediaRequestTypeID = uint32(0x519bc2b1)
	maxPeekGunzipBytes                     = 8192
)

// gunzipPrefix safely decompresses at most limit bytes of a gzip stream without zip-bomb exposure.
// Always closes the gzip reader and returns (nil, false) on corrupt/truncated streams without panicking.
func gunzipPrefix(compressed []byte, limit int) ([]byte, bool) {
	if len(compressed) == 0 || limit <= 0 {
		return nil, false
	}
	gzr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, false
	}
	defer gzr.Close()
	prefix, err := io.ReadAll(io.LimitReader(gzr, int64(limit)))
	if err != nil || len(prefix) < 4 {
		return nil, false
	}
	return prefix, true
}

// isAsyncMediaSendPayload reports whether a raw TL payload is a potentially I/O-heavy media send/upload
// RPC (messages.sendMedia, messages.uploadMedia, legacy Android messages.uploadMedia#519bc2b1,
// messages.sendMultiMedia) that must run off the handleRawConn read loop so ping_delay_disconnect
// never blocks during large video commits. Safely unwraps proto.GZIPTypeID (8 KiB bounded prefix)
// and standard MTProto invocation wrappers up to exact maxEnvelopeRecursionDepth (6) parity with dispatchEnvelope.
func isAsyncMediaSendPayload(raw []byte) bool {
	if len(raw) < 4 {
		return false
	}
	b := &bin.Buffer{Buf: raw}
	for depth := 0; depth <= maxEnvelopeRecursionDepth; depth++ {
		id, err := b.PeekID()
		if err != nil {
			return false
		}
		switch id {
		case tg.MessagesSendMediaRequestTypeID,
			tg.MessagesUploadMediaRequestTypeID,
			legacyMessagesUploadMediaRequestTypeID,
			tg.MessagesSendMultiMediaRequestTypeID:
			return true
		case proto.GZIPTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			packed, err := b.Bytes()
			if err != nil {
				return false
			}
			prefix, ok := gunzipPrefix(packed, maxPeekGunzipBytes)
			if !ok {
				return false
			}
			b = &bin.Buffer{Buf: prefix}
		case tg.InvokeWithoutUpdatesRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
		case tg.InvokeWithLayerRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			if _, err := b.Int(); err != nil {
				return false
			}
		case tg.InitConnectionRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			var h initConnectionHeader
			if err := h.decodeHeader(b); err != nil {
				return false
			}
		case tg.InvokeAfterMsgRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			if _, err := b.Long(); err != nil {
				return false
			}
		case tg.InvokeAfterMsgsRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			n, err := b.VectorHeader()
			if err != nil || n < 0 || n > maxInvokeAfterMsgs {
				return false
			}
			for i := 0; i < n; i++ {
				if _, err := b.Long(); err != nil {
					return false
				}
			}
		case tg.InvokeWithMessagesRangeRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			var mr tg.MessageRange
			if err := mr.Decode(b); err != nil {
				return false
			}
		case tg.InvokeWithTakeoutRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			if _, err := b.Long(); err != nil {
				return false
			}
		default:
			return false
		}
	}
	return false
}

// hasInFlightInvokeAfterDep reports whether raw wraps an RPC in InvokeAfterMsg/InvokeAfterMsgs
// referencing at least one dependency msg_id currently in-flight on tracker. Used to route dependent
// non-media RPCs (e.g., messages.sendMessage after an async album) onto sendMediaPool so rpcTracker.wait
// never stalls handleRawConn's TCP read loop or starves ping_delay_disconnect. Returns false on any
// invalid/oversized InvokeAfterMsgs (n < 0 || n > maxInvokeAfterMsgs) or wrapper depth > maxEnvelopeRecursionDepth
// so anti-DDoS envelope checks still fire synchronously on handleRawConn.
func hasInFlightInvokeAfterDep(raw []byte, selfMsgID int64, tracker *connRPCTracker) bool {
	if tracker == nil || len(raw) < 4 || !tracker.hasAnyActive() {
		return false
	}
	b := &bin.Buffer{Buf: raw}
	var depIDs []int64
	for depth := 0; depth <= maxEnvelopeRecursionDepth; depth++ {
		id, err := b.PeekID()
		if err != nil {
			return false
		}
		switch id {
		case proto.GZIPTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			packed, err := b.Bytes()
			if err != nil {
				return false
			}
			prefix, ok := gunzipPrefix(packed, maxPeekGunzipBytes)
			if !ok {
				return false
			}
			b = &bin.Buffer{Buf: prefix}
		case tg.InvokeWithoutUpdatesRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
		case tg.InvokeWithLayerRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			if _, err := b.Int(); err != nil {
				return false
			}
		case tg.InitConnectionRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			var h initConnectionHeader
			if err := h.decodeHeader(b); err != nil {
				return false
			}
		case tg.InvokeAfterMsgRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			depID, err := b.Long()
			if err != nil {
				return false
			}
			if depID != 0 && depID != selfMsgID {
				depIDs = append(depIDs, depID)
			}
		case tg.InvokeAfterMsgsRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			n, err := b.VectorHeader()
			if err != nil || n < 0 || n > maxInvokeAfterMsgs {
				return false
			}
			for i := 0; i < n; i++ {
				depID, err := b.Long()
				if err != nil {
					return false
				}
				if depID != 0 && depID != selfMsgID {
					depIDs = append(depIDs, depID)
				}
			}
		case tg.InvokeWithMessagesRangeRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			var mr tg.MessageRange
			if err := mr.Decode(b); err != nil {
				return false
			}
		case tg.InvokeWithTakeoutRequestTypeID:
			if depth >= maxEnvelopeRecursionDepth {
				return false
			}
			if _, err := b.ID(); err != nil {
				return false
			}
			if _, err := b.Long(); err != nil {
				return false
			}
		case proto.MessageContainerTypeID:
			return false
		default:
			return tracker.hasAnyInFlight(selfMsgID, depIDs...)
		}
	}
	return false
}

// tgEntitiesToTranslateEntities converts MTProto UTF-16 entities to shared API TranslateEntity items.
func tgEntitiesToTranslateEntities(entities []tg.MessageEntityClass) []api.TranslateEntity {
	if len(entities) == 0 {
		return nil
	}
	out := make([]api.TranslateEntity, 0, len(entities))
	for _, e := range entities {
		switch v := e.(type) {
		case *tg.MessageEntityBold:
			out = append(out, api.TranslateEntity{Type: "bold", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityItalic:
			out = append(out, api.TranslateEntity{Type: "italic", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityUnderline:
			out = append(out, api.TranslateEntity{Type: "underline", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityStrike:
			out = append(out, api.TranslateEntity{Type: "strike", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntitySpoiler:
			out = append(out, api.TranslateEntity{Type: "spoiler", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityCode:
			out = append(out, api.TranslateEntity{Type: "code", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityPre:
			out = append(out, api.TranslateEntity{Type: "pre", Offset: v.Offset, Length: v.Length, Language: v.Language})
		case *tg.MessageEntityTextURL:
			out = append(out, api.TranslateEntity{Type: "text_url", Offset: v.Offset, Length: v.Length, URL: v.URL})
		case *tg.MessageEntityURL:
			out = append(out, api.TranslateEntity{Type: "url", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityEmail:
			out = append(out, api.TranslateEntity{Type: "email", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityMention:
			out = append(out, api.TranslateEntity{Type: "mention", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityMentionName:
			out = append(out, api.TranslateEntity{Type: "mention_name", Offset: v.Offset, Length: v.Length, UserID: v.UserID})
		case *tg.MessageEntityHashtag:
			out = append(out, api.TranslateEntity{Type: "hashtag", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityBlockquote:
			out = append(out, api.TranslateEntity{Type: "blockquote", Offset: v.Offset, Length: v.Length, Collapsed: v.Collapsed})
		case *tg.MessageEntityCustomEmoji:
			out = append(out, api.TranslateEntity{Type: "custom_emoji", Offset: v.Offset, Length: v.Length, DocumentID: v.DocumentID})
		}
	}
	return out
}

// translateEntitiesToTG converts preserved TranslateEntity items back to MTProto MessageEntityClass values.
func translateEntitiesToTG(entities []api.TranslateEntity) []tg.MessageEntityClass {
	if len(entities) == 0 {
		return nil
	}
	out := make([]tg.MessageEntityClass, 0, len(entities))
	for _, e := range entities {
		if e.Offset < 0 || e.Length <= 0 {
			continue
		}
		switch e.Type {
		case "bold":
			out = append(out, &tg.MessageEntityBold{Offset: e.Offset, Length: e.Length})
		case "italic":
			out = append(out, &tg.MessageEntityItalic{Offset: e.Offset, Length: e.Length})
		case "underline":
			out = append(out, &tg.MessageEntityUnderline{Offset: e.Offset, Length: e.Length})
		case "strike":
			out = append(out, &tg.MessageEntityStrike{Offset: e.Offset, Length: e.Length})
		case "spoiler":
			out = append(out, &tg.MessageEntitySpoiler{Offset: e.Offset, Length: e.Length})
		case "code":
			out = append(out, &tg.MessageEntityCode{Offset: e.Offset, Length: e.Length})
		case "pre":
			out = append(out, &tg.MessageEntityPre{Offset: e.Offset, Length: e.Length, Language: e.Language})
		case "text_url":
			out = append(out, &tg.MessageEntityTextURL{Offset: e.Offset, Length: e.Length, URL: e.URL})
		case "url":
			out = append(out, &tg.MessageEntityURL{Offset: e.Offset, Length: e.Length})
		case "email":
			out = append(out, &tg.MessageEntityEmail{Offset: e.Offset, Length: e.Length})
		case "mention":
			out = append(out, &tg.MessageEntityMention{Offset: e.Offset, Length: e.Length})
		case "mention_name":
			if e.UserID > 0 {
				out = append(out, &tg.MessageEntityMentionName{Offset: e.Offset, Length: e.Length, UserID: e.UserID})
			}
		case "hashtag":
			out = append(out, &tg.MessageEntityHashtag{Offset: e.Offset, Length: e.Length})
		case "blockquote":
			out = append(out, &tg.MessageEntityBlockquote{Offset: e.Offset, Length: e.Length, Collapsed: e.Collapsed})
		case "custom_emoji":
			if e.DocumentID > 0 {
				out = append(out, &tg.MessageEntityCustomEmoji{Offset: e.Offset, Length: e.Length, DocumentID: e.DocumentID})
			}
		}
	}
	return out
}

// build1v1NoForwardsUpdates constructs the Telegram Updates envelope (MessageActionNoForwardsToggle
// + UpdateUser + UpdatePeerSettings) for a given viewer of a 1v1 protect_content toggle.
func (g *Gateway) build1v1NoForwardsUpdates(ctx context.Context, viewerUID, actorUID, peerUID string, svcMsgID, pts int, prevValue, enabled bool) *tg.Updates {
	now := int(time.Now().Unix())
	actorU, _ := g.store.GetUserByUID(ctx, actorUID)
	peerU, _ := g.store.GetUserByUID(ctx, peerUID)
	var actorTG, peerTG *tg.User
	var users []tg.UserClass
	if actorU != nil {
		actorTG = g.mapUser(ctx, actorU, viewerUID, false)
		users = append(users, actorTG)
	}
	if peerU != nil {
		peerTG = g.mapUser(ctx, peerU, viewerUID, false)
		users = append(users, peerTG)
	}
	actorID := g.idMap.UserID(ctx, g.store, actorUID)
	peerID := g.idMap.UserID(ctx, g.store, peerUID)

	otherID := peerID
	if viewerUID == peerUID {
		otherID = actorID
	}

	svcMsg := &tg.MessageService{
		Out:    viewerUID == actorUID,
		ID:     svcMsgID,
		PeerID: &tg.PeerUser{UserID: otherID},
		Date:   now,
		Action: &tg.MessageActionNoForwardsToggle{
			PrevValue: prevValue,
			NewValue:  enabled,
		},
	}
	svcMsg.SetFromID(&tg.PeerUser{UserID: actorID})

	if pts <= 0 {
		pts = g.currentUserPts(viewerUID)
	}
	viewerUser, otherUser := actorU, peerU
	if viewerUID == peerUID {
		viewerUser, otherUser = peerU, actorU
	}
	var peerSettings tg.PeerSettings
	if viewerUser != nil && otherUser != nil {
		peerSettings = g.buildPeerSettings(ctx, viewerUser, otherUser)
	}
	return &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message:  svcMsg,
				Pts:      pts,
				PtsCount: 1,
			},
			&tg.UpdateUser{
				UserID: otherID,
			},
			&tg.UpdatePeerSettings{
				Peer:     &tg.PeerUser{UserID: otherID},
				Settings: peerSettings,
			},
		},
		Users: users,
		Date:  now,
		Seq:   0,
	}
}

// push1v1NoForwardsUpdates broadcasts 1v1 protect_content toggle updates to both sides,
// persisting 1 PTS log entry per participant (even if offline) inside lockUserPush via pushDMUpdatesSerialized.
func (g *Gateway) push1v1NoForwardsUpdates(ctx context.Context, exclude sessionKey, actorUID, peerUID string, prevValue, enabled bool) (*tg.Updates, int) {
	if actorUID == "" || peerUID == "" || actorUID == peerUID {
		return &tg.Updates{Date: int(time.Now().Unix())}, 0
	}
	svcMsgID := g.idMap.MsgID("nf_" + uuid.NewString())
	var callerUpdates *tg.Updates
	g.pushDMUpdatesSerialized(ctx, []string{actorUID}, exclude, func(sessCtx context.Context, viewerUID string, _ bool) tg.UpdatesClass {
		pts := g.logUserPtsNoForwards(sessCtx, viewerUID, actorUID, peerUID, svcMsgID, prevValue, enabled)
		callerUpdates = g.build1v1NoForwardsUpdates(sessCtx, viewerUID, actorUID, peerUID, svcMsgID, pts, prevValue, enabled)
		return callerUpdates
	})
	g.pushDMUpdatesSerialized(ctx, []string{peerUID}, sessionKey{}, func(sessCtx context.Context, viewerUID string, _ bool) tg.UpdatesClass {
		pts := g.logUserPtsNoForwards(sessCtx, viewerUID, actorUID, peerUID, svcMsgID, prevValue, enabled)
		return g.build1v1NoForwardsUpdates(sessCtx, viewerUID, actorUID, peerUID, svcMsgID, pts, prevValue, enabled)
	})
	return callerUpdates, svcMsgID
}
