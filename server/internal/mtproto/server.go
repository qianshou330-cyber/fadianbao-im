package mtproto

import (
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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"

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

	mu             sync.RWMutex
	authKeys       map[int64]*authKeyEntry              // authKeyID -> entry
	liveSessions   map[sessionKey]*liveSession          // (authKeyID, sessionID) -> active connection
	sessionsByUser map[string]map[sessionKey]*liveSession // uid -> sessionKey -> liveSession
	authExports    map[string]authExportEntry           // hex token -> exported user auth

	uploadsMu         sync.Mutex
	uploads           map[uploadKey]*uploadBuffer
	userUploadBytes   map[string]int64
	globalUploadBytes atomic.Int64
	lastUploadSweep   atomic.Int64
	mediaDims         map[string][2]int // goFileID -> [width, height]
	mediaMetaCache    *mtMediaMetaCache

	authRateMu   sync.Mutex
	authFailures map[string][]time.Time // per-IP / per-username failed auth.signIn timestamps
	sendCodeHits map[string][]time.Time // per-IP / per-username auth.sendCode timestamps

	ptsMu      sync.Mutex
	userPts    map[string]*atomic.Int64 // uid -> monotonic personal pts
	channelPts map[string]*atomic.Int64 // groupID -> monotonic channel pts

	recentSentMu     sync.Mutex
	recentSentBySess map[string]recentOrigin // msgID -> originating MTProto sessionKey + assigned channelPts

	dbStickerMu      sync.RWMutex
	dbStickerByDocID map[int64]dbStickerRef
	dbStickerBySetID map[int64]models.StickerPack
	dbStickerByShort map[string]models.StickerPack

	qrLoginMu     sync.Mutex
	qrLoginTokens map[string]*qrLoginEntry

	slowModeMu       sync.Mutex
	slowModeLastSent map[string]time.Time // "groupID:uid" -> last message time

	ptsCounter atomic.Int64
	seqCounter atomic.Int64
	qtsCounter atomic.Int64
}

type qrLoginEntry struct {
	Token         []byte
	WaiterSession *liveSession
	AcceptedUID   string
	ExpiresAt     time.Time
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
	UserUID   string
	TGUserID  int64
	ExpiresAt time.Time
}

type authKeyEntry struct {
	Key           crypto.AuthKey
	KeyID64       int64
	PermAuthKeyID int64 // non-zero when this is a PFS temporary key bound to a permanent key
	UserUID       string
	Layer         int
	Salt          int64
}

type liveSession struct {
	SessionID     int64
	AuthKeyID64   int64
	AuthKey       crypto.AuthKey
	Salt          int64
	UserUID       string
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

	mu          sync.Mutex
	sendMu      sync.Mutex // serializes seqNo+msgID allocation & encrypted socket write for concurrent media workers
	seqNo       int32
	sentCreated bool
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

type reqCtx struct {
	ctx       context.Context
	session   *liveSession
	msgID     int64
	buf       *bin.Buffer
	mediaPool *connMediaPool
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
	mu            sync.Mutex // protects parts, partLocs, spillFile, spillPath, spillWriteOff, totalParts, totalBytes, lastActiveAt
	parts         map[int][]byte
	partLocs      map[int]uploadPartLoc
	spillFile     *os.File
	spillPath     string
	spillWriteOff int64
	totalParts    int
	totalBytes    int64
	committing    int // guarded by Gateway.uploadsMu
	inFlight      int // guarded by Gateway.uploadsMu
	createdAt     time.Time
	lastActiveAt  time.Time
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

	g := &Gateway{
		cfg:              cfg,
		store:            st,
		hub:              hub,
		apiSrv:           apiSrv,
		rsaKey:           priv,
		cipher:           crypto.NewServerCipher(rand.Reader),
		msgIDGen:         proto.NewMessageIDGen(clock.System.Now),
		idMap:            NewIDMapper(cfg.JWTSecret),
		typesMap:         tg.TypesMap(),
		dcID:             dcID,
		publicHost:       pubHost,
		publicPort:       pubPort,
		authKeys:         make(map[int64]*authKeyEntry),
		liveSessions:     make(map[sessionKey]*liveSession),
		sessionsByUser:   make(map[string]map[sessionKey]*liveSession),
		authExports:      make(map[string]authExportEntry),
		uploads:          make(map[uploadKey]*uploadBuffer),
		userUploadBytes:  make(map[string]int64),
		mediaDims:        make(map[string][2]int),
		mediaMetaCache:   newMTMediaMetaCache(mtMediaCacheCapacity),
		authFailures:     make(map[string][]time.Time),
		sendCodeHits:     make(map[string][]time.Time),
		userPts:          make(map[string]*atomic.Int64),
		channelPts:       make(map[string]*atomic.Int64),
		recentSentBySess: make(map[string]recentOrigin),
		dbStickerByDocID: make(map[int64]dbStickerRef),
		dbStickerBySetID: make(map[int64]models.StickerPack),
		dbStickerByShort: make(map[string]models.StickerPack),
		qrLoginTokens:    make(map[string]*qrLoginEntry),
		slowModeLastSent: make(map[string]time.Time),
	}
	g.lastUploadSweep.Store(time.Now().Unix())
	g.ptsCounter.Store(100)
	g.seqCounter.Store(1)
	g.qtsCounter.Store(0)

	g.idMap.SeedFromStore(context.Background(), st)
	if hub != nil {
		hub.AddEventListener(g.onHubEvent)
	}
	return g, nil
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

func (g *Gateway) ptsBaseline() int64 {
	base := int64(1000)
	if g.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		maxID, err := g.store.MaxMTProtoMsgID(ctx)
		cancel()
		if err == nil && int64(maxID) > base {
			base = int64(maxID)
		}
	}
	return base
}

func (g *Gateway) isFeatureAllowed(ctx context.Context, me *models.User, key string) bool {
	if g.store == nil {
		return true
	}
	settings, err := g.store.GetSettings(ctx)
	if err != nil {
		return true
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

func (g *Gateway) getUserPtsCounter(uid string) *atomic.Int64 {
	g.ptsMu.Lock()
	defer g.ptsMu.Unlock()
	c, ok := g.userPts[uid]
	if !ok {
		c = &atomic.Int64{}
		c.Store(g.ptsBaseline())
		g.userPts[uid] = c
	}
	return c
}

func (g *Gateway) currentUserPts(uid string) int {
	return int(g.getUserPtsCounter(uid).Load())
}

func (g *Gateway) nextUserPts(uid string) int {
	return int(g.getUserPtsCounter(uid).Add(1))
}

func (g *Gateway) addUserPts(uid string, delta int) int {
	if delta <= 0 {
		delta = 1
	}
	return int(g.getUserPtsCounter(uid).Add(int64(delta)))
}

func (g *Gateway) getChannelPtsCounter(gid string) *atomic.Int64 {
	g.ptsMu.Lock()
	defer g.ptsMu.Unlock()
	c, ok := g.channelPts[gid]
	if !ok {
		c = &atomic.Int64{}
		c.Store(g.ptsBaseline())
		g.channelPts[gid] = c
	}
	return c
}

func (g *Gateway) currentChannelPts(gid string) int {
	return int(g.getChannelPtsCounter(gid).Load())
}

func (g *Gateway) nextChannelPts(gid string) int {
	return int(g.getChannelPtsCounter(gid).Add(1))
}

func (g *Gateway) addChannelPts(gid string, delta int) int {
	if delta <= 0 {
		delta = 1
	}
	return int(g.getChannelPtsCounter(gid).Add(int64(delta)))
}

func (g *Gateway) setMediaDims(goFileID string, w, h int) {
	if goFileID == "" || w <= 0 || h <= 0 {
		return
	}
	g.uploadsMu.Lock()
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
		}
		go g.handleRawConn(ctx, raw)
	}
}

func (g *Gateway) handleRawConn(ctx context.Context, raw net.Conn) {
	defer raw.Close()

	conn, protoName, err := acceptMTProtoConn(raw)
	if err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			log.Printf("[mtproto] accept failed remote=%s err=%v", raw.RemoteAddr(), err)
		}
		return
	}
	connCtx, cancelConn := context.WithCancel(ctx)
	mediaPool := newConnMediaPool(connMediaWorkerPoolSize)
	connSessions := make(map[sessionKey]struct{})
	defer func() {
		cancelConn()
		_ = conn.Close()
		mediaPool.wait()
		for sk := range connSessions {
			g.unregisterLiveSession(sk, conn)
		}
	}()

	buffered := newBufferedConn(conn)
	b := new(bin.Buffer)
	for {
		b.Reset()
		if err := buffered.Recv(ctx, b); err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil {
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
			// Unencrypted MTProto 2.0 Diffie-Hellman + RSA-2048 key exchange
			// (also cleanly handles Telegram Desktop's fake req_pq liveness probe on every new TCP socket,
			// Android tgnet's unencrypted msgs_ack + negative media-temp DC IDs, and iOS MTProtoKit).
			connDC := conn.dcID
			if connDC <= 0 {
				connDC = g.dcID
			}
			buffered.push(b.Copy())
			res, err := g.runServerDHExchange(ctx, buffered, connDC)
			if err != nil {
				// Official Telegram Desktop sends a fake req_pq ping on every new TCP connection
				// and immediately follows with an encrypted frame once resPQ arrives.
				// Replay that frame directly into the main loop instead of replying -404.
				var unexp *exchange.UnexpectedEncryptedError
				if errors.As(err, &unexp) {
					buffered.push(unexp.Frame)
					continue
				}
				if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
					// Normal close of a speculative/losing fake req_pq probe socket
					return
				}
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					// Idle warm connection after fake req_pq liveness reply; return to main packet loop
					continue
				}
				log.Printf("[mtproto] dh exchange failed remote=%s proto=%s dc=%d err=%v", conn.RemoteAddr(), protoName, connDC, err)
				var exErr *exchange.ServerExchangeError
				if errors.As(err, &exErr) {
					_ = g.sendProtoError(ctx, conn, exErr.Code)
					return
				}
				return
			}
			if conn.dcID <= 0 && res.NegotiatedDC >= 1 && res.NegotiatedDC <= 5 {
				conn.dcID = res.NegotiatedDC
			}
			entry := g.saveAuthKey(ctx, res.Key, res.ServerSalt)
			log.Printf("[mtproto] dh ok remote=%s proto=%s dc=%d key=%d", conn.RemoteAddr(), protoName, res.NegotiatedDC, entry.KeyID64)
			continue
		}

		entry, ok := g.lookupAuthKey(ctx, authKeyID64)
		if !ok {
			_ = g.sendProtoError(ctx, conn, codec.CodeAuthKeyNotFound)
			continue
		}

		encMsg := &crypto.EncryptedMessage{}
		if err := encMsg.DecodeWithoutCopy(b); err != nil {
			return
		}
		plain, err := g.cipher.Decrypt(entry.Key, encMsg)
		if err != nil {
			log.Printf("[mtproto] decrypt failed remote=%s key=%d err=%v", conn.RemoteAddr(), authKeyID64, err)
			_ = g.sendProtoError(ctx, conn, codec.CodeAuthKeyNotFound)
			continue
		}

		sess, _ := g.ensureLiveSession(plain.SessionID, entry, conn)
		connSessions[sess.key()] = struct{}{}

		// MTProto 2.0 spec: when a client sends Salt=0 (notably iOS MTProtoKit's
		// _bindMtProto time-fix ping when initializing an explicit temporary auth key
		// before auth.bindTempAuthKey), replying with Pong leaves the client's salt
		// table empty and livelocks in an infinite ping/pong loop. Return
		// bad_server_salt (#edab447b, error 48) with sess.Salt so the client adopts
		// the server salt immediately and proceeds to bind/RPC.
		if plain.Salt == 0 && sess.Salt != 0 {
			_ = g.sendEncrypted(ctx, sess, proto.MessageServerResponse, false, &mt.BadServerSalt{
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
			_ = g.sendEncrypted(ctx, sess, proto.MessageFromServer, true, &mt.NewSessionCreated{
				FirstMsgID: plain.MessageID,
				UniqueID:   plain.SessionID ^ plain.MessageID,
				ServerSalt: sess.Salt,
			})
		}

		reqData := append([]byte(nil), plain.Data()...)
		rc := &reqCtx{
			ctx:       withSessionDC(connCtx, g.connDC(sess)),
			session:   sess,
			msgID:     plain.MessageID,
			buf:       &bin.Buffer{Buf: reqData},
			mediaPool: mediaPool,
		}
		if isIdempotentMediaPayload(reqData) {
			mediaPool.submit(func() {
				if err := g.dispatchEnvelope(rc); err != nil {
					log.Printf("[mtproto] dispatch err uid=%s: %v", sess.getUserUID(), err)
				}
			})
		} else {
			peekID, _ := rc.buf.PeekID()
			if peekID != proto.MessageContainerTypeID && peekID != mt.MsgsAckTypeID && peekID != mt.PingRequestTypeID && peekID != mt.PingDelayDisconnectRequestTypeID {
				mediaPool.wait()
			}
			if err := g.dispatchEnvelope(rc); err != nil {
				log.Printf("[mtproto] dispatch err uid=%s: %v", sess.getUserUID(), err)
			}
		}
	}
}

func (g *Gateway) saveAuthKey(ctx context.Context, k crypto.AuthKey, salt int64) *authKeyEntry {
	id64 := int64(binary.LittleEndian.Uint64(k.ID[:]))
	if salt == 0 {
		salt = id64
	}
	entry := &authKeyEntry{
		Key:     k,
		KeyID64: id64,
		Layer:   tg.Layer,
		Salt:    salt,
	}
	g.mu.Lock()
	g.authKeys[id64] = entry
	g.mu.Unlock()

	if g.store != nil {
		_ = g.store.UpsertMTProtoAuthKey(ctx, &models.MTProtoAuthKey{
			AuthKeyID: id64,
			AuthKey:   k.Value[:],
			Layer:     tg.Layer,
		})
	}
	return entry
}

func (g *Gateway) lookupAuthKey(ctx context.Context, id64 int64) (*authKeyEntry, bool) {
	g.mu.RLock()
	if e, ok := g.authKeys[id64]; ok {
		g.mu.RUnlock()
		return e, true
	}
	g.mu.RUnlock()

	if g.store == nil {
		return nil, false
	}
	rec, err := g.store.GetMTProtoAuthKey(ctx, id64)
	if err != nil || rec == nil || len(rec.AuthKey) != 256 {
		return nil, false
	}
	var rawKey crypto.Key
	copy(rawKey[:], rec.AuthKey)
	ak := rawKey.WithID()
	entry := &authKeyEntry{
		Key:           ak,
		KeyID64:       id64,
		PermAuthKeyID: rec.PermAuthKeyID,
		UserUID:       rec.UserUID,
		Layer:         rec.Layer,
		Salt:          id64,
	}
	if entry.Layer <= 0 {
		entry.Layer = tg.Layer
	}
	// If this is a bound temporary key whose own row lacks user_uid, inherit from permanent key.
	if entry.UserUID == "" && entry.PermAuthKeyID != 0 && entry.PermAuthKeyID != id64 {
		if permRec, err := g.store.GetMTProtoAuthKey(ctx, entry.PermAuthKeyID); err == nil && permRec != nil && permRec.UserUID != "" {
			entry.UserUID = permRec.UserUID
		}
	}
	g.mu.Lock()
	if existing, ok := g.authKeys[id64]; ok {
		g.mu.Unlock()
		return existing, true
	}
	g.authKeys[id64] = entry
	g.mu.Unlock()
	return entry, true
}

func (g *Gateway) linkTempToPermKey(ctx context.Context, sess *liveSession, permKeyID int64) {
	if sess == nil || permKeyID == 0 {
		return
	}
	tempKeyID := sess.AuthKeyID64
	permEntry, _ := g.lookupAuthKey(ctx, permKeyID)

	var inheritedUID string
	var propagateToPermUID string
	var layer int

	g.mu.Lock()
	tempEntry := g.authKeys[tempKeyID]
	if tempEntry != nil {
		tempEntry.PermAuthKeyID = permKeyID
		layer = tempEntry.Layer
	}
	curUID := sess.getUserUID()
	if permEntry != nil {
		if permEntry.UserUID != "" && curUID == "" {
			inheritedUID = permEntry.UserUID
		} else if curUID != "" && permEntry.UserUID == "" {
			propagateToPermUID = curUID
			permEntry.UserUID = curUID
		}
	}
	if inheritedUID != "" {
		sess.setUserUID(inheritedUID)
		if tempEntry != nil {
			tempEntry.UserUID = inheritedUID
		}
		if g.sessionsByUser[inheritedUID] == nil {
			g.sessionsByUser[inheritedUID] = make(map[sessionKey]*liveSession)
		}
		g.sessionsByUser[inheritedUID][sess.key()] = sess
	}
	g.mu.Unlock()

	if g.store != nil {
		_ = g.store.BindMTProtoTempKey(ctx, tempKeyID, permKeyID)
		if inheritedUID != "" {
			_ = g.store.BindMTProtoAuthKeyUser(ctx, tempKeyID, inheritedUID, layer)
		}
		if propagateToPermUID != "" {
			_ = g.store.BindMTProtoAuthKeyUser(ctx, permKeyID, propagateToPermUID, layer)
		}
	}
}

func (g *Gateway) bindSessionUser(ctx context.Context, sess *liveSession, uid string) {
	if sess == nil {
		return
	}
	var permKeyID int64
	var siblingTempIDs []int64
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
	if entry, ok := g.authKeys[sess.AuthKeyID64]; ok {
		entry.UserUID = uid
		permKeyID = entry.PermAuthKeyID
		if permKeyID != 0 {
			if permEntry, ok := g.authKeys[permKeyID]; ok {
				permEntry.UserUID = uid
			}
			// Propagate login/logout across sibling temporary keys bound to the same permanent key
			for kid, ke := range g.authKeys {
				if ke.PermAuthKeyID == permKeyID && kid != sess.AuthKeyID64 {
					ke.UserUID = uid
					siblingTempIDs = append(siblingTempIDs, kid)
				}
			}
		}
	}
	// On logout (uid == ""), also detach sibling live sessions sharing the same permanent/auth key!
	if uid == "" {
		effectivePerm := permKeyID
		if effectivePerm == 0 {
			effectivePerm = sess.AuthKeyID64
		}
		for lsKey, ls := range g.liveSessions {
			prev := ls.getUserUID()
			if ls == sess || prev == "" {
				continue
			}
			ke := g.authKeys[ls.AuthKeyID64]
			if ls.AuthKeyID64 == effectivePerm || (ke != nil && ke.PermAuthKeyID == effectivePerm) {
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
	}
	g.mu.Unlock()

	if g.store != nil {
		if uid == "" {
			effectivePerm := permKeyID
			if effectivePerm == 0 {
				effectivePerm = sess.AuthKeyID64
			}
			_ = g.store.UnbindMTProtoKeysByPermID(ctx, effectivePerm)
			_ = g.store.BindMTProtoAuthKeyUser(ctx, sess.AuthKeyID64, "", layer)
		} else {
			_ = g.store.BindMTProtoAuthKeyUser(ctx, sess.AuthKeyID64, uid, layer)
			if permKeyID != 0 {
				_ = g.store.BindMTProtoAuthKeyUser(ctx, permKeyID, uid, layer)
			}
			for _, kid := range siblingTempIDs {
				_ = g.store.BindMTProtoAuthKeyUser(ctx, kid, uid, layer)
			}
		}
	}
}

// kickUserSessions immediately revokes all MTProto auth keys (RAM + DB) and closes all active TCP connections for uid.
func (g *Gateway) kickUserSessions(ctx context.Context, uid string) int {
	if uid == "" {
		return 0
	}
	var toClose []*liveSession
	seen := make(map[*liveSession]struct{})
	g.mu.Lock()
	for _, ke := range g.authKeys {
		if ke.UserUID == uid {
			ke.UserUID = ""
		}
	}
	if m := g.sessionsByUser[uid]; m != nil {
		for _, sess := range m {
			sess.setUserUID("")
			if _, ok := seen[sess]; !ok {
				seen[sess] = struct{}{}
				toClose = append(toClose, sess)
			}
		}
		delete(g.sessionsByUser, uid)
	}
	for _, ls := range g.liveSessions {
		if ls.getUserUID() == uid {
			ls.setUserUID("")
			if _, ok := seen[ls]; !ok {
				seen[ls] = struct{}{}
				toClose = append(toClose, ls)
			}
		}
	}
	g.mu.Unlock()

	if g.store != nil {
		_ = g.store.UnbindMTProtoKeysByUser(ctx, uid)
	}
	for _, sess := range toClose {
		if c := sess.getConn(); c != nil {
			_ = c.Close()
		}
	}
	return len(toClose)
}

// kickOtherUserSessions revokes and closes all MTProto sessions of uid EXCEPT keepSess and its sibling PFS keys.
func (g *Gateway) kickOtherUserSessions(ctx context.Context, uid string, keepSess *liveSession) int {
	if uid == "" {
		return 0
	}
	var toClose []*liveSession
	var toUnbindKeys []int64
	seen := make(map[*liveSession]struct{})

	g.mu.Lock()
	keepPerm := int64(0)
	keepAuthID := int64(0)
	if keepSess != nil {
		keepAuthID = keepSess.AuthKeyID64
		if cur := g.authKeys[keepAuthID]; cur != nil && cur.PermAuthKeyID != 0 {
			keepPerm = cur.PermAuthKeyID
		} else {
			keepPerm = keepAuthID
		}
	}
	isKeptKey := func(authID int64) bool {
		if keepAuthID == 0 {
			return false
		}
		if authID == keepAuthID || authID == keepPerm {
			return true
		}
		if ke := g.authKeys[authID]; ke != nil && keepPerm != 0 && ke.PermAuthKeyID == keepPerm {
			return true
		}
		return false
	}

	for kid, ke := range g.authKeys {
		if ke.UserUID == uid && !isKeptKey(kid) {
			ke.UserUID = ""
			toUnbindKeys = append(toUnbindKeys, kid)
		}
	}
	if m := g.sessionsByUser[uid]; m != nil {
		for sk, ls := range m {
			if ls == keepSess || isKeptKey(ls.AuthKeyID64) {
				continue
			}
			ls.setUserUID("")
			delete(m, sk)
			if _, ok := seen[ls]; !ok {
				seen[ls] = struct{}{}
				toClose = append(toClose, ls)
			}
		}
		if len(m) == 0 {
			delete(g.sessionsByUser, uid)
		}
	}
	for _, ls := range g.liveSessions {
		if ls == keepSess || isKeptKey(ls.AuthKeyID64) {
			continue
		}
		if ls.getUserUID() == uid {
			ls.setUserUID("")
			if _, ok := seen[ls]; !ok {
				seen[ls] = struct{}{}
				toClose = append(toClose, ls)
			}
		}
	}
	g.mu.Unlock()

	if g.store != nil {
		for _, kid := range toUnbindKeys {
			_ = g.store.BindMTProtoAuthKeyUser(ctx, kid, "", tg.Layer)
		}
	}
	for _, sess := range toClose {
		if c := sess.getConn(); c != nil {
			_ = c.Close()
		}
	}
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
	cur := g.authKeys[sess.AuthKeyID64]
	permID := int64(0)
	if cur != nil {
		permID = cur.PermAuthKeyID
	}
	if permID != 0 {
		for kid, ke := range g.authKeys {
			if ke.PermAuthKeyID == permID && !keep[kid] {
				delete(g.authKeys, kid)
				toDelete = append(toDelete, kid)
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

func (g *Gateway) saveAuthExport(tokKey, uid string, tgUserID int64) {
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
		UserUID:   uid,
		TGUserID:  tgUserID,
		ExpiresAt: now.Add(5 * time.Minute),
	}
}

func (g *Gateway) consumeAuthExport(tokKey string) (string, int64, bool) {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.authExports[tokKey]
	if !ok {
		return "", 0, false
	}
	delete(g.authExports, tokKey)
	if now.After(entry.ExpiresAt) {
		return "", 0, false
	}
	return entry.UserUID, entry.TGUserID, true
}

func (g *Gateway) ensureLiveSession(sessionID int64, entry *authKeyEntry, conn *mtConn) (*liveSession, bool) {
	sk := sessionKey{authKeyID: uint64(entry.KeyID64), sessionID: sessionID}
	g.mu.Lock()
	defer g.mu.Unlock()
	if existing, ok := g.liveSessions[sk]; ok {
		existing.setConn(conn)
		if existing.getUserUID() == "" && entry.UserUID != "" {
			existing.setUserUID(entry.UserUID)
			if g.sessionsByUser[entry.UserUID] == nil {
				g.sessionsByUser[entry.UserUID] = make(map[sessionKey]*liveSession)
			}
			g.sessionsByUser[entry.UserUID][sk] = existing
		}
		return existing, false
	}
	sess := &liveSession{
		SessionID:   sessionID,
		AuthKeyID64: entry.KeyID64,
		AuthKey:     entry.Key,
		Salt:        entry.Salt,
		UserUID:     entry.UserUID,
		Layer:       entry.Layer,
		Conn:        conn,
	}
	g.liveSessions[sk] = sess
	if entry.UserUID != "" {
		if g.sessionsByUser[entry.UserUID] == nil {
			g.sessionsByUser[entry.UserUID] = make(map[sessionKey]*liveSession)
		}
		g.sessionsByUser[entry.UserUID][sk] = sess
	}
	return sess, true
}

func (g *Gateway) unregisterLiveSession(sk sessionKey, conn *mtConn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	sess, ok := g.liveSessions[sk]
	if !ok || sess.getConn() != conn {
		return
	}
	delete(g.liveSessions, sk)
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
	var buf bin.Buffer
	buf.PutInt32(-code)
	return conn.Send(ctx, &buf)
}

func (g *Gateway) sendEncrypted(ctx context.Context, sess *liveSession, msgType proto.MessageType, contentRelated bool, payload bin.Encoder) error {
	if sess == nil {
		return errors.New("nil session")
	}
	var plain bin.Buffer
	if err := payload.Encode(&plain); err != nil {
		return err
	}
	sess.sendMu.Lock()
	defer sess.sendMu.Unlock()
	conn := sess.getConn()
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
	var body bin.Buffer
	if err := obj.Encode(&body); err != nil {
		return err
	}
	return g.sendEncrypted(r.ctx, r.session, proto.MessageServerResponse, true, &proto.Result{
		RequestMessageID: r.msgID,
		Result:           body.Raw(),
	})
}

func (g *Gateway) sendRPCError(r *reqCtx, code int, msg string) error {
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

func (g *Gateway) dispatchEnvelope(r *reqCtx) error {
	if r.buf.Len() < 4 {
		return nil
	}
	id, err := r.buf.PeekID()
	if err != nil {
		return err
	}

	switch id {
	case proto.MessageContainerTypeID:
		var container proto.MessageContainer
		if err := container.Decode(r.buf); err != nil {
			return err
		}
		for _, m := range container.Messages {
			bodyCopy := append([]byte(nil), m.Body...)
			child := &reqCtx{
				ctx:       r.ctx,
				session:   r.session,
				msgID:     m.ID,
				buf:       &bin.Buffer{Buf: bodyCopy},
				mediaPool: r.mediaPool,
			}
			if r.mediaPool != nil && isIdempotentMediaPayload(bodyCopy) {
				r.mediaPool.submit(func() {
					_ = g.dispatchEnvelope(child)
				})
			} else {
				childID, _ := child.buf.PeekID()
				if r.mediaPool != nil && childID != mt.MsgsAckTypeID && childID != mt.PingRequestTypeID && childID != mt.PingDelayDisconnectRequestTypeID {
					r.mediaPool.wait()
				}
				_ = g.dispatchEnvelope(child)
			}
		}
		return nil

	case proto.GZIPTypeID:
		var gz proto.GZIP
		if err := gz.Decode(r.buf); err != nil {
			return err
		}
		r.buf = &bin.Buffer{Buf: gz.Data}
		return g.dispatchEnvelope(r)

	case mt.MsgsAckTypeID:
		var ack mt.MsgsAck
		_ = ack.Decode(r.buf)
		return nil

	case mt.PingRequestTypeID:
		var req mt.PingRequest
		if err := req.Decode(r.buf); err != nil {
			return err
		}
		return g.sendEncrypted(r.ctx, r.session, proto.MessageServerResponse, false, &mt.Pong{
			MsgID:  r.msgID,
			PingID: req.PingID,
		})

	case mt.PingDelayDisconnectRequestTypeID:
		var req mt.PingDelayDisconnectRequest
		if err := req.Decode(r.buf); err != nil {
			return err
		}
		return g.sendEncrypted(r.ctx, r.session, proto.MessageServerResponse, false, &mt.Pong{
			MsgID:  r.msgID,
			PingID: req.PingID,
		})

	case mt.GetFutureSaltsRequestTypeID:
		var req mt.GetFutureSaltsRequest
		if err := req.Decode(r.buf); err != nil {
			return err
		}
		now := int(time.Now().Unix())
		return g.sendEncrypted(r.ctx, r.session, proto.MessageServerResponse, false, &mt.FutureSalts{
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

	// Unwrap Layer / InitConnection / InvokeAfter / InvokeWithoutUpdates wrappers recursively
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
		return g.dispatchEnvelope(r)

	case tg.InitConnectionRequestTypeID:
		var rawInit initConnectionHeader
		if err := rawInit.decodeHeader(r.buf); err != nil {
			return err
		}
		if r.session != nil {
			r.session.setClientMeta(rawInit.apiID, rawInit.deviceModel, rawInit.systemVersion, rawInit.appVersion, rawInit.langPack)
		}
		return g.dispatchEnvelope(r)

	case tg.InvokeWithoutUpdatesRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		return g.dispatchEnvelope(r)

	case tg.InvokeAfterMsgRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		if _, err := r.buf.Long(); err != nil {
			return err
		}
		return g.dispatchEnvelope(r)

	case tg.InvokeAfterMsgsRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		n, err := r.buf.VectorHeader()
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			if _, err := r.buf.Long(); err != nil {
				return err
			}
		}
		return g.dispatchEnvelope(r)

	case tg.InvokeWithMessagesRangeRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		var mr tg.MessageRange
		if err := mr.Decode(r.buf); err != nil {
			return err
		}
		return g.dispatchEnvelope(r)

	case tg.InvokeWithTakeoutRequestTypeID:
		if _, err := r.buf.ID(); err != nil {
			return err
		}
		if _, err := r.buf.Long(); err != nil {
			return err
		}
		return g.dispatchEnvelope(r)
	}

	// Acknowledge receipt of client RPC cleanly
	_ = g.sendEncrypted(r.ctx, r.session, proto.MessageFromServer, false, &mt.MsgsAck{
		MsgIDs: []int64{r.msgID},
	})

	obj, err := g.dispatchRPC(r, id)
	if err != nil {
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

func (g *Gateway) requireAuth(r *reqCtx) (*models.User, error) {
	uid := r.session.getUserUID()
	if uid == "" {
		return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	u, err := g.store.GetUserByUID(r.ctx, uid)
	if err != nil || u == nil {
		return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	if u.Status != "active" {
		return nil, tgerr.New(401, "USER_DEACTIVATED_BAN")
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

// dispatchRPC routes decoded Layer 236 RPC method type IDs to domain handlers.
func (g *Gateway) dispatchRPC(r *reqCtx, id uint32) (bin.Encoder, error) {
	// 0. Official Mini Apps (AttachMenu, WebView, BotApp, PopularAppBots)
	if res, handled, err := g.handleMiniAppsRPC(r, id); handled {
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
