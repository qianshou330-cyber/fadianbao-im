package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/routesign"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
	"path/filepath"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"
)

const (
	defaultInitialPts                 = int64(1000)
	maxUnknownAuthKeyHitsPerConn      = 3
	maxUnknownAuthKeyLookupsPerIPSec  = 10
	unknownAuthKeyNegCacheMax         = 20000
	unknownAuthKeyNegCacheTTL         = 30 * time.Second
	unboundAuthKeyCacheMax            = 20000
	unboundAuthKeyCacheTTL            = 60 * time.Minute
	maxSessionsPerConn                = 8
	maxLiveSessionsPerAuthKey         = 16
	maxEnvelopeRecursionDepth         = 6
	maxContainerMessages              = 160
	maxInvokeAfterMsgs                = 64
	maxFrameDecompressedBytes         = 12 << 20 // 12 MiB per frame cumulative decompression cap
	maxMediaDimsEntries               = 10000
	maxSlowModeEntries                = 10000
	maxConcurrentUploadsPerUser       = 64
	shardedRateLimiterMaxEntries      = 20000
	maxMTProtoBatchIDs                = 200
	defaultMaxConcurrentDH            = 128
	defaultDHSemAcquireWait           = 2 * time.Second
	authCacheTTL                      = 5 * time.Second
	authCacheMaxEntries               = 8192
	maxPtsCacheEntries                = 20000
	pushWriteTimeout                  = 1500 * time.Millisecond
	ossBackedUploadTTL                = 15 * time.Minute
	sendMediaWorkerPoolSize           = 16
	sendMediaQueueCapacity            = 128
	invokeAfterWaitTimeout            = 30 * time.Second
)

var errEnvelopeLimitExceeded = errors.New("mtproto envelope limit exceeded")

// Gateway is the unified Layer 236 MTProto 2.0 server running inside im-api.
// It shares the exact PostgreSQL store, /data/media filesystem, RegisterUserWithInvite domain
// service, and real-time wshub.Hub with Web Client and Admin Console.
type Gateway struct {
	cfg      config.Config
	store    store.Store
	hub      *wshub.Hub
	apiSrv   *api.Server
	rsaKey   *rsa.PrivateKey
	cipher   crypto.Cipher
	msgIDGen *proto.MessageIDGen
	idMap    *IDMapper
	typesMap map[uint32]string

	dcID       int
	publicHost string
	publicPort int

	mu                sync.RWMutex
	authKeys          map[int64]*authKeyEntry                // bound authKeyID -> entry
	userAuthKeys      map[string]map[int64]struct{}          // P0-D6: uid -> set of bound authKeyIDs (O(1) lookup)
	permAuthKeys      map[int64]map[int64]struct{}           // P0-D6: permAuthKeyID -> set of sibling temp authKeyIDs
	unboundAuthKeys   *unboundAuthKeyCache                   // P0-D6 / P1-MTP-1: pre-login DH keys (20k / 60m LRU, no DB write until login)
	permNotFoundLogAt atomic.Int64                           // P1-MTP-1: rate-limits perm_not_found log spam
	liveSessions      map[sessionKey]*liveSession            // (authKeyID, sessionID) -> active connection
	sessionsByUser    map[string]map[sessionKey]*liveSession // uid -> sessionKey -> liveSession
	sessionsByAuthKey map[int64]map[sessionKey]*liveSession  // P0-D6: authKeyID -> active sessions (capped at 16)
	authExports       map[string]authExportEntry             // hex token -> exported user auth

	uploadsMu         sync.Mutex
	uploads           map[uploadKey]*uploadBuffer
	userUploadBytes   map[string]int64
	userUploadCount   map[string]int // P2-1 / SRV-4: concurrent active upload files per user (<= 64)
	globalUploadBytes atomic.Int64
	lastUploadSweep   atomic.Int64
	mediaDims         map[string][2]int // goFileID -> [width, height] (capped at 10k)
	mediaMetaCache    *mtMediaMetaCache

	// Round 20 / Stage 1 Iter3: Zero-copy direct-OSS upload stub bridge (uid + mtproto_file_id -> ready MediaFile)
	// and per-uploadKey direct-thumb flight serialization (pure leaf lock, never held across I/O).
	ossBackedMu         sync.Mutex
	ossBackedUploads    map[uploadKey]ossBackedUpload
	directThumbInFlight map[uploadKey]chan struct{}

	// Round 20: Short-TTL (5s) positive auth cache eliminating 2x PG queries per saveBigFilePart
	authCacheMu sync.RWMutex
	authCache   map[string]cachedAuthEntry // key: dbSid + "|" + uid

	// P1-D3 / P0-D3: sharded bounded rate limiters & negative caches
	dhLimiter          *shardedRateLimiter
	sendCodeLimiter    *shardedRateLimiter
	authFailLimiter    *shardedRateLimiter
	signUpLimiter      *shardedRateLimiter
	qrLimiter          *shardedRateLimiter
	unknownAuthKeyRate *shardedRateLimiter
	unknownAuthKeyNeg  *unknownAuthKeyNegCache
	transcribeLimiter  *shardedRateLimiter

	ptsMu      sync.Mutex
	userPts    map[string]*atomic.Int64 // uid -> monotonic personal pts
	userQts    map[string]*atomic.Int64 // uid -> monotonic personal qts (starts at 0)
	channelPts map[string]*atomic.Int64 // groupID -> monotonic channel pts
	ptsLoading map[string]chan struct{} // scopeKey -> per-scope singleflight while seeding from DB outside ptsMu

	recentSentMu     sync.Mutex
	recentSentBySess map[string]recentOrigin // msgID -> originating MTProto sessionKey + assigned channelPts

	dbStickerMu      sync.RWMutex
	dbStickerByDocID map[int64]dbStickerRef
	dbStickerBySetID map[int64]models.StickerPack
	dbStickerByShort map[string]models.StickerPack

	qrLoginMu     sync.Mutex
	qrLoginTokens map[string]*qrLoginEntry

	slowModeMu       sync.Mutex
	slowModeLastSent map[string]time.Time // "groupID:uid" -> last message time (capped at 10k)

	screenshotDebounceMu sync.Mutex
	screenshotDebounce   map[string]time.Time // "uid|channelKey" -> last screenshot notify time (3s debounce, capped at 10k)

	// v4.5 (Round 9): cached absMediaDir, PROXY/conn/DH hardening, revocation, throttled touch, routes & voice calls
	absMediaDir      string
	trustedProxyNets []*net.IPNet
	maxConns         int
	maxConnsPerIP    int
	handshakeTimeout time.Duration
	idleReadTimeout  time.Duration
	kickFlushDelay   time.Duration

	connGuardMu     sync.Mutex
	activeConns     int
	activeConnsByIP map[string]int
	dhSem           chan struct{} // P1-2: global concurrent RSA/DH handshake cap (default 128)
	dhSemWait       time.Duration // P1-2: max wait to acquire a DH concurrency slot (default 2s)

	revokedMu       sync.RWMutex
	revokedPermKeys map[int64]time.Time
	revokedSessions map[string]time.Time

	sessionTouchMu   sync.Mutex
	sessionLastTouch map[string]time.Time

	routesMu        sync.RWMutex
	routesMtime     time.Time
	routesEndpoints []routesign.Endpoint

	callsMu     sync.Mutex
	activeCalls map[int64]*mtPhoneCall
	callByUser  map[string]int64
	callSeq     atomic.Int64

	groupCallsMu      sync.RWMutex
	groupCallByID     map[int64]*mtGroupCallMeta
	groupCallByCallID map[string]*mtGroupCallMeta

	// v4.6 (Round 10): Persistent PTS pruning counter, serialized per-channel bridge workers,
	// and 5-minute (uid, random_id) send idempotency cache.
	bridgeMu        sync.RWMutex
	bridgeShards    [ptsBridgeShardCount]chan func()
	bridgeCloseOnce sync.Once
	bridgeClosed    atomic.Bool
	bridgeWG        sync.WaitGroup
	randIDMu        sync.Mutex
	randIDCache     map[string]randIDCacheEntry
	randIDInFlight  map[string]*randIDFlight
	ptsWrites       atomic.Int64

	// v4.6.3 (Round 12): short-TTL per-user privacy map cache avoiding 14x redundant SQL queries on startup
	privacyCacheMu sync.RWMutex
	privacyCache   map[string]cachedPrivacyEntry

	// v4.6.5 (Round 14) / v4.6.20 (SRV-2b): 64-shard per-viewer DM push & per-channel album persistence locks, 10s group create dedup, 10s status push throttle
	userPushMu         [userPushShardCount]sync.Mutex
	channelPushMu      [userPushShardCount]sync.Mutex
	groupCreateDedupMu sync.Mutex
	groupCreateDedup   map[string]groupCreateDedupEntry
	statusPushMu       sync.Mutex
	statusLastPush     map[string]statusThrottleEntry

	// v4.6.15 (Round 24): bounded 30s media ACL cache (SRV-08) & 60s group video avatar negative cache (SRV-09)
	mediaACLMu            sync.RWMutex
	mediaACLCache         map[string]cachedMediaACLEntry
	videoAvatarMissMu     sync.RWMutex
	videoAvatarMissCache  map[string]time.Time

	// v4.6.21 (Round 29): Real 2FA SRP challenge cache, bounded takeout sessions, cached fallback API server, group call comment rate limits
	srpCache                 *models.SRPChallengeCache
	takeoutMu                sync.Mutex
	takeoutSessions          map[int64]takeoutSessionEntry
	fallbackAPISrvOnce       sync.Once
	fallbackAPISrv           *api.Server
	mtGroupCallCommentRateMu sync.Mutex
	mtGroupCallCommentRate   map[string][]time.Time

	ptsCounter atomic.Int64
	seqCounter atomic.Int64
	qtsCounter atomic.Int64
	editSeq    atomic.Int64
}

type cachedMediaACLEntry struct {
	allowed   bool
	expiresAt time.Time
}

type cachedAuthEntry struct {
	user      models.User
	uid       string
	dbSid     string
	expiresAt time.Time
}

type ossBackedUpload struct {
	UID             string
	MediaFile       *models.MediaFile
	IsolatedByThumb map[string]*models.MediaFile // key: "kind:thumbFID" for isolateDirectThumb 60s idempotency (SRV-3)
	ExpiresAt       time.Time
}

type cachedPrivacyEntry struct {
	rules     map[string]models.PrivacyRule
	expiresAt time.Time
}

type qrLoginEntry struct {
	Token               []byte
	WaiterSession       *liveSession
	WaiterPermAuthKeyID int64
	IsWebOrigin         bool
	AcceptedUID         string
	ExpiresAt           time.Time
}

type takeoutSessionEntry struct {
	UID               string    `json:"uid"`
	Contacts          bool      `json:"contacts"`
	MessageUsers      bool      `json:"message_users"`
	MessageChats      bool      `json:"message_chats"`
	MessageMegagroups bool      `json:"message_megagroups"`
	MessageChannels   bool      `json:"message_channels"`
	Files             bool      `json:"files"`
	FileMaxSize       int64     `json:"file_max_size"`
	CreatedAt         time.Time `json:"created_at"`
	ExpiresAt         time.Time `json:"expires_at"`
}

type sessionKey struct {
	authKeyID uint64
	sessionID int64
}

type recentOrigin struct {
	Key        sessionKey
	ChannelPts int
}

type authExportEntry struct {
	UserUID     string
	TGUserID    int64
	Unconfirmed bool
	ExpiresAt   time.Time
}

type authKeyEntry struct {
	Key           crypto.AuthKey
	KeyID64       int64
	PermAuthKeyID int64 // non-zero when this is a PFS temporary key bound to a permanent key
	IsTemp        bool
	ExpiresIn     int
	CreatedAt     time.Time
	bindCh        chan struct{} // closed under g.mu once temp key binds or authenticates
	UserUID       string
	Layer         int
	Salt          int64
	APIID         int
	DeviceModel   string
	SystemVersion string
	AppVersion    string
	LangPack      string
	Platform      string
}

func closeTempBindLocked(e *authKeyEntry) {
	if e != nil && e.bindCh != nil {
		close(e.bindCh)
		e.bindCh = nil
	}
}

type liveSession struct {
	SessionID     int64
	AuthKeyID64   int64
	AuthKey       crypto.AuthKey
	Salt          int64
	UserUID       string
	Pending2FAUID string
	Layer         int
	Conn          *mtConn
	APIID         int
	DeviceModel   string
	SystemVersion string
	AppVersion    string
	LangPack      string
	Platform      string
	CreatedAt     time.Time
	DBSessionID   string

	withoutUpdates          atomic.Bool
	seenUpdatesRPC          atomic.Bool
	seenWithoutUpdatesMedia atomic.Bool
	clientOffline           atomic.Bool
	mu                      sync.Mutex
	sendMu                  sync.Mutex // serializes seqNo+msgID allocation & encrypted socket write for concurrent media workers
	seqNo                   int32
	sentCreated             bool
	msgStates               map[int64]byte // msgID -> mt.MsgsStateInfo status byte (3=received, 4=answered)
}

func (s *liveSession) setClientOffline(offline bool) {
	if s == nil {
		return
	}
	s.clientOffline.Store(offline)
}

func (s *liveSession) isClientOffline() bool {
	if s == nil {
		return false
	}
	return s.clientOffline.Load()
}

func (s *liveSession) setClientMeta(apiID int, deviceModel, systemVersion, appVersion, langPack string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if apiID > 0 {
		s.APIID = apiID
	}
	if deviceModel != "" {
		s.DeviceModel = deviceModel
	}
	if systemVersion != "" {
		s.SystemVersion = systemVersion
	}
	if appVersion != "" {
		s.AppVersion = appVersion
	}
	if langPack != "" {
		s.LangPack = langPack
	}
	if s.Platform == "" {
		lp := strings.ToLower(langPack)
		sv := strings.ToLower(systemVersion)
		switch {
		case lp == "ios" || strings.Contains(sv, "ios") || strings.Contains(sv, "iphone") || strings.Contains(sv, "ipad"):
			s.Platform = "iOS"
		case lp == "android" || strings.Contains(sv, "android") || strings.Contains(sv, "sdk"):
			s.Platform = "Android"
		case strings.Contains(sv, "mac") || strings.Contains(sv, "darwin"):
			s.Platform = "macOS"
		case strings.Contains(sv, "linux"):
			s.Platform = "Linux"
		case strings.Contains(sv, "win"):
			s.Platform = "Windows"
		case lp == "tdesktop":
			s.Platform = "Desktop"
		}
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now()
	}
	s.mu.Unlock()
}

func (s *liveSession) getClientMeta() (apiID int, deviceModel, systemVersion, appVersion, platform string, createdAt time.Time, dbSessID string) {
	if s == nil {
		return 0, "", "", "", "", time.Time{}, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.APIID, s.DeviceModel, s.SystemVersion, s.AppVersion, s.Platform, s.CreatedAt, s.DBSessionID
}

func (s *liveSession) getDeviceInfo() (deviceModel, systemVersion string) {
	if s == nil {
		return "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.DeviceModel, s.SystemVersion
}

func (s *liveSession) setDBSessionID(sid string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.DBSessionID = sid
	s.mu.Unlock()
}

func (s *liveSession) key() sessionKey {
	if s == nil {
		return sessionKey{}
	}
	return sessionKey{authKeyID: uint64(s.AuthKeyID64), sessionID: s.SessionID}
}

func (s *liveSession) getConn() *mtConn {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	c := s.Conn
	s.mu.Unlock()
	return c
}

func (s *liveSession) setConn(c *mtConn) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.Conn = c
	s.mu.Unlock()
}

func (s *liveSession) getUserUID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	u := s.UserUID
	s.mu.Unlock()
	return u
}

func (s *liveSession) setUserUID(u string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.UserUID = u
	s.Pending2FAUID = ""
	s.mu.Unlock()
}

func (s *liveSession) getPending2FAUID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	u := s.Pending2FAUID
	s.mu.Unlock()
	return u
}

func (s *liveSession) setPending2FAUID(u string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.Pending2FAUID = u
	s.mu.Unlock()
}

func (s *liveSession) getLayer() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	l := s.Layer
	s.mu.Unlock()
	return l
}

func (s *liveSession) setLayer(l int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.Layer = l
	s.mu.Unlock()
}

func (s *liveSession) nextSeqNo(contentRelated bool) int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.seqNo
	if contentRelated {
		s.seqNo++
		return n*2 + 1
	}
	return n * 2
}

type connMediaPool struct {
	sem chan struct{}
	wg  sync.WaitGroup
}

func newConnMediaPool(maxWorkers int) *connMediaPool {
	if maxWorkers <= 0 {
		maxWorkers = connMediaWorkerPoolSize
	}
	return &connMediaPool{sem: make(chan struct{}, maxWorkers)}
}

func (p *connMediaPool) submit(fn func()) {
	if p == nil {
		fn()
		return
	}
	p.sem <- struct{}{}
	p.wg.Add(1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[mtproto] mediaPool worker panic recovered: %v\n%s", rec, debug.Stack())
			}
			<-p.sem
			p.wg.Done()
		}()
		fn()
	}()
}

func (p *connMediaPool) wait() {
	if p != nil {
		p.wg.Wait()
	}
}

// connSendMediaPool is a lazy-worker non-blocking bounded async execution pool (SRV-1a)
// for media send/upload RPCs. Workers spawn on demand up to maxWorkers and exit cleanly when
// the bounded FIFO queue drains; trySubmit never blocks the caller TCP read loop.
type connSendMediaPool struct {
	mu         sync.Mutex
	closed     bool
	maxWorkers int
	maxQueue   int
	active     int
	queue      []func()
	head       int
	count      int
	wg         sync.WaitGroup
}

func newConnSendMediaPool(maxWorkers, maxQueue int) *connSendMediaPool {
	if maxWorkers <= 0 {
		maxWorkers = sendMediaWorkerPoolSize
	}
	if maxQueue < 0 {
		maxQueue = sendMediaQueueCapacity
	}
	return &connSendMediaPool{
		maxWorkers: maxWorkers,
		maxQueue:   maxQueue,
	}
}

func (p *connSendMediaPool) trySubmit(fn func()) bool {
	if p == nil {
		if fn != nil {
			fn()
		}
		return true
	}
	if fn == nil {
		return true
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false
	}
	if p.active < p.maxWorkers && p.count == 0 {
		p.active++
		p.wg.Add(1)
		p.mu.Unlock()
		go p.runWorker(fn)
		return true
	}
	if p.count >= p.maxQueue {
		p.mu.Unlock()
		return false
	}
	if p.queue == nil {
		p.queue = make([]func(), p.maxQueue)
	}
	tail := (p.head + p.count) % p.maxQueue
	p.queue[tail] = fn
	p.count++
	if p.active < p.maxWorkers {
		next := p.queue[p.head]
		p.queue[p.head] = nil
		p.head = (p.head + 1) % p.maxQueue
		p.count--
		p.active++
		p.wg.Add(1)
		p.mu.Unlock()
		go p.runWorker(next)
		return true
	}
	p.mu.Unlock()
	return true
}

func (p *connSendMediaPool) runWorker(first func()) {
	defer p.wg.Done()
	task := first
	for {
		if task != nil {
			func(fn func()) {
				defer func() {
					if rec := recover(); rec != nil {
						log.Printf("[mtproto] sendMediaPool worker panic recovered: %v\n%s", rec, debug.Stack())
					}
				}()
				fn()
			}(task)
		}
		p.mu.Lock()
		if p.count == 0 {
			p.active--
			p.mu.Unlock()
			return
		}
		task = p.queue[p.head]
		p.queue[p.head] = nil
		p.head = (p.head + 1) % p.maxQueue
		p.count--
		p.mu.Unlock()
	}
}

func (p *connSendMediaPool) closeAndWait() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.wg.Wait()
}

// connRPCTracker tracks per-connection in-flight RPC msg_ids so InvokeAfterMsg / InvokeAfterMsgs
// strictly serialize dependent RPCs (e.g., over-10 album Group 1 -> Group 2) with bounded 30s wait.
type connRPCTracker struct {
	mu       sync.Mutex
	inFlight map[int64]chan struct{}
}

func newConnRPCTracker() *connRPCTracker {
	return &connRPCTracker{
		inFlight: make(map[int64]chan struct{}, 32),
	}
}

func (t *connRPCTracker) begin(msgID int64) func() {
	if t == nil || msgID == 0 {
		return func() {}
	}
	ch := make(chan struct{})
	t.mu.Lock()
	if t.inFlight == nil {
		t.inFlight = make(map[int64]chan struct{}, 32)
	}
	t.inFlight[msgID] = ch
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if cur, ok := t.inFlight[msgID]; ok && cur == ch {
				delete(t.inFlight, msgID)
			}
			t.mu.Unlock()
			close(ch)
		})
	}
}

func (t *connRPCTracker) wait(ctx context.Context, selfMsgID int64, depIDs ...int64) error {
	if t == nil || len(depIDs) == 0 {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return errRequestCanceled
	}
	var deadline time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for _, depID := range depIDs {
		if depID == 0 || depID == selfMsgID {
			continue
		}
		t.mu.Lock()
		ch := t.inFlight[depID]
		t.mu.Unlock()
		if ch == nil {
			continue
		}
		if ctx != nil && ctx.Err() != nil {
			return errRequestCanceled
		}
		select {
		case <-ch:
			continue
		default:
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(invokeAfterWaitTimeout)
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil
		}
		if timer == nil {
			timer = time.NewTimer(rem)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(rem)
		}
		if ctx != nil {
			select {
			case <-ch:
			case <-ctx.Done():
				return errRequestCanceled
			case <-timer.C:
				return nil
			}
		} else {
			select {
			case <-ch:
			case <-timer.C:
				return nil
			}
		}
	}
	return nil
}

func (t *connRPCTracker) hasAnyActive() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	n := len(t.inFlight)
	t.mu.Unlock()
	return n > 0
}

func (t *connRPCTracker) hasAnyInFlight(selfMsgID int64, depIDs ...int64) bool {
	if t == nil || len(depIDs) == 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, depID := range depIDs {
		if depID != 0 && depID != selfMsgID && t.inFlight[depID] != nil {
			return true
		}
	}
	return false
}

func isMessageContainerPayload(raw []byte) bool {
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
		case proto.MessageContainerTypeID:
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
		default:
			return false
		}
	}
	return false
}

func (g *Gateway) sendPoolSaturatedFloodWait(r *reqCtx, baseCtx context.Context) {
	if g == nil || r == nil {
		return
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if baseCtx.Err() != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(baseCtx, pushWriteTimeout)
	defer cancel()
	errReq := *r
	errReq.ctx = writeCtx
	_ = g.sendRPCError(&errReq, 420, "FLOOD_WAIT_3")
}

type reqCtx struct {
	ctx               context.Context
	connCtx           context.Context
	closeConn         func()
	session           *liveSession
	reqConn           *mtConn
	msgID             int64
	buf               *bin.Buffer
	mediaPool         *connMediaPool
	sendMediaPool     *connSendMediaPool
	rpcTracker        *connRPCTracker
	finishSelf        func()
	withoutUpdates    bool
	depth             int
	decompressedBytes *atomic.Int64
	takeoutID         int64
}

// uploadKey scopes in-flight upload.saveFilePart chunks by authenticated UploaderUID + FileID
// so official Telegram Desktop's separate upload connections (ShiftUploadDcId) share parts
// seamlessly with the main session connection calling messages.uploadMedia / messages.sendMedia.
type uploadKey struct {
	UploaderUID string
	FileID      int64
}

type uploadPartLoc struct {
	offset int64
	length int
}

type uploadBuffer struct {
	ioMu           sync.RWMutex // RLock for concurrent WriteAt; Lock for Close/Rename/cleanup (strict lock order: ioMu -> mu)
	mu             sync.Mutex   // protects parts, partLocs, spillFile, spillPath, spillWriteOff, directLayout, totalParts, totalBytes, lastActiveAt
	parts          map[int][]byte
	partLocs       map[int]uploadPartLoc
	spillFile      *os.File
	spillPath      string
	spillWriteOff  int64
	directLayout   bool
	directPartSz   int
	irregularPart  bool
	totalParts     int
	totalBytes     int64
	committing     int  // guarded by Gateway.uploadsMu
	inFlight       int  // guarded by Gateway.uploadsMu
	releasePending bool // guarded by Gateway.uploadsMu (SRV-3: deferred release queued while committing/inFlight > 0)
	createdAt      time.Time
	lastActiveAt   time.Time
}

func (b *uploadBuffer) cleanup() {
	if b == nil {
		return
	}
	b.parts = nil
	b.partLocs = nil
	if b.spillFile != nil {
		_ = b.spillFile.Close()
		b.spillFile = nil
	}
	if b.spillPath != "" {
		_ = os.Remove(b.spillPath)
		b.spillPath = ""
	}
}

// Options configures optional overrides (used in tests and embedded startup).
type Options struct {
	RSAKey     *rsa.PrivateKey
	PublicHost string
	PublicPort int
	DCID       int
}

func NewGateway(cfg config.Config, st store.Store, hub *wshub.Hub, apiSrv *api.Server, opts *Options) (*Gateway, error) {
	var priv *rsa.PrivateKey
	if opts != nil && opts.RSAKey != nil {
		priv = opts.RSAKey
	} else {
		k, err := loadRSAPrivateKey(cfg.MTProtoRSAPrivateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load MTProto RSA private key (%s): %w", cfg.MTProtoRSAPrivateKeyFile, err)
		}
		priv = k
	}

	dcID := 1
	pubHost := cfg.MTProtoPublicHost
	pubPort := cfg.MTProtoPublicPort
	if opts != nil {
		if opts.DCID > 0 {
			dcID = opts.DCID
		}
		if opts.PublicHost != "" {
			pubHost = opts.PublicHost
		}
		if opts.PublicPort > 0 {
			pubPort = opts.PublicPort
		}
	}
	if pubHost == "" {
		pubHost = "127.0.0.1"
	}
	if pubPort <= 0 {
		pubPort = 18802
	}

	absMediaDir := ""
	if strings.TrimSpace(cfg.MediaDir) != "" {
		if abs, err := filepath.Abs(cfg.MediaDir); err == nil {
			absMediaDir = abs
		}
	}
	maxConns := cfg.MTProtoMaxConns
	if maxConns <= 0 {
		maxConns = 10000
	}
	maxConnsPerIP := cfg.MTProtoMaxConnsPerIP
	if maxConnsPerIP <= 0 {
		maxConnsPerIP = 256
	}

	accessHashSecret := strings.TrimSpace(cfg.AccessHashSecret)
	if accessHashSecret == "" {
		accessHashSecret = cfg.JWTSecret
	}

	g := &Gateway{
		cfg:                cfg,
		store:              st,
		hub:                hub,
		apiSrv:             apiSrv,
		rsaKey:             priv,
		cipher:             crypto.NewServerCipher(rand.Reader),
		msgIDGen:           proto.NewMessageIDGen(clock.System.Now),
		idMap:              NewIDMapper(accessHashSecret),
		typesMap:           tg.TypesMap(),
		dcID:               dcID,
		publicHost:         pubHost,
		publicPort:         pubPort,
		authKeys:           make(map[int64]*authKeyEntry),
		userAuthKeys:       make(map[string]map[int64]struct{}),
		permAuthKeys:       make(map[int64]map[int64]struct{}),
		unboundAuthKeys:    newUnboundAuthKeyCache(unboundAuthKeyCacheMax, unboundAuthKeyCacheTTL),
		liveSessions:       make(map[sessionKey]*liveSession),
		sessionsByUser:     make(map[string]map[sessionKey]*liveSession),
		sessionsByAuthKey:  make(map[int64]map[sessionKey]*liveSession),
		authExports:        make(map[string]authExportEntry),
		uploads:            make(map[uploadKey]*uploadBuffer),
		userUploadBytes:    make(map[string]int64),
		userUploadCount:    make(map[string]int),
		mediaDims:          make(map[string][2]int),
		mediaMetaCache:     newMTMediaMetaCache(mtMediaCacheCapacity),
		ossBackedUploads:   make(map[uploadKey]ossBackedUpload),
		authCache:          make(map[string]cachedAuthEntry),
		dhLimiter:          newShardedRateLimiter(shardedRateLimiterMaxEntries),
		sendCodeLimiter:    newShardedRateLimiter(shardedRateLimiterMaxEntries),
		authFailLimiter:    newShardedRateLimiter(shardedRateLimiterMaxEntries),
		signUpLimiter:      newShardedRateLimiter(shardedRateLimiterMaxEntries),
		qrLimiter:          newShardedRateLimiter(shardedRateLimiterMaxEntries),
		unknownAuthKeyRate: newShardedRateLimiter(shardedRateLimiterMaxEntries),
		unknownAuthKeyNeg:  newUnknownAuthKeyNegCache(unknownAuthKeyNegCacheMax, unknownAuthKeyNegCacheTTL),
		transcribeLimiter:  newShardedRateLimiter(shardedRateLimiterMaxEntries),
		userPts:            make(map[string]*atomic.Int64),
		userQts:            make(map[string]*atomic.Int64),
		channelPts:         make(map[string]*atomic.Int64),
		ptsLoading:         make(map[string]chan struct{}),
		recentSentBySess:   make(map[string]recentOrigin),
		dbStickerByDocID:   make(map[int64]dbStickerRef),
		dbStickerBySetID:   make(map[int64]models.StickerPack),
		dbStickerByShort:   make(map[string]models.StickerPack),
		qrLoginTokens:      make(map[string]*qrLoginEntry),
		slowModeLastSent:   make(map[string]time.Time),
		screenshotDebounce: make(map[string]time.Time),
		absMediaDir:        absMediaDir,
		trustedProxyNets:   parseTrustedCIDRs(cfg.TrustedProxyCIDRs),
		maxConns:           maxConns,
		maxConnsPerIP:      maxConnsPerIP,
		handshakeTimeout:   defaultMTProtoHandshakeTimeout,
		idleReadTimeout:    defaultMTProtoIdleReadTimeout,
		kickFlushDelay:     defaultKickFlushDelay,
		activeConnsByIP:    make(map[string]int),
		dhSem:              make(chan struct{}, defaultMaxConcurrentDH),
		dhSemWait:          defaultDHSemAcquireWait,
		revokedPermKeys:    make(map[int64]time.Time),
		revokedSessions:    make(map[string]time.Time),
		sessionLastTouch:   make(map[string]time.Time),
		activeCalls:        make(map[int64]*mtPhoneCall),
		callByUser:         make(map[string]int64),
		randIDCache:        make(map[string]randIDCacheEntry),
		groupCreateDedup:   make(map[string]groupCreateDedupEntry),
		statusLastPush:     make(map[string]statusThrottleEntry),
		srpCache:           models.NewSRPChallengeCache(),
		takeoutSessions:    make(map[int64]takeoutSessionEntry),
	}
	if apiSrv != nil {
		apiSrv.SetRound29MTProtoHooks(api.Round29MTProtoHooks{
			OnWelcomeDeliver:          g.pushWelcomeMessagesToUser,
			OnGroupMemberRank:         g.broadcastMTProtoParticipantRank,
			OnGroupCallComment:        g.broadcastMTProtoGroupCallComment,
			OnGroupCallCommentDeleted: g.broadcastMTProtoGroupCallCommentDeleted,
			OnPollUpdated:             g.broadcastMTProtoPollUpdated,
		})
	}
	g.startBridgeWorkers()
	g.lastUploadSweep.Store(time.Now().Unix())
	g.ptsCounter.Store(100)
	g.seqCounter.Store(1)
	g.qtsCounter.Store(0)
	g.callSeq.Store(time.Now().UnixNano() & 0x7fffffffff)
	g.loadSignedRoutesFile()

	g.idMap.SeedFromStore(context.Background(), st)
	if hub != nil {
		hub.AddEventListener(g.onHubEvent)
	}
	if apiSrv != nil {
		apiSrv.SetMTProtoOnlineChecker(g.IsUserOnline)
		apiSrv.SetMTProtoActiveSessionChecker(g.HasLiveNonAuxSession)
		apiSrv.SetMTProtoActiveIOSChecker(g.HasLiveIOSForegroundSession)
		apiSrv.SetMTProtoIDResolvers(
			func(ctx context.Context, uid string) int64 { return g.idMap.UserID(ctx, g.store, uid) },
			func(ctx context.Context, gid string) int64 { return g.idMap.GroupID(ctx, g.store, gid) },
		)
		apiSrv.SetMTProtoCallBridge(g)
		apiSrv.SetPrivacyUpdatedHook(g.InvalidatePrivacyCache)
		apiSrv.SetDirectUploadReadyHook(g.RegisterDirectUploadMedia)
		apiSrv.SetAuthCacheInvalidator(g.InvalidateAuthCacheForUser, g.InvalidateAuthCacheForSession)
	}
	api.RegisterMediaUpdatedHook(g.InvalidateOrUpdateMediaCache)
	return g, nil
}

// HasLiveNonAuxSession reports whether uid currently has at least one live non-auxiliary MTProto session.
func (g *Gateway) HasLiveNonAuxSession(uid string) bool {
	if uid == "" {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, sess := range g.sessionsByUser[uid] {
		if sess != nil && !isAuxiliaryMediaOnlySession(sess) {
			return true
		}
	}
	return false
}

// HasLiveIOSForegroundSession reports whether uid currently has an active non-auxiliary iOS MTProto session.
// Used by APNs suppression (R18-D4) so Desktop/Android/Web online sessions never suppress iOS push notifications.
func (g *Gateway) HasLiveIOSForegroundSession(uid string) bool {
	if uid == "" {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, sess := range g.sessionsByUser[uid] {
		if sess == nil || isAuxiliaryMediaOnlySession(sess) || sess.isClientOffline() {
			continue
		}
		_, devModel, sysVer, _, plat, _, _ := sess.getClientMeta()
		sess.mu.Lock()
		lp := strings.ToLower(strings.TrimSpace(sess.LangPack))
		sess.mu.Unlock()
		pLow := strings.ToLower(strings.TrimSpace(plat))
		dLow := strings.ToLower(strings.TrimSpace(devModel))
		sLow := strings.ToLower(strings.TrimSpace(sysVer))
		if pLow == "ios" || lp == "ios" ||
			strings.Contains(dLow, "iphone") || strings.Contains(dLow, "ipad") || strings.Contains(dLow, "ipod") ||
			strings.Contains(sLow, "ios") || strings.Contains(sLow, "iphone") || strings.Contains(sLow, "ipad") {
			return true
		}
	}
	return false
}

// OnlineUserCount returns the number of unique authenticated users currently online via MTProto.
func (g *Gateway) OnlineUserCount() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	count := 0
	for uid, m := range g.sessionsByUser {
		if uid != "" && len(m) > 0 {
			count++
		}
	}
	return count
}

type dcCtxKeyType struct{}

var dcCtxKey dcCtxKeyType

func withSessionDC(ctx context.Context, dcID int) context.Context {
	if dcID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, dcCtxKey, dcID)
}

func (g *Gateway) dcFromCtx(ctx context.Context) int {
	if ctx != nil {
		if dc, ok := ctx.Value(dcCtxKey).(int); ok && dc > 0 {
			return dc
		}
	}
	return g.dcID
}

func (g *Gateway) connDC(sess *liveSession) int {
	if c := sess.getConn(); c != nil && c.dcID > 0 {
		return c.dcID
	}
	return g.dcID
}

func (g *Gateway) sessionDC(r *reqCtx) int {
	if r != nil {
		if c := r.session.getConn(); c != nil && c.dcID > 0 {
			return c.dcID
		}
		if dc := g.dcFromCtx(r.ctx); dc > 0 {
			return dc
		}
	}
	return g.dcID
}

// ptsBaseline returns the fixed initial PTS baseline (1000) for newly created scopes.
// v4.6.5: NEVER couple PTS baseline to globally growing MaxMTProtoMsgID — doing so caused
// cold restarts to jump persisted scope PTS forward and create permanent sync holes!
func (g *Gateway) ptsBaseline() int64 {
	return defaultInitialPts
}

func (g *Gateway) isFeatureAllowed(ctx context.Context, me *models.User, key string) bool {
	if g.store == nil {
		return true
	}
	settings, err := g.store.GetSettings(ctx)
	if err != nil {
		return true
	}
	if key == "allow_voice_call" {
		role := models.RoleMember
		if me != nil {
			role = me.Role
		}
		return models.CanInitiateVoiceCall(settings, role)
	}
	if !models.IsGlobalNonBypassFlag(key) && me != nil && models.IsAdminRole(me.Role) && settings.AdminBypassFlags {
		return true
	}
	return settings.Features.IsEnabled(key)
}

func (g *Gateway) isGlobalProtectContentActiveForViewer(ctx context.Context, viewerUID string) bool {
	if g.store == nil {
		return false
	}
	settings, err := g.store.GetSettings(ctx)
	if err != nil || !settings.Features.GlobalProtectContent {
		return false
	}
	if viewerUID != "" && settings.AdminBypassFlags {
		if u, err := g.store.GetUserByUID(ctx, viewerUID); err == nil && u != nil && models.IsAdminRole(u.Role) {
			return false
		}
	}
	return true
}

func (g *Gateway) isOnlinePresenceAllowedForViewer(ctx context.Context, viewerUID string) bool {
	if g.store == nil {
		return true
	}
	settings, err := g.store.GetSettings(ctx)
	if err != nil || settings.Features.AllowOnlinePresence {
		return true
	}
	if viewerUID != "" && settings.AdminBypassFlags {
		if u, err := g.store.GetUserByUID(ctx, viewerUID); err == nil && u != nil && models.IsAdminRole(u.Role) {
			return true
		}
	}
	return false
}

func (g *Gateway) shouldRetainRecalledForViewer(ctx context.Context, settings models.SystemSettings, viewerUID string) bool {
	if models.EffectiveAntiRecallMode(settings) != models.AntiRecallModeKeepWithNotice {
		return false
	}
	switch settings.AntiRecallPolicy {
	case models.PolicyAllUsers:
		return true
	case models.PolicyAdminsOnly:
		if viewerUID == "" || g.store == nil {
			return false
		}
		u, err := g.store.GetUserByUID(ctx, viewerUID)
		return err == nil && u != nil && models.IsAdminRole(u.Role)
	default:
		return false
	}
}

func (g *Gateway) groupMemberUIDs(ctx context.Context, groupID string, fallback []string) []string {
	if g.store != nil && groupID != "" {
		if uids, err := g.store.ListGroupMemberUIDs(ctx, groupID); err == nil && len(uids) > 0 {
			return uids
		}
	}
	return fallback
}

func (g *Gateway) getOrLoadPtsCounter(target map[string]*atomic.Int64, key, scopeKey string) *atomic.Int64 {
	for {
		g.ptsMu.Lock()
		if c, ok := target[key]; ok {
			g.ptsMu.Unlock()
			return c
		}
		if g.ptsLoading == nil {
			g.ptsLoading = make(map[string]chan struct{})
		}
		if waitCh, loading := g.ptsLoading[scopeKey]; loading {
			g.ptsMu.Unlock()
			<-waitCh
			continue
		}
		done := make(chan struct{})
		g.ptsLoading[scopeKey] = done
		g.ptsMu.Unlock()

		// Seed from persistent DB OUTSIDE global ptsMu so slow DB queries never stall other scopes.
		seed := g.seedScopePts(scopeKey)

		g.ptsMu.Lock()
		delete(g.ptsLoading, scopeKey)
		close(done)
		if c, ok := target[key]; ok {
			g.ptsMu.Unlock()
			return c
		}
		if len(target) >= maxPtsCacheEntries {
			// Evict ~25% of cached entries; DB mtproto_pts_state remains authoritative on next reload.
			evictTarget := maxPtsCacheEntries / 4
			evicted := 0
			for k := range target {
				delete(target, k)
				evicted++
				if evicted >= evictTarget {
					break
				}
			}
		}
		c := &atomic.Int64{}
		c.Store(seed)
		target[key] = c
		g.ptsMu.Unlock()
		return c
	}
}

func (g *Gateway) getUserPtsCounter(uid string) *atomic.Int64 {
	return g.getOrLoadPtsCounter(g.userPts, uid, userPtsScope(uid))
}

func (g *Gateway) currentUserPts(uid string) int {
	return int(g.getUserPtsCounter(uid).Load())
}

func (g *Gateway) getUserQtsCounter(uid string) *atomic.Int64 {
	g.ptsMu.Lock()
	if g.userQts == nil {
		g.userQts = make(map[string]*atomic.Int64)
	}
	g.ptsMu.Unlock()
	return g.getOrLoadPtsCounter(g.userQts, uid, userQtsScope(uid))
}

func (g *Gateway) currentUserQts(uid string) int {
	return int(g.getUserQtsCounter(uid).Load())
}

func (g *Gateway) nextUserPts(uid string) int {
	return g.advanceUserPtsLogged(context.Background(), uid, 1, nil)
}

func (g *Gateway) addUserPts(uid string, delta int) int {
	if delta <= 0 {
		delta = 1
	}
	return g.advanceUserPtsLogged(context.Background(), uid, delta, nil)
}

func (g *Gateway) getChannelPtsCounter(gid string) *atomic.Int64 {
	return g.getOrLoadPtsCounter(g.channelPts, gid, channelPtsScope(gid))
}

func (g *Gateway) currentChannelPts(gid string) int {
	return int(g.getChannelPtsCounter(gid).Load())
}

func (g *Gateway) nextChannelPts(gid string) int {
	return g.advanceChannelPtsLogged(context.Background(), gid, 1, nil)
}

func (g *Gateway) addChannelPts(gid string, delta int) int {
	if delta <= 0 {
		delta = 1
	}
	return g.advanceChannelPtsLogged(context.Background(), gid, delta, nil)
}

func (g *Gateway) setMediaDims(goFileID string, w, h int) {
	if goFileID == "" || w <= 0 || h <= 0 {
		return
	}
	g.uploadsMu.Lock()
	if _, exists := g.mediaDims[goFileID]; !exists && len(g.mediaDims) >= maxMediaDimsEntries {
		// Evict a quarter of cached dimensions to maintain bounded memory
		drop := maxMediaDimsEntries / 4
		for k := range g.mediaDims {
			delete(g.mediaDims, k)
			drop--
			if drop <= 0 {
				break
			}
		}
	}
	g.mediaDims[goFileID] = [2]int{w, h}
	g.uploadsMu.Unlock()
}

func (g *Gateway) getMediaDims(goFileID string) (int, int) {
	if goFileID == "" {
		return 0, 0
	}
	g.uploadsMu.Lock()
	d, ok := g.mediaDims[goFileID]
	g.uploadsMu.Unlock()
	if ok && d[0] > 0 && d[1] > 0 {
		return d[0], d[1]
	}
	if g.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		mf, err := g.getMediaFileCached(ctx, goFileID)
		cancel()
		if err == nil && mf != nil && mf.Width > 0 && mf.Height > 0 {
			g.setMediaDims(goFileID, mf.Width, mf.Height)
			return mf.Width, mf.Height
		}
	}
	return d[0], d[1]
}

func (g *Gateway) markOriginSession(msgID string, sk sessionKey, channelPts int) {
	if msgID == "" || (sk == (sessionKey{}) && channelPts == 0) {
		return
	}
	g.recentSentMu.Lock()
	if len(g.recentSentBySess) > 4096 {
		g.recentSentBySess = make(map[string]recentOrigin, 256)
	}
	g.recentSentBySess[msgID] = recentOrigin{Key: sk, ChannelPts: channelPts}
	g.recentSentMu.Unlock()
}

func (g *Gateway) originForMsg(msgID string) recentOrigin {
	if msgID == "" {
		return recentOrigin{}
	}
	g.recentSentMu.Lock()
	orig := g.recentSentBySess[msgID]
	g.recentSentMu.Unlock()
	return orig
}

func loadRSAPrivateKey(path string) (*rsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("invalid PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	anyKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaK, ok := anyKey.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("PEM key is not RSA")
	}
	return rsaK, nil
}

// ListenAndServe starts accepting MTProto 2.0 TCP connections on addr until ctx is cancelled.
func (g *Gateway) ListenAndServe(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Printf("发电报 MTProto 2.0 Gateway (Layer %d, DC=%d) listening on %s (advertised %s:%d)",
		tg.Layer, g.dcID, ln.Addr().String(), g.publicHost, g.publicPort)
	return g.Serve(ctx, ln)
}

func (g *Gateway) Serve(ctx context.Context, ln net.Listener) error {
	defer ln.Close()
	defer g.cleanupAllUploads()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		raw, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		if tc, ok := raw.(*net.TCPConn); ok {
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(30 * time.Second)
			_ = tc.SetNoDelay(true)
			_ = tc.SetReadBuffer(4 << 20)
			_ = tc.SetWriteBuffer(4 << 20)
		}
		// P0-D2: Acquire global (and non-proxy per-IP) slot immediately on Accept BEFORE handshake/goroutine spawn!
		rawIP := remoteIPFromAddr(raw.RemoteAddr())
		trackedIP, ok := g.acquirePreHandshakeSlot(rawIP, g.isTrustedProxyAddr(raw.RemoteAddr()))
		if !ok {
			log.Printf("[mtproto] pre-handshake connection cap exceeded remote=%s", rawIP)
			_ = raw.Close()
			continue
		}
		go g.handleRawConn(ctx, raw, trackedIP)
	}
}

// HandleRawConn accepts an incoming raw TCP or WebSocket-wrapped net.Conn into the MTProto 2.0 gateway.
func (g *Gateway) HandleRawConn(ctx context.Context, raw net.Conn) {
	rawIP := remoteIPFromAddr(raw.RemoteAddr())
	trackedIP, ok := g.acquirePreHandshakeSlot(rawIP, g.isTrustedProxyAddr(raw.RemoteAddr()))
	if !ok {
		log.Printf("[mtproto] pre-handshake connection cap exceeded remote=%s", rawIP)
		_ = raw.Close()
		return
	}
	g.handleRawConn(ctx, raw, trackedIP)
}

func (g *Gateway) handleRawConn(ctx context.Context, raw net.Conn, trackedIP string) {
	slotIP := trackedIP
	defer func() {
		g.releaseConnSlot(slotIP)
		_ = raw.Close()
	}()
	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4 << 20)
		_ = tc.SetWriteBuffer(4 << 20)
	}

	conn, protoName, err := acceptMTProtoConnWithOptions(raw, acceptOptions{
		handshakeTimeout: g.handshakeTimeout,
		idleReadTimeout:  g.idleReadTimeout,
		trustedProxyFn:   g.isTrustedProxyAddr,
	})
	if err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			log.Printf("[mtproto] accept failed remote=%s err=%v", raw.RemoteAddr(), err)
		}
		return
	}
	clientIP := remoteIPFromAddr(conn.RemoteAddr())
	if clientIP != slotIP {
		if !g.migrateConnSlot(slotIP, clientIP) {
			log.Printf("[mtproto] connection cap exceeded remote=%s", clientIP)
			_ = conn.Close()
			return
		}
		slotIP = clientIP
	}

	connCtx, cancelConn := context.WithCancel(ctx)
	var closeConnOnce sync.Once
	closeConn := func() {
		closeConnOnce.Do(func() {
			cancelConn()
			_ = conn.Close()
		})
	}
	mediaPool := newConnMediaPool(connMediaWorkerPoolSize)
	sendMediaPool := newConnSendMediaPool(sendMediaWorkerPoolSize, sendMediaQueueCapacity)
	rpcTracker := newConnRPCTracker()
	connSessions := make(map[sessionKey]struct{})
	defer func() {
		closeConn()
		mediaPool.wait()
		sendMediaPool.closeAndWait()
		for sk := range connSessions {
			g.unregisterLiveSession(sk, conn)
		}
	}()
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("[mtproto] handleRawConn panic recovered remote=%s: %v\n%s", clientIP, rec, debug.Stack())
		}
	}()

	buffered := newBufferedConn(conn)
	b := new(bin.Buffer)
	unknownKeyHits := 0
	dhState := &connDHState{}
	for {
		b.Reset()
		if err := buffered.Recv(connCtx, b); err != nil {
			if !errors.Is(err, io.EOF) && connCtx.Err() == nil {
				// Normal client disconnect or idle close
			}
			return
		}
		if b.Len() < 8 {
			continue
		}

		var authKeyIDBytes [8]byte
		if err := b.PeekN(authKeyIDBytes[:], 8); err != nil {
			return
		}
		authKeyID64 := int64(binary.LittleEndian.Uint64(authKeyIDBytes[:]))

		if authKeyID64 == 0 {
			// Skip stray unencrypted TL_msgs_ack (e.g. Android tgnet acking dh_gen_ok)
			if isUnencryptedMsgsAck(b.Buf) {
				continue
			}
			preCharged := false
			if !dhState.hasPending() {
				if !g.allowDHExchange(clientIP) {
					log.Printf("[mtproto] dh rate limit exceeded remote=%s", clientIP)
					return
				}
				preCharged = true
			}
			// Unencrypted MTProto 2.0 Diffie-Hellman + RSA-2048 key exchange (P0-D1 bounded retries & 15s timeout,
			// supporting Android tgnet pipelined multi-nonce Perm + Temp + MediaTemp handshakes).
			connDC := conn.dcID
			if connDC <= 0 {
				connDC = g.dcID
			}
			buffered.push(b.Copy())
			err := g.runServerDHExchangeBatchForIP(connCtx, buffered, connDC, clientIP, dhState, preCharged, func(res dhExchangeResult) {
				if conn.dcID <= 0 && res.NegotiatedDC >= 1 && res.NegotiatedDC <= 5 {
					conn.dcID = res.NegotiatedDC
				}
				entry := g.saveAuthKeyWithMeta(connCtx, res.Key, res.ServerSalt, res.IsTemp, res.ExpiresIn)
				log.Printf("[mtproto] dh ok remote=%s proto=%s dc=%d key=%d is_temp=%v", conn.RemoteAddr(), protoName, res.NegotiatedDC, entry.KeyID64, entry.IsTemp)
			})
			if err != nil {
				var unexp *exchange.UnexpectedEncryptedError
				if errors.As(err, &unexp) {
					buffered.push(unexp.Frame)
					continue
				}
				if errors.Is(err, errDHRateLimitExceeded) {
					log.Printf("[mtproto] dh rate limit exceeded remote=%s", clientIP)
					return
				}
				if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || connCtx.Err() != nil {
					return
				}
				// P0-D1: Never continue on DH timeout — disconnect stalled/malicious DH peers immediately.
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					log.Printf("[mtproto] dh exchange timeout remote=%s proto=%s dc=%d", conn.RemoteAddr(), protoName, connDC)
					return
				}
				if errors.Is(err, context.DeadlineExceeded) {
					log.Printf("[mtproto] dh exchange deadline exceeded remote=%s proto=%s dc=%d", conn.RemoteAddr(), protoName, connDC)
					return
				}
				log.Printf("[mtproto] dh exchange failed remote=%s proto=%s dc=%d err=%v", conn.RemoteAddr(), protoName, connDC, err)
				var exErr *exchange.ServerExchangeError
				if errors.As(err, &exErr) {
					_ = g.sendProtoError(connCtx, conn, exErr.Code)
					return
				}
				return
			}
			continue
		}

		entry, ok, lookupErr := g.lookupAuthKeyForIP(connCtx, authKeyID64, clientIP)
		if lookupErr != nil {
			// Transient DB/context error: close TCP cleanly so client reconnects instead of wiping auth key via -404!
			log.Printf("[mtproto] lookupAuthKey transient error key=%d err=%v", authKeyID64, lookupErr)
			return
		}
		if !ok {
			unknownKeyHits++
			_ = g.sendProtoError(connCtx, conn, codec.CodeAuthKeyNotFound)
			// P0-D3: Disconnect after 3 unknown authKeyIDs on the same TCP connection.
			if unknownKeyHits >= maxUnknownAuthKeyHitsPerConn {
				log.Printf("[mtproto] disconnecting after %d unknown authKeyIDs remote=%s", unknownKeyHits, clientIP)
				return
			}
			continue
		}

		encMsg := &crypto.EncryptedMessage{}
		if err := encMsg.DecodeWithoutCopy(b); err != nil {
			return
		}
		plain, err := g.cipher.Decrypt(entry.Key, encMsg)
		if err != nil {
			// Never emit -404 on decrypt corruption/desync; close TCP cleanly so client reconnects safely.
			log.Printf("[mtproto] decrypt failed remote=%s key=%d err=%v", conn.RemoteAddr(), authKeyID64, err)
			return
		}

		// P0-D6: Enforce max 8 distinct SessionIDs per TCP connection and max 16 liveSessions per authKey.
		sk := sessionKey{authKeyID: uint64(entry.KeyID64), sessionID: plain.SessionID}
		if _, known := connSessions[sk]; !known && len(connSessions) >= maxSessionsPerConn {
			log.Printf("[mtproto] max sessions per conn (%d) exceeded remote=%s key=%d", maxSessionsPerConn, clientIP, authKeyID64)
			return
		}
		sess, _, migrated := g.ensureLiveSessionWithMigration(plain.SessionID, entry, conn)
		if sess == nil {
			log.Printf("[mtproto] max live sessions per authKey (%d) exceeded remote=%s key=%d", maxLiveSessionsPerAuthKey, clientIP, authKeyID64)
			return
		}
		connSessions[sess.key()] = struct{}{}

		if plain.Salt == 0 && sess.Salt != 0 && shouldRejectZeroSaltWithBadServerSalt(plain.Data()) {
			_ = g.sendEncryptedOnConn(connCtx, sess, conn, proto.MessageServerResponse, false, &mt.BadServerSalt{
				BadMsgID:      plain.MessageID,
				BadMsgSeqno:   int(plain.SeqNo),
				ErrorCode:     48,
				NewServerSalt: sess.Salt,
			})
			continue
		}

		sess.mu.Lock()
		needCreated := !sess.sentCreated
		if needCreated {
			sess.sentCreated = true
		}
		sess.mu.Unlock()
		if needCreated {
			_ = g.sendEncryptedOnConn(connCtx, sess, conn, proto.MessageFromServer, true, &mt.NewSessionCreated{
				FirstMsgID: plain.MessageID,
				UniqueID:   plain.SessionID ^ plain.MessageID,
				ServerSalt: sess.Salt,
			})
		} else if migrated && sess.getUserUID() != "" {
			// Same-session TCP migration: notify client to fetch any gap via updates.getDifference.
			_ = g.sendEncryptedOnConn(connCtx, sess, conn, proto.MessageFromServer, true, &tg.UpdatesTooLong{})
		}

		reqData := append([]byte(nil), plain.Data()...)
		rc := &reqCtx{
			ctx:               withSessionDC(connCtx, g.connDC(sess)),
			connCtx:           connCtx,
			closeConn:         closeConn,
			session:           sess,
			reqConn:           conn,
			msgID:             plain.MessageID,
			buf:               &bin.Buffer{Buf: reqData},
			mediaPool:         mediaPool,
			sendMediaPool:     sendMediaPool,
			rpcTracker:        rpcTracker,
			decompressedBytes: &atomic.Int64{},
		}
		if isIdempotentMediaPayload(reqData) {
			finish := rpcTracker.begin(rc.msgID)
			rc.finishSelf = finish
			mediaPool.submit(func() {
				defer finish()
				if err, panicked := g.dispatchEnvelopeSafe(rc); panicked {
					return
				} else if err != nil && !errors.Is(err, errRequestCanceled) {
					log.Printf("[mtproto] dispatch err uid=%s: %v", sess.getUserUID(), err)
					if errors.Is(err, errEnvelopeLimitExceeded) && rc.closeConn != nil {
						rc.closeConn()
					}
				}
			})
		} else if isAsyncMediaSendPayload(reqData) || hasInFlightInvokeAfterDep(reqData, rc.msgID, rpcTracker) {
			finish := rpcTracker.begin(rc.msgID)
			rc.finishSelf = finish
			submitted := sendMediaPool.trySubmit(func() {
				defer finish()
				sendCtx, sendCancel := context.WithTimeout(withSessionDC(connCtx, g.connDC(sess)), 180*time.Second)
				defer sendCancel()
				rc.ctx = sendCtx
				if err, panicked := g.dispatchEnvelopeSafe(rc); panicked {
					return
				} else if err != nil && !errors.Is(err, errRequestCanceled) {
					log.Printf("[mtproto] async media send err uid=%s: %v", sess.getUserUID(), err)
					if errors.Is(err, errEnvelopeLimitExceeded) && rc.closeConn != nil {
						rc.closeConn()
					}
				}
			})
			if !submitted {
				finish()
				g.sendPoolSaturatedFloodWait(rc, connCtx)
			}
		} else {
			// Never block unrelated non-media RPCs (chat/pings/sync) behind in-flight media downloads!
			var finish func()
			if !isMessageContainerPayload(reqData) {
				finish = rpcTracker.begin(rc.msgID)
				rc.finishSelf = finish
			}
			err, panicked := g.dispatchEnvelopeSafe(rc)
			if finish != nil {
				finish()
			}
			if panicked {
				return
			}
			if err != nil && !errors.Is(err, errRequestCanceled) {
				log.Printf("[mtproto] dispatch err uid=%s: %v", sess.getUserUID(), err)
				if errors.Is(err, errEnvelopeLimitExceeded) {
					return
				}
			}
		}
	}
}

// dispatchEnvelopeSafe executes dispatchEnvelope inside a recover guard so an unexpected
// handler panic closes only the offending connection instead of crashing the im-api process.
func (g *Gateway) dispatchEnvelopeSafe(rc *reqCtx) (err error, panicked bool) {
	defer func() {
		if rec := recover(); rec != nil {
			panicked = true
			uid := ""
			if rc != nil && rc.session != nil {
				uid = rc.session.getUserUID()
			}
			log.Printf("[mtproto] dispatchEnvelope panic recovered uid=%s: %v\n%s", uid, rec, debug.Stack())
			if rc != nil && rc.closeConn != nil {
				rc.closeConn()
			}
		}
	}()
	return g.dispatchEnvelope(rc), false
}

func (g *Gateway) getAuthKeyReadLocked(id64 int64) *authKeyEntry {
	if e, ok := g.authKeys[id64]; ok && e != nil {
		return e
	}
	if g.unboundAuthKeys != nil {
		if e, ok := g.unboundAuthKeys.GetReadLocked(id64); ok && e != nil {
			return e
		}
	}
	return nil
}

func (g *Gateway) promoteAuthKeyLocked(id64 int64) *authKeyEntry {
	if e, ok := g.authKeys[id64]; ok && e != nil {
		return e
	}
	if g.unboundAuthKeys != nil {
		if e, ok := g.unboundAuthKeys.PopLocked(id64); ok && e != nil {
			g.authKeys[id64] = e
			return e
		}
	}
	return nil
}

func (g *Gateway) indexAuthKeyLocked(entry *authKeyEntry) {
	if entry == nil || entry.KeyID64 == 0 {
		return
	}
	g.authKeys[entry.KeyID64] = entry
	if entry.UserUID != "" {
		if g.userAuthKeys == nil {
			g.userAuthKeys = make(map[string]map[int64]struct{})
		}
		if g.userAuthKeys[entry.UserUID] == nil {
			g.userAuthKeys[entry.UserUID] = make(map[int64]struct{})
		}
		g.userAuthKeys[entry.UserUID][entry.KeyID64] = struct{}{}
	}
	if entry.PermAuthKeyID != 0 {
		if g.permAuthKeys == nil {
			g.permAuthKeys = make(map[int64]map[int64]struct{})
		}
		if g.permAuthKeys[entry.PermAuthKeyID] == nil {
			g.permAuthKeys[entry.PermAuthKeyID] = make(map[int64]struct{})
		}
		g.permAuthKeys[entry.PermAuthKeyID][entry.KeyID64] = struct{}{}
	}
}

func (g *Gateway) unindexAuthKeyUserLocked(kid int64, oldUID string) {
	if oldUID == "" || g.userAuthKeys == nil {
		return
	}
	if set := g.userAuthKeys[oldUID]; set != nil {
		delete(set, kid)
		if len(set) == 0 {
			delete(g.userAuthKeys, oldUID)
		}
	}
}

func (g *Gateway) deleteAuthKeyLocked(kid int64) {
	if kid == 0 {
		return
	}
	if g.unboundAuthKeys != nil {
		g.unboundAuthKeys.DeleteLocked(kid)
	}
	if e, ok := g.authKeys[kid]; ok {
		if e != nil {
			if e.UserUID != "" {
				g.unindexAuthKeyUserLocked(kid, e.UserUID)
			}
			if e.PermAuthKeyID != 0 && g.permAuthKeys != nil {
				if pset := g.permAuthKeys[e.PermAuthKeyID]; pset != nil {
					delete(pset, kid)
					if len(pset) == 0 {
						delete(g.permAuthKeys, e.PermAuthKeyID)
					}
				}
			}
		}
		delete(g.authKeys, kid)
	}
	if g.permAuthKeys != nil {
		delete(g.permAuthKeys, kid)
	}
}

func (g *Gateway) persistBoundAuthKey(ctx context.Context, entry *authKeyEntry) {
	if g.store == nil || entry == nil || entry.KeyID64 == 0 {
		return
	}
	layer := entry.Layer
	if layer <= 0 {
		layer = tg.Layer
	}
	rec := &models.MTProtoAuthKey{
		AuthKeyID:     entry.KeyID64,
		AuthKey:       append([]byte(nil), entry.Key.Value[:]...),
		PermAuthKeyID: entry.PermAuthKeyID,
		IsTemp:        entry.IsTemp,
		UserUID:       entry.UserUID,
		Layer:         layer,
	}
	if entry.IsTemp && entry.ExpiresIn > 0 {
		created := entry.CreatedAt
		if created.IsZero() {
			created = time.Now().UTC()
		}
		exp := created.UTC().Add(time.Duration(entry.ExpiresIn) * time.Second)
		rec.ExpiresAt = &exp
	}
	retryDBOnce("UpsertMTProtoAuthKey", func() error {
		return g.store.UpsertMTProtoAuthKey(ctx, rec)
	})
}

func (g *Gateway) saveAuthKey(ctx context.Context, k crypto.AuthKey, salt int64) *authKeyEntry {
	return g.saveAuthKeyWithMeta(ctx, k, salt, false, 0)
}

// saveAuthKeyWithMeta stores freshly negotiated pre-login DH auth keys in a bounded 20k/10m LRU
// WITHOUT writing to PostgreSQL until the key actually binds to an authenticated user (P0-D6).
func (g *Gateway) saveAuthKeyWithMeta(_ context.Context, k crypto.AuthKey, salt int64, isTemp bool, expiresIn int) *authKeyEntry {
	id64 := int64(binary.LittleEndian.Uint64(k.ID[:]))
	if salt == 0 {
		salt = id64
	}
	entry := &authKeyEntry{
		Key:       k,
		KeyID64:   id64,
		IsTemp:    isTemp,
		ExpiresIn: expiresIn,
		CreatedAt: time.Now(),
		Layer:     tg.Layer,
		Salt:      salt,
	}
	if isTemp {
		entry.bindCh = make(chan struct{})
	}
	g.mu.Lock()
	if g.unboundAuthKeys == nil {
		g.unboundAuthKeys = newUnboundAuthKeyCache(unboundAuthKeyCacheMax, unboundAuthKeyCacheTTL)
	}
	g.unboundAuthKeys.PutLocked(entry)
	g.mu.Unlock()
	if g.unknownAuthKeyNeg != nil {
		g.unknownAuthKeyNeg.Delete(id64)
	}
	return entry
}

func (g *Gateway) lookupAuthKey(ctx context.Context, id64 int64) (*authKeyEntry, bool, error) {
	return g.lookupAuthKeyForIP(ctx, id64, "")
}

// lookupAuthKeyForIP resolves an authKeyID from bound memory -> unbound LRU -> negative cache
// -> per-IP DB-lookup rate limit (10/s) -> PostgreSQL (P0-D3).
func (g *Gateway) lookupAuthKeyForIP(ctx context.Context, id64 int64, clientIP string) (*authKeyEntry, bool, error) {
	g.mu.RLock()
	if e := g.getAuthKeyReadLocked(id64); e != nil {
		g.mu.RUnlock()
		return e, true, nil
	}
	g.mu.RUnlock()

	if g.unknownAuthKeyNeg != nil && g.unknownAuthKeyNeg.Has(id64) {
		return nil, false, nil
	}
	if g.store == nil {
		return nil, false, nil
	}
	// P0-D3: Per-IP unknown authKey DB lookup rate limit (10/s) to prevent PostgreSQL flood.
	if clientIP != "" && g.unknownAuthKeyRate != nil && !g.unknownAuthKeyRate.Allow(clientIP, time.Second, maxUnknownAuthKeyLookupsPerIPSec) {
		return nil, false, nil
	}
	rec, err := g.store.GetMTProtoAuthKey(ctx, id64)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if g.unknownAuthKeyNeg != nil {
				g.unknownAuthKeyNeg.Put(id64)
			}
			return nil, false, nil
		}
		return nil, false, err
	}
	if rec == nil || len(rec.AuthKey) != 256 {
		if g.unknownAuthKeyNeg != nil {
			g.unknownAuthKeyNeg.Put(id64)
		}
		return nil, false, nil
	}
	var rawKey crypto.Key
	copy(rawKey[:], rec.AuthKey)
	ak := rawKey.WithID()
	entry := &authKeyEntry{
		Key:           ak,
		KeyID64:       id64,
		PermAuthKeyID: rec.PermAuthKeyID,
		IsTemp:        rec.IsTemp,
		UserUID:       rec.UserUID,
		Layer:         rec.Layer,
		Salt:          id64,
	}
	if entry.Layer <= 0 {
		entry.Layer = tg.Layer
	}
	// If this is a bound temporary key whose own row lacks user_uid, inherit from permanent key.
	if entry.UserUID == "" && entry.PermAuthKeyID != 0 && entry.PermAuthKeyID != id64 {
		permRec, pErr := g.store.GetMTProtoAuthKey(ctx, entry.PermAuthKeyID)
		if pErr != nil && !errors.Is(pErr, store.ErrNotFound) {
			return nil, false, pErr
		}
		if pErr == nil && permRec != nil && permRec.UserUID != "" {
			entry.UserUID = permRec.UserUID
		}
	}
	g.mu.Lock()
	if existing, ok := g.authKeys[id64]; ok {
		g.mu.Unlock()
		return existing, true, nil
	}
	g.indexAuthKeyLocked(entry)
	g.mu.Unlock()
	return entry, true, nil
}

func (g *Gateway) linkTempToPermKey(ctx context.Context, sess *liveSession, permKeyID int64) {
	if sess == nil || permKeyID == 0 {
		return
	}
	tempKeyID := sess.AuthKeyID64
	permEntry, _, _ := g.lookupAuthKey(ctx, permKeyID)

	var inheritedUID string
	var propagateToPermUID string
	var persistList []*authKeyEntry
	var syncedSessions []*liveSession

	g.mu.Lock()
	tempEntry := g.getAuthKeyReadLocked(tempKeyID)
	if tempEntry != nil {
		tempEntry.PermAuthKeyID = permKeyID
		if g.permAuthKeys == nil {
			g.permAuthKeys = make(map[int64]map[int64]struct{})
		}
		if g.permAuthKeys[permKeyID] == nil {
			g.permAuthKeys[permKeyID] = make(map[int64]struct{})
		}
		g.permAuthKeys[permKeyID][tempKeyID] = struct{}{}
	}
	if lockedPerm := g.getAuthKeyReadLocked(permKeyID); lockedPerm != nil {
		permEntry = lockedPerm
	}
	curUID := sess.getUserUID()
	if curUID == "" && tempEntry != nil && tempEntry.UserUID != "" {
		curUID = tempEntry.UserUID
	}
	if permEntry != nil {
		if permEntry.UserUID != "" && curUID == "" {
			inheritedUID = permEntry.UserUID
		} else if curUID != "" && permEntry.UserUID == "" {
			propagateToPermUID = curUID
		}
	}
	effectiveUID := inheritedUID
	if effectiveUID == "" {
		effectiveUID = propagateToPermUID
	}
	if effectiveUID == "" && curUID != "" {
		effectiveUID = curUID
	}
	if effectiveUID == "" && permEntry != nil && permEntry.UserUID != "" {
		effectiveUID = permEntry.UserUID
	}

	if inheritedUID != "" {
		if promotedTemp := g.promoteAuthKeyLocked(tempKeyID); promotedTemp != nil {
			promotedTemp.PermAuthKeyID = permKeyID
			promotedTemp.UserUID = inheritedUID
			g.indexAuthKeyLocked(promotedTemp)
			persistList = append(persistList, promotedTemp)
			tempEntry = promotedTemp
		}
		if promotedPerm := g.promoteAuthKeyLocked(permKeyID); promotedPerm != nil {
			promotedPerm.UserUID = inheritedUID
			g.indexAuthKeyLocked(promotedPerm)
		}
	} else if propagateToPermUID != "" {
		if promotedPerm := g.promoteAuthKeyLocked(permKeyID); promotedPerm != nil {
			promotedPerm.UserUID = propagateToPermUID
			g.indexAuthKeyLocked(promotedPerm)
			persistList = append(persistList, promotedPerm)
		}
		if promotedTemp := g.promoteAuthKeyLocked(tempKeyID); promotedTemp != nil {
			promotedTemp.PermAuthKeyID = permKeyID
			promotedTemp.UserUID = propagateToPermUID
			g.indexAuthKeyLocked(promotedTemp)
			persistList = append(persistList, promotedTemp)
			tempEntry = promotedTemp
		}
	} else if effectiveUID != "" {
		if promotedTemp := g.promoteAuthKeyLocked(tempKeyID); promotedTemp != nil {
			promotedTemp.PermAuthKeyID = permKeyID
			if promotedTemp.UserUID == "" {
				promotedTemp.UserUID = effectiveUID
			}
			g.indexAuthKeyLocked(promotedTemp)
			persistList = append(persistList, promotedTemp)
			tempEntry = promotedTemp
		}
		if promotedPerm := g.promoteAuthKeyLocked(permKeyID); promotedPerm != nil {
			if promotedPerm.UserUID == "" {
				promotedPerm.UserUID = effectiveUID
			}
			g.indexAuthKeyLocked(promotedPerm)
		}
	}

	// Propagate effectiveUID across ALL live sessions sharing tempKeyID, permKeyID, or sibling temp keys
	// under permKeyID (e.g. Android tgnet ConnectionTypePush/Download sharing authKeyTemp with Generic).
	relatedKeyIDs := []int64{tempKeyID}
	if permKeyID != tempKeyID {
		relatedKeyIDs = append(relatedKeyIDs, permKeyID)
	}
	if siblings := g.permAuthKeys[permKeyID]; siblings != nil {
		for kid := range siblings {
			if kid != tempKeyID && kid != permKeyID {
				relatedKeyIDs = append(relatedKeyIDs, kid)
			}
		}
	}
	seenSess := make(map[*liveSession]struct{}, 4)
	addSynced := func(ls *liveSession) {
		if ls == nil {
			return
		}
		if _, dup := seenSess[ls]; dup {
			return
		}
		seenSess[ls] = struct{}{}
		syncedSessions = append(syncedSessions, ls)
	}
	addSynced(sess)
	if effectiveUID != "" {
		if g.sessionsByUser[effectiveUID] == nil {
			g.sessionsByUser[effectiveUID] = make(map[sessionKey]*liveSession)
		}
		syncSessionUID := func(ls *liveSession) {
			if ls == nil {
				return
			}
			addSynced(ls)
			prev := ls.getUserUID()
			if prev != "" && prev != effectiveUID {
				if m := g.sessionsByUser[prev]; m != nil {
					delete(m, ls.key())
					if len(m) == 0 {
						delete(g.sessionsByUser, prev)
					}
				}
			}
			ls.setUserUID(effectiveUID)
			sk := ls.key()
			if ls == sess || g.liveSessions[sk] == ls {
				g.sessionsByUser[effectiveUID][sk] = ls
			}
		}
		syncSessionUID(sess)
		for _, kid := range relatedKeyIDs {
			for _, ls := range g.sessionsByAuthKey[kid] {
				syncSessionUID(ls)
			}
		}
	} else {
		for _, kid := range relatedKeyIDs {
			for _, ls := range g.sessionsByAuthKey[kid] {
				addSynced(ls)
			}
		}
	}
	// Wake any sibling liveSession goroutine waiting in requireAuth for this temp key to bind.
	closeTempBindLocked(tempEntry)
	g.mu.Unlock()

	if g.store != nil {
		for _, pe := range persistList {
			g.persistBoundAuthKey(ctx, pe)
		}
	}
	// Restore canonical DB session ID for this permanent auth key across sess + all sibling sessions.
	if sid := mtSessionIDForPermKey(permKeyID); sid != "" && g.store != nil {
		if dbSess, err := g.store.GetSessionByID(ctx, sid); err == nil && dbSess != nil {
			for _, ls := range syncedSessions {
				ls.setDBSessionID(sid)
			}
		}
	}
}

func (g *Gateway) bindSessionUser(ctx context.Context, sess *liveSession, uid string) {
	if sess == nil {
		return
	}
	var permKeyID int64
	var persistEntries []*authKeyEntry
	sessKey := sess.key()
	layer := sess.getLayer()

	g.mu.Lock()
	oldUID := sess.getUserUID()
	if oldUID != "" && oldUID != uid {
		if m := g.sessionsByUser[oldUID]; m != nil {
			delete(m, sessKey)
			if len(m) == 0 {
				delete(g.sessionsByUser, oldUID)
			}
		}
	}
	sess.setUserUID(uid)

	var entry *authKeyEntry
	if uid != "" {
		entry = g.promoteAuthKeyLocked(sess.AuthKeyID64)
	} else {
		entry = g.getAuthKeyReadLocked(sess.AuthKeyID64)
	}
	if entry != nil {
		prevEntryUID := entry.UserUID
		if prevEntryUID != "" && prevEntryUID != uid {
			g.unindexAuthKeyUserLocked(entry.KeyID64, prevEntryUID)
		}
		entry.UserUID = uid
		if layer > 0 {
			entry.Layer = layer
		}
		permKeyID = entry.PermAuthKeyID
		if uid != "" {
			g.indexAuthKeyLocked(entry)
			persistEntries = append(persistEntries, entry)
		}
		closeTempBindLocked(entry)
	}
	effectivePermLocked := permKeyID
	if effectivePermLocked == 0 {
		effectivePermLocked = sess.AuthKeyID64
	}
	if effectivePermLocked != 0 {
		if effectivePermLocked != sess.AuthKeyID64 {
			var permEntry *authKeyEntry
			if uid != "" {
				permEntry = g.promoteAuthKeyLocked(effectivePermLocked)
			} else {
				permEntry = g.getAuthKeyReadLocked(effectivePermLocked)
			}
			if permEntry != nil {
				if permEntry.UserUID != "" && permEntry.UserUID != uid {
					g.unindexAuthKeyUserLocked(permEntry.KeyID64, permEntry.UserUID)
				}
				permEntry.UserUID = uid
				if layer > 0 {
					permEntry.Layer = layer
				}
				if uid != "" {
					g.indexAuthKeyLocked(permEntry)
					persistEntries = append(persistEntries, permEntry)
				}
			}
		}
		// P0-D6: Propagate login/logout across ALL sibling temporary keys via O(1) permAuthKeys index (no O(N) authKeys scan).
		if siblings := g.permAuthKeys[effectivePermLocked]; siblings != nil {
			for kid := range siblings {
				if kid == sess.AuthKeyID64 {
					continue
				}
				var ke *authKeyEntry
				if uid != "" {
					ke = g.promoteAuthKeyLocked(kid)
				} else {
					ke = g.getAuthKeyReadLocked(kid)
				}
				if ke == nil {
					delete(siblings, kid)
					continue
				}
				if ke.UserUID != "" && ke.UserUID != uid {
					g.unindexAuthKeyUserLocked(kid, ke.UserUID)
				}
				ke.UserUID = uid
				if layer > 0 {
					ke.Layer = layer
				}
				if uid != "" {
					g.indexAuthKeyLocked(ke)
					persistEntries = append(persistEntries, ke)
				}
				closeTempBindLocked(ke)
			}
		}
	}

	// Collect all live sessions belonging to effectivePermLocked + its sibling temp keys in O(sibling count).
	relatedKeyIDs := []int64{effectivePermLocked}
	if sess.AuthKeyID64 != effectivePermLocked {
		relatedKeyIDs = append(relatedKeyIDs, sess.AuthKeyID64)
	}
	if siblings := g.permAuthKeys[effectivePermLocked]; siblings != nil {
		for kid := range siblings {
			relatedKeyIDs = append(relatedKeyIDs, kid)
		}
	}
	if uid == "" {
		for _, kid := range relatedKeyIDs {
			for lsKey, ls := range g.sessionsByAuthKey[kid] {
				if ls == nil || ls == sess {
					continue
				}
				prev := ls.getUserUID()
				if prev == "" {
					continue
				}
				ls.setUserUID("")
				if m := g.sessionsByUser[prev]; m != nil {
					delete(m, lsKey)
					if len(m) == 0 {
						delete(g.sessionsByUser, prev)
					}
				}
			}
		}
	} else {
		if g.sessionsByUser[uid] == nil {
			g.sessionsByUser[uid] = make(map[sessionKey]*liveSession)
		}
		g.sessionsByUser[uid][sessKey] = sess
		for _, kid := range relatedKeyIDs {
			for lsKey, ls := range g.sessionsByAuthKey[kid] {
				if ls == nil || ls == sess {
					continue
				}
				prev := ls.getUserUID()
				if prev != "" && prev != uid {
					if m := g.sessionsByUser[prev]; m != nil {
						delete(m, lsKey)
						if len(m) == 0 {
							delete(g.sessionsByUser, prev)
						}
					}
				}
				ls.setUserUID(uid)
				g.sessionsByUser[uid][lsKey] = ls
			}
		}
	}
	g.mu.Unlock()

	effectivePerm := permKeyID
	if effectivePerm == 0 {
		effectivePerm = sess.AuthKeyID64
	}
	if uid != "" {
		g.clearRevoked(effectivePerm, mtSessionIDForPermKey(effectivePerm))
	}

	if g.store != nil {
		if uid == "" {
			retryDBOnce("UnbindMTProtoKeysByPermID", func() error {
				return g.store.UnbindMTProtoKeysByPermID(ctx, effectivePerm)
			})
			retryDBOnce("BindMTProtoAuthKeyUser(logout)", func() error {
				return g.store.BindMTProtoAuthKeyUser(ctx, sess.AuthKeyID64, "", layer)
			})
		} else {
			// P0-D6: First time bound to user -> upsert full 256-byte key(s) + UserUID + PermAuthKeyID to PostgreSQL.
			for _, pe := range persistEntries {
				g.persistBoundAuthKey(ctx, pe)
			}
		}
	}
}

// finalizeMTProtoKick marks keys/sessions revoked, nudges live victim sockets with
// tg.UpdatesTooLong{} so they immediately call updates.getDifference and receive
// 401 SESSION_REVOKED within <200ms, physically deletes DB keys immediately, and
// after kickFlushDelay removes RAM authKeys & closes TCP sockets.
func (g *Gateway) finalizeMTProtoKick(toClose []*liveSession, keyIDsToDelete []int64, dbSessIDs []string, permKeyIDs []int64) {
	for _, pk := range permKeyIDs {
		g.markRevoked(pk, mtSessionIDForPermKey(pk))
	}
	for _, sid := range dbSessIDs {
		g.markRevoked(0, sid)
	}
	liveWithConn := make([]*liveSession, 0, len(toClose))
	for _, sess := range toClose {
		if sess != nil && sess.getConn() != nil {
			g.pushUpdatesTooLong(sess)
			liveWithConn = append(liveWithConn, sess)
		}
	}
	cleanupRAMAndSockets := func() {
		g.mu.Lock()
		for _, kid := range keyIDsToDelete {
			g.deleteAuthKeyLocked(kid)
		}
		for _, sess := range toClose {
			if sess == nil {
				continue
			}
			sk := sess.key()
			if cur, ok := g.liveSessions[sk]; ok && cur == sess {
				delete(g.liveSessions, sk)
			}
			if am := g.sessionsByAuthKey[sess.AuthKeyID64]; am != nil {
				delete(am, sk)
				if len(am) == 0 {
					delete(g.sessionsByAuthKey, sess.AuthKeyID64)
				}
			}
			sess.setUserUID("")
		}
		g.mu.Unlock()
		for _, sess := range toClose {
			if sess == nil {
				continue
			}
			if c := sess.getConn(); c != nil {
				_ = c.Close()
			}
		}
	}
	if len(liveWithConn) == 0 {
		cleanupRAMAndSockets()
		return
	}
	delay := g.effectiveKickFlushDelay()
	time.AfterFunc(delay, cleanupRAMAndSockets)
}

// kickUserSessions immediately revokes all MTProto auth keys (RAM + DB) and closes all active TCP connections for uid.
func (g *Gateway) kickUserSessions(ctx context.Context, uid string) int {
	if uid == "" {
		return 0
	}
	g.InvalidateAuthCacheForUser(uid)
	var toClose []*liveSession
	var keyIDs []int64
	var permIDs []int64
	var dbSessIDs []string
	seen := make(map[*liveSession]struct{})
	seenKeys := make(map[int64]struct{})

	g.mu.Lock()
	// P0-D6: O(1) lookup via userAuthKeys secondary index instead of scanning full g.authKeys map.
	if uKeys := g.userAuthKeys[uid]; uKeys != nil {
		for kid := range uKeys {
			ke := g.authKeys[kid]
			if ke != nil {
				ke.UserUID = ""
				pk := ke.PermAuthKeyID
				if pk == 0 {
					pk = kid
				}
				permIDs = append(permIDs, pk)
			}
			if _, dup := seenKeys[kid]; !dup {
				seenKeys[kid] = struct{}{}
				keyIDs = append(keyIDs, kid)
			}
		}
		delete(g.userAuthKeys, uid)
	}
	if m := g.sessionsByUser[uid]; m != nil {
		for _, sess := range m {
			if _, ok := seen[sess]; !ok {
				seen[sess] = struct{}{}
				toClose = append(toClose, sess)
			}
			_, _, _, _, _, _, sid := sess.getClientMeta()
			if sid != "" {
				dbSessIDs = append(dbSessIDs, sid)
			}
			pk := g.permKeyForAuthKeyLocked(sess.AuthKeyID64)
			if pk != 0 {
				permIDs = append(permIDs, pk)
				if _, dup := seenKeys[sess.AuthKeyID64]; !dup {
					seenKeys[sess.AuthKeyID64] = struct{}{}
					keyIDs = append(keyIDs, sess.AuthKeyID64)
				}
			}
		}
		delete(g.sessionsByUser, uid)
	}
	for _, kid := range keyIDs {
		for _, ls := range g.sessionsByAuthKey[kid] {
			if ls == nil {
				continue
			}
			if _, ok := seen[ls]; !ok {
				seen[ls] = struct{}{}
				toClose = append(toClose, ls)
			}
			_, _, _, _, _, _, sid := ls.getClientMeta()
			if sid != "" {
				dbSessIDs = append(dbSessIDs, sid)
			}
		}
	}
	g.mu.Unlock()

	if g.store != nil {
		_ = g.store.DeleteMTProtoKeysByUser(ctx, uid)
	}
	g.finalizeMTProtoKick(toClose, keyIDs, dbSessIDs, permIDs)
	return len(toClose)
}

func (g *Gateway) permKeyForAuthKeyLocked(authKeyID int64) int64 {
	if authKeyID == 0 {
		return 0
	}
	if ke := g.getAuthKeyReadLocked(authKeyID); ke != nil && ke.PermAuthKeyID != 0 {
		return ke.PermAuthKeyID
	}
	return authKeyID
}

// kickMTProtoSession atomically revokes a single MTProto device session (by dbSessionID and/or permAuthKeyID).
func (g *Gateway) kickMTProtoSession(ctx context.Context, uid, sessionID string, permAuthKeyID int64) int {
	sessionOwned := uid == ""
	permOwnedByDB := false
	if sessionID != "" && g.store != nil {
		if dbSess, err := g.store.GetSessionByID(ctx, sessionID); err == nil && dbSess != nil {
			if uid != "" && dbSess.UID != "" && dbSess.UID != uid {
				// P0-MTP-4: sessionID explicitly belongs to another user — refuse cross-user kick.
				return 0
			}
			if uid == "" || dbSess.UID == uid {
				sessionOwned = true
			}
			if permAuthKeyID == 0 && dbSess.PermAuthKeyID != 0 {
				permAuthKeyID = dbSess.PermAuthKeyID
			}
		}
	}
	if permAuthKeyID == 0 && sessionID != "" {
		if parsed, ok := parsePermAuthKeyIDFromSessionID(sessionID); ok {
			permAuthKeyID = parsed
		}
	}
	if permAuthKeyID != 0 && uid != "" && g.store != nil {
		if dbKey, err := g.store.GetMTProtoAuthKey(ctx, permAuthKeyID); err == nil && dbKey != nil && dbKey.UserUID != "" {
			if dbKey.UserUID != uid {
				// P0-MTP-4: permAuthKeyID explicitly belongs to another user in DB — refuse cross-user kick.
				permAuthKeyID = 0
			} else {
				permOwnedByDB = true
			}
		}
	}

	var toClose []*liveSession
	var keyIDs []int64
	var permIDs []int64
	var dbSessIDs []string
	seen := make(map[*liveSession]struct{})
	seenKeys := make(map[int64]struct{})

	g.mu.Lock()
	// P0-D6 / P0-MTP-4: O(1) lookup via permAuthKeys secondary index with strict ownerUID verification!
	ownerForDBDelete := uid
	if permAuthKeyID != 0 {
		permOwned := uid == "" || permOwnedByDB
		if ke := g.getAuthKeyReadLocked(permAuthKeyID); ke != nil {
			if uid == "" || ke.UserUID == uid {
				permOwned = true
				if ownerForDBDelete == "" && ke.UserUID != "" {
					ownerForDBDelete = ke.UserUID
				}
			} else if ke.UserUID != "" && ke.UserUID != uid {
				permOwned = false
			}
		}
		if !permOwned && uid != "" {
			if siblings := g.permAuthKeys[permAuthKeyID]; siblings != nil {
				for kid := range siblings {
					if ke := g.getAuthKeyReadLocked(kid); ke != nil && ke.UserUID == uid {
						permOwned = true
						break
					}
				}
			}
		}
		if !permOwned && uid != "" {
			if m := g.sessionsByUser[uid]; m != nil {
				for _, ls := range m {
					if ls != nil && (ls.AuthKeyID64 == permAuthKeyID || g.permKeyForAuthKeyLocked(ls.AuthKeyID64) == permAuthKeyID) {
						permOwned = true
						break
					}
				}
			}
		}
		if permOwned {
			permIDs = append(permIDs, permAuthKeyID)
			if sessionID != "" {
				sessionOwned = true
			}
			if ke := g.getAuthKeyReadLocked(permAuthKeyID); ke != nil {
				if uid == "" || ke.UserUID == "" || ke.UserUID == uid {
					if ke.UserUID != "" {
						g.unindexAuthKeyUserLocked(permAuthKeyID, ke.UserUID)
					}
					ke.UserUID = ""
					seenKeys[permAuthKeyID] = struct{}{}
					keyIDs = append(keyIDs, permAuthKeyID)
				}
			}
			if siblings := g.permAuthKeys[permAuthKeyID]; siblings != nil {
				for kid := range siblings {
					if ke := g.getAuthKeyReadLocked(kid); ke != nil {
						if uid != "" && ke.UserUID != "" && ke.UserUID != uid {
							continue
						}
						if ke.UserUID != "" {
							g.unindexAuthKeyUserLocked(kid, ke.UserUID)
						}
						ke.UserUID = ""
					}
					if _, dup := seenKeys[kid]; !dup {
						seenKeys[kid] = struct{}{}
						keyIDs = append(keyIDs, kid)
					}
				}
			}
		} else {
			// Target permAuthKeyID does not belong to uid -> clear so neither DB nor live sessions/revocation caches of another user are affected.
			permAuthKeyID = 0
		}
	}
	matchSession := func(ls *liveSession) bool {
		if ls == nil {
			return false
		}
		_, _, _, _, _, _, sid := ls.getClientMeta()
		if sessionID != "" && sid == sessionID {
			return true
		}
		if permAuthKeyID != 0 {
			pk := g.permKeyForAuthKeyLocked(ls.AuthKeyID64)
			if ls.AuthKeyID64 == permAuthKeyID || pk == permAuthKeyID {
				return true
			}
		}
		return false
	}
	if uid != "" {
		if m := g.sessionsByUser[uid]; m != nil {
			for sk, ls := range m {
				if matchSession(ls) {
					delete(m, sk)
					if sessionID != "" {
						sessionOwned = true
					}
					if _, ok := seen[ls]; !ok {
						seen[ls] = struct{}{}
						toClose = append(toClose, ls)
					}
					pk := g.permKeyForAuthKeyLocked(ls.AuthKeyID64)
					if pk != 0 {
						permIDs = append(permIDs, pk)
						if _, dup := seenKeys[ls.AuthKeyID64]; !dup {
							seenKeys[ls.AuthKeyID64] = struct{}{}
							keyIDs = append(keyIDs, ls.AuthKeyID64)
						}
						if _, dup := seenKeys[pk]; !dup {
							seenKeys[pk] = struct{}{}
							keyIDs = append(keyIDs, pk)
						}
					}
				}
			}
			if len(m) == 0 {
				delete(g.sessionsByUser, uid)
			}
		}
	} else {
		for u, m := range g.sessionsByUser {
			for sk, ls := range m {
				if matchSession(ls) {
					delete(m, sk)
					if ownerForDBDelete == "" && u != "" {
						ownerForDBDelete = u
					}
					if _, ok := seen[ls]; !ok {
						seen[ls] = struct{}{}
						toClose = append(toClose, ls)
					}
					pk := g.permKeyForAuthKeyLocked(ls.AuthKeyID64)
					if pk != 0 {
						permIDs = append(permIDs, pk)
						if _, dup := seenKeys[ls.AuthKeyID64]; !dup {
							seenKeys[ls.AuthKeyID64] = struct{}{}
							keyIDs = append(keyIDs, ls.AuthKeyID64)
						}
						if _, dup := seenKeys[pk]; !dup {
							seenKeys[pk] = struct{}{}
							keyIDs = append(keyIDs, pk)
						}
					}
				}
			}
			if len(m) == 0 {
				delete(g.sessionsByUser, u)
			}
		}
	}
	if sessionID != "" && sessionOwned {
		dbSessIDs = append(dbSessIDs, sessionID)
	}
	for _, kid := range keyIDs {
		for _, ls := range g.sessionsByAuthKey[kid] {
			if ls == nil {
				continue
			}
			if uid != "" && ls.getUserUID() != "" && ls.getUserUID() != uid {
				continue
			}
			if matchSession(ls) {
				if _, ok := seen[ls]; !ok {
					seen[ls] = struct{}{}
					toClose = append(toClose, ls)
				}
			}
		}
	}
	g.mu.Unlock()

	if len(toClose) == 0 && len(keyIDs) == 0 && len(dbSessIDs) == 0 && len(permIDs) == 0 {
		return 0
	}
	if g.store != nil && permAuthKeyID != 0 && ownerForDBDelete != "" {
		_ = g.store.DeleteMTProtoKeysByPermID(ctx, permAuthKeyID, ownerForDBDelete)
	}
	g.finalizeMTProtoKick(toClose, keyIDs, dbSessIDs, permIDs)
	return len(toClose)
}

// kickOtherUserSessions revokes and closes all MTProto sessions of uid EXCEPT keepSess and its sibling PFS keys.
func (g *Gateway) kickOtherUserSessions(ctx context.Context, uid string, keepSess *liveSession) int {
	if uid == "" {
		return 0
	}
	keepPerm := int64(0)
	if keepSess != nil {
		keepPerm = g.permKeyForAuthKey(keepSess.AuthKeyID64)
	}
	return g.kickOtherUserSessionsByPermKey(ctx, uid, keepPerm, keepSess)
}

// kickOtherUserSessionsByPermKey revokes and deletes all MTProto keys/sessions of uid except keepPerm (and keepSess).
func (g *Gateway) kickOtherUserSessionsByPermKey(ctx context.Context, uid string, keepPerm int64, keepSess *liveSession) int {
	if uid == "" {
		return 0
	}
	g.InvalidateAuthCacheForUser(uid)
	var toClose []*liveSession
	var keyIDs []int64
	var permIDs []int64
	var dbSessIDs []string
	seen := make(map[*liveSession]struct{})
	seenKeys := make(map[int64]struct{})

	g.mu.Lock()
	keepAuthID := int64(0)
	if keepSess != nil {
		keepAuthID = keepSess.AuthKeyID64
		if keepPerm == 0 {
			keepPerm = g.permKeyForAuthKeyLocked(keepAuthID)
		}
	}
	isKeptKey := func(authID int64) bool {
		if keepPerm == 0 && keepAuthID == 0 {
			return false
		}
		if (keepAuthID != 0 && authID == keepAuthID) || (keepPerm != 0 && authID == keepPerm) {
			return true
		}
		if ke := g.getAuthKeyReadLocked(authID); ke != nil && keepPerm != 0 && ke.PermAuthKeyID == keepPerm {
			return true
		}
		return false
	}

	// P0-D6: O(1) lookup via userAuthKeys secondary index.
	if uKeys := g.userAuthKeys[uid]; uKeys != nil {
		for kid := range uKeys {
			if isKeptKey(kid) {
				continue
			}
			delete(uKeys, kid)
			if ke := g.authKeys[kid]; ke != nil {
				ke.UserUID = ""
				pk := ke.PermAuthKeyID
				if pk == 0 {
					pk = kid
				}
				permIDs = append(permIDs, pk)
			}
			if _, dup := seenKeys[kid]; !dup {
				seenKeys[kid] = struct{}{}
				keyIDs = append(keyIDs, kid)
			}
		}
		if len(uKeys) == 0 {
			delete(g.userAuthKeys, uid)
		}
	}
	if m := g.sessionsByUser[uid]; m != nil {
		for sk, ls := range m {
			if (keepSess != nil && ls == keepSess) || isKeptKey(ls.AuthKeyID64) {
				continue
			}
			delete(m, sk)
			if _, ok := seen[ls]; !ok {
				seen[ls] = struct{}{}
				toClose = append(toClose, ls)
			}
			_, _, _, _, _, _, sid := ls.getClientMeta()
			if sid != "" {
				dbSessIDs = append(dbSessIDs, sid)
			}
			if pk := g.permKeyForAuthKeyLocked(ls.AuthKeyID64); pk != 0 {
				permIDs = append(permIDs, pk)
			}
		}
		if len(m) == 0 {
			delete(g.sessionsByUser, uid)
		}
	}
	for _, kid := range keyIDs {
		for _, ls := range g.sessionsByAuthKey[kid] {
			if ls == nil || (keepSess != nil && ls == keepSess) || isKeptKey(ls.AuthKeyID64) {
				continue
			}
			if _, ok := seen[ls]; !ok {
				seen[ls] = struct{}{}
				toClose = append(toClose, ls)
			}
			_, _, _, _, _, _, sid := ls.getClientMeta()
			if sid != "" {
				dbSessIDs = append(dbSessIDs, sid)
			}
			if pk := g.permKeyForAuthKeyLocked(ls.AuthKeyID64); pk != 0 {
				permIDs = append(permIDs, pk)
			}
		}
	}
	g.mu.Unlock()

	if g.store != nil {
		// SQL batch delete covers offline keys too!
		_ = g.store.DeleteOtherMTProtoKeysByUser(ctx, uid, keepPerm)
	}
	g.finalizeMTProtoKick(toClose, keyIDs, dbSessIDs, permIDs)
	return len(toClose)
}

func (g *Gateway) dropTempAuthKeys(ctx context.Context, sess *liveSession, except []int64) {
	if sess == nil {
		return
	}
	keep := make(map[int64]bool, len(except)+1)
	keep[sess.AuthKeyID64] = true
	for _, id := range except {
		keep[id] = true
	}
	var toDelete []int64
	g.mu.Lock()
	cur := g.getAuthKeyReadLocked(sess.AuthKeyID64)
	permID := int64(0)
	if cur != nil {
		permID = cur.PermAuthKeyID
	}
	if permID != 0 && g.permAuthKeys != nil {
		if siblings := g.permAuthKeys[permID]; siblings != nil {
			for kid := range siblings {
				if !keep[kid] {
					toDelete = append(toDelete, kid)
				}
			}
			for _, kid := range toDelete {
				g.deleteAuthKeyLocked(kid)
			}
		}
	}
	g.mu.Unlock()

	if g.store != nil {
		for _, kid := range toDelete {
			_ = g.store.DeleteMTProtoAuthKey(ctx, kid)
		}
	}
}

func (g *Gateway) touchUnboundAuthKey(keyID int64) {
	if g == nil || keyID == 0 {
		return
	}
	g.mu.Lock()
	if g.unboundAuthKeys != nil {
		g.unboundAuthKeys.TouchLocked(keyID)
		if e, ok := g.unboundAuthKeys.GetReadLocked(keyID); ok && e != nil && e.PermAuthKeyID != 0 {
			g.unboundAuthKeys.TouchLocked(e.PermAuthKeyID)
		}
	}
	g.mu.Unlock()
}

func (g *Gateway) saveAuthExport(tokKey, uid string, tgUserID int64, unconfirmed bool) {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.authExports == nil {
		g.authExports = make(map[string]authExportEntry)
	}
	for k, v := range g.authExports {
		if now.After(v.ExpiresAt) {
			delete(g.authExports, k)
		}
	}
	g.authExports[tokKey] = authExportEntry{
		UserUID:     uid,
		TGUserID:    tgUserID,
		Unconfirmed: unconfirmed,
		ExpiresAt:   now.Add(5 * time.Minute),
	}
}

func (g *Gateway) consumeAuthExport(tokKey string) (string, int64, bool, bool) {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.authExports[tokKey]
	if !ok {
		return "", 0, false, false
	}
	delete(g.authExports, tokKey)
	if now.After(entry.ExpiresAt) {
		return "", 0, false, false
	}
	return entry.UserUID, entry.TGUserID, entry.Unconfirmed, true
}

func (g *Gateway) ensureLiveSession(sessionID int64, entry *authKeyEntry, conn *mtConn) (*liveSession, bool) {
	sess, created, _ := g.ensureLiveSessionWithMigration(sessionID, entry, conn)
	return sess, created
}

func (g *Gateway) ensureLiveSessionWithMigration(sessionID int64, entry *authKeyEntry, conn *mtConn) (*liveSession, bool, bool) {
	sk := sessionKey{authKeyID: uint64(entry.KeyID64), sessionID: sessionID}
	effectivePerm := entry.PermAuthKeyID
	if effectivePerm == 0 {
		effectivePerm = entry.KeyID64
	}
	canonicalSID := mtSessionIDForPermKey(effectivePerm)

	// Restore persisted DBSessionID and device metadata on reconnect so AccountsGetAuthorizations
	// never loses device model/platform/app version after socket reconnection!
	var restoredDBSess *models.UserSession
	restoredSID := ""
	if entry.UserUID != "" && canonicalSID != "" && g.store != nil {
		qctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if dbSess, err := g.store.GetSessionByID(qctx, canonicalSID); err == nil && dbSess != nil {
			restoredSID = canonicalSID
			restoredDBSess = dbSess
		}
		cancel()
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	// Merge cached metadata across temp entry, perm entry, and DB row.
	permEntry := g.getAuthKeyReadLocked(effectivePerm)
	mergedAPIID := entry.APIID
	mergedDev := entry.DeviceModel
	mergedSys := entry.SystemVersion
	mergedApp := entry.AppVersion
	mergedLang := entry.LangPack
	mergedPlat := entry.Platform
	if permEntry != nil {
		if mergedAPIID == 0 {
			mergedAPIID = permEntry.APIID
		}
		if mergedDev == "" {
			mergedDev = permEntry.DeviceModel
		}
		if mergedSys == "" {
			mergedSys = permEntry.SystemVersion
		}
		if mergedApp == "" {
			mergedApp = permEntry.AppVersion
		}
		if mergedLang == "" {
			mergedLang = permEntry.LangPack
		}
		if mergedPlat == "" {
			mergedPlat = permEntry.Platform
		}
	}
	if restoredDBSess != nil {
		if mergedDev == "" && strings.TrimSpace(restoredDBSess.DeviceName) != "" {
			mergedDev = restoredDBSess.DeviceName
		}
		if mergedPlat == "" && strings.TrimSpace(restoredDBSess.Platform) != "" {
			mergedPlat = restoredDBSess.Platform
		}
		if mergedSys == "" && strings.TrimSpace(restoredDBSess.SystemVersion) != "" {
			mergedSys = restoredDBSess.SystemVersion
		}
		if mergedApp == "" && strings.TrimSpace(restoredDBSess.AppVersion) != "" {
			mergedApp = restoredDBSess.AppVersion
		}
		// Persist hydrated values back into authKeyEntry & permEntry for sibling reconnects
		if entry.DeviceModel == "" {
			entry.DeviceModel = mergedDev
		}
		if entry.Platform == "" {
			entry.Platform = mergedPlat
		}
		if entry.SystemVersion == "" {
			entry.SystemVersion = mergedSys
		}
		if entry.AppVersion == "" {
			entry.AppVersion = mergedApp
		}
		if permEntry != nil {
			if permEntry.DeviceModel == "" {
				permEntry.DeviceModel = mergedDev
			}
			if permEntry.Platform == "" {
				permEntry.Platform = mergedPlat
			}
			if permEntry.SystemVersion == "" {
				permEntry.SystemVersion = mergedSys
			}
			if permEntry.AppVersion == "" {
				permEntry.AppVersion = mergedApp
			}
		}
	}

	if existing, ok := g.liveSessions[sk]; ok {
		prevConn := existing.getConn()
		migrated := conn != nil && prevConn != conn
		existing.setConn(conn)
		if existing.getUserUID() == "" && entry.UserUID != "" {
			existing.setUserUID(entry.UserUID)
			if g.sessionsByUser[entry.UserUID] == nil {
				g.sessionsByUser[entry.UserUID] = make(map[sessionKey]*liveSession)
			}
			g.sessionsByUser[entry.UserUID][sk] = existing
		}
		curAPI, curDev, curSys, curApp, curPlat, _, curSID := existing.getClientMeta()
		if curSID == "" && restoredSID != "" {
			existing.setDBSessionID(restoredSID)
		}
		if curDev == "" || curPlat == "" || curSys == "" || curApp == "" || curAPI == 0 {
			existing.hydrateMissingMeta(mergedAPIID, mergedDev, mergedSys, mergedApp, mergedLang, mergedPlat)
		}
		return existing, false, migrated
	}

	// P0-D6: Enforce max 16 live sessions per authKey (prune detached nil-conn sessions first).
	if g.sessionsByAuthKey == nil {
		g.sessionsByAuthKey = make(map[int64]map[sessionKey]*liveSession)
	}
	if am := g.sessionsByAuthKey[entry.KeyID64]; len(am) >= maxLiveSessionsPerAuthKey {
		for oldSK, oldSess := range am {
			if oldSess == nil || oldSess.getConn() == nil {
				delete(am, oldSK)
				delete(g.liveSessions, oldSK)
				if oldSess != nil {
					if u := oldSess.getUserUID(); u != "" {
						if um := g.sessionsByUser[u]; um != nil {
							delete(um, oldSK)
							if len(um) == 0 {
								delete(g.sessionsByUser, u)
							}
						}
					}
				}
			}
		}
		if len(am) >= maxLiveSessionsPerAuthKey {
			return nil, false, false
		}
	}

	sess := &liveSession{
		SessionID:     sessionID,
		AuthKeyID64:   entry.KeyID64,
		AuthKey:       entry.Key,
		Salt:          entry.Salt,
		UserUID:       entry.UserUID,
		Layer:         entry.Layer,
		Conn:          conn,
		APIID:         mergedAPIID,
		DeviceModel:   mergedDev,
		SystemVersion: mergedSys,
		AppVersion:    mergedApp,
		LangPack:      mergedLang,
		Platform:      mergedPlat,
		DBSessionID:   restoredSID,
	}
	if restoredDBSess != nil && !restoredDBSess.CreatedAt.IsZero() {
		sess.CreatedAt = restoredDBSess.CreatedAt
	}
	g.liveSessions[sk] = sess
	if g.sessionsByAuthKey[entry.KeyID64] == nil {
		g.sessionsByAuthKey[entry.KeyID64] = make(map[sessionKey]*liveSession)
	}
	g.sessionsByAuthKey[entry.KeyID64][sk] = sess
	if entry.UserUID != "" {
		if g.sessionsByUser[entry.UserUID] == nil {
			g.sessionsByUser[entry.UserUID] = make(map[sessionKey]*liveSession)
		}
		g.sessionsByUser[entry.UserUID][sk] = sess
	}
	return sess, true, false
}

func (s *liveSession) hydrateMissingMeta(apiID int, deviceModel, systemVersion, appVersion, langPack, platform string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.APIID == 0 && apiID > 0 {
		s.APIID = apiID
	}
	if s.DeviceModel == "" && deviceModel != "" {
		s.DeviceModel = deviceModel
	}
	if s.SystemVersion == "" && systemVersion != "" {
		s.SystemVersion = systemVersion
	}
	if s.AppVersion == "" && appVersion != "" {
		s.AppVersion = appVersion
	}
	if s.LangPack == "" && langPack != "" {
		s.LangPack = langPack
	}
	if s.Platform == "" && platform != "" {
		s.Platform = platform
	}
	s.mu.Unlock()
}

func (g *Gateway) cacheAuthKeyClientMeta(authKeyID int64, apiID int, deviceModel, systemVersion, appVersion, langPack, platform string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	apply := func(e *authKeyEntry) {
		if e == nil {
			return
		}
		if apiID > 0 {
			e.APIID = apiID
		}
		if deviceModel != "" {
			e.DeviceModel = deviceModel
		}
		if systemVersion != "" {
			e.SystemVersion = systemVersion
		}
		if appVersion != "" {
			e.AppVersion = appVersion
		}
		if langPack != "" {
			e.LangPack = langPack
		}
		if platform != "" {
			e.Platform = platform
		}
	}
	if e := g.getAuthKeyReadLocked(authKeyID); e != nil {
		apply(e)
		if e.PermAuthKeyID != 0 {
			apply(g.getAuthKeyReadLocked(e.PermAuthKeyID))
		}
	}
}

func (g *Gateway) getUserPrivacyCached(ctx context.Context, uid string) map[string]models.PrivacyRule {
	if g == nil || g.store == nil || uid == "" {
		return nil
	}
	now := time.Now()
	g.privacyCacheMu.RLock()
	if ce, ok := g.privacyCache[uid]; ok && now.Before(ce.expiresAt) {
		g.privacyCacheMu.RUnlock()
		return ce.rules
	}
	g.privacyCacheMu.RUnlock()

	rules, err := g.store.GetUserPrivacySettings(ctx, uid)
	if err != nil {
		return nil
	}
	g.privacyCacheMu.Lock()
	if g.privacyCache == nil {
		g.privacyCache = make(map[string]cachedPrivacyEntry)
	}
	if len(g.privacyCache) > 10000 {
		g.privacyCache = make(map[string]cachedPrivacyEntry)
	}
	g.privacyCache[uid] = cachedPrivacyEntry{
		rules:     rules,
		expiresAt: now.Add(3 * time.Second),
	}
	g.privacyCacheMu.Unlock()
	return rules
}

func (g *Gateway) invalidateUserPrivacyCache(uid string) {
	if g == nil || uid == "" {
		return
	}
	g.privacyCacheMu.Lock()
	delete(g.privacyCache, uid)
	g.privacyCacheMu.Unlock()
}

func (g *Gateway) unregisterLiveSession(sk sessionKey, conn *mtConn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	sess, ok := g.liveSessions[sk]
	if !ok || sess.getConn() != conn {
		return
	}
	delete(g.liveSessions, sk)
	if am := g.sessionsByAuthKey[sess.AuthKeyID64]; am != nil {
		delete(am, sk)
		if len(am) == 0 {
			delete(g.sessionsByAuthKey, sess.AuthKeyID64)
		}
	}
	if uid := sess.getUserUID(); uid != "" {
		if m := g.sessionsByUser[uid]; m != nil {
			delete(m, sk)
			if len(m) == 0 {
				delete(g.sessionsByUser, uid)
			}
		}
	}
}

func (g *Gateway) sendProtoError(ctx context.Context, conn *mtConn, code int32) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var buf bin.Buffer
	buf.PutInt32(-code)
	return conn.Send(ctx, &buf)
}

func (g *Gateway) sendEncrypted(ctx context.Context, sess *liveSession, msgType proto.MessageType, contentRelated bool, payload bin.Encoder) error {
	return g.sendEncryptedOnConn(ctx, sess, nil, msgType, contentRelated, payload)
}

func (g *Gateway) sendEncryptedOnConn(ctx context.Context, sess *liveSession, targetConn *mtConn, msgType proto.MessageType, contentRelated bool, payload bin.Encoder) error {
	if sess == nil {
		return errors.New("nil session")
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var plain bin.Buffer
	if err := payload.Encode(&plain); err != nil {
		return err
	}
	sess.sendMu.Lock()
	defer sess.sendMu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	conn := targetConn
	if conn == nil {
		conn = sess.getConn()
	}
	if conn == nil {
		return errors.New("nil session")
	}
	data := crypto.EncryptedMessageData{
		SessionID:              sess.SessionID,
		Salt:                   sess.Salt,
		SeqNo:                  sess.nextSeqNo(contentRelated),
		MessageID:              g.msgIDGen.New(msgType),
		MessageDataLen:         int32(plain.Len()),
		MessageDataWithPadding: plain.Copy(),
	}
	var out bin.Buffer
	if err := g.cipher.Encrypt(sess.AuthKey, data, &out); err != nil {
		return err
	}
	return conn.Send(ctx, &out)
}

func (g *Gateway) sendResult(r *reqCtx, obj bin.Encoder) error {
	if r != nil && r.ctx != nil && r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	var body bin.Buffer
	if err := obj.Encode(&body); err != nil {
		return err
	}
	resObj := &proto.Result{
		RequestMessageID: r.msgID,
		Result:           body.Raw(),
	}
	err := g.sendEncryptedOnConn(r.ctx, r.session, r.reqConn, proto.MessageServerResponse, true, resObj)
	if err != nil && r.session != nil {
		// Round 10: if the original TCP socket closed while a large media send was finishing,
		// deliver the result on the session's current live socket if reconnected.
		if curConn := r.session.getConn(); curConn != nil && curConn != r.reqConn {
			err = g.sendEncryptedOnConn(r.ctx, r.session, curConn, proto.MessageServerResponse, true, resObj)
		}
	}
	if err == nil && r.session != nil && r.msgID != 0 {
		r.session.setMsgState(r.msgID, 4) // 4 = received & response sent
	}
	return err
}

func (g *Gateway) sendRPCError(r *reqCtx, code int, msg string) error {
	if r != nil && r.ctx != nil && r.ctx.Err() != nil {
		return nil
	}
	return g.sendResult(r, &mt.RPCError{
		ErrorCode:    code,
		ErrorMessage: msg,
	})
}

func (g *Gateway) sendBool(r *reqCtx, v bool) error {
	if v {
		return g.sendResult(r, &tg.BoolTrue{})
	}
	return g.sendResult(r, &tg.BoolFalse{})
}

// shouldRejectZeroSaltWithBadServerSalt reports whether an encrypted frame carrying Salt==0
// is a salt-bootstrap ping probe (iOS MTProtoKit _bindMtProto time-fix ping or Windows tdesktop
// authKeyChecked ping) that expects mt.BadServerSalt (error 48) to adopt sess.Salt.
//
// Android tgnet ConnectionTypeDownload (when hasMediaAddress()==false on single-edge deployments)
// has an empty mediaServerSalts table on cold start and sends its initial media download RPC
// (upload.getFile wrapped in invokeWithLayer/initConnection/invokeWithoutUpdates or msg_container)
// with Salt==0. Replying mt.BadServerSalt causes tgnet to enqueue TL_get_future_salts on
// ConnectionTypeGenericMedia (which lacks authKeyMediaTemp), livelocking HandshakeTypeTemp every
// ~2s on Android v4.0.13+. Letting non-ping Salt==0 RPCs proceed emits mt.NewSessionCreated{ServerSalt}
// (populating mediaServerSalts cleanly via ConnectionsManager.cpp:1525) and completes the RPC in 1 RTT.
func shouldRejectZeroSaltWithBadServerSalt(raw []byte) bool {
	if len(raw) < 4 {
		return false
	}
	b := &bin.Buffer{Buf: raw}
	id, err := b.PeekID()
	if err != nil {
		return false
	}
	switch id {
	case mt.PingRequestTypeID, mt.PingDelayDisconnectRequestTypeID:
		return true
	case proto.MessageContainerTypeID:
		if len(raw) < 8 {
			return false
		}
		cnt := int32(binary.LittleEndian.Uint32(raw[4:8]))
		if cnt <= 0 || cnt > maxContainerMessages {
			return false
		}
		var container proto.MessageContainer
		if err := container.Decode(&bin.Buffer{Buf: raw}); err != nil || len(container.Messages) == 0 {
			return false
		}
		hasPing := false
		for _, m := range container.Messages {
			if len(m.Body) < 4 {
				return false
			}
			mid, err := (&bin.Buffer{Buf: m.Body}).PeekID()
			if err != nil {
				return false
			}
			switch mid {
			case mt.PingRequestTypeID, mt.PingDelayDisconnectRequestTypeID:
				hasPing = true
			case mt.MsgsAckTypeID:
				// Allowed alongside ping in salt-bootstrap container
			default:
				return false
			}
		}
		return hasPing
	default:
		return false
	}
}

func isPureMediaRPC(id uint32) bool {
	switch id {
	case tg.UploadGetFileRequestTypeID,
		tg.UploadSaveFilePartRequestTypeID,
		tg.UploadSaveBigFilePartRequestTypeID,
		tg.UploadGetWebFileRequestTypeID,
		tg.UploadGetCDNFileRequestTypeID,
		tg.UploadGetFileHashesRequestTypeID:
		return true
	default:
		return false
	}
}

func (g *Gateway) dispatchEnvelope(r *reqCtx) error {
	if r.ctx != nil && r.ctx.Err() != nil {
		return errRequestCanceled
	}
	if r.depth > maxEnvelopeRecursionDepth {
		return fmt.Errorf("%w: recursion depth %d > %d", errEnvelopeLimitExceeded, r.depth, maxEnvelopeRecursionDepth)
	}
	if r.decompressedBytes == nil {
		r.decompressedBytes = &atomic.Int64{}
	}
	if r.buf.Len() < 4 {
		return nil
	}
	id, err := r.buf.PeekID()
	if err != nil {
		return err
	}

	switch id {
	case proto.MessageContainerTypeID:
		if r.takeoutID != 0 {
			return g.sendRPCError(r, 400, "TAKEOUT_INVALID")
		}
		// Never keep an outer container's msgID registered in rpcTracker.inFlight while children run
		// (even if wrapped in GzipPacked or another outer envelope).
		if r.finishSelf != nil {
			r.finishSelf()
		}
		// P0-D7: Validate container item count BEFORE proto.MessageContainer.Decode allocates slices.
		if len(r.buf.Buf) < 8 {
			return io.ErrUnexpectedEOF
		}
		cnt := int32(binary.LittleEndian.Uint32(r.buf.Buf[4:8]))
		if cnt < 0 || cnt > maxContainerMessages {
			return fmt.Errorf("%w: container messages %d > %d", errEnvelopeLimitExceeded, cnt, maxContainerMessages)
		}
		var container proto.MessageContainer
		if err := container.Decode(r.buf); err != nil {
			return err
		}
		if len(container.Messages) > maxContainerMessages {
			return fmt.Errorf("%w: container messages %d > %d", errEnvelopeLimitExceeded, len(container.Messages), maxContainerMessages)
		}
		for _, m := range container.Messages {
			if r.ctx != nil && r.ctx.Err() != nil {
				return errRequestCanceled
			}
			bodyCopy := append([]byte(nil), m.Body...)
			child := &reqCtx{
				ctx:               r.ctx,
				connCtx:           r.connCtx,
				closeConn:         r.closeConn,
				session:           r.session,
				reqConn:           r.reqConn,
				msgID:             m.ID,
				buf:               &bin.Buffer{Buf: bodyCopy},
				mediaPool:         r.mediaPool,
				sendMediaPool:     r.sendMediaPool,
				rpcTracker:        r.rpcTracker,
				depth:             r.depth + 1,
				takeoutID:         r.takeoutID,
				decompressedBytes: r.decompressedBytes,
			}
			if r.mediaPool != nil && isIdempotentMediaPayload(bodyCopy) {
				finish := r.rpcTracker.begin(child.msgID)
				child.finishSelf = finish
				if r.connCtx != nil {
					child.ctx = withSessionDC(r.connCtx, g.connDC(r.session))
				}
				r.mediaPool.submit(func() {
					defer finish()
					if err, panicked := g.dispatchEnvelopeSafe(child); panicked {
						return
					} else if err != nil && !errors.Is(err, errRequestCanceled) {
						uid := ""
						if r.session != nil {
							uid = r.session.getUserUID()
						}
						log.Printf("[mtproto] async container media err uid=%s: %v", uid, err)
						if errors.Is(err, errEnvelopeLimitExceeded) && child.closeConn != nil {
							child.closeConn()
						}
					}
				})
			} else if r.sendMediaPool != nil && (isAsyncMediaSendPayload(bodyCopy) || hasInFlightInvokeAfterDep(bodyCopy, child.msgID, r.rpcTracker)) {
				finish := r.rpcTracker.begin(child.msgID)
				child.finishSelf = finish
				submitted := r.sendMediaPool.trySubmit(func() {
					defer finish()
					parentCtx := r.connCtx
					if parentCtx == nil {
						parentCtx = r.ctx
					}
					if parentCtx == nil {
						parentCtx = context.Background()
					}
					sendCtx, sendCancel := context.WithTimeout(withSessionDC(parentCtx, g.connDC(r.session)), 180*time.Second)
					defer sendCancel()
					child.ctx = sendCtx
					if err, panicked := g.dispatchEnvelopeSafe(child); panicked {
						return
					} else if err != nil && !errors.Is(err, errRequestCanceled) {
						uid := ""
						if r.session != nil {
							uid = r.session.getUserUID()
						}
						log.Printf("[mtproto] async container media send err uid=%s: %v", uid, err)
						if errors.Is(err, errEnvelopeLimitExceeded) && child.closeConn != nil {
							child.closeConn()
						}
					}
				})
				if !submitted {
					finish()
					parentCtx := r.connCtx
					if parentCtx == nil {
						parentCtx = r.ctx
					}
					g.sendPoolSaturatedFloodWait(child, parentCtx)
				}
			} else {
				var finish func()
				if !isMessageContainerPayload(bodyCopy) {
					finish = r.rpcTracker.begin(child.msgID)
					child.finishSelf = finish
				}
				err, panicked := g.dispatchEnvelopeSafe(child)
				if finish != nil {
					finish()
				}
				if panicked {
					return errEnvelopeLimitExceeded
				}
				if errors.Is(err, errEnvelopeLimitExceeded) {
					return err
				}
			}
		}
		return nil

	case proto.GZIPTypeID:
		// P0-D7: Bounded streaming GZIP decompression (<= 12 MiB cumulative per frame) with per-chunk
		// atomic accounting to eliminate concurrent MessageContainer decompression TOCTOU amplification.
		if err := r.buf.ConsumeID(proto.GZIPTypeID); err != nil {
			return err
		}
		packed, err := r.buf.Bytes()
		if err != nil {
			return err
		}
		if r.decompressedBytes != nil && r.decompressedBytes.Load() >= maxFrameDecompressedBytes {
			return fmt.Errorf("%w: decompressed byte budget exceeded", errEnvelopeLimitExceeded)
		}
		gzr, err := gzip.NewReader(bytes.NewReader(packed))
		if err != nil {
			return err
		}
		var out bytes.Buffer
		var chunk [32 << 10]byte
		for {
			if r.ctx != nil && r.ctx.Err() != nil {
				_ = gzr.Close()
				return errRequestCanceled
			}
			n, readErr := gzr.Read(chunk[:])
			if n > 0 {
				if r.decompressedBytes != nil {
					if r.decompressedBytes.Add(int64(n)) > maxFrameDecompressedBytes {
						_ = gzr.Close()
						return fmt.Errorf("%w: decompressed payload exceeds %d bytes", errEnvelopeLimitExceeded, maxFrameDecompressedBytes)
					}
				} else if int64(out.Len()+n) > maxFrameDecompressedBytes {
					_ = gzr.Close()
					return fmt.Errorf("%w: decompressed payload exceeds %d bytes", errEnvelopeLimitExceeded, maxFrameDecompressedBytes)
				}
				_, _ = out.Write(chunk[:n])
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				_ = gzr.Close()
				return readErr
			}
		}
		if err := gzr.Close(); err != nil {
			return err
		}
		r.depth++
		r.buf = &bin.Buffer{Buf: out.Bytes()}
		return g.dispatchEnvelope(r)

	case mt.MsgsAckTypeID:
		var ack mt.MsgsAck
		_ = ack.Decode(r.buf)
		return nil

	case mt.MsgsStateReqTypeID:
		return g.handleMsgsStateReq(r)

	case destroyAuthKeyRequestTypeID:
		return g.handleDestroyAuthKey(r)

	case mt.PingRequestTypeID:
		var req mt.PingRequest
		if err := req.Decode(r.buf); err != nil {
			return err
		}
		if r.session != nil {
			g.touchUnboundAuthKey(r.session.AuthKeyID64)
		}
		return g.sendEncryptedOnConn(r.ctx, r.session, r.reqConn, proto.MessageServerResponse, false, &mt.Pong{
			MsgID:  r.msgID,
			PingID: req.PingID,
		})

	case mt.PingDelayDisconnectRequestTypeID:
		var req mt.PingDelayDisconnectRequest
		if err := req.Decode(r.buf); err != nil {
			return err
		}
		if r.session != nil {
			g.touchUnboundAuthKey(r.session.AuthKeyID64)
		}
		if r.reqConn != nil && req.DisconnectDelay > 0 {
			d := time.Duration(req.DisconnectDelay) * time.Second
			if d < 30*time.Second {
				d = 30 * time.Second
			} else if d > 480*time.Second {
				d = 480 * time.Second
			}
			r.reqConn.setIdleTimeout(d)
		}
		return g.sendEncryptedOnConn(r.ctx, r.session, r.reqConn, proto.MessageServerResponse, false, &mt.Pong{
			MsgID:  r.msgID,
			PingID: req.PingID,
		})

	case mt.GetFutureSaltsRequestTypeID:
		var req mt.GetFutureSaltsRequest
		if err := req.Decode(r.buf); err != nil {
			return err
		}
		now := int(time.Now().Unix())
		return g.sendEncryptedOnConn(r.ctx, r.session, r.reqConn, proto.MessageServerResponse, false, &mt.FutureSalts{
			ReqMsgID: r.msgID,
			Now:      now,
			Salts: []mt.FutureSalt{{
				ValidSince: now - 3600,
				ValidUntil: now + 86400*365,
				Salt:       r.session.Salt,
			}},
		})

	case mt.RPCDropAnswerRequestTypeID:
		var req mt.RPCDropAnswerRequest
		_ = req.Decode(r.buf)
		return g.sendResult(r, &mt.RPCAnswerDroppedRunning{})

	case mt.DestroySessionRequestTypeID:
		var req mt.DestroySessionRequest
		if err := req.Decode(r.buf); err != nil {
			return err
		}
		return g.sendResult(r, &mt.DestroySessionOk{SessionID: req.SessionID})

	case mt.HTTPWaitRequestTypeID:
		var req mt.HTTPWaitRequest
		_ = req.Decode(r.buf)
		return nil

	// Unwrap Layer / InitConnection / InvokeAfter / InvokeWithoutUpdates wrappers recursively (bounded by maxEnvelopeRecursionDepth)
	case tg.InvokeWithLayerRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		layer, err := r.buf.Int()
		if err != nil {
			return err
		}
		if layer > 0 {
			r.session.setLayer(layer)
		}
		r.depth++
		return g.dispatchEnvelope(r)

	case tg.InitConnectionRequestTypeID:
		var rawInit initConnectionHeader
		if err := rawInit.decodeHeader(r.buf); err != nil {
			return err
		}
		if r.session != nil {
			r.session.setClientMeta(rawInit.apiID, rawInit.deviceModel, rawInit.systemVersion, rawInit.appVersion, rawInit.langPack)
			apiID, devModel, sysVer, appVer, plat, _, _ := r.session.getClientMeta()
			g.cacheAuthKeyClientMeta(r.session.AuthKeyID64, apiID, devModel, sysVer, appVer, rawInit.langPack, plat)
		}
		r.depth++
		return g.dispatchEnvelope(r)

	case tg.InvokeWithoutUpdatesRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		// v4.6.4: Scope invokeWithoutUpdates strictly to this single RPC request;
		// NEVER permanently mute updates for the entire session!
		r.withoutUpdates = true
		r.depth++
		return g.dispatchEnvelope(r)

	case tg.InvokeAfterMsgRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		depID, err := r.buf.Long()
		if err != nil {
			return err
		}
		if err := r.rpcTracker.wait(r.ctx, r.msgID, depID); err != nil {
			return err
		}
		r.depth++
		return g.dispatchEnvelope(r)

	case tg.InvokeAfterMsgsRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		n, err := r.buf.VectorHeader()
		if err != nil {
			return err
		}
		if n < 0 || n > maxInvokeAfterMsgs {
			return fmt.Errorf("%w: invokeAfterMsgs count %d > %d", errEnvelopeLimitExceeded, n, maxInvokeAfterMsgs)
		}
		var depIDs []int64
		if n > 0 {
			depIDs = make([]int64, n)
			for i := 0; i < n; i++ {
				depID, err := r.buf.Long()
				if err != nil {
					return err
				}
				depIDs[i] = depID
			}
		}
		if err := r.rpcTracker.wait(r.ctx, r.msgID, depIDs...); err != nil {
			return err
		}
		r.depth++
		return g.dispatchEnvelope(r)

	case tg.InvokeWithMessagesRangeRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		var mr tg.MessageRange
		if err := mr.Decode(r.buf); err != nil {
			return err
		}
		r.depth++
		return g.dispatchEnvelope(r)

	case tg.InvokeWithTakeoutRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		takeoutID, err := r.buf.Long()
		if err != nil {
			return err
		}
		if r.takeoutID != 0 || takeoutID == 0 {
			return g.sendRPCError(r, 400, "TAKEOUT_INVALID")
		}
		r.takeoutID = takeoutID
		r.depth++
		return g.dispatchEnvelope(r)
	}

	if r.session != nil {
		if r.withoutUpdates && isPureMediaRPC(id) {
			r.session.seenWithoutUpdatesMedia.Store(true)
		} else if !r.withoutUpdates && !isPureMediaRPC(id) {
			r.session.seenUpdatesRPC.Store(true)
		}
		if r.msgID != 0 {
			r.session.setMsgState(r.msgID, 3) // 3 = received / in-flight
		}
	}

	// Acknowledge receipt of client RPC cleanly on originating socket.
	// Skip redundant standalone MsgsAck for upload.saveFilePart / upload.saveBigFilePart since
	// the immediate rpc_result(BoolTrue) already confirms receipt, halving per-part AES-IGE write locks!
	if id != tg.UploadSaveFilePartRequestTypeID && id != tg.UploadSaveBigFilePartRequestTypeID {
		_ = g.sendEncryptedOnConn(r.ctx, r.session, r.reqConn, proto.MessageFromServer, false, &mt.MsgsAck{
			MsgIDs: []int64{r.msgID},
		})
	}

	obj, err := g.dispatchRPC(r, id)
	if err != nil {
		if errors.Is(err, errRequestCanceled) || (r.ctx != nil && r.ctx.Err() != nil) {
			return nil
		}
		var rpcErr *tgerr.Error
		if errors.As(err, &rpcErr) {
			return g.sendRPCError(r, rpcErr.Code, rpcErr.Message)
		}
		return g.sendRPCError(r, 400, err.Error())
	}
	if obj != nil {
		return g.sendResult(r, obj)
	}
	return nil
}

// initConnectionHeader decodes the fixed prefix fields of initConnection#c1cd5ea9
// leaving r.buf positioned directly at the nested query TL object.
type initConnectionHeader struct {
	apiID          int
	deviceModel    string
	systemVersion  string
	appVersion     string
	systemLangCode string
	langPack       string
	langCode       string
}

func (h *initConnectionHeader) decodeHeader(b *bin.Buffer) error {
	if _, err := b.ID(); err != nil {
		return err
	}
	var flags bin.Fields
	if err := flags.Decode(b); err != nil {
		return err
	}
	apiID, err := b.Int()
	if err != nil {
		return err
	}
	h.apiID = apiID
	fields := []*string{&h.deviceModel, &h.systemVersion, &h.appVersion, &h.systemLangCode, &h.langPack, &h.langCode}
	for _, dst := range fields {
		s, err := b.String()
		if err != nil {
			return err
		}
		*dst = s
	}
	if flags.Has(0) { // proxy:InputClientProxy
		var proxy tg.InputClientProxy
		if err := proxy.Decode(b); err != nil {
			return err
		}
	}
	if flags.Has(1) { // params:JSONValue
		if _, err := tg.DecodeJSONValue(b); err != nil {
			return err
		}
	}
	return nil
}

// InvalidateAuthCacheForUser immediately removes all cached positive auth entries for uid.
func (g *Gateway) InvalidateAuthCacheForUser(uid string) {
	if g == nil || strings.TrimSpace(uid) == "" {
		return
	}
	g.authCacheMu.Lock()
	for k, e := range g.authCache {
		if e.uid == uid {
			delete(g.authCache, k)
		}
	}
	g.authCacheMu.Unlock()
}

// InvalidateAuthCacheForSession immediately removes all cached positive auth entries for dbSid.
func (g *Gateway) InvalidateAuthCacheForSession(dbSid string) {
	if g == nil || strings.TrimSpace(dbSid) == "" {
		return
	}
	g.authCacheMu.Lock()
	for k, e := range g.authCache {
		if e.dbSid == dbSid {
			delete(g.authCache, k)
		}
	}
	g.authCacheMu.Unlock()
}

func (g *Gateway) requireAuth(r *reqCtx) (*models.User, error) {
	if r == nil || r.session == nil {
		return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	if r.ctx != nil && r.ctx.Err() != nil {
		return nil, errRequestCanceled
	}
	_, _, _, _, _, _, dbSid := r.session.getClientMeta()
	permID := g.permKeyForAuthKey(r.session.AuthKeyID64)

	// 1. Instant in-memory revocation check (NEVER bypassed by authCache).
	if g.isRevokedInMemory(permID, r.session.AuthKeyID64, dbSid) {
		return nil, tgerr.New(401, "SESSION_REVOKED")
	}

	// 2. Check bound UID; lazily inherit from authKeyEntry / permEntry and wait briefly (<=400ms)
	// on freshly negotiated (<2s) unbound PFS temp keys so concurrent sessions sharing authKeyTemp
	// don't race ahead of auth.bindTempAuthKey and trigger 401 AUTH_KEY_PERM_EMPTY destroy loops.
	uid := r.session.getUserUID()
	if uid == "" {
		tryResolveUID := func() (resolved string, bindCh chan struct{}, isUnboundTemp bool, shouldWait bool) {
			g.mu.Lock()
			defer g.mu.Unlock()
			if cur := r.session.getUserUID(); cur != "" {
				return cur, nil, false, false
			}
			entry := g.getAuthKeyReadLocked(r.session.AuthKeyID64)
			if entry == nil {
				return "", nil, false, false
			}
			resolved = entry.UserUID
			if resolved == "" && entry.PermAuthKeyID != 0 {
				if pe := g.getAuthKeyReadLocked(entry.PermAuthKeyID); pe != nil && pe.UserUID != "" {
					resolved = pe.UserUID
					entry.UserUID = resolved
				}
			}
			if resolved != "" {
				r.session.setUserUID(resolved)
				sk := r.session.key()
				if g.liveSessions[sk] == r.session {
					if g.sessionsByUser[resolved] == nil {
						g.sessionsByUser[resolved] = make(map[sessionKey]*liveSession)
					}
					g.sessionsByUser[resolved][sk] = r.session
				}
				return resolved, nil, false, false
			}
			if entry.IsTemp && entry.PermAuthKeyID == 0 {
				fresh := !entry.CreatedAt.IsZero() && time.Since(entry.CreatedAt) < 2*time.Second
				return "", entry.bindCh, true, fresh
			}
			return "", nil, false, false
		}

		resolved, bindCh, isUnboundTemp, shouldWait := tryResolveUID()
		if resolved == "" && shouldWait {
			const maxTempBindWait = 400 * time.Millisecond
			if bindCh != nil {
				timer := time.NewTimer(maxTempBindWait)
				if r.ctx != nil {
					select {
					case <-bindCh:
					case <-timer.C:
					case <-r.ctx.Done():
						timer.Stop()
						return nil, errRequestCanceled
					}
				} else {
					select {
					case <-bindCh:
					case <-timer.C:
					}
				}
				timer.Stop()
			} else {
				deadline := time.Now().Add(maxTempBindWait)
				ticker := time.NewTicker(20 * time.Millisecond)
				for time.Now().Before(deadline) {
					if r.ctx != nil {
						select {
						case <-ticker.C:
						case <-r.ctx.Done():
							ticker.Stop()
							return nil, errRequestCanceled
						}
					} else {
						<-ticker.C
					}
					resolved, _, isUnboundTemp, _ = tryResolveUID()
					if resolved != "" || !isUnboundTemp {
						break
					}
				}
				ticker.Stop()
			}
			if resolved == "" {
				resolved, _, isUnboundTemp, _ = tryResolveUID()
			}
		}
		if resolved == "" {
			if isUnboundTemp {
				return nil, tgerr.New(401, "AUTH_KEY_PERM_EMPTY")
			}
			return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		uid = resolved
		permID = g.permKeyForAuthKey(r.session.AuthKeyID64)
		_, _, _, _, _, _, dbSid = r.session.getClientMeta()
		if dbSid == "" && permID != 0 && g.store != nil {
			if sid := mtSessionIDForPermKey(permID); sid != "" {
				qctx := r.ctx
				if qctx == nil {
					qctx = context.Background()
				}
				if dbSess, err := g.store.GetSessionByID(qctx, sid); err == nil && dbSess != nil {
					r.session.setDBSessionID(sid)
					dbSid = sid
				}
			}
		}
		if g.isRevokedInMemory(permID, r.session.AuthKeyID64, dbSid) {
			return nil, tgerr.New(401, "SESSION_REVOKED")
		}
	}

	// 3. Round 20: Short-TTL (5s) positive auth cache eliminates 2x PG queries per saveBigFilePart.
	cacheKey := dbSid + "|" + uid
	now := time.Now()
	g.authCacheMu.RLock()
	cached, hit := g.authCache[cacheKey]
	g.authCacheMu.RUnlock()
	if hit && now.Before(cached.expiresAt) && cached.user.Status == "active" && !cached.user.IsFrozen() {
		if dbSid != "" {
			g.touchSessionThrottled(r.ctx, dbSid)
		}
		uCopy := cached.user
		return &uCopy, nil
	}

	// 4. DB revocation check on cache miss.
	if dbSid != "" && g.store != nil {
		revoked, err := g.store.IsSessionRevoked(r.ctx, dbSid)
		if r.ctx != nil && r.ctx.Err() != nil {
			return nil, errRequestCanceled
		}
		if err != nil {
			return nil, tgerr.New(500, "INTERNAL")
		}
		if revoked {
			g.markRevoked(permID, dbSid)
			return nil, tgerr.New(401, "SESSION_REVOKED")
		}
	}

	// 5. Load user; distinguish ErrNotFound from canceled ctx or transient DB failures.
	u, err := g.store.GetUserByUID(r.ctx, uid)
	if r.ctx != nil && r.ctx.Err() != nil {
		return nil, errRequestCanceled
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}
		return nil, tgerr.New(500, "INTERNAL")
	}
	if u == nil {
		return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	if u.Status != "active" || u.IsFrozen() {
		return nil, tgerr.New(401, "USER_DEACTIVATED_BAN")
	}

	// Store positive snapshot in bounded 5s authCache.
	g.authCacheMu.Lock()
	if g.authCache == nil {
		g.authCache = make(map[string]cachedAuthEntry, 64)
	}
	if len(g.authCache) >= authCacheMaxEntries {
		for k, e := range g.authCache {
			if !now.Before(e.expiresAt) {
				delete(g.authCache, k)
			}
		}
		if len(g.authCache) >= authCacheMaxEntries {
			g.authCache = make(map[string]cachedAuthEntry, 256)
		}
	}
	g.authCache[cacheKey] = cachedAuthEntry{
		user:      *u,
		uid:       uid,
		dbSid:     dbSid,
		expiresAt: now.Add(authCacheTTL),
	}
	g.authCacheMu.Unlock()

	// 6. Keep session fresh in DB (throttled to once every 5 minutes per session).
	if dbSid != "" {
		g.touchSessionThrottled(r.ctx, dbSid)
	}
	return u, nil
}

// bufferedConn replays the first packet read before DH exchange starts.
type bufferedConn struct {
	transport.Conn
	mu    sync.Mutex
	queue [][]byte
}

func newBufferedConn(c transport.Conn) *bufferedConn {
	return &bufferedConn{Conn: c}
}

func (b *bufferedConn) push(data []byte) {
	b.mu.Lock()
	b.queue = append(b.queue, data)
	b.mu.Unlock()
}

func (b *bufferedConn) Recv(ctx context.Context, buf *bin.Buffer) error {
	b.mu.Lock()
	if len(b.queue) > 0 {
		data := b.queue[0]
		b.queue = b.queue[1:]
		b.mu.Unlock()
		buf.ResetTo(data)
		return nil
	}
	b.mu.Unlock()
	return b.Conn.Recv(ctx, buf)
}

// dispatchRPC routes decoded Layer 236/237 RPC method type IDs to domain handlers.
func (g *Gateway) dispatchRPC(r *reqCtx, id uint32) (bin.Encoder, error) {
	if id == tg.InvokeWithTakeoutRequestTypeID {
		if r.depth >= maxEnvelopeRecursionDepth || r.takeoutID != 0 {
			return nil, tgerr.New(400, "TAKEOUT_INVALID")
		}
		if _, err := r.buf.ID(); err != nil {
			return nil, err
		}
		takeoutID, err := r.buf.Long()
		if err != nil {
			return nil, err
		}
		if takeoutID == 0 {
			return nil, tgerr.New(400, "TAKEOUT_INVALID")
		}
		innerID, err := r.buf.PeekID()
		if err != nil {
			return nil, err
		}
		if innerID == tg.InvokeWithTakeoutRequestTypeID {
			return nil, tgerr.New(400, "TAKEOUT_INVALID")
		}
		r.takeoutID = takeoutID
		r.depth++
		return g.dispatchRPC(r, innerID)
	}
	if r.takeoutID != 0 {
		me, authErr := g.requireAuth(r)
		if authErr != nil {
			return nil, authErr
		}
		if tkErr := g.validateTakeoutSession(r.ctx, me, r.takeoutID); tkErr != nil {
			return nil, tkErr
		}
	}
	// R19-M2: Any active user interaction RPC proves the client is back in foreground.
	switch id {
	case tg.MessagesSendMessageRequestTypeID,
		tg.MessagesSendMediaRequestTypeID,
		tg.MessagesSendMultiMediaRequestTypeID,
		tg.MessagesForwardMessagesRequestTypeID,
		tg.MessagesReadHistoryRequestTypeID,
		tg.ChannelsReadHistoryRequestTypeID,
		tg.MessagesSetTypingRequestTypeID,
		tg.MessagesSendInlineBotResultRequestTypeID,
		tg.MessagesSendReactionRequestTypeID,
		tg.MessagesSendVoteRequestTypeID,
		tg.MessagesEditMessageRequestTypeID:
		r.session.setClientOffline(false)
	}
	// 0. Official Mini Apps (AttachMenu, WebView, BotApp, PopularAppBots)
	if res, handled, err := g.handleMiniAppsRPC(r, id); handled {
		return res, err
	}
	// 0b. 1-on-1 E2E Voice Calls (messages.getDhConfig, phone.*)
	if res, handled, err := g.handleCallsRPC(r, id); handled {
		return res, err
	}
	// 0c. Multi-Party Group Calls backed by Go Pion fadianbao-sfu (14 phone.*GroupCall RPCs)
	if res, handled, err := g.handleGroupCallsRPC(r, id); handled {
		return res, err
	}
	// 0d. Round 29 (v4.6.21) Telegram Official Blog Parity & Private AI RPCs
	if res, handled, err := g.handleRound29RPC(r, id); handled {
		return res, err
	}
	// 1. System, Config, LangPack & Bootstrap RPCs
	if res, handled, err := g.handleSystemRPC(r, id); handled {
		return res, err
	}
	// 2. Authentication & Session RPCs
	if res, handled, err := g.handleAuthRPC(r, id); handled {
		return res, err
	}
	// 3. Users, Profile & Contacts RPCs
	if res, handled, err := g.handleUsersRPC(r, id); handled {
		return res, err
	}
	// 4. Messages, Dialogs, Groups, Forward, Delete, Polls, Todos, Stickers RPCs
	if res, handled, err := g.handleMessagesRPC(r, id); handled {
		return res, err
	}
	// 4b. Group/Channel Management, Invites, History Clear & Dialog Pin/Archive RPCs
	if res, handled, err := g.handleGroupsRPC(r, id); handled {
		return res, err
	}
	// 4c. Round 4 Parity RPCs (chatlists.*, forum topics, stories.*, wallpapers/themes, birthday, adminLog)
	if res, handled, err := g.handleParityRPC(r, id); handled {
		return res, err
	}
	// 5. Media Upload & Download RPCs
	if res, handled, err := g.handleMediaRPC(r, id); handled {
		return res, err
	}
	// 6. Updates & Difference Sync RPCs
	if res, handled, err := g.handleUpdatesRPC(r, id); handled {
		return res, err
	}

	// Graceful fallback for non-essential optional Telegram Desktop background queries
	name := g.typesMap[id]
	log.Printf("[mtproto] unhandled RPC 0x%x (%s) uid=%s", id, name, r.session.getUserUID())
	return nil, tgerr.New(400, "METHOD_NOT_IMPLEMENTED_"+name)
}
