package wshub

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fadianbao/server/internal/wukong"

	"github.com/coder/websocket"
)

const (
	clientSendBufSize           = 256
	maxPresenceSubscribe        = 100
	fanoutShards                = 16
	parallelFanoutMinCount      = 64
	wsMaxReadFrameBytes         = 64 << 10 // 64 KiB max inbound WS frame (P0-D5)
	wsMaxSignalFrameBytes       = 16 << 10 // 16 KiB max typing/call.signal frame (P1-D2)
	wsInboundFramesPerSec       = 30.0
	wsInboundBurst              = 60.0
	wsSignalFramesPerSec        = 10.0
	wsSignalBurst               = 10.0
	defaultWSMaxGlobalConns     = 20000
	defaultWSMaxConnsPerUID     = 32
	defaultWSMaxConnsPerSession = 8

	CloseCodeSessionRevoked websocket.StatusCode = 4001
	CloseCodeAccountBanned  websocket.StatusCode = 4003
)

func wsRevokeCloseCode(reason string) websocket.StatusCode {
	low := strings.ToLower(strings.TrimSpace(reason))
	if strings.Contains(low, "ban") || strings.Contains(low, "disable") ||
		strings.Contains(low, "froze") || strings.Contains(low, "freeze") ||
		strings.Contains(low, "禁用") || strings.Contains(low, "冻结") || strings.Contains(low, "封禁") {
		return CloseCodeAccountBanned
	}
	return CloseCodeSessionRevoked
}

// Event is the canonical JSON envelope pushed over `/ws` to connected clients.
type Event struct {
	Type        string          `json:"type"`
	ChannelID   string          `json:"channel_id,omitempty"`
	ChannelType uint8           `json:"channel_type,omitempty"`
	FromUID     string          `json:"from_uid,omitempty"`
	TargetUID   string          `json:"target_uid,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Timestamp   int64           `json:"ts"`
}

type ClientConn struct {
	UID       string
	SessionID string
	Platform  string
	conn      *websocket.Conn
	writeMu   sync.Mutex
	closed    bool
	sendCh    chan []byte
	done         chan struct{}
	closeOnce    sync.Once
	cancel       context.CancelFunc
	registered   atomic.Bool
	unregistered atomic.Bool

	signalMu     sync.Mutex
	signalTokens float64
	signalLast   time.Time
}

// AllowSignalFrame enforces P1-D2 typing / call.signal bounds (<= 16 KiB, <= 10 frames/sec).
func (c *ClientConn) AllowSignalFrame(rawLen int) bool {
	if rawLen > wsMaxSignalFrameBytes {
		return false
	}
	if c == nil {
		return true
	}
	now := time.Now()
	c.signalMu.Lock()
	defer c.signalMu.Unlock()
	if c.signalLast.IsZero() {
		c.signalTokens = wsSignalBurst
		c.signalLast = now
	} else {
		elapsed := now.Sub(c.signalLast).Seconds()
		if elapsed > 0 {
			c.signalTokens += elapsed * wsSignalFramesPerSec
			if c.signalTokens > wsSignalBurst {
				c.signalTokens = wsSignalBurst
			}
			c.signalLast = now
		}
	}
	if c.signalTokens < 1.0 {
		return false
	}
	c.signalTokens -= 1.0
	return true
}

// SendEvent queues a JSON Event directly onto this specific WebSocket connection only.
func (c *ClientConn) SendEvent(evt Event) {
	if c == nil {
		return
	}
	raw, err := json.Marshal(evt)
	if err != nil {
		return
	}
	c.trySend(raw)
}

func (c *ClientConn) Close(reason string) {
	c.closeOnce.Do(func() {
		if c.done != nil {
			close(c.done)
		}
		if c.conn != nil {
			c.writeMu.Lock()
			c.closed = true
			c.writeMu.Unlock()
			closeCode := websocket.StatusNormalClosure
			if reason == "slow_consumer" {
				closeCode = websocket.StatusGoingAway
			}
			go func() {
				_ = c.conn.Close(closeCode, reason)
				if c.cancel != nil {
					c.cancel()
				}
			}()
			return
		}
		if c.cancel != nil {
			c.cancel()
		}
	})
}

// CloseWithEvent synchronously writes a final JSON event frame (200ms deadline)
// BEFORE sending the WebSocket close frame with a custom close code (4001 revoked / 4003 banned/frozen).
func (c *ClientConn) CloseWithEvent(evtRaw []byte, code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		if c.done != nil {
			close(c.done)
		}
		if c.conn == nil {
			if len(evtRaw) > 0 {
				select {
				case c.sendCh <- evtRaw:
				default:
				}
			}
			if c.cancel != nil {
				c.cancel()
			}
			return
		}
		c.writeMu.Lock()
		c.closed = true
		if len(evtRaw) > 0 {
			wctx, wcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_ = c.conn.Write(wctx, websocket.MessageText, evtRaw)
			wcancel()
		}
		c.writeMu.Unlock()
		// Send close frame BEFORE canceling read ctx so the peer observes exact code 4001/4003,
		// running the close handshake asynchronously so half-open clients never block HTTP revoke/ban handlers.
		go func() {
			_ = c.conn.Close(code, reason)
			if c.cancel != nil {
				c.cancel()
			}
		}()
	})
}

// Hub is a high-concurrency native Go WebSocket broker engineered for 50,000+ friends
// and 50,000+ member mega-groups:
//   - onlineGroupMembers tracks ONLY online members per group (zero 50k scan on send)
//   - presenceSubs implements viewport-scoped presence subscriptions (eliminates O(N^2) presence storms)
//   - PushToUIDs reuses a single zero-copy JSON payload across 16 parallel fanout shards
type Hub struct {
	mu                 sync.RWMutex
	byUID              map[string]map[string]map[*ClientConn]struct{} // uid -> sessionID -> concurrent tab conns
	totalConns         int
	maxGlobalConns     int
	maxConnsPerUID     int
	maxConnsPerSession int
	channelSubs        map[string]map[string]struct{} // legacy fallback "type:channelID" -> uids
	onlineGroupMembers map[string]map[string]struct{} // groupID -> online uids
	userGroups         map[string]map[string]struct{} // online uid -> groupIDs
	presenceSubs       map[string]map[string]struct{} // targetUID -> subscriberUIDs
	subTargets         map[string]map[string]struct{} // subscriberUID -> targetUIDs
	external           wukong.Messenger               // optional WuKongIM cluster bridge
	onPresence         func(uid string, online bool)
	presenceFilter     func(viewerUID, targetUID string) bool
	eventListeners     []func(uids []string, evt Event)
}

func NewHub(external wukong.Messenger) *Hub {
	return &Hub{
		byUID:              make(map[string]map[string]map[*ClientConn]struct{}),
		maxGlobalConns:     defaultWSMaxGlobalConns,
		maxConnsPerUID:     defaultWSMaxConnsPerUID,
		maxConnsPerSession: defaultWSMaxConnsPerSession,
		channelSubs:        make(map[string]map[string]struct{}),
		onlineGroupMembers: make(map[string]map[string]struct{}),
		userGroups:         make(map[string]map[string]struct{}),
		presenceSubs:       make(map[string]map[string]struct{}),
		subTargets:         make(map[string]map[string]struct{}),
		external:           external,
	}
}

// SetConnLimits overrides default WebSocket connection caps (primarily for tests/tuning).
func (h *Hub) SetConnLimits(global, perUID, perSession int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if global > 0 {
		h.maxGlobalConns = global
	}
	if perUID > 0 {
		h.maxConnsPerUID = perUID
	}
	if perSession > 0 {
		h.maxConnsPerSession = perSession
	}
}

func (h *Hub) SetPresenceHook(fn func(uid string, online bool)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onPresence = fn
}

// SetPresenceFilter registers an optional privacy/blocklist filter deciding whether viewerUID
// may receive presence.update notifications for targetUID.
func (h *Hub) SetPresenceFilter(fn func(viewerUID, targetUID string) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.presenceFilter = fn
}

// AddEventListener registers a non-blocking cross-protocol listener (e.g., MTProto 2.0 gateway).
func (h *Hub) AddEventListener(fn func(uids []string, evt Event)) {
	if fn == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.eventListeners = append(h.eventListeners, fn)
}

func (h *Hub) HasExternalCluster() bool {
	return h.external != nil
}

// AttachUserGroups binds an online user to their groups' online-intersection sets in O(G).
func (h *Hub) AttachUserGroups(uid string, groupIDs []string) {
	if uid == "" || len(groupIDs) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ug := h.userGroups[uid]
	if ug == nil {
		ug = make(map[string]struct{}, len(groupIDs))
		h.userGroups[uid] = ug
	}
	for _, gid := range groupIDs {
		if gid == "" {
			continue
		}
		ug[gid] = struct{}{}
		gm := h.onlineGroupMembers[gid]
		if gm == nil {
			gm = make(map[string]struct{})
			h.onlineGroupMembers[gid] = gm
		}
		gm[uid] = struct{}{}
	}
}

// JoinGroupOnline attaches a user to a group's online delivery set if the user is currently online.
func (h *Hub) JoinGroupOnline(uid, groupID string) {
	if uid == "" || groupID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.byUID[uid]) == 0 {
		return
	}
	if h.userGroups[uid] == nil {
		h.userGroups[uid] = make(map[string]struct{})
	}
	h.userGroups[uid][groupID] = struct{}{}
	if h.onlineGroupMembers[groupID] == nil {
		h.onlineGroupMembers[groupID] = make(map[string]struct{})
	}
	h.onlineGroupMembers[groupID][uid] = struct{}{}
}

// LeaveGroupOnline removes a user from a group's online delivery set immediately.
func (h *Hub) LeaveGroupOnline(uid, groupID string) {
	if uid == "" || groupID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if ug := h.userGroups[uid]; ug != nil {
		delete(ug, groupID)
	}
	if gm := h.onlineGroupMembers[groupID]; gm != nil {
		delete(gm, uid)
		if len(gm) == 0 {
			delete(h.onlineGroupMembers, groupID)
		}
	}
}

// RemoveGroup purges all in-memory membership and channel subscription entries for a deleted group.
func (h *Hub) RemoveGroup(groupID string) {
	if h == nil || groupID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if gm := h.onlineGroupMembers[groupID]; gm != nil {
		for uid := range gm {
			if ug := h.userGroups[uid]; ug != nil {
				delete(ug, groupID)
			}
		}
		delete(h.onlineGroupMembers, groupID)
	}
	delete(h.channelSubs, subKey(groupID, 2))
}

// SubscribePresence replaces a subscriber's viewport target list (capped at 100 UIDs)
// and returns the immediate online status map of those targets.
func (h *Hub) SubscribePresence(subscriberUID string, targetUIDs []string) map[string]bool {
	if subscriberUID == "" {
		return nil
	}
	if len(targetUIDs) > maxPresenceSubscribe {
		targetUIDs = targetUIDs[:maxPresenceSubscribe]
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	// Remove previous subscriptions for this subscriber
	if prev := h.subTargets[subscriberUID]; prev != nil {
		for oldTarget := range prev {
			if subs := h.presenceSubs[oldTarget]; subs != nil {
				delete(subs, subscriberUID)
				if len(subs) == 0 {
					delete(h.presenceSubs, oldTarget)
				}
			}
		}
	}

	nextTargets := make(map[string]struct{}, len(targetUIDs))
	status := make(map[string]bool, len(targetUIDs))
	for _, t := range targetUIDs {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		nextTargets[t] = struct{}{}
		if h.presenceSubs[t] == nil {
			h.presenceSubs[t] = make(map[string]struct{})
		}
		h.presenceSubs[t][subscriberUID] = struct{}{}
		status[t] = len(h.byUID[t]) > 0
	}
	if len(nextTargets) > 0 {
		h.subTargets[subscriberUID] = nextTargets
	} else {
		delete(h.subTargets, subscriberUID)
	}
	return status
}

// --- Implement wukong.Messenger interface ---

func (h *Hub) Ready(ctx context.Context) error {
	if h.external != nil {
		return h.external.Ready(ctx)
	}
	return nil
}

func (h *Hub) RegisterUserToken(ctx context.Context, uid, token string, deviceFlag, deviceLevel uint8) error {
	if h.external != nil {
		return h.external.RegisterUserToken(ctx, uid, token, deviceFlag, deviceLevel)
	}
	return nil
}

func (h *Hub) UpsertChannel(ctx context.Context, channelID string, channelType uint8, subscribers []string) error {
	h.mu.Lock()
	if channelType == 2 {
		// Only index currently-online members for mega-group scale!
		gm := make(map[string]struct{})
		for _, u := range subscribers {
			if u != "" && len(h.byUID[u]) > 0 {
				gm[u] = struct{}{}
				if h.userGroups[u] == nil {
					h.userGroups[u] = make(map[string]struct{})
				}
				h.userGroups[u][channelID] = struct{}{}
			}
		}
		if len(gm) > 0 {
			h.onlineGroupMembers[channelID] = gm
		}
	}
	// Keep small channelSubs fallback only when list is reasonably bounded
	if len(subscribers) <= 500 {
		key := subKey(channelID, channelType)
		set := make(map[string]struct{}, len(subscribers))
		for _, u := range subscribers {
			if u != "" {
				set[u] = struct{}{}
			}
		}
		h.channelSubs[key] = set
	}
	h.mu.Unlock()

	if h.external != nil {
		return h.external.UpsertChannel(ctx, channelID, channelType, subscribers)
	}
	return nil
}

func (h *Hub) AddSubscribers(ctx context.Context, channelID string, channelType uint8, subscribers []string) error {
	h.mu.Lock()
	if channelType == 2 {
		for _, u := range subscribers {
			if u != "" && len(h.byUID[u]) > 0 {
				if h.onlineGroupMembers[channelID] == nil {
					h.onlineGroupMembers[channelID] = make(map[string]struct{})
				}
				h.onlineGroupMembers[channelID][u] = struct{}{}
				if h.userGroups[u] == nil {
					h.userGroups[u] = make(map[string]struct{})
				}
				h.userGroups[u][channelID] = struct{}{}
			}
		}
	}
	key := subKey(channelID, channelType)
	if set, ok := h.channelSubs[key]; ok && len(set)+len(subscribers) <= 500 {
		for _, u := range subscribers {
			if u != "" {
				set[u] = struct{}{}
			}
		}
	}
	h.mu.Unlock()

	if h.external != nil {
		return h.external.AddSubscribers(ctx, channelID, channelType, subscribers)
	}
	return nil
}

func (h *Hub) RemoveSubscriber(channelID string, channelType uint8, uid string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := subKey(channelID, channelType)
	if set, ok := h.channelSubs[key]; ok {
		delete(set, uid)
	}
	if channelType == 2 {
		if gm := h.onlineGroupMembers[channelID]; gm != nil {
			delete(gm, uid)
			if len(gm) == 0 {
				delete(h.onlineGroupMembers, channelID)
			}
		}
		if ug := h.userGroups[uid]; ug != nil {
			delete(ug, channelID)
		}
	}
}

func (h *Hub) SendMessage(ctx context.Context, fromUID, channelID string, channelType uint8, payloadJSON []byte) error {
	evt := Event{
		Type:        "message.event",
		ChannelID:   channelID,
		ChannelType: channelType,
		FromUID:     fromUID,
		Payload:     json.RawMessage(payloadJSON),
		Timestamp:   time.Now().UnixMilli(),
	}
	targets := h.resolveTargets(fromUID, channelID, channelType)
	if len(targets) > 0 {
		h.PushToUIDs(targets, evt)
	} else if channelType == 2 {
		h.notifyEventListeners(nil, evt)
	}

	if h.external != nil {
		return h.external.SendMessage(ctx, fromUID, channelID, channelType, payloadJSON)
	}
	return nil
}

// --- Real-time WebSocket Connection Lifecycle ---

func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request, uid, sessionID, platform string, groupIDs []string, onClientEvent func(uid, sessionID string, raw []byte)) {
	var wrapped func(cc *ClientConn, uid, sessionID string, raw []byte)
	if onClientEvent != nil {
		wrapped = func(_ *ClientConn, u, s string, raw []byte) {
			onClientEvent(u, s, raw)
		}
	}
	h.ServeWSConn(w, r, uid, sessionID, platform, groupIDs, wrapped)
}

// ServeWSConn serves a live WebSocket client and passes the exact *ClientConn to onClientEvent
// so connection-scoped frames (such as "ping" -> "pong") reply ONLY to the requesting connection.
func (h *Hub) ServeWSConn(w http.ResponseWriter, r *http.Request, uid, sessionID, platform string, groupIDs []string, onClientEvent func(cc *ClientConn, uid, sessionID string, raw []byte)) {
	if !h.canAcceptConn(uid, sessionID) {
		http.Error(w, "too many websocket connections", http.StatusTooManyRequests)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Auth validated via signed JWT bearer/query token
		CompressionMode:    websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(wsMaxReadFrameBytes)

	ctx, cancel := context.WithCancel(r.Context())
	cc := &ClientConn{
		UID:       uid,
		SessionID: sessionID,
		Platform:  platform,
		conn:      conn,
		sendCh:    make(chan []byte, clientSendBufSize),
		done:      make(chan struct{}),
		cancel:    cancel,
	}

	becameOnline, accepted := h.registerConn(cc, groupIDs, true)
	if !accepted {
		cancel()
		_ = conn.Close(websocket.StatusPolicyViolation, "connection_limit_exceeded")
		return
	}
	if becameOnline {
		h.broadcastPresence(uid, true)
	}

	hello, _ := json.Marshal(Event{
		Type:      "ws.ready",
		TargetUID: uid,
		Payload:   mustJSON(map[string]any{"uid": uid, "session_id": sessionID}),
		Timestamp: time.Now().UnixMilli(),
	})
	cc.trySend(hello)

	// Writer loop with 25s ping keepalive
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-cc.done:
				return
			case msg := <-cc.sendCh:
				cc.writeMu.Lock()
				if cc.closed {
					cc.writeMu.Unlock()
					return
				}
				wctx, wcancel := context.WithTimeout(ctx, 8*time.Second)
				err := conn.Write(wctx, websocket.MessageText, msg)
				wcancel()
				cc.writeMu.Unlock()
				if err != nil {
					cc.Close("write_error")
					return
				}
			case <-ticker.C:
				cc.writeMu.Lock()
				isClosed := cc.closed
				cc.writeMu.Unlock()
				if isClosed {
					return
				}
				pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					cc.Close("ping_timeout")
					return
				}
			}
		}
	}()

	defer func() {
		becameOffline := h.unregisterConn(cc)
		cc.Close("disconnect")
		if becameOffline {
			h.broadcastPresence(uid, false)
		}
	}()

	// P0-D5: Per-connection inbound token bucket (30 frames/s, burst 60).
	tokens := wsInboundBurst
	lastRefill := time.Now()
	consecutiveDrops := 0
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		now := time.Now()
		if elapsed := now.Sub(lastRefill).Seconds(); elapsed > 0 {
			tokens += elapsed * wsInboundFramesPerSec
			if tokens > wsInboundBurst {
				tokens = wsInboundBurst
			}
			lastRefill = now
		}
		if tokens < 1.0 {
			consecutiveDrops++
			if consecutiveDrops >= 120 {
				_ = conn.Close(websocket.StatusPolicyViolation, "rate_limit_exceeded")
				return
			}
			continue
		}
		tokens -= 1.0
		consecutiveDrops = 0
		if onClientEvent != nil {
			onClientEvent(cc, uid, sessionID, data)
		}
	}
}

// RegisterMockOnlineForTest registers an in-memory buffered sink for scale benchmarking.
func (h *Hub) RegisterMockOnlineForTest(uid, sessionID string, groupIDs []string) chan []byte {
	cc := &ClientConn{
		UID:       uid,
		SessionID: sessionID,
		Platform:  "bench",
		sendCh:    make(chan []byte, clientSendBufSize),
		done:      make(chan struct{}),
	}
	h.registerConn(cc, groupIDs, false)
	return cc.sendCh
}

func (c *ClientConn) trySend(raw []byte) {
	if c.done != nil {
		select {
		case <-c.done:
			return
		default:
		}
	}
	select {
	case c.sendCh <- raw:
	default:
		// Slow-consumer protection: never block fanout for other 49,999 members,
		// AND disconnect real WS clients whose outbound buffer overflowed so they reconnect and run sync()!
		if c.conn != nil {
			go c.Close("slow_consumer")
		}
	}
}

func (h *Hub) canAcceptConnLocked(uid, sessionID string) bool {
	if h.maxGlobalConns > 0 && h.totalConns >= h.maxGlobalConns {
		return false
	}
	if sessMap := h.byUID[uid]; sessMap != nil {
		if h.maxConnsPerUID > 0 {
			uidCount := 0
			for _, tabs := range sessMap {
				uidCount += len(tabs)
			}
			if uidCount >= h.maxConnsPerUID {
				return false
			}
		}
		if h.maxConnsPerSession > 0 && len(sessMap[sessionID]) >= h.maxConnsPerSession {
			return false
		}
	}
	return true
}

func (h *Hub) canAcceptConn(uid, sessionID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.canAcceptConnLocked(uid, sessionID)
}

func (h *Hub) registerConn(cc *ClientConn, groupIDs []string, enforceLimits bool) (bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if enforceLimits && !h.canAcceptConnLocked(cc.UID, cc.SessionID) {
		return false, false
	}
	wasEmpty := len(h.byUID[cc.UID]) == 0
	if h.byUID[cc.UID] == nil {
		h.byUID[cc.UID] = make(map[string]map[*ClientConn]struct{})
	}
	if h.byUID[cc.UID][cc.SessionID] == nil {
		h.byUID[cc.UID][cc.SessionID] = make(map[*ClientConn]struct{})
	}
	// Round 10: Allow multiple concurrent browser tabs sharing the same SessionID
	// without closing earlier tabs with "replaced".
	if _, exists := h.byUID[cc.UID][cc.SessionID][cc]; !exists {
		h.byUID[cc.UID][cc.SessionID][cc] = struct{}{}
		cc.registered.Store(true)
		cc.unregistered.Store(false)
		h.totalConns++
	}

	if len(groupIDs) > 0 {
		ug := h.userGroups[cc.UID]
		if ug == nil {
			ug = make(map[string]struct{}, len(groupIDs))
			h.userGroups[cc.UID] = ug
		}
		for _, gid := range groupIDs {
			if gid == "" {
				continue
			}
			ug[gid] = struct{}{}
			if h.onlineGroupMembers[gid] == nil {
				h.onlineGroupMembers[gid] = make(map[string]struct{})
			}
			h.onlineGroupMembers[gid][cc.UID] = struct{}{}
		}
	}
	return wasEmpty, true
}

func (h *Hub) releaseConnCountLocked(cc *ClientConn) {
	if cc == nil || !cc.registered.Load() {
		return
	}
	if cc.unregistered.CompareAndSwap(false, true) {
		if h.totalConns > 0 {
			h.totalConns--
		}
	}
}

func (h *Hub) unregisterConn(cc *ClientConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cc == nil {
		return false
	}
	defer h.releaseConnCountLocked(cc)
	m := h.byUID[cc.UID]
	if m == nil {
		return false
	}
	if tabSet, ok := m[cc.SessionID]; ok {
		delete(tabSet, cc)
		if len(tabSet) == 0 {
			delete(m, cc.SessionID)
		}
	}
	if len(m) == 0 {
		delete(h.byUID, cc.UID)
		h.detachOnlineIndexesLocked(cc.UID)
		return true
	}
	return false
}

func (h *Hub) detachOnlineIndexesLocked(uid string) {
	if ug := h.userGroups[uid]; ug != nil {
		for gid := range ug {
			if gm := h.onlineGroupMembers[gid]; gm != nil {
				delete(gm, uid)
				if len(gm) == 0 {
					delete(h.onlineGroupMembers, gid)
				}
			}
		}
		delete(h.userGroups, uid)
	}
	if prev := h.subTargets[uid]; prev != nil {
		for target := range prev {
			if subs := h.presenceSubs[target]; subs != nil {
				delete(subs, uid)
				if len(subs) == 0 {
					delete(h.presenceSubs, target)
				}
			}
		}
		delete(h.subTargets, uid)
	}
}

// BroadcastPresence notifies viewport subscribers of uid's online/offline status (used by MTProto account.updateStatus).
func (h *Hub) BroadcastPresence(uid string, online bool) {
	if h == nil || uid == "" {
		return
	}
	h.broadcastPresence(uid, online)
}

// broadcastPresence notifies ONLY viewport subscribers of uid (O(subscribers), zero BroadcastAll storm!).
func (h *Hub) broadcastPresence(uid string, online bool) {
	h.mu.RLock()
	hook := h.onPresence
	filter := h.presenceFilter
	subs := h.presenceSubs[uid]
	targets := make([]string, 0, len(subs))
	for subUID := range subs {
		targets = append(targets, subUID)
	}
	h.mu.RUnlock()

	if hook != nil {
		go hook(uid, online)
	}
	if len(targets) == 0 {
		return
	}
	if filter != nil {
		filtered := targets[:0]
		for _, subUID := range targets {
			if filter(subUID, uid) {
				filtered = append(filtered, subUID)
			}
		}
		targets = filtered
	}
	if len(targets) == 0 {
		return
	}
	h.PushToUIDs(targets, Event{
		Type:    "presence.update",
		FromUID: uid,
		Payload: mustJSON(map[string]any{
			"uid":          uid,
			"online":       online,
			"last_seen_at": time.Now().UTC().Format(time.RFC3339),
		}),
		Timestamp: time.Now().UnixMilli(),
	})
}

func (h *Hub) PushToUIDs(uids []string, evt Event) {
	if len(uids) == 0 {
		return
	}
	raw, err := json.Marshal(evt)
	if err != nil {
		return
	}

	h.mu.RLock()
	listeners := append([]func(uids []string, evt Event){}, h.eventListeners...)
	conns := make([]*ClientConn, 0, len(uids))
	seen := make(map[string]struct{}, len(uids))
	dedupUIDs := make([]string, 0, len(uids))
	for _, uid := range uids {
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		dedupUIDs = append(dedupUIDs, uid)
		for _, tabSet := range h.byUID[uid] {
			for cc := range tabSet {
				conns = append(conns, cc)
			}
		}
	}
	h.mu.RUnlock()

	if len(listeners) > 0 && len(dedupUIDs) > 0 {
		for _, fn := range listeners {
			fn(dedupUIDs, evt)
		}
	}

	if len(conns) == 0 {
		return
	}
	if len(conns) < parallelFanoutMinCount {
		for _, cc := range conns {
			cc.trySend(raw)
		}
		return
	}

	// Zero-copy 16-shard parallel fanout for large mega-groups
	shards := fanoutShards
	if len(conns) < shards {
		shards = len(conns)
	}
	chunk := (len(conns) + shards - 1) / shards
	var wg sync.WaitGroup
	for i := 0; i < len(conns); i += chunk {
		end := i + chunk
		if end > len(conns) {
			end = len(conns)
		}
		slice := conns[i:end]
		wg.Add(1)
		go func(batch []*ClientConn) {
			defer wg.Done()
			for _, cc := range batch {
				cc.trySend(raw)
			}
		}(slice)
	}
	wg.Wait()
}

func (h *Hub) BroadcastAll(evt Event) {
	raw, err := json.Marshal(evt)
	if err != nil {
		return
	}
	h.mu.RLock()
	listeners := append([]func(uids []string, evt Event){}, h.eventListeners...)
	conns := make([]*ClientConn, 0, len(h.byUID))
	for _, sessions := range h.byUID {
		for _, tabSet := range sessions {
			for cc := range tabSet {
				conns = append(conns, cc)
			}
		}
	}
	h.mu.RUnlock()

	if len(listeners) > 0 {
		for _, fn := range listeners {
			fn(nil, evt)
		}
	}

	if len(conns) < parallelFanoutMinCount {
		for _, cc := range conns {
			cc.trySend(raw)
		}
		return
	}
	chunk := (len(conns) + fanoutShards - 1) / fanoutShards
	var wg sync.WaitGroup
	for i := 0; i < len(conns); i += chunk {
		end := i + chunk
		if end > len(conns) {
			end = len(conns)
		}
		slice := conns[i:end]
		wg.Add(1)
		go func(batch []*ClientConn) {
			defer wg.Done()
			for _, cc := range batch {
				cc.trySend(raw)
			}
		}(slice)
	}
	wg.Wait()
}

func (h *Hub) notifyEventListeners(uids []string, evt Event) {
	h.mu.RLock()
	listeners := append([]func(uids []string, evt Event){}, h.eventListeners...)
	h.mu.RUnlock()
	for _, fn := range listeners {
		fn(uids, evt)
	}
}

// PushToOtherSessions sends evt to all live WebSocket sessions of uid EXCEPT excludeSessionID,
// and bridges evt to cross-protocol eventListeners (e.g. MTProto native devices) so Web new logins
// always trigger native confirmation banners.
func (h *Hub) PushToOtherSessions(uid, excludeSessionID string, evt Event) {
	if uid == "" {
		return
	}
	raw, err := json.Marshal(evt)
	if err != nil {
		return
	}
	h.mu.RLock()
	listeners := append([]func(uids []string, evt Event){}, h.eventListeners...)
	var conns []*ClientConn
	for sid, tabSet := range h.byUID[uid] {
		if excludeSessionID != "" && sid == excludeSessionID {
			continue
		}
		for cc := range tabSet {
			conns = append(conns, cc)
		}
	}
	h.mu.RUnlock()
	for _, cc := range conns {
		cc.trySend(raw)
	}
	if len(listeners) > 0 {
		for _, fn := range listeners {
			fn([]string{uid}, evt)
		}
	}
}

// PushToGroupOnline delivers an event strictly to online members of groupID (O(online), zero DB).
// Even when zero WebSocket clients are online in the group (MTProto-only group), eventListeners
// are still invoked so the MTProto bridge fans out group events to native sessions.
func (h *Hub) PushToGroupOnline(groupID, excludeUID string, evt Event) {
	if evt.ChannelID == "" {
		evt.ChannelID = groupID
	}
	if evt.ChannelType == 0 {
		evt.ChannelType = 2
	}
	targets := h.resolveTargets("", groupID, 2)
	if excludeUID != "" {
		filtered := make([]string, 0, len(targets))
		for _, u := range targets {
			if u != excludeUID {
				filtered = append(filtered, u)
			}
		}
		targets = filtered
	}
	if len(targets) > 0 {
		h.PushToUIDs(targets, evt)
	} else {
		h.notifyEventListeners(nil, evt)
	}
}

// KickUser disconnects all live sessions for a user (used on ban, freeze, or admin force-kick).
func (h *Hub) KickUser(uid, reason string) int {
	evt := Event{
		Type:      "session.revoked",
		TargetUID: uid,
		Payload:   mustJSON(map[string]any{"reason": reason}),
		Timestamp: time.Now().UnixMilli(),
	}
	evtRaw, _ := json.Marshal(evt)
	code := wsRevokeCloseCode(reason)
	h.mu.Lock()
	listeners := append([]func(uids []string, evt Event){}, h.eventListeners...)
	sessions := h.byUID[uid]
	for _, tabSet := range sessions {
		for cc := range tabSet {
			h.releaseConnCountLocked(cc)
		}
	}
	delete(h.byUID, uid)
	h.detachOnlineIndexesLocked(uid)
	h.mu.Unlock()
	kicked := 0
	for _, tabSet := range sessions {
		for cc := range tabSet {
			cc.CloseWithEvent(evtRaw, code, reason)
			kicked++
		}
	}
	for _, fn := range listeners {
		fn([]string{uid}, evt)
	}
	return kicked
}

// KickSession disconnects all tabs of one specific device session.
func (h *Hub) KickSession(uid, sessionID, reason string) bool {
	evt := Event{
		Type:      "session.revoked",
		TargetUID: uid,
		Payload:   mustJSON(map[string]any{"session_id": sessionID, "reason": reason}),
		Timestamp: time.Now().UnixMilli(),
	}
	evtRaw, _ := json.Marshal(evt)
	code := wsRevokeCloseCode(reason)
	h.mu.Lock()
	listeners := append([]func(uids []string, evt Event){}, h.eventListeners...)
	m := h.byUID[uid]
	var targets []*ClientConn
	if m != nil {
		if tabSet, ok := m[sessionID]; ok {
			for cc := range tabSet {
				h.releaseConnCountLocked(cc)
				targets = append(targets, cc)
			}
			delete(m, sessionID)
		}
		if len(m) == 0 {
			delete(h.byUID, uid)
			h.detachOnlineIndexesLocked(uid)
		}
	}
	h.mu.Unlock()
	for _, fn := range listeners {
		fn([]string{uid}, evt)
	}
	if len(targets) > 0 {
		for _, cc := range targets {
			cc.CloseWithEvent(evtRaw, code, reason)
		}
		return true
	}
	return false
}

// KickOtherSessions disconnects all live sessions for uid EXCEPT keepSessionID.
func (h *Hub) KickOtherSessions(uid, keepSessionID, reason string) int {
	evt := Event{
		Type:      "session.revoked",
		TargetUID: uid,
		Payload:   mustJSON(map[string]any{"keep_session_id": keepSessionID, "reason": reason}),
		Timestamp: time.Now().UnixMilli(),
	}
	evtRaw, _ := json.Marshal(evt)
	code := wsRevokeCloseCode(reason)
	h.mu.Lock()
	listeners := append([]func(uids []string, evt Event){}, h.eventListeners...)
	var kicked []*ClientConn
	if m := h.byUID[uid]; m != nil {
		for sid, tabSet := range m {
			if keepSessionID != "" && sid == keepSessionID {
				continue
			}
			for cc := range tabSet {
				h.releaseConnCountLocked(cc)
				kicked = append(kicked, cc)
			}
			delete(m, sid)
		}
		if len(m) == 0 {
			delete(h.byUID, uid)
			h.detachOnlineIndexesLocked(uid)
		}
	}
	h.mu.Unlock()
	for _, cc := range kicked {
		cc.CloseWithEvent(evtRaw, code, reason)
	}
	for _, fn := range listeners {
		fn([]string{uid}, evt)
	}
	return len(kicked)
}

func (h *Hub) TotalConns() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.totalConns
}

func (h *Hub) IsOnline(uid string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.byUID[uid]) > 0
}

func (h *Hub) OnlineStats() (users int, sessions int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	users = len(h.byUID)
	for _, m := range h.byUID {
		for _, tabSet := range m {
			sessions += len(tabSet)
		}
	}
	return users, sessions
}

func (h *Hub) resolveTargets(fromUID, channelID string, channelType uint8) []string {
	if channelType == 1 {
		if strings.HasPrefix(channelID, "p:") {
			parts := strings.Split(channelID, ":")
			if len(parts) == 3 {
				return []string{parts[1], parts[2]}
			}
		}
		return []string{fromUID, channelID}
	}
	// Group / Channel / Forum: O(online members) intersection lookup!
	h.mu.RLock()
	onlineSet := h.onlineGroupMembers[channelID]
	legacySet := h.channelSubs[subKey(channelID, channelType)]
	out := make([]string, 0, len(onlineSet)+len(legacySet)+1)
	for uid := range onlineSet {
		out = append(out, uid)
	}
	for uid := range legacySet {
		if _, exists := onlineSet[uid]; !exists {
			if len(h.byUID[uid]) > 0 {
				out = append(out, uid)
			}
		}
	}
	h.mu.RUnlock()
	if fromUID != "" {
		out = append(out, fromUID)
	}
	return out
}

func subKey(channelID string, channelType uint8) string {
	if channelType == 2 {
		return "2:" + channelID
	}
	return "1:" + channelID
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("wshub json marshal error: %v", err)
		return json.RawMessage("{}")
	}
	return b
}
