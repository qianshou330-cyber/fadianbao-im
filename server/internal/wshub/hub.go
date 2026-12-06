package wshub

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/wukong"

	"github.com/coder/websocket"
)

// Event is the canonical JSON envelope pushed over `/ws` to connected clients
// (both the official Telegram Web A `web-client` adapter and Flutter/mobile clients).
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
	sendCh    chan []byte
	closeOnce sync.Once
	cancel    context.CancelFunc
}

func (c *ClientConn) Close(reason string) {
	c.closeOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		_ = c.conn.Close(websocket.StatusNormalClosure, reason)
		close(c.sendCh)
	})
}

// Hub is a zero-dependency native Go WebSocket broker that enables single-container
// free cloud deployment (Render / HuggingFace / Fly.io) while also bridging cleanly
// alongside WuKongIM v3.0.0 clusters on large VPS deployments.
type Hub struct {
	mu          sync.RWMutex
	byUID       map[string]map[string]*ClientConn // uid -> sessionID -> conn
	channelSubs map[string]map[string]struct{}    // "type:channelID" -> uids
	external    wukong.Messenger                  // optional WuKongIM v3.0.0 sidecar
	onPresence  func(uid string, online bool)
}

func NewHub(external wukong.Messenger) *Hub {
	return &Hub{
		byUID:       make(map[string]map[string]*ClientConn),
		channelSubs: make(map[string]map[string]struct{}),
		external:    external,
	}
}

func (h *Hub) SetPresenceHook(fn func(uid string, online bool)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onPresence = fn
}

func (h *Hub) HasExternalCluster() bool {
	return h.external != nil
}

// --- Implement wukong.Messenger interface so Server works identically in both modes ---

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
	key := subKey(channelID, channelType)
	set := make(map[string]struct{}, len(subscribers))
	for _, u := range subscribers {
		if u != "" {
			set[u] = struct{}{}
		}
	}
	h.channelSubs[key] = set
	h.mu.Unlock()

	if h.external != nil {
		return h.external.UpsertChannel(ctx, channelID, channelType, subscribers)
	}
	return nil
}

func (h *Hub) AddSubscribers(ctx context.Context, channelID string, channelType uint8, subscribers []string) error {
	h.mu.Lock()
	key := subKey(channelID, channelType)
	set, ok := h.channelSubs[key]
	if !ok {
		set = make(map[string]struct{})
		h.channelSubs[key] = set
	}
	for _, u := range subscribers {
		if u != "" {
			set[u] = struct{}{}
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
}

func (h *Hub) SendMessage(ctx context.Context, fromUID, channelID string, channelType uint8, payloadJSON []byte) error {
	// Always deliver live over built-in WebSocket hub!
	evt := Event{
		Type:        "message.event",
		ChannelID:   channelID,
		ChannelType: channelType,
		FromUID:     fromUID,
		Payload:     json.RawMessage(payloadJSON),
		Timestamp:   time.Now().UnixMilli(),
	}
	targets := h.resolveTargets(fromUID, channelID, channelType)
	h.PushToUIDs(targets, evt)

	if h.external != nil {
		return h.external.SendMessage(ctx, fromUID, channelID, channelType, payloadJSON)
	}
	return nil
}

// --- Real-time WebSocket Connection Lifecycle ---

func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request, uid, sessionID, platform string, onClientEvent func(uid, sessionID string, raw []byte)) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // CORS validated by JWT bearer/query token
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20) // 1 MB max signaling frame

	ctx, cancel := context.WithCancel(r.Context())
	cc := &ClientConn{
		UID:       uid,
		SessionID: sessionID,
		Platform:  platform,
		conn:      conn,
		sendCh:    make(chan []byte, 128),
		cancel:    cancel,
	}

	becameOnline := h.registerConn(cc)
	if becameOnline {
		h.broadcastPresence(uid, true)
	}

	// Send immediate hello frame with server timestamp & session ID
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
			case msg, ok := <-cc.sendCh:
				if !ok {
					return
				}
				wctx, wcancel := context.WithTimeout(ctx, 8*time.Second)
				err := conn.Write(wctx, websocket.MessageText, msg)
				wcancel()
				if err != nil {
					cc.Close("write_error")
					return
				}
			case <-ticker.C:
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

	// Reader loop (handles client ping, typing, WebRTC signaling)
	defer func() {
		becameOffline := h.unregisterConn(cc)
		cc.Close("disconnect")
		if becameOffline {
			h.broadcastPresence(uid, false)
		}
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if onClientEvent != nil {
			onClientEvent(uid, sessionID, data)
		}
	}
}

func (c *ClientConn) trySend(raw []byte) {
	defer func() { _ = recover() }()
	select {
	case c.sendCh <- raw:
	default:
		// Drop oldest frame if consumer is completely stalled
	}
}

func (h *Hub) registerConn(cc *ClientConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	wasEmpty := len(h.byUID[cc.UID]) == 0
	if h.byUID[cc.UID] == nil {
		h.byUID[cc.UID] = make(map[string]*ClientConn)
	}
	if old, exists := h.byUID[cc.UID][cc.SessionID]; exists {
		old.Close("replaced")
	}
	h.byUID[cc.UID][cc.SessionID] = cc
	return wasEmpty
}

func (h *Hub) unregisterConn(cc *ClientConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.byUID[cc.UID]
	if m == nil {
		return false
	}
	if cur, ok := m[cc.SessionID]; ok && cur == cc {
		delete(m, cc.SessionID)
	}
	if len(m) == 0 {
		delete(h.byUID, cc.UID)
		return true
	}
	return false
}

func (h *Hub) broadcastPresence(uid string, online bool) {
	h.mu.RLock()
	hook := h.onPresence
	h.mu.RUnlock()
	if hook != nil {
		go hook(uid, online)
	}
	h.BroadcastAll(Event{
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
	raw, err := json.Marshal(evt)
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	seen := make(map[string]struct{}, len(uids))
	for _, uid := range uids {
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		for _, cc := range h.byUID[uid] {
			cc.trySend(raw)
		}
	}
}

func (h *Hub) BroadcastAll(evt Event) {
	raw, err := json.Marshal(evt)
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, sessions := range h.byUID {
		for _, cc := range sessions {
			cc.trySend(raw)
		}
	}
}

// KickUser disconnects all live sessions for a user (used on ban or admin force-kick).
func (h *Hub) KickUser(uid, reason string) int {
	evtRaw, _ := json.Marshal(Event{
		Type:      "session.revoked",
		TargetUID: uid,
		Payload:   mustJSON(map[string]any{"reason": reason}),
		Timestamp: time.Now().UnixMilli(),
	})
	h.mu.Lock()
	sessions := h.byUID[uid]
	delete(h.byUID, uid)
	h.mu.Unlock()
	for _, cc := range sessions {
		cc.trySend(evtRaw)
		cc.Close(reason)
	}
	return len(sessions)
}

// KickSession disconnects one specific device session.
func (h *Hub) KickSession(uid, sessionID, reason string) bool {
	evtRaw, _ := json.Marshal(Event{
		Type:      "session.revoked",
		TargetUID: uid,
		Payload:   mustJSON(map[string]any{"session_id": sessionID, "reason": reason}),
		Timestamp: time.Now().UnixMilli(),
	})
	h.mu.Lock()
	m := h.byUID[uid]
	var target *ClientConn
	if m != nil {
		target = m[sessionID]
		delete(m, sessionID)
		if len(m) == 0 {
			delete(h.byUID, uid)
		}
	}
	h.mu.Unlock()
	if target != nil {
		target.trySend(evtRaw)
		target.Close(reason)
		return true
	}
	return false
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
		sessions += len(m)
	}
	return users, sessions
}

func (h *Hub) resolveTargets(fromUID, channelID string, channelType uint8) []string {
	if channelType == 1 {
		// Direct person message: channelID is peer UID (or canonical "p:uidA:uidB")
		if strings.HasPrefix(channelID, "p:") {
			parts := strings.Split(channelID, ":")
			if len(parts) == 3 {
				return []string{parts[1], parts[2]}
			}
		}
		return []string{fromUID, channelID}
	}
	// Group / Channel / Forum: look up registered subscribers
	h.mu.RLock()
	set := h.channelSubs[subKey(channelID, channelType)]
	out := make([]string, 0, len(set)+1)
	for uid := range set {
		out = append(out, uid)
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
