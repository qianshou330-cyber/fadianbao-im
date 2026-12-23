package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/sfu"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wshub"
	"fadianbao/server/internal/wukong"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

type ctxKey string

const ctxClaimsKey ctxKey = "claims"

type Claims struct {
	UID       string `json:"uid"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	SessionID string `json:"sid,omitempty"`
	jwt.RegisteredClaims
}

type Server struct {
	cfg                           config.Config
	store                         store.Store
	messenger                     wukong.Messenger
	hub                           *wshub.Hub
	mediaCache                    *mediaMetaCache
	sms                           *SMSManager
	router                        chi.Router
	trustedProxyCIDRs             []*net.IPNet
	strictProxyCIDRs              bool
	vapidOnce                     sync.Once
	vapidPubKey                   string
	webPushMu                     sync.RWMutex
	webPushHTTPClient             *http.Client
	mtprotoOnlineFn               func() int
	mtprotoUserOnlineFn           func(uid string) bool
	mtprotoActiveSessionFn        func(uid string) bool
	mtprotoActiveIOSFn            func(uid string) bool
	mtprotoUserIDFn               func(ctx context.Context, uid string) int64
	mtprotoGroupIDFn              func(ctx context.Context, gid string) int64
	mtprotoWSHandler              http.HandlerFunc
	mtprotoCallBridge             MTProtoCallBridge
	fallbackCallOnce              sync.Once
	fallbackCallBridge            *apiFallbackCallBridge
	apnsSender                    *APNSSender
	androidPushSender             AndroidPushSender
	sessionTouchMu                sync.Mutex
	sessionLastTouch              map[string]time.Time
	slowModeMu                    sync.Mutex
	slowModeLastSent              map[string]time.Time
	phoneRegLocks                 [256]sync.Mutex
	privacyHookMu                 sync.RWMutex
	onPrivacyUpdatedFn            func(uid string)
	builtinStickersFS             fs.FS
	builtinStickerPacksFn         func() []models.StickerPack
	miniAppProxyOnce              sync.Once
	miniAppProxySafeClient        *http.Client
	miniAppProxyInsecureClient    *http.Client
	miniAppProxyPinnedMu          sync.Mutex
	miniAppProxyPinnedClients     map[string]*http.Client
	allowLocalProxyTargetsForTest atomic.Bool
	watchdogAlertMu               sync.Mutex
	watchdogLastAlert             map[string]time.Time
	miniAppWSMu                   sync.Mutex
	miniAppWSConns                map[int64]*atomic.Int64
	miniAppQuotaAlertMu           sync.Mutex
	miniAppQuotaAlerted           map[string]bool
	ossUploader                   func(ctx context.Context, objectKey, contentType string, data []byte) error
	inspectorMu                   sync.RWMutex
	inspectorHooks                InspectorHooks
	inspectorLastScanAt           *time.Time
	inspectorLastPassing          int
	inspectorRepairMu             sync.Mutex
	inspectorRepairBusy           atomic.Bool
	mediaOSSMu                    sync.RWMutex
	mediaOSS                      *MediaObjectStore
	translateRateMu               sync.Mutex
	translateRateMap              map[string][]time.Time
	transcribeRateMu              sync.Mutex
	transcribeRateMap             map[string][]time.Time
	linkPreviewRateMu             sync.Mutex
	linkPreviewRateMap            map[string][]time.Time
	viewsRateMu                   sync.Mutex
	viewsRateMap                  map[string][]time.Time
	viewsDedupMu                  sync.Mutex
	viewsDedupMap                 map[string]time.Time
	qrBridgeMu             sync.RWMutex
	qrBridge               QRLoginBridge
	qrLocalMu              sync.Mutex
	qrLocalTokens          map[string]*localQRTokenEntry
	directUploadMu         sync.Mutex
	directUploads          map[string]*directUploadSession
	directUploadPending    map[string]int
	directUploadDone       map[string]completedDirectUploadEntry
	directUploadReaperOnce sync.Once
	directUploadStopCh     chan struct{}
	directUploadHookMu     sync.RWMutex
	onDirectUploadReady    func(uid string, mtprotoFileID int64, mf *models.MediaFile)
	authInvalidatorMu      sync.RWMutex
	onInvalidateUserAuth   func(uid string)
	onInvalidateSessAuth   func(sessionID string)
	lifecycleCtx           context.Context
	lifecycleCancel        context.CancelFunc
	broadcastRunMu         sync.Mutex
	broadcastActiveTasks   map[string]struct{}
	broadcastActiveByUser  map[string]int
	miniAppProxyTicketMu   sync.Mutex
	miniAppProxyTicketUsed map[string]time.Time
	ossDeadMu              sync.Mutex
	ossDeadQuarantine      map[string]time.Time
	sfuMu                  sync.RWMutex
	sfuClient              *sfu.Client
}

func NewServer(cfg config.Config, st store.Store, msg wukong.Messenger) *Server {
	var hub *wshub.Hub
	if existing, ok := msg.(*wshub.Hub); ok && existing != nil {
		hub = existing
	} else {
		hub = wshub.NewHub(msg)
	}
	hub.SetPresenceHook(func(uid string, online bool) {
		if !online {
			_ = st.UpdateUserLastSeen(context.Background(), uid, time.Now())
		}
	})
	trustedCIDRs := parseTrustedProxyCIDRs(cfg.TrustedProxyCIDRs)
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:                    cfg,
		store:                  st,
		messenger:              hub,
		hub:                    hub,
		mediaCache:             newMediaMetaCache(mediaMetaCacheCapacity),
		sms:                    newSMSManager(),
		trustedProxyCIDRs:      trustedCIDRs,
		strictProxyCIDRs:       len(trustedCIDRs) > 0,
		apnsSender:             NewAPNSSender(cfg),
		sessionLastTouch:       make(map[string]time.Time),
		slowModeLastSent:       make(map[string]time.Time),
		watchdogLastAlert:      make(map[string]time.Time),
		miniAppWSConns:         make(map[int64]*atomic.Int64),
		miniAppQuotaAlerted:    make(map[string]bool),
		mediaOSS:               NewMediaObjectStoreFromEnvFile(cfg.OSSSyncEnvFile),
		translateRateMap:       make(map[string][]time.Time),
		transcribeRateMap:      make(map[string][]time.Time),
		linkPreviewRateMap:     make(map[string][]time.Time),
		viewsRateMap:           make(map[string][]time.Time),
		viewsDedupMap:          make(map[string]time.Time),
		directUploads:          make(map[string]*directUploadSession),
		directUploadPending:    make(map[string]int),
		directUploadDone:       make(map[string]completedDirectUploadEntry),
		directUploadStopCh:     make(chan struct{}),
		lifecycleCtx:           lifeCtx,
		lifecycleCancel:        lifeCancel,
		broadcastActiveTasks:   make(map[string]struct{}),
		broadcastActiveByUser:  make(map[string]int),
		miniAppProxyTicketUsed: make(map[string]time.Time),
		ossDeadQuarantine:      make(map[string]time.Time),
		sfuClient:              sfu.NewClientFromEnv(),
	}
	s.sms.configureSSRFTransport(s.proxyDialContext, s.allowLocalProxyTargetsForTest.Load)
	hub.SetPresenceFilter(func(viewerUID, targetUID string) bool {
		if viewerUID == "" || targetUID == "" {
			return false
		}
		if viewerUID == targetUID {
			return true
		}
		ctx := context.Background()
		if s.store.IsBlocked(ctx, targetUID, viewerUID) {
			return false
		}
		viewer, _ := s.store.GetUserByUID(ctx, viewerUID)
		if viewer != nil && models.IsAdminRole(viewer.Role) {
			return true
		}
		target, _ := s.store.GetUserByUID(ctx, targetUID)
		if target == nil {
			return true
		}
		return s.canViewUserLastSeen(ctx, viewer, target)
	})
	RegisterMediaUpdatedHook(func(updated *models.MediaFile) {
		if updated == nil || updated.FileID == "" {
			return
		}
		cp := *updated
		s.populateMediaURLs(&cp)
		s.mediaCache.Put(&cp)
	})
	s.router = s.routes()
	return s
}

func (s *Server) clientIP(r *http.Request) string {
	return extractClientIPWithCDN(r, s.trustedProxyCIDRs, s.strictProxyCIDRs, s.cfg.TrustedCDNHeader, s.cfg.OriginAuthSecret)
}

// ClientIPFromRequest returns the trusted-proxy-aware client IP for HTTP/WebSocket handlers (e.g. /mtproto-ws).
func (s *Server) ClientIPFromRequest(r *http.Request) string {
	return s.clientIP(r)
}

func (s *Server) isUserOnline(uid string) bool {
	if strings.TrimSpace(uid) == "" {
		return false
	}
	if s.hub != nil && s.hub.IsOnline(uid) {
		return true
	}
	if s.mtprotoUserOnlineFn != nil && s.mtprotoUserOnlineFn(uid) {
		return true
	}
	return false
}

func (s *Server) lockPhoneReg(phone string) func() {
	mu := &s.phoneRegLocks[phoneLockShardIndex(phone)]
	mu.Lock()
	return mu.Unlock
}

// SetBuiltinStickers registers the embedded `.tgs` sticker FS and built-in pack metadata provider
// so HTTP clients can load built-in animated stickers from /api/v1/stickers/builtin/{file}
// without creating an api -> mtproto import cycle.
func (s *Server) SetBuiltinStickers(fsys fs.FS, listFn func() []models.StickerPack) {
	s.builtinStickersFS = fsys
	s.builtinStickerPacksFn = listFn
}

func (s *Server) Hub() *wshub.Hub {
	return s.hub
}

func (s *Server) Handler() http.Handler {
	return s.router
}

func (s *Server) EnsureDefaultAdmin(ctx context.Context) error {
	s.EnsureSystemServiceUser(ctx)
	if existing, err := s.store.GetUserByUsernameOrPhone(ctx, s.cfg.AdminUsername); err == nil {
		// Ensure existing admin always has a personal 6-digit invite code
		_, _ = s.store.EnsureAdminInviteCode(ctx, existing.UID)
		return nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(s.cfg.AdminPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	u := &models.User{
		UID:           "u_admin",
		Username:      s.cfg.AdminUsername,
		Nickname:      "超级管理员",
		Bio:           "发电报系统超级管理员",
		PasswordHash:  string(hash),
		Role:          models.RoleSuperAdmin,
		Status:        "active",
		OnlinePrivacy: "everyone",
	}
	if err := s.store.CreateUser(ctx, u); err != nil && !errors.Is(err, store.ErrConflict) {
		return err
	}
	// Seed a personal 6-digit numeric invite code for the default admin
	_, _ = s.store.EnsureAdminInviteCode(ctx, u.UID)
	// Apply DEFAULT_REG_MODE on initial bootstrap when configured
	if s.cfg.DefaultRegMode == models.RegModeOpen || s.cfg.DefaultRegMode == models.RegModeInviteOnly || s.cfg.DefaultRegMode == models.RegModeAdminOnly || s.cfg.DefaultRegMode == models.RegModeSMSOpen || s.cfg.DefaultRegMode == models.RegModeSMSAndInvite {
		if cur, err := s.store.GetSettings(ctx); err == nil {
			cur.RegistrationMode = s.cfg.DefaultRegMode
			_ = s.store.UpdateSettings(ctx, cur)
		}
	}
	return nil
}

func (s *Server) clusterID() string {
	if strings.TrimSpace(s.cfg.ClusterID) != "" {
		return strings.TrimSpace(s.cfg.ClusterID)
	}
	return "fdb-cluster-main"
}

func isExactWebSocketRoute(p string) bool {
	if p == "/ws" || p == "/mtproto-ws" {
		return true
	}
	if strings.HasPrefix(p, "/api/v1/mini-apps/") {
		rest := strings.TrimPrefix(p, "/api/v1/mini-apps/")
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			tail := rest[slash:]
			return tail == "/ws" || strings.HasPrefix(tail, "/ws/")
		}
	}
	return false
}

func perRouteDeadlineMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		p := r.URL.Path
		switch {
		case isExactWebSocketRoute(p) && strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket"):
			_ = rc.SetReadDeadline(time.Time{})
			_ = rc.SetWriteDeadline(time.Time{})
		case p == "/api/v1/media/upload" || strings.HasPrefix(p, "/api/v1/media/upload/"):
			_ = rc.SetReadDeadline(time.Now().Add(10 * time.Minute))
			_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Minute))
		case strings.HasPrefix(p, "/api/v1/media/"):
			_ = rc.SetReadDeadline(time.Now().Add(60 * time.Second))
			_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Minute))
		default:
			_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
			_ = rc.SetWriteDeadline(time.Now().Add(60 * time.Second))
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(perRouteDeadlineMiddleware)
	r.Use(securityHeadersMiddleware)
	r.Use(originAuthMiddleware(s.cfg.OriginAuthSecret))
	r.Use(s.corsMiddleware)
	maxUploadBody := int64(512 << 20)
	if s.cfg.MaxUploadMB > 500 {
		maxUploadBody = (s.cfg.MaxUploadMB + 32) << 20
	}
	r.Use(maxBodyBytesMiddleware(2<<20, maxUploadBody))

	var authLimiter *IPRateLimiter
	var telemetryLimiter *IPRateLimiter
	var mediaLimiter *IPRateLimiter
	var miniAppProxyLimiter *IPRateLimiter
	if s.cfg.RateLimitEnabled {
		genLimiter := NewIPRateLimiterWithCDN(200, 600, s.cfg.TrustedProxyCIDRs, s.cfg.TrustedCDNHeader, s.cfg.OriginAuthSecret)
		r.Use(genLimiter.MiddlewareWithExempt("api", func(req *http.Request) bool {
			p := req.URL.Path
			return p == "/api/v1/health" || strings.HasPrefix(p, "/api/v1/media/") || p == "/mtproto-ws"
		}))
		authLimiter = NewIPRateLimiterWithCDN(0.5, 20, s.cfg.TrustedProxyCIDRs, s.cfg.TrustedCDNHeader, s.cfg.OriginAuthSecret)
		telemetryLimiter = NewIPRateLimiterWithCDN(1, 60, s.cfg.TrustedProxyCIDRs, s.cfg.TrustedCDNHeader, s.cfg.OriginAuthSecret)
		mediaLimiter = NewIPRateLimiterWithCDN(60, 200, s.cfg.TrustedProxyCIDRs, s.cfg.TrustedCDNHeader, s.cfg.OriginAuthSecret)
		miniAppProxyLimiter = NewIPRateLimiterWithCDN(15, 45, s.cfg.TrustedProxyCIDRs, s.cfg.TrustedCDNHeader, s.cfg.OriginAuthSecret)
	}
	r.Use(s.miniAppProxyRefererMiddlewareWithLimiter(miniAppProxyLimiter))

	// Standalone Admin Console Web UI at /admin/
	s.mountAdminConsoleStatic(r)
	// Customer Showcase Site at /showcase/
	s.mountShowcaseStatic(r)
	// Fast client installer mirror downloads at /downloads/*
	s.mountDownloadsStatic(r)
	// Unified branded deep-link redirects (https://aiwl2027.com/u/..., /join/..., /contact/..., /+86...)
	r.Get("/u/{username}", s.handleDeepLinkRedirect)
	r.Get("/u/{username}/s/{storyID}", s.handleDeepLinkRedirect)
	r.Get("/join/{slug}", s.handleDeepLinkRedirect)
	r.Get("/contact/{token}", s.handleDeepLinkRedirect)
	r.Get("/{plusPhone:\\+[0-9]{6,20}}", s.handleDeepLinkRedirect)

	// Built-in full-duplex WebSocket endpoint (works on single-port free cloud hosts!)
	r.Get("/ws", s.handleWebSocket)
	// MTProto-over-WSS binary tunnel for CDN/WSS anti-DDoS routing
	r.Get("/mtproto-ws", s.handleMTProtoWS)

	r.Get("/privacy", s.handlePrivacyPage)
	r.Head("/privacy", s.handlePrivacyPage)
	r.Get("/terms", s.handleTermsPage)
	r.Head("/terms", s.handleTermsPage)
	r.Get("/tos", s.handleTermsPage)
	r.Head("/tos", s.handleTermsPage)
	r.Get("/.well-known/apple-app-site-association", s.handleAppleAppSiteAssociation)
	r.Head("/.well-known/apple-app-site-association", s.handleAppleAppSiteAssociation)
	r.Get("/.well-known/assetlinks.json", s.handleAndroidAssetLinks)
	r.Head("/.well-known/assetlinks.json", s.handleAndroidAssetLinks)

	r.Get("/api/v1/health", s.handleHealth)
	r.Get("/api/v1/config/public", s.handlePublicConfig)
	r.Get("/api/v1/mini-apps", s.handleListMiniApps)
	r.Get("/api/v1/mini-apps/{id}/launch", s.handleLaunchMiniApp)
	r.Group(func(mr chi.Router) {
		if miniAppProxyLimiter != nil {
			mr.Use(miniAppProxyLimiter.Middleware("miniapp_proxy"))
		}
		mr.HandleFunc("/api/v1/mini-apps/{id}/proxy", s.handleMiniAppProxy)
		mr.HandleFunc("/api/v1/mini-apps/{id}/proxy/*", s.handleMiniAppProxy)
	})
	r.Get("/api/v1/mini-apps/{id}/hosted/*", s.handleServeHostedMiniApp)
	r.Head("/api/v1/mini-apps/{id}/hosted/*", s.handleServeHostedMiniApp)
	r.Get("/api/v1/mini-apps/{id}/ws", s.handleMiniAppWSRelay)
	r.Get("/api/v1/mini-apps/{id}/ws/*", s.handleMiniAppWSRelay)
	r.Get("/api/v1/cluster/routes", s.handleClusterRoutes)
	r.Get("/api/v1/updater/check", s.handleUpdaterCheck)
	// Round 20: Direct-to-OSS / ESA HTTP/3 chunked upload control plane (accepts Bearer JWT OR X-Fdb-Upload-Token).
	// Registered BEFORE catch-all /api/v1/media/{fileID} routes.
	r.Group(func(upR chi.Router) {
		if mediaLimiter != nil {
			upR.Use(mediaLimiter.Middleware("media_upload"))
		}
		upR.Use(s.uploadAuthMiddleware)
		upR.Post("/api/v1/media/upload/init", s.handleDirectUploadInit)
		upR.Post("/api/v1/media/upload/presign", s.handleDirectUploadPresign)
		upR.Put("/api/v1/media/upload/part", s.handleDirectUploadPart)
		upR.Post("/api/v1/media/upload/complete", s.handleDirectUploadComplete)
		upR.Post("/api/v1/media/upload/abort", s.handleDirectUploadAbort)
	})
	r.Group(func(medR chi.Router) {
		if mediaLimiter != nil {
			medR.Use(mediaLimiter.Middleware("media"))
		}
		medR.Get("/api/v1/media/{fileID}", s.handleMediaDownload)
		medR.Head("/api/v1/media/{fileID}", s.handleMediaDownload)
		medR.Get("/api/v1/media/{fileID}/{variant}", s.handleMediaDownload)
		medR.Head("/api/v1/media/{fileID}/{variant}", s.handleMediaDownload)
	})
	r.Get("/uploads/branding/{filename}", s.handleServeBrandingFile)
	r.Head("/uploads/branding/{filename}", s.handleServeBrandingFile)
	r.Get("/api/v1/stickers/builtin/{file}", s.handleBuiltinStickerFile)
	r.Head("/api/v1/stickers/builtin/{file}", s.handleBuiltinStickerFile)
	r.Get("/api/v1/auth/qr/status", s.handleQRLoginStatus)
	r.Get("/api/v1/auth/qr/{token}", s.handleQRLoginStatus)
	r.Post("/api/v1/webhooks/sms/report", s.handleSMSReportWebhook)
	r.Post("/api/v1/webhooks/sms/mo", s.handleSMSMOWebhook)
	r.Group(func(tr chi.Router) {
		if telemetryLimiter != nil {
			tr.Use(telemetryLimiter.Middleware("telemetry"))
		}
		tr.Post("/api/v1/telemetry/report", s.handleTelemetryReport)
	})
	s.mountPublicV33Routes(r)
	s.mountPublicV34Routes(r)

	// Watchdog-token OR Admin-JWT routes (allows automated probes without calling /auth/login)
	r.Group(func(wr chi.Router) {
		wr.Use(s.watchdogOrAdminMiddleware)
		wr.Get("/api/v1/admin/health/overview", s.handleAdminHealthOverview)
		wr.Get("/api/v1/admin/health/issues", s.handleAdminListTelemetryIssues)
		wr.Post("/api/v1/admin/health/watchdog-run", s.handleAdminCreateWatchdogRun)
	})

	r.Group(func(authR chi.Router) {
		if authLimiter != nil {
			authR.Use(authLimiter.Middleware("auth"))
		}
		authR.Post("/api/v1/auth/sms/send", s.handleSendRegisterSMS)
		authR.Post("/api/v1/auth/sms/login-or-register", s.handleSMSLoginOrRegister)
		authR.Post("/api/v1/auth/register", s.handleRegister)
		authR.Post("/api/v1/auth/login", s.handleLogin)
		authR.Post("/api/v1/auth/qr/create", s.handleQRLoginCreate)
		authR.Post("/api/v1/auth/qr", s.handleQRLoginCreate)
	})

	r.Group(func(pr chi.Router) {
		pr.Use(s.authMiddleware)
		pr.Get("/api/v1/auth/me", s.handleMe)
		pr.Post("/api/v1/auth/refresh", s.handleRefreshToken)
		pr.Post("/api/v1/auth/logout", s.handleLogout)
		pr.Post("/api/v1/auth/qr/accept", s.handleQRLoginAccept)
		pr.Get("/api/v1/auth/my-invite-code", s.handleMyInviteCode)
		pr.Get("/api/v1/features", s.handleGetFeatures)
		pr.Get("/api/v1/users/search", s.handleSearchUsers)
		pr.Get("/api/v1/users/resolve/{username}", s.handleResolveUsername)
		pr.Patch("/api/v1/account/sessions/{sessionID}", s.handleConfirmSession)
		pr.Post("/api/v1/mini-apps/{id}/ws-ticket", s.handleIssueMiniAppWSTicket)
		pr.Post("/api/v1/mini-apps/{id}/proxy-session", s.handleCreateMiniAppProxySession)
		pr.Get("/api/v1/privacy/rules", s.handleGetPrivacySettings)
		pr.Put("/api/v1/privacy/rules", s.handlePutPrivacyRules)

		// MTProto <-> Web Unified Voice Call Bridge
		pr.Route("/api/v1/calls/mtproto", func(cr chi.Router) {
			cr.Get("/dh-config", s.handleCallMTProtoDHConfig)
			cr.Post("/request", s.handleCallMTProtoRequest)
			cr.Post("/{callID}/received", s.handleCallMTProtoReceived)
			cr.Post("/{callID}/accept", s.handleCallMTProtoAccept)
			cr.Post("/{callID}/confirm", s.handleCallMTProtoConfirm)
			cr.Post("/{callID}/discard", s.handleCallMTProtoDiscard)
			cr.Post("/{callID}/signaling", s.handleCallMTProtoSignaling)
		})

		// Contacts & Groups
		pr.Get("/api/v1/contacts", s.handleListContacts)
		pr.Post("/api/v1/contacts/add", s.handleAddContact)
		pr.Post("/api/v1/contacts/token", s.handleExportContactToken)
		pr.Post("/api/v1/contacts/token/import", s.handleImportContactToken)
		pr.Get("/api/v1/groups", s.handleListGroups)
		pr.Post("/api/v1/groups", s.handleCreateGroup)
		pr.Post("/api/v1/groups/{groupID}/members", s.handleAddGroupMembers)
		pr.Post("/api/v1/groups/{groupID}/join", s.handleJoinPublicGroup)

		// Messages, Edit, Anti-Recall & Read receipts
		pr.Post("/api/v1/messages/send", s.handleSendMessage)
		pr.Post("/api/v1/messages/edit", s.handleEditMessage)
		pr.Post("/api/v1/messages/recall", s.handleRecallMessage)
		pr.Post("/api/v1/messages/read", s.handleReadReceipt)
		pr.Get("/api/v1/messages/history", s.handleMessageHistory)

		// Folders & Tags
		pr.Get("/api/v1/folders", s.handleListFolders)
		pr.Post("/api/v1/folders", s.handleCreateFolder)
		pr.Patch("/api/v1/folders/{folderID}", s.handleUpdateFolder)
		pr.Delete("/api/v1/folders/{folderID}", s.handleDeleteFolder)
		pr.Put("/api/v1/folders/{folderID}/items", s.handleSetFolderItems)

		// Quick Replies & Broadcast
		pr.Get("/api/v1/quick-replies", s.handleListQuickReplies)
		pr.Post("/api/v1/quick-replies", s.handleCreateQuickReply)
		pr.Delete("/api/v1/quick-replies/{id}", s.handleDeleteQuickReply)

		pr.Post("/api/v1/broadcast/tasks", s.handleCreateBroadcastTask)
		pr.Get("/api/v1/broadcast/tasks", s.handleListBroadcastTasks)
		pr.Get("/api/v1/broadcast/tasks/{taskID}", s.handleGetBroadcastTask)
		pr.Post("/api/v1/broadcast/tasks/{taskID}/retry", s.handleRetryBroadcastTask)

		// Media upload
		pr.Post("/api/v1/media/upload", s.handleMediaUpload)

		// Round 27 (P0-SRV-8 / P0-WEB-6): Mini App CloudStorage & WebView Data
		pr.Post("/api/v1/mini-apps/{id}/custom-method", s.handleMiniAppCustomMethod)
		pr.Post("/api/v1/mini-apps/{id}/web-view-data", s.handleMiniAppWebViewData)

		// v2.0.0 & v2.2.0 feature routes
		s.mountV2Routes(pr)
		// v3.0.0 routes
		s.mountV3Routes(pr)
		// v3.1.0 50K scale pagination, drafts, blocks, seen-by & extended governance routes
		s.mountV31Routes(pr)
		// v3.3.0 China single-RTT bootstrap, official parity & reports routes
		s.mountV33Routes(pr)
		// v3.4.0 Full P0 + P1 official parity routes
		s.mountV34Routes(pr)
		// v4.1 (Round 5) user profile privacy & 1v1 protect_content routes
		s.mountV41UserRoutes(pr)

		// Standalone Admin Panel routes
		pr.Group(func(ar chi.Router) {
			ar.Use(s.adminMiddleware)
			ar.Get("/api/v1/admin/users", s.handleAdminListUsers)
			ar.Post("/api/v1/admin/users", s.handleAdminCreateUser)
			ar.Get("/api/v1/admin/invites", s.handleAdminListInvites)
			ar.Post("/api/v1/admin/invites", s.handleAdminCreateInvite)
			ar.Get("/api/v1/admin/settings", s.handleAdminGetSettings)
			ar.Patch("/api/v1/admin/settings", s.handleAdminUpdateSettings)
			ar.Put("/api/v1/admin/settings", s.handleAdminUpdateSettings)
			ar.Post("/api/v1/admin/settings/login-logo", s.handleAdminUploadLoginLogo)
			ar.Delete("/api/v1/admin/settings/login-logo", s.handleAdminDeleteLoginLogo)
			ar.Get("/api/v1/admin/mini-apps", s.handleAdminListMiniApps)
			ar.Post("/api/v1/admin/mini-apps", s.handleAdminCreateMiniApp)
			ar.Patch("/api/v1/admin/mini-apps/{id}", s.handleAdminUpdateMiniApp)
			ar.Delete("/api/v1/admin/mini-apps/{id}", s.handleAdminDeleteMiniApp)
			ar.Post("/api/v1/admin/mini-apps/{id}/upload-package", s.handleAdminUploadMiniAppPackage)
			ar.Post("/api/v1/admin/mini-apps/{id}/rollback", s.handleAdminRollbackMiniAppPackage)
			ar.Post("/api/v1/admin/mini-apps/{id}/probe-ssl", s.handleAdminProbeMiniAppSSL)
			ar.Get("/api/v1/admin/push/status", s.handleAdminPushStatus)
			ar.Post("/api/v1/admin/push/test", s.handleAdminPushTest)
			ar.Patch("/api/v1/admin/health/issues/{id}", s.handleAdminUpdateTelemetryIssue)
			ar.Post("/api/v1/admin/health/mark-read", s.handleAdminHealthMarkRead)
			ar.Post("/api/v1/admin/health/purge-legacy-777000", s.handleAdminPurgeLegacy777000)
			ar.Get("/api/v1/admin/inspector/summary", s.handleAdminInspectorSummary)
			ar.Get("/api/v1/admin/inspector/findings", s.handleAdminInspectorFindings)
			ar.Post("/api/v1/admin/inspector/scan", s.handleAdminInspectorScan)
			ar.Post("/api/v1/admin/inspector/repair", s.handleAdminInspectorRepair)
			ar.Get("/api/v1/admin/inspector/jobs", s.handleAdminInspectorJobs)
			ar.Post("/api/v1/admin/inspector/findings/{id}/status", s.handleAdminInspectorFindingStatus)
			ar.Post("/api/v1/admin/inspector/findings/{id}/ticket", s.handleAdminInspectorFindingTicket)
			ar.Post("/api/v1/admin/notifications/preview", s.handleAdminPreviewNotification)
			ar.Post("/api/v1/admin/notifications/send", s.handleAdminSendNotification)
			ar.Get("/api/v1/admin/notifications/history", s.handleAdminNotificationHistory)
			ar.Post("/api/v1/admin/media/backfill", s.handleAdminMediaBackfill)
			ar.Get("/api/v1/admin/media/oss-status", s.handleAdminMediaOSSStatus)
			ar.Post("/api/v1/admin/media/oss-retry", s.handleAdminMediaOSSRetry)
			ar.Get("/api/v1/admin/sms/overage", s.handleAdminSMSOverage)
			ar.Post("/api/v1/admin/sms/test", s.handleAdminSMSTest)
			ar.Get("/api/v1/admin/sms/logs", s.handleAdminSMSLogs)
			ar.Get("/api/v1/admin/audit/recalled", s.handleAdminRecalledAudit)
			ar.Post("/api/v1/admin/releases", s.handleAdminCreateRelease)
			s.mountAdminV3Routes(ar)
			s.mountAdminV33Routes(ar)
			s.mountAdminV41Routes(ar)
		})
	})

	// Serve compiled commercial Web Client SPA at / when WEB_DIST_DIR is available
	s.mountWebClientStatic(r)

	return r
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	allowedRaw := strings.TrimSpace(s.cfg.CORSAllowedOrigins)
	var allowedList []string
	if allowedRaw != "" && allowedRaw != "*" {
		for _, part := range strings.Split(allowedRaw, ",") {
			if p := strings.TrimRight(strings.TrimSpace(part), "/"); p != "" {
				allowedList = append(allowedList, p)
			}
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimRight(strings.TrimSpace(r.Header.Get("Origin")), "/")
		if len(allowedList) == 0 {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else if origin != "" {
			for _, a := range allowedList {
				if strings.EqualFold(a, origin) {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Vary", "Origin")
					break
				}
			}
		}
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Range, If-None-Match, X-Watchdog-Token, X-Fdb-Upload-Token")
		w.Header().Set("Access-Control-Expose-Headers", "Content-Range, Accept-Ranges, Content-Length, ETag, X-Cache-Status, X-Content-SHA256, X-Media-Variant, X-Fdb-Refresh-Token")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr := r.Header.Get("Authorization")
		if !strings.HasPrefix(hdr, "Bearer ") {
			writeErr(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		raw := strings.TrimPrefix(hdr, "Bearer ")
		claims, err := s.parseHS256Claims(raw)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		u, err := s.store.GetUserByUID(r.Context(), claims.UID)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusServiceUnavailable, "服务暂时繁忙，请稍后重试")
				return
			}
			writeErr(w, http.StatusUnauthorized, "账号不存在或已被删除")
			return
		}
		if u == nil {
			writeErr(w, http.StatusUnauthorized, "账号不存在或已被删除")
			return
		}
		if u.IsFrozen() {
			writeFrozenAccountError(w)
			return
		}
		if u.Status != "active" {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": "账号已被管理员禁用",
				"code":  "ACCOUNT_BANNED",
			})
			return
		}
		if claims.SessionID != "" {
			revoked, revErr := s.store.IsSessionRevoked(r.Context(), claims.SessionID)
			if revErr != nil {
				writeErr(w, http.StatusServiceUnavailable, "服务暂时繁忙，请稍后重试")
				return
			}
			if revoked {
				writeErr(w, http.StatusUnauthorized, "当前设备登录已被踢出，请重新登录")
				return
			}
			s.touchSessionThrottled(r.Context(), claims.SessionID)
		}
		claims.Role = u.Role
		// Sliding session renewal: when remaining JWT TTL < 90 days, transparently emit fresh 365-day token.
		// Round 25 (R25-SRV-09): NEVER sliding-refresh legacy sessionless JWTs (SessionID == "").
		if strings.TrimSpace(claims.SessionID) != "" && claims.ExpiresAt != nil && time.Until(claims.ExpiresAt.Time) < jwtSlidingRefreshLeft {
			if fresh, signErr := s.signJWTWithSession(u, claims.SessionID); signErr == nil {
				w.Header().Set("X-Fdb-Refresh-Token", fresh)
			}
		}
		ctx := context.WithValue(r.Context(), ctxClaimsKey, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) adminMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := getClaims(r.Context())
		if claims == nil || !models.IsAdminRole(claims.Role) {
			writeErr(w, http.StatusForbidden, "admin permission required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func getClaims(ctx context.Context) *Claims {
	c, _ := ctx.Value(ctxClaimsKey).(*Claims)
	return c
}

func (s *Server) signJWTWithSession(u *models.User, sessionID string) (string, error) {
	claims := Claims{
		UID:       u.UID,
		Username:  u.Username,
		Role:      u.Role,
		SessionID: sessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(jwtSessionTTL)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.cfg.JWTSecret))
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func canonicalPersonChannel(uidA, uidB string) string {
	pair := []string{uidA, uidB}
	sort.Strings(pair)
	return "p:" + pair[0] + ":" + pair[1]
}

func auditChannelKey(selfUID, targetChannelID string, channelType uint8) string {
	if channelType == models.ChannelTypePerson {
		return canonicalPersonChannel(selfUID, targetChannelID)
	}
	return targetChannelID
}

func parsePersonChannelParticipants(channelKey string) (string, string, bool) {
	if !strings.HasPrefix(channelKey, "p:") {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(channelKey, "p:"), ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func isPersonChannelParticipant(channelKey, uid string) bool {
	if uid == "" {
		return false
	}
	a, b, ok := parsePersonChannelParticipants(channelKey)
	if !ok {
		return false
	}
	return a == uid || b == uid
}

func personChannelPeerUID(channelKey, selfUID string) string {
	a, b, ok := parsePersonChannelParticipants(channelKey)
	if !ok {
		return ""
	}
	if a == selfUID {
		return b
	}
	if b == selfUID {
		return a
	}
	return ""
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	// Anti-DDoS / origin stealth: unauthenticated probes only receive minimal {"status":"ok"};
	// detailed brand/version/cluster/online stats require valid X-Watchdog-Token or Bearer JWT.
	authed := s.isWatchdogTokenValid(r)
	if !authed {
		if _, ok := s.parseOptionalMediaClaims(r); ok {
			authed = true
		}
	}
	if !authed {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
		})
		return
	}
	wkOK := true
	wkErr := ""
	if s.messenger != nil {
		if err := s.messenger.Ready(r.Context()); err != nil {
			wkOK = false
			wkErr = err.Error()
		}
	}
	engineMode := "builtin_ws"
	if s.hub.HasExternalCluster() {
		engineMode = "wukongim_cluster"
	}
	onlineUsers, onlineSessions := s.totalOnlineStats()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"brand":           "发电报",
		"version":         models.ServerVersion,
		"mtproto_enabled": s.cfg.MTProtoListenAddr != "",
		"cluster_id":      s.clusterID(),
		"engine_mode":     engineMode,
		"online_users":    onlineUsers,
		"online_sessions": onlineSessions,
		"server_time":     time.Now().UTC().Format(time.RFC3339),
		"wukongim_ready":  wkOK,
		"wukongim_error":  wkErr,
		"ws_url":          s.resolvedWSURL(r),
	})
}

func (s *Server) handlePublicConfig(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	pubSettings := redactedSettings(settings)
	resolvedSMS := resolveSMSConfig(settings, s.cfg)
	pubSettings.SMSEnabled = resolvedSMS.Enabled
	policy := models.EffectiveVoiceCallPolicy(settings)
	pubSettings.VoiceCallPolicy = policy
	antiRecallMode := models.EffectiveAntiRecallMode(settings)
	pubSettings.AntiRecallMode = antiRecallMode
	cdnBase, cdnURLs, directOSS := s.EffectiveMediaCDNConfig(r.Context())
	if cdnURLs == nil {
		cdnURLs = []string{}
	}
	resolvedLogoURL := s.resolveBrandingURL(r.Context(), settings.LoginLogoTgsURL)
	pubSettings.LoginLogoTgsURL = resolvedLogoURL
	pubSettings.MediaCDNURLs = cdnURLs
	pubSettings.MediaCDNDirectOSSEnabled = directOSS
	pubSettings.StoryDailyLimit = models.EffectiveStoryDailyLimit(settings)
	pubSettings.StoryMaxVideoSec = models.EffectiveStoryMaxVideoSec(settings)
	pubSettings.StoryArchiveRetentionDays = models.EffectiveStoryArchiveRetentionDays(settings)
	pubSettings.StoryDefaultNoForwards = settings.StoryDefaultNoForwards
	enableScreenshotNotify := models.EffectiveEnableScreenshotNotify(settings)
	pubSettings.EnableScreenshotNotify = &enableScreenshotNotify

	viewerRole := models.RoleMember
	if optClaims, ok := s.parseOptionalMediaClaims(r); ok && optClaims != nil {
		viewerRole = optClaims.Role
	}
	effectiveFeatures := models.EffectiveFeatureFlagsForRole(settings, viewerRole)
	pubSettings.Features = effectiveFeatures

	directOSSUploadEnabled := models.EffectiveDirectOSSUploadEnabled(settings)
	ossUploadEndpoint := strings.TrimSpace(settings.OSSUploadEndpoint)

	writeJSON(w, http.StatusOK, map[string]any{
		"brand":                          "发电报",
		"version":                        models.ServerVersion,
		"cluster_id":                     s.clusterID(),
		"ws_url":                         s.cfg.PublicWSURL,
		"api_url":                        s.cfg.PublicAPIURL,
		"media_cdn_base_url":             cdnBase,
		"media_cdn_urls":                 cdnURLs,
		"media_cdn_direct_oss_enabled":   directOSS,
		"direct_upload_enabled":          true,
		"direct_oss_upload_enabled":      directOSSUploadEnabled && s.MediaObjectStore() != nil,
		"direct_upload_min_bytes":        DirectUploadMinBytes,
		"direct_upload_chunk_bytes":      directUploadDefaultPartSize,
		"direct_upload_concurrency":      DirectUploadDefaultConcurrency,
		"oss_upload_accelerated":         isOSSUploadEndpointAccelerated(ossUploadEndpoint),
		"route_sign_public_key":          s.routeSignPublicKey(),
		"voice_call_policy":              policy,
		"allow_incoming_admin_call":      models.CanReceiveAdminVoiceCall(settings),
		"anti_recall_mode":               antiRecallMode,
		"anti_recall_policy":             settings.AntiRecallPolicy,
		"enable_screenshot_notify":       enableScreenshotNotify,
		"is_admin":                       models.IsAdminRole(viewerRole),
		"settings":                       pubSettings,
		"features":                       effectiveFeatures,
		"admin_bypass_flags":             settings.AdminBypassFlags,
		"registration_mode":              settings.RegistrationMode,
		"sms_enabled":                    resolvedSMS.Enabled,
		"sms_register_required":          IsSMSRegisterRequired(settings, s.cfg),
		"group_message_retention_days":   settings.GroupMessageRetentionDays,
		"private_message_retention_days": settings.PrivateMessageRetentionDays,
		"story_daily_limit":              pubSettings.StoryDailyLimit,
		"story_max_video_sec":            pubSettings.StoryMaxVideoSec,
		"story_archive_retention_days":   pubSettings.StoryArchiveRetentionDays,
		"story_default_noforwards":       pubSettings.StoryDefaultNoForwards,
		"translate_api_configured":       strings.TrimSpace(settings.TranslateAPIURL) != "",
		"vapid_public_key":               s.ensureVAPIDPublicKey(r.Context()),
		"login_logo_tgs_url":             resolvedLogoURL,
		"fdb_miniapp_insecure_hosts":     CollectMiniAppInsecureHosts(r.Context(), s.store),
		"available_effects":              models.BuiltinMessageEffectsIfEnabled(effectiveFeatures.AllowMessageEffects),
	})
}

func (s *Server) handleClusterRoutes(w http.ResponseWriter, r *http.Request) {
	if p := strings.TrimSpace(s.cfg.SignedRoutesFile); p != "" {
		if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}
	wsURL := s.cfg.PublicWSURL
	mtWSURL := ""
	if wsURL != "" {
		mtWSURL = strings.TrimSuffix(strings.TrimRight(wsURL, "/"), "/ws") + "/mtproto-ws"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"signed":                false,
		"cluster_id":            s.clusterID(),
		"route_sign_public_key": s.routeSignPublicKey(),
		"endpoints": []map[string]any{
			{
				"id":             "self",
				"name":           "当前主节点",
				"api_url":        s.cfg.PublicAPIURL,
				"ws_url":         wsURL,
				"mtproto_ws_url": mtWSURL,
				"priority":       10,
			},
		},
	})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username   string `json:"username"`
		Phone      string `json:"phone"`
		SMSCode    string `json:"sms_code"`
		Nickname   string `json:"nickname"`
		Password   string `json:"password"`
		InviteCode string `json:"invite_code"`
		DeviceFlag uint8  `json:"device_flag"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	res, err := s.RegisterUserWithInvite(r.Context(), RegisterInput{
		Username:   req.Username,
		Phone:      req.Phone,
		SMSCode:    req.SMSCode,
		Nickname:   req.Nickname,
		Password:   req.Password,
		InviteCode: req.InviteCode,
	})
	if err != nil {
		var regErr *RegisterError
		if errors.As(err, &regErr) {
			writeErr(w, regErr.Status, regErr.Message)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.finishAuthResponse(w, r, res.User, req.DeviceFlag)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Login      string `json:"login"`
		Username   string `json:"username"`
		Password   string `json:"password"`
		DeviceFlag uint8  `json:"device_flag"`
		DeviceName string `json:"device_name"`
		Platform   string `json:"platform"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	login := strings.TrimSpace(req.Login)
	if login == "" {
		login = strings.TrimSpace(req.Username)
	}
	u, err := s.store.GetUserByUsernameOrPhone(r.Context(), login)
	if err != nil {
		if normPhone, ok := NormalizeChinaPhone(login); ok && normPhone != login {
			u, err = s.store.GetUserByUsernameOrPhone(r.Context(), normPhone)
		}
	}
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "账号或密码错误")
		return
	}
	if u.IsFrozen() {
		writeFrozenAccountError(w)
		return
	}
	if u.Status != "active" {
		msg := "账号已被管理员禁用"
		if u.DisabledReason != "" {
			msg += "：" + u.DisabledReason
		}
		writeErr(w, http.StatusForbidden, msg)
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(req.Password)) != nil {
		writeErr(w, http.StatusUnauthorized, "账号或密码错误")
		return
	}
	s.finishAuthResponseWithDevice(w, r, u, req.DeviceFlag, req.DeviceName, req.Platform)
}

func (s *Server) handleSMSLoginOrRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone      string `json:"phone"`
		SMSCode    string `json:"sms_code"`
		InviteCode string `json:"invite_code"`
		DeviceFlag uint8  `json:"device_flag"`
		DeviceName string `json:"device_name"`
		Platform   string `json:"platform"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	res, err := s.LoginOrRegisterWithSMS(r.Context(), SMSAuthInput{
		Phone:      req.Phone,
		SMSCode:    req.SMSCode,
		InviteCode: req.InviteCode,
	})
	if err != nil {
		var regErr *RegisterError
		if errors.As(err, &regErr) {
			payload := map[string]any{
				"error": regErr.Message,
			}
			if regErr.RPCCode != "" {
				payload["code"] = regErr.RPCCode
			}
			writeJSON(w, regErr.Status, payload)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.finishAuthResponseWithExtra(w, r, res.User, req.DeviceFlag, req.DeviceName, req.Platform, map[string]any{
		"is_new_user": res.IsNewUser,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if claims != nil && claims.SessionID != "" {
		_ = s.store.RevokeSession(r.Context(), claims.UID, claims.SessionID)
		s.notifyAuthCacheInvalidateSession(claims.SessionID)
		if s.hub != nil {
			s.hub.KickSession(claims.UID, claims.SessionID, "logout")
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleBuiltinStickerFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Del("Vary")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if s.builtinStickersFS == nil {
		writeErr(w, http.StatusNotFound, "builtin stickers unavailable")
		return
	}
	name := strings.TrimSpace(chi.URLParam(r, "file"))
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		writeErr(w, http.StatusBadRequest, "invalid sticker file")
		return
	}
	data, err := fs.ReadFile(s.builtinStickersFS, name)
	if err != nil {
		writeErr(w, http.StatusNotFound, "sticker not found")
		return
	}
	ct := "application/x-tgsticker"
	switch strings.ToLower(filepath.Ext(name)) {
	case ".webp":
		ct = "image/webp"
	case ".png":
		ct = "image/png"
	case ".gif":
		ct = "image/gif"
	case ".webm":
		ct = "video/webm"
	case ".json":
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *Server) finishAuthResponse(w http.ResponseWriter, r *http.Request, u *models.User, deviceFlag uint8) {
	s.finishAuthResponseWithDevice(w, r, u, deviceFlag, "", "")
}

func (s *Server) finishAuthResponseWithDevice(w http.ResponseWriter, r *http.Request, u *models.User, deviceFlag uint8, deviceName, platform string) {
	s.finishAuthResponseWithExtra(w, r, u, deviceFlag, deviceName, platform, nil)
}

func (s *Server) finishAuthResponseWithExtra(w http.ResponseWriter, r *http.Request, u *models.User, deviceFlag uint8, deviceName, platform string, extra map[string]any) {
	sid := "sess_" + randomHex(8)
	if strings.TrimSpace(platform) == "" {
		platform = "web"
		if deviceFlag == 1 {
			platform = "desktop"
		} else if deviceFlag == 2 {
			platform = "mobile"
		}
	}
	cleanDevice, cleanPlatform := SanitizeDeviceDisplay(deviceName, "", platform)
	if strings.TrimSpace(deviceName) == "" {
		deviceName = cleanDevice
	} else {
		deviceName = cleanDevice
	}
	existingSessions, _ := s.store.ListSessions(r.Context(), u.UID)
	nowUTC := time.Now().UTC()
	isNewDevice := false
	for _, ex := range existingSessions {
		if ex.RevokedAt != nil || models.IsAuxiliarySession(ex) {
			continue
		}
		if ex.Unconfirmed && !ex.CreatedAt.IsZero() && nowUTC.Sub(ex.CreatedAt) > 24*time.Hour {
			continue
		}
		if models.IsHistoricalAuxiliarySession(ex) {
			lastAct := ex.LastActiveAt
			if lastAct.IsZero() {
				lastAct = ex.CreatedAt
			}
			if !lastAct.IsZero() && nowUTC.Sub(lastAct) > time.Hour {
				continue
			}
		}
		isNewDevice = true
		break
	}
	var confirmedAt *time.Time
	if !isNewDevice {
		now := nowUTC
		confirmedAt = &now
	}
	newSess := &models.UserSession{
		SessionID:   sid,
		UID:         u.UID,
		DeviceName:  deviceName,
		Platform:    cleanPlatform,
		IPAddr:      s.clientIP(r),
		UserAgent:   r.UserAgent(),
		Unconfirmed: isNewDevice,
		ConfirmedAt: confirmedAt,
	}
	createErr := s.store.CreateSession(r.Context(), newSess)
	if createErr != nil {
		time.Sleep(50 * time.Millisecond)
		createErr = s.store.CreateSession(r.Context(), newSess)
	}
	if createErr != nil {
		log.Printf("error: CreateSession failed for uid=%s sid=%s: %v", u.UID, TruncateSID(sid), createErr)
		writeErr(w, http.StatusInternalServerError, "会话保存失败，请重试登录")
		return
	}
	if isNewDevice {
		s.notifyNewAuthorizationSession(u.UID, newSess)
	}

	jwtToken, err := s.signJWTWithSession(u, sid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to sign jwt")
		return
	}
	imToken := randomHex(20)
	if s.messenger != nil {
		if err := s.messenger.RegisterUserToken(r.Context(), u.UID, imToken, deviceFlag, 1); err != nil {
			log.Printf("warn: register wukong token for %s failed: %v", u.UID, err)
		}
	}
	settings, _ := s.store.GetSettings(r.Context())
	if u != nil && !models.IsSystemUser(u.UID, u.Role) {
		alertTitle, alertBody := FormatLoginAlert(deviceName, cleanPlatform, time.Now())
		_, _ = s.SendServiceNotification(r.Context(), u.UID, alertTitle, alertBody, false)
	}
	userOut := *u
	models.PopulateUserFdbID(&userOut)
	s.hydrateUserMedia(r.Context(), &userOut)
	resp := map[string]any{
		"token":       jwtToken,
		"session_id":  sid,
		"unconfirmed": isNewDevice,
		"im_token":    imToken,
		"cluster_id":  s.clusterID(),
		"ws_url":      s.resolvedWSURL(r),
		"user":        &userOut,
		"settings":    redactedSettings(settings),
	}
	for k, v := range extra {
		resp[k] = v
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	u, err := s.store.GetUserByUID(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	models.PopulateUserFdbID(u)
	s.hydrateUserMedia(r.Context(), u)
	settings, _ := s.store.GetSettings(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"user":       u,
		"session_id": claims.SessionID,
		"settings":   redactedSettings(settings),
		"ws_url":     s.resolvedWSURL(r),
	})
}

func (s *Server) handleSearchUsers(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	isAdmin := claims != nil && models.IsAdminRole(claims.Role)
	if !isAdmin && !s.requireFeature(w, r, "allow_global_search") {
		return
	}
	q := models.NormalizeSearchQuery(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{"users": []models.User{}})
		return
	}
	// Anti-enumeration: require at least 2 characters for non-admin user search (valid FdbIDs are 6+ digits).
	if !isAdmin && len([]rune(q)) < 2 {
		writeJSON(w, http.StatusOK, map[string]any{"users": []models.User{}})
		return
	}
	users, err := s.store.ListUsers(r.Context(), q, 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	viewer := s.viewerUser(r.Context(), claims)
	allowAddContact := isAdmin || s.checkFeature(r.Context(), claims, "allow_add_contact")
	filtered := make([]models.User, 0, len(users))
	for _, u := range users {
		if u.UID == claims.UID || models.IsSystemUser(u.UID, u.Role) || u.Status != "active" || u.IsFrozen() {
			continue
		}
		if !isAdmin && s.store.IsBlocked(r.Context(), u.UID, claims.UID) {
			continue
		}
		if !allowAddContact && !s.store.HasContact(r.Context(), claims.UID, u.UID) && !s.canInteractWithUser(r.Context(), claims, u.UID) {
			continue
		}
		if !isAdmin && queryMatchedOnlyByPhone(q, &u) && !s.canDiscoverUserByPhone(r.Context(), viewer, &u) {
			continue
		}
		s.sanitizeUserForViewer(r.Context(), viewer, &u)
		filtered = append(filtered, u)
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": filtered})
}

func (s *Server) handleListContacts(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	limitStr := strings.TrimSpace(r.URL.Query().Get("limit"))
	limit, _ := strconv.Atoi(limitStr)

	viewer := s.viewerUser(r.Context(), claims)
	showPresence := (viewer != nil && models.IsAdminRole(viewer.Role)) || s.checkFeature(r.Context(), claims, "allow_online_presence")
	if cursor != "" || q != "" || limit > 0 {
		if limit <= 0 || limit > 200 {
			limit = 50
		}
		contacts, nextCursor, total, err := s.store.ListContactsPaginated(r.Context(), claims.UID, q, cursor, limit)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		for i := range contacts {
			s.sanitizeContactForViewer(r.Context(), viewer, &contacts[i], showPresence)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"contacts":    contacts,
			"next_cursor": nextCursor,
			"has_more":    nextCursor != "",
			"total":       total,
		})
		return
	}

	contacts, err := s.store.ListContacts(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range contacts {
		s.sanitizeContactForViewer(r.Context(), viewer, &contacts[i], showPresence)
	}
	writeJSON(w, http.StatusOK, map[string]any{"contacts": contacts})
}

func (s *Server) handleAddContact(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	isAdmin := claims != nil && models.IsAdminRole(claims.Role)
	var req struct {
		PeerUID   string `json:"peer_uid"`
		TargetUID string `json:"target_uid"`
		Username  string `json:"username"`
		Phone     string `json:"phone"`
		Remark    string `json:"remark"`
		Note      string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	viewer := s.viewerUser(r.Context(), claims)
	peerUID := strings.TrimSpace(req.PeerUID)
	if peerUID == "" {
		peerUID = strings.TrimSpace(req.TargetUID)
	}
	var peer *models.User
	var err error
	matchedByPhone := false
	if peerUID != "" {
		peer, err = s.store.GetUserByUID(r.Context(), peerUID)
	} else if phoneRaw := strings.TrimSpace(req.Phone); phoneRaw != "" {
		peer, err = s.store.GetUserByPhone(r.Context(), phoneRaw)
		matchedByPhone = true
	} else {
		raw := strings.TrimSpace(req.Username)
		normUname := models.NormalizeSearchQuery(raw)
		if models.IsValidUsername(normUname) {
			peer, err = s.store.GetUserByUsername(r.Context(), normUname)
		}
		if peer == nil && len(models.ExtractDigits(raw)) >= 7 {
			peer, err = s.store.GetUserByPhone(r.Context(), raw)
			if err == nil && peer != nil {
				matchedByPhone = true
			}
		}
	}
	if err != nil || peer == nil {
		writeErr(w, http.StatusNotFound, "目标用户不存在")
		return
	}
	if peer.UID == claims.UID {
		writeErr(w, http.StatusBadRequest, "不能添加自己为好友")
		return
	}
	if models.IsSystemUser(peer.UID, peer.Role) {
		writeErr(w, http.StatusBadRequest, "不能添加官方系统服务账号为好友")
		return
	}
	if peer.Status != "active" || peer.IsFrozen() {
		writeErr(w, http.StatusBadRequest, "目标用户账号已被禁用或冻结，无法添加为好友")
		return
	}
	if !isAdmin && s.store.IsBlocked(r.Context(), peer.UID, claims.UID) {
		writeErr(w, http.StatusForbidden, "对方已将您拉黑，无法添加为联系人")
		return
	}
	if matchedByPhone && !s.canDiscoverUserByPhone(r.Context(), viewer, peer) {
		writeErr(w, http.StatusNotFound, "目标用户不存在")
		return
	}
	alreadyFriend := s.store.HasContact(r.Context(), claims.UID, peer.UID)
	if !alreadyFriend && !isAdmin && !s.requireFeature(w, r, "allow_add_contact") {
		return
	}
	remark := models.TruncateRunes(req.Remark, models.ContactRemarkMaxRunes)
	if err := s.store.AddFriend(r.Context(), claims.UID, peer.UID, remark); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	note := models.TruncateRunes(req.Note, models.ContactNoteMaxRunes)
	if strings.TrimSpace(req.Note) != "" {
		_ = s.store.UpdateContactNote(r.Context(), claims.UID, peer.UID, note)
	}
	s.broadcastContactChanged(r.Context(), claims.UID, peer.UID, "add")

	savedRemark, savedNote, _, _ := s.store.GetFriendship(r.Context(), claims.UID, peer.UID)
	showPresence := isAdmin || s.checkFeature(r.Context(), claims, "allow_online_presence")
	contact := models.Contact{
		FdbID:           models.ComputeUserFdbID(peer),
		UID:             peer.UID,
		Username:        peer.Username,
		Phone:           peer.Phone,
		Nickname:        peer.Nickname,
		AvatarURL:       peer.AvatarURL,
		Bio:             peer.Bio,
		Role:            peer.Role,
		Remark:          savedRemark,
		Note:            savedNote,
		IsMutualContact: s.store.IsMutualContact(r.Context(), claims.UID, peer.UID),
		LastSeenAt:      peer.LastSeenAt,
	}
	s.sanitizeContactForViewer(r.Context(), viewer, &contact, showPresence)
	writeJSON(w, http.StatusOK, map[string]any{
		"contact": contact,
	})
}

func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	groups, err := s.store.ListGroupsForUser(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	sanitized := make([]models.Group, 0, len(groups))
	for i := range groups {
		gCopy := s.sanitizeGroupForViewer(r.Context(), claims, &groups[i])
		s.hydrateGroupMedia(gCopy)
		s.attachGroupViewerRights(r.Context(), gCopy, claims.UID)
		sanitized = append(sanitized, *gCopy)
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": sanitized})
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Name         string   `json:"name"`
		Kind         string   `json:"kind"` // group | channel | forum
		Description  string   `json:"description"`
		InviteSlug   string   `json:"invite_slug"`
		MemberUIDs   []string `json:"member_uids"`
		Announcement string   `json:"announcement"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeErr(w, http.StatusBadRequest, "群名称不能为空")
		return
	}
	kind := strings.TrimSpace(req.Kind)
	if kind != models.GroupKindChannel && kind != models.GroupKindForum {
		kind = models.GroupKindGroup
	}
	if kind == models.GroupKindChannel {
		if !s.requireFeature(w, r, "allow_create_channel") {
			return
		}
	} else {
		if !s.requireFeature(w, r, "allow_create_group") {
			return
		}
		if kind == models.GroupKindForum && !s.requireFeature(w, r, "allow_forum_topics") {
			return
		}
	}
	slug := strings.TrimSpace(req.InviteSlug)
	if slug == "" {
		slug = "join-" + randomHex(4)
	}
	actor := s.viewerUser(r.Context(), claims)
	members := []string{claims.UID}
	for _, rawUID := range dedupStrings(req.MemberUIDs) {
		uid := strings.TrimSpace(rawUID)
		if uid == "" || uid == claims.UID {
			continue
		}
		if ok, _ := s.canInviteUserToGroup(r.Context(), actor, uid); ok {
			members = append(members, uid)
		}
	}
	unique := dedupStrings(members)
	now := time.Now()
	g := &models.Group{
		GroupID:      "g_" + randomHex(6),
		Name:         req.Name,
		Kind:         kind,
		Description:  strings.TrimSpace(req.Description),
		OwnerUID:     claims.UID,
		Announcement: req.Announcement,
		InviteSlug:   slug,
		MemberUIDs:   unique,
		MemberCount:  len(unique),
		CreatedAt:    now,
	}
	if err := s.store.CreateGroup(r.Context(), g); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if kind == models.GroupKindForum {
		_ = s.store.CreateForumTopic(r.Context(), &models.ForumTopic{
			TopicID:    "t_general_" + randomHex(3),
			GroupID:    g.GroupID,
			Title:      "综合讨论",
			IconEmoji:  "💬",
			IconColor:  "#40A7E3",
			CreatorUID: claims.UID,
			IsPinned:   true,
		})
	}
	if s.messenger != nil {
		if err := s.messenger.UpsertChannel(r.Context(), g.GroupID, models.ChannelTypeGroup, unique); err != nil {
			log.Printf("warn: wukong upsert group %s failed: %v", g.GroupID, err)
		}
	}
	for _, uid := range unique {
		s.hub.JoinGroupOnline(uid, g.GroupID)
	}
	// Round 14 (P0): Persist & broadcast canonical initial channel_create service message so
	// REST-created groups also render cleanly with preview & timestamp across iOS/Android/Windows/Web.
	svcMsgID := "svc_grp_" + randomHex(8)
	svcText := fmt.Sprintf("创建了群聊「%s」", g.Name)
	if kind == models.GroupKindChannel {
		svcText = fmt.Sprintf("创建了频道「%s」", g.Name)
	}
	creatorName := claims.Username
	if creator, uErr := s.store.GetUserByUID(r.Context(), claims.UID); uErr == nil && creator != nil && creator.Nickname != "" {
		creatorName = creator.Nickname
	}
	tgMsgID, _ := s.store.GetOrCreateMTProtoMsgID(r.Context(), svcMsgID)
	svcPayloadMap := map[string]any{
		"type":           models.MsgTypeService,
		"message_id":     svcMsgID,
		"tg_msg_id":      tgMsgID,
		"from_uid":       claims.UID,
		"from_name":      creatorName,
		"service_action": "channel_create",
		"title":          g.Name,
		"member_uids":    unique,
		"text":           svcText,
		"sent_at":        now.UTC().Format(time.RFC3339),
	}
	svcPayloadBytes, _ := json.Marshal(svcPayloadMap)
	_ = s.store.SaveAuditMessage(r.Context(), &models.AuditMessage{
		MessageID:   svcMsgID,
		ChannelID:   g.GroupID,
		ChannelType: models.ChannelTypeGroup,
		FromUID:     claims.UID,
		MsgType:     models.MsgTypeService,
		PayloadJSON: string(svcPayloadBytes),
		TGMsgID:     tgMsgID,
		CreatedAt:   now,
	})
	if s.messenger != nil {
		_ = s.messenger.SendMessage(r.Context(), claims.UID, g.GroupID, models.ChannelTypeGroup, svcPayloadBytes)
	}
	s.hydrateGroupMedia(g)
	s.attachGroupViewerRights(r.Context(), g, claims.UID)
	writeJSON(w, http.StatusCreated, map[string]any{"group": g})
}

// CanInviteUserToGroup (SRV-11) is the single shared invitation guard enforcing:
// non-system target (!IsSystemUser), active/non-frozen account, !IsBlocked(target, actor),
// and target's chatInvite privacy rule (sysadmins bypass block/privacy, never system/inactive targets).
func (s *Server) canInviteUserToGroup(ctx context.Context, actor *models.User, targetUID string) (bool, string) {
	targetUID = strings.TrimSpace(targetUID)
	if targetUID == "" {
		return false, "USER_ID_INVALID"
	}
	if models.IsSystemUser(targetUID, "") {
		return false, "USER_ID_INVALID"
	}
	target, err := s.store.GetUserByUID(ctx, targetUID)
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
		if s.store.IsBlocked(ctx, target.UID, actorUID) {
			return false, "USER_IS_BLOCKED"
		}
		var rulePtr *models.PrivacyRule
		if rules, rErr := s.store.GetUserPrivacySettings(ctx, target.UID); rErr == nil && rules != nil {
			if r, ok := rules[models.PrivacyKeyChatInvite]; ok {
				cp := r
				rulePtr = &cp
			}
		}
		isContact := s.store.HasContact(ctx, target.UID, actorUID)
		if !models.CanInviteUserToGroup(actor, target, isContact, rulePtr) {
			return false, "USER_PRIVACY_RESTRICTED"
		}
	}
	return true, ""
}

func (s *Server) handleAddGroupMembers(w http.ResponseWriter, r *http.Request) {
	groupID := chi.URLParam(r, "groupID")
	if !s.requireGroupManager(w, r, groupID) {
		return
	}
	claims := getClaims(r.Context())
	g, err := s.store.GetGroup(r.Context(), groupID)
	if err != nil || g == nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	isSysAdmin := models.IsAdminRole(claims.Role)
	isOwner := g.OwnerUID == claims.UID
	canUnban := isSysAdmin || isOwner
	if !isSysAdmin && !isOwner {
		actorInfo, _ := s.store.GetGroupMemberInfo(r.Context(), groupID, claims.UID)
		if actorInfo != nil && len(actorInfo.AdminRights) > 0 {
			if !actorInfo.AdminRights["invite_users"] {
				writeErr(w, http.StatusForbidden, "您没有邀请成员（invite_users）的权限")
				return
			}
			canUnban = actorInfo.AdminRights["ban_users"]
		} else {
			canUnban = true
		}
	}
	var req struct {
		MemberUIDs []string `json:"member_uids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	actor := s.viewerUser(r.Context(), claims)
	allowedUIDs := make([]string, 0, len(req.MemberUIDs))
	var deniedReason string
	for _, rawUID := range dedupStrings(req.MemberUIDs) {
		uid := strings.TrimSpace(rawUID)
		if uid == "" {
			continue
		}
		ok, reason := s.canInviteUserToGroup(r.Context(), actor, uid)
		if !ok {
			if deniedReason == "" {
				deniedReason = reason
			}
			continue
		}
		allowedUIDs = append(allowedUIDs, uid)
	}
	if len(allowedUIDs) == 0 && len(req.MemberUIDs) > 0 {
		switch deniedReason {
		case "USER_IS_BLOCKED":
			writeErr(w, http.StatusForbidden, "对方已将您拉黑，无法邀请入群")
		case "USER_PRIVACY_RESTRICTED":
			writeErr(w, http.StatusForbidden, "对方隐私设置不允许被拉入群聊")
		default:
			writeErr(w, http.StatusForbidden, "目标账号不可邀请入群")
		}
		return
	}
	if !canUnban {
		for _, uid := range allowedUIDs {
			if s.store.IsGroupBanned(r.Context(), groupID, uid) {
				writeErr(w, http.StatusForbidden, "您没有解封黑名单成员（ban_users）的权限")
				return
			}
		}
	} else {
		for _, uid := range allowedUIDs {
			_ = s.store.RemoveGroupBan(r.Context(), groupID, uid)
		}
	}
	if err := s.store.AddGroupMembers(r.Context(), groupID, allowedUIDs); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.messenger != nil && len(allowedUIDs) > 0 {
		_ = s.messenger.AddSubscribers(r.Context(), groupID, models.ChannelTypeGroup, allowedUIDs)
	}
	for _, uid := range allowedUIDs {
		s.hub.JoinGroupOnline(uid, groupID)
	}
	g, err = s.store.GetGroup(r.Context(), groupID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "group not found")
		return
	}
	gCopy := s.sanitizeGroupForViewer(r.Context(), claims, g)
	s.hydrateGroupMedia(gCopy)
	writeJSON(w, http.StatusOK, map[string]any{"group": gCopy})
}

// isClientSendableMsgType defines the strict whitelist of user-sendable message types accepted by
// REST /messages/send and /scheduled endpoints. Control-plane types (101..107), service actions (13),
// and call records (10) are strictly forbidden from client injection.
func isClientSendableMsgType(msgType int) bool {
	switch msgType {
	case models.MsgTypeText,
		models.MsgTypeImage,
		models.MsgTypeFile,
		models.MsgTypeVoice,
		models.MsgTypePoll,
		models.MsgTypeMergedForward,
		models.MsgTypeSticker,
		models.MsgTypeAlbum,
		models.MsgTypeVideoNote,
		models.MsgTypeTodoList,
		models.MsgTypeDice:
		return true
	default:
		return false
	}
}

// parseAndValidateClientMsgType extracts and strictly validates payload["type"] against isClientSendableMsgType.
// Missing or nil "type" defaults to MsgTypeText (1). Any control-plane, service, non-integer, or unknown value is rejected.
func parseAndValidateClientMsgType(payload map[string]any) (int, bool) {
	if payload == nil {
		return 0, false
	}
	raw, exists := payload["type"]
	if !exists || raw == nil {
		payload["type"] = models.MsgTypeText
		if _, hasAlt := payload["msg_type"]; hasAlt {
			payload["msg_type"] = models.MsgTypeText
		}
		return models.MsgTypeText, true
	}
	var msgType int
	switch v := raw.(type) {
	case float64:
		if v != float64(int(v)) {
			return 0, false
		}
		msgType = int(v)
	case int:
		msgType = v
	case int64:
		msgType = int(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		msgType = int(n)
	default:
		return 0, false
	}
	if !isClientSendableMsgType(msgType) {
		return 0, false
	}
	payload["type"] = msgType
	if _, hasAlt := payload["msg_type"]; hasAlt {
		payload["msg_type"] = msgType
	}
	return msgType, true
}

func sanitizeClientMessagePayload(payload map[string]any, realNickname string) {
	if payload == nil {
		return
	}
	delete(payload, "service_notif")
	delete(payload, "service_action")
	delete(payload, "show_banner")
	delete(payload, "edited_msg_type")
	payload["from_name"] = realNickname
}

func isImageCompatibleMediaFile(mf *models.MediaFile) bool {
	if mf == nil {
		return false
	}
	k := strings.ToLower(strings.TrimSpace(mf.Kind))
	m := strings.ToLower(strings.TrimSpace(mf.MimeType))
	if m == "image/svg+xml" || !strings.HasPrefix(m, "image/") {
		return false
	}
	switch k {
	case "image", "photo", "avatar", "gif":
		return true
	default:
		return false
	}
}

func isVideoCompatibleMediaFile(mf *models.MediaFile) bool {
	if mf == nil {
		return false
	}
	k := strings.ToLower(strings.TrimSpace(mf.Kind))
	m := strings.ToLower(strings.TrimSpace(mf.MimeType))
	if !strings.HasPrefix(m, "video/") {
		return false
	}
	switch k {
	case "video", "video_note", "avatar", "gif":
		return true
	default:
		return false
	}
}

func isStickerCompatibleMediaFile(mf *models.MediaFile) bool {
	if mf == nil {
		return false
	}
	k := strings.ToLower(strings.TrimSpace(mf.Kind))
	m := strings.ToLower(strings.TrimSpace(mf.MimeType))
	if k == "sticker" {
		return true
	}
	if (k == "image" || k == "photo") && (m == "image/webp" || m == "image/png") {
		return true
	}
	return false
}

// validatePayloadMediaKindCompatibility blocks P0-SRV-3 kind-spoofing (e.g. uploading an image bomb
// with kind:"video"/"file" and broadcasting it as MsgTypeImage or MsgTypeSticker).
func (s *Server) validatePayloadMediaKindCompatibility(ctx context.Context, msgType int, isGIF bool, payload map[string]any, attachedMF *models.MediaFile) (int, string) {
	resolveMF := func(m map[string]any) *models.MediaFile {
		if m == nil {
			return nil
		}
		if fid, _ := m["file_id"].(string); strings.TrimSpace(fid) != "" {
			if mf, err := s.store.GetMediaFile(ctx, strings.TrimSpace(fid)); err == nil && mf != nil {
				return mf
			}
		}
		if rawURL, _ := m["url"].(string); strings.TrimSpace(rawURL) != "" {
			if fid := extractMediaFileIDFromURLAPI(strings.TrimSpace(rawURL)); fid != "" {
				if mf, err := s.store.GetMediaFile(ctx, fid); err == nil && mf != nil {
					return mf
				}
			}
		}
		return nil
	}
	if attachedMF == nil {
		attachedMF = resolveMF(payload)
	}
	switch msgType {
	case models.MsgTypeImage:
		if !isGIF && attachedMF != nil && !isImageCompatibleMediaFile(attachedMF) {
			return http.StatusBadRequest, "媒体类型与图片消息不兼容"
		}
	case models.MsgTypeSticker:
		if attachedMF != nil && !isStickerCompatibleMediaFile(attachedMF) {
			return http.StatusBadRequest, "媒体类型与贴纸消息不兼容"
		}
	case models.MsgTypeAlbum:
		if items, ok := payload["items"].([]any); ok {
			for _, it := range items {
				im, ok := it.(map[string]any)
				if !ok || im == nil {
					continue
				}
				itemMF := resolveMF(im)
				if itemMF == nil {
					continue
				}
				itemType := intFromAny(im["type"])
				if itemType == models.MsgTypeImage && !isImageCompatibleMediaFile(itemMF) {
					return http.StatusBadRequest, "相册媒体类型与图片不兼容"
				}
			}
		}
	}
	return 0, ""
}

// validateAvatarMediaCompatibility enforces P0-SRV-3 on REST user/group avatar endpoints so
// a media uploaded with kind:"video" or kind:"file" cannot be broadcast as a static image avatar.
func validateAvatarMediaCompatibility(mf *models.MediaFile, isVideoSlot bool, rawURL string, pairedVideoFileID string) (int, string) {
	if mf == nil {
		return 0, ""
	}
	if isVideoSlot {
		if !isVideoCompatibleMediaFile(mf) {
			return http.StatusBadRequest, "视频头像仅支持合法视频媒体"
		}
		return 0, ""
	}
	// Static avatar_url slot: allow explicit /poster variant of a video avatar or paired videoFileID
	// (which the handler normalizes to /poster or clears).
	lowerURL := strings.ToLower(strings.TrimSpace(rawURL))
	if strings.Contains(lowerURL, "/poster") || strings.Contains(lowerURL, "variant=poster") {
		if isVideoCompatibleMediaFile(mf) || isImageCompatibleMediaFile(mf) {
			return 0, ""
		}
		return http.StatusBadRequest, "头像媒体类型不兼容"
	}
	if pairedVideoFileID != "" && mf.FileID == pairedVideoFileID && isVideoCompatibleMediaFile(mf) {
		return 0, ""
	}
	if !isImageCompatibleMediaFile(mf) {
		return http.StatusBadRequest, "头像仅支持合法图片媒体（禁止使用 file/video 类型冒充图片头像）"
	}
	return 0, ""
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		MessageID          string          `json:"message_id"`
		ChannelID          string          `json:"channel_id"`
		ChannelType        uint8           `json:"channel_type"`
		TopicID            string          `json:"topic_id"`
		TTLSec             int             `json:"ttl_sec"`
		TTLSeconds         int             `json:"ttl_seconds"`
		IsRound            bool            `json:"is_round"`
		HasSpoiler         bool            `json:"has_spoiler"`
		EffectID           json.RawMessage `json:"effect_id"`
		IsSilent           bool            `json:"is_silent"`
		Silent             bool            `json:"silent"`
		ScheduleWhenOnline bool            `json:"schedule_when_online"`
		ScheduleDate       int64           `json:"schedule_date"`
		Payload            map[string]any  `json:"payload"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.ChannelID == "" || req.Payload == nil {
		writeErr(w, http.StatusBadRequest, "channel_id and payload required")
		return
	}
	isStructuredMedia, hasLinkPreview, linkPreviewJSON, okStruct := s.validateAndNormalizeStructuredPayload(w, r, claims, req.Payload)
	if !okStruct {
		return
	}
	isRound, isSilent, mediaTTL, effectID, schedWhenOnline := normalizeParityMessagePayload(
		req.Payload,
		req.IsRound,
		req.HasSpoiler,
		req.IsSilent || req.Silent,
		req.TTLSeconds,
		parseEffectIDRaw(req.EffectID),
		req.ScheduleWhenOnline,
	)
	if mediaTTL <= 0 {
		if mt := intFromAny(req.Payload["media_ttl"]); mt > 0 {
			mediaTTL = mt
			req.Payload["ttl_seconds"] = mt
		}
	}
	schedDate := req.ScheduleDate
	if schedDate <= 0 {
		schedDate = int64(intFromAny(req.Payload["schedule_date"]))
	}
	// P0-2: Always normalize legacy "content"/"caption" into canonical "text" so Windows/Android/iOS MTProto never see blank bubbles.
	normalizeMessageTextPayload(req.Payload)
	// P0-SRV-1: Strict client MsgType whitelist — reject control-plane (101..107), service (13), call (10), and unknown types!
	msgType, okType := parseAndValidateClientMsgType(req.Payload)
	if !okType {
		writeErr(w, http.StatusBadRequest, "不支持的消息类型")
		return
	}
	if code, detail := ValidatePayloadAntiBomb(req.Payload, msgType); code != "" {
		writeValidationErr(w, code, detail)
		return
	}
	if req.ChannelType == 0 {
		req.ChannelType = models.ChannelTypePerson
	}
	if req.ChannelType == models.ChannelTypePerson {
		if models.IsSystemUser(req.ChannelID, "") {
			writeErr(w, http.StatusForbidden, "官方服务通知账号为只读通道，不支持回复消息")
			return
		}
		if req.ChannelID == claims.UID {
			if !s.checkFeature(r.Context(), claims, "allow_saved_messages") {
				writeErr(w, http.StatusForbidden, "管理员已关闭个人收藏夹功能")
				return
			}
		} else if !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "当前暂不支持私聊非好友成员")
			return
		}
	} else if req.ChannelType == models.ChannelTypeGroup {
		if !s.requireGroupMember(w, r, req.ChannelID) {
			return
		}
	}
	// Detect GIF / animated media payloads (whether uploaded via /media/upload with kind=gif,
	// sent as image/gif, marked is_animated, or referencing a built-in GIF).
	isAnimatedPayload, _ := req.Payload["is_animated"].(bool)
	payloadMime, _ := req.Payload["mime_type"].(string)
	payloadKind, _ := req.Payload["kind"].(string)
	payloadFileID, _ := req.Payload["file_id"].(string)
	payloadBuiltinGIF, _ := req.Payload["builtin_gif_id"].(string)
	if code, errMsg := s.authorizePayloadMediaRefs(r.Context(), claims, req.Payload); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	var attachedMF *models.MediaFile
	if strings.TrimSpace(payloadFileID) != "" {
		if mf, err := s.store.GetMediaFile(r.Context(), strings.TrimSpace(payloadFileID)); err == nil && mf != nil {
			attachedMF = mf
			if strings.EqualFold(mf.Kind, "gif") {
				isAnimatedPayload = true
			}
		}
	}
	isGIFPayload := isAnimatedPayload ||
		strings.EqualFold(strings.TrimSpace(payloadKind), "gif") ||
		strings.EqualFold(strings.TrimSpace(payloadMime), "image/gif") ||
		strings.TrimSpace(payloadBuiltinGIF) != ""
	if code, errMsg := s.validatePayloadMediaKindCompatibility(r.Context(), msgType, isGIFPayload, req.Payload, attachedMF); code != 0 {
		writeErr(w, code, errMsg)
		return
	}
	if isGIFPayload {
		req.Payload["is_animated"] = true
		if attachedMF != nil {
			s.populateMediaURLs(attachedMF)
			if _, ok := req.Payload["mime_type"]; !ok && attachedMF.MimeType != "" {
				req.Payload["mime_type"] = attachedMF.MimeType
			}
			if _, ok := req.Payload["width"]; !ok && attachedMF.Width > 0 {
				req.Payload["width"] = attachedMF.Width
			}
			if _, ok := req.Payload["height"]; !ok && attachedMF.Height > 0 {
				req.Payload["height"] = attachedMF.Height
			}
			if _, ok := req.Payload["thumb_url"]; !ok && attachedMF.PreviewURL != "" {
				req.Payload["thumb_url"] = attachedMF.PreviewURL
			}
		}
	}
	if msgType == models.MsgTypeVoice && attachedMF != nil && attachedMF.DurationMS > 0 {
		curDur, _ := req.Payload["duration_ms"].(float64)
		if curDur <= 0 {
			req.Payload["duration_ms"] = attachedMF.DurationMS
		}
	}

	// Feature Flag enforcement per message payload type
	if isGIFPayload {
		if !s.requireFeature(w, r, "allow_stickers_and_gif") {
			return
		}
	} else {
		switch msgType {
		case models.MsgTypeImage, models.MsgTypeAlbum:
			if !s.requireFeature(w, r, "allow_send_image") {
				return
			}
			if orig, _ := req.Payload["is_original"].(bool); orig {
				if !s.requireFeature(w, r, "allow_send_original_image") {
					return
				}
			}
		case models.MsgTypeFile:
			if !s.requireFeature(w, r, "allow_send_file") {
				return
			}
			if mime, _ := req.Payload["mime_type"].(string); strings.HasPrefix(strings.ToLower(mime), "image/") {
				if !s.requireFeature(w, r, "allow_send_original_image") {
					return
				}
			}
		case models.MsgTypeVoice:
			if !s.requireFeature(w, r, "allow_send_voice") {
				return
			}
		case models.MsgTypeVideoNote:
			if !s.requireFeature(w, r, "allow_send_video") {
				return
			}
			if isRound || strings.EqualFold(strings.TrimSpace(payloadKind), "video_note") || (attachedMF != nil && strings.EqualFold(attachedMF.Kind, "video_note")) {
				if !s.requireFeature(w, r, "allow_video_notes") {
					return
				}
			}
		case models.MsgTypeSticker:
			if !s.requireFeature(w, r, "allow_stickers_and_gif") {
				return
			}
		case models.MsgTypeDice:
			if !s.requireFeature(w, r, "allow_dice_games") {
				return
			}
		case models.MsgTypePoll:
			if !s.requireFeature(w, r, "allow_create_poll") {
				return
			}
		case models.MsgTypeTodoList:
			if !s.requireFeature(w, r, "allow_todo_lists") {
				return
			}
		}
	}
	if effectID != "" && !s.requireFeature(w, r, "allow_message_effects") {
		return
	}
	if (req.TTLSec > 0 || mediaTTL > 0) && !s.requireFeature(w, r, "allow_auto_delete") {
		return
	}
	if (schedWhenOnline || schedDate > time.Now().Unix()) && !s.requireFeature(w, r, "allow_scheduled_messages") {
		return
	}

	if req.ChannelType == models.ChannelTypePerson {
		if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) {
			writeErr(w, http.StatusForbidden, "对方已拒收您的消息")
			return
		}
	} else if req.ChannelType == models.ChannelTypeGroup {
		if g, err := s.store.GetGroup(r.Context(), req.ChannelID); err == nil {
			if code, errMsg := s.checkGroupStructuredMediaAndLinksAllowed(r.Context(), claims, g, isStructuredMedia, hasLinkPreview); code != 0 {
				writeErr(w, code, errMsg)
				return
			}
			if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, g, msgType, isGIFPayload, true); code != 0 {
				writeErr(w, code, errMsg)
				return
			}
			// Zero 50k member scan: Hub already tracks onlineGroupMembers on WS connect!
		}
	}

	// Handle explicit schedule_date or schedule_when_online cleanly.
	if schedDate > time.Now().Unix() || (schedWhenOnline && req.ChannelType == models.ChannelTypePerson && req.ChannelID != claims.UID && !s.isUserCurrentlyOnline(req.ChannelID)) {
		realNickname := ""
		if u, err := s.store.GetUserByUID(r.Context(), claims.UID); err == nil && u != nil {
			realNickname = u.Nickname
		}
		sanitizeClientMessagePayload(req.Payload, realNickname)
		req.Payload["from_uid"] = claims.UID
		if req.TopicID != "" {
			req.Payload["topic_id"] = req.TopicID
		}
		sendAt := time.Now().UTC().Add(7 * 24 * time.Hour)
		if schedDate > time.Now().Unix() {
			sendAt = time.Unix(schedDate, 0).UTC()
		}
		rawSched, _ := json.Marshal(req.Payload)
		sm := &models.ScheduledMessage{
			ID:          "sch_" + randomHex(6),
			OwnerUID:    claims.UID,
			ChannelID:   req.ChannelID,
			ChannelType: req.ChannelType,
			PayloadJSON: string(rawSched),
			SendAt:      sendAt,
			Status:      "pending",
		}
		if err := s.store.CreateScheduledMessage(r.Context(), sm); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if mediaTTL > 0 {
			s.markTTLMediaPayloadFilesForScheduled(r.Context(), sm.ID, claims.UID, req.Payload)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"scheduled":            sm,
			"schedule_when_online": schedWhenOnline,
			"deferred":             true,
		})
		return
	}
	if schedWhenOnline {
		// Peer is already online (or self/group chat): deliver immediately and clear pending marker.
		delete(req.Payload, "schedule_when_online")
	}
	_ = isSilent
	expectedAuditKey := auditChannelKey(claims.UID, req.ChannelID, req.ChannelType)
	if req.MessageID == "" {
		req.MessageID = uuid.NewString()
	} else if existing, err := s.store.GetAuditMessage(r.Context(), req.MessageID); err == nil && existing != nil {
		if existing.FromUID == claims.UID && existing.ChannelID == expectedAuditKey && existing.ChannelType == req.ChannelType {
			writeJSON(w, http.StatusOK, map[string]any{
				"message":    existing,
				"idempotent": true,
			})
			return
		}
		writeErr(w, http.StatusConflict, "message_id 已被占用")
		return
	}
	// P0-SRV-1: Always overwrite from_name with authenticated user's authoritative nickname (never trust client-supplied from_name).
	realNickname := ""
	if u, err := s.store.GetUserByUID(r.Context(), claims.UID); err == nil && u != nil {
		realNickname = u.Nickname
	}
	sanitizeClientMessagePayload(req.Payload, realNickname)
	req.Payload["message_id"] = req.MessageID
	req.Payload["from_uid"] = claims.UID
	req.Payload["sent_at"] = time.Now().UTC().Format(time.RFC3339)
	if req.TopicID != "" {
		req.Payload["topic_id"] = req.TopicID
	}

	if rawReplyID, ok := req.Payload["reply_to_msg_id"].(string); ok {
		replyID := strings.TrimSpace(rawReplyID)
		if replyID != "" {
			parentMsg, pErr := s.store.GetAuditMessage(r.Context(), replyID)
			if pErr != nil || parentMsg == nil {
				parentMsg, pErr = s.store.GetMessageByID(r.Context(), replyID)
			}
			if pErr == nil && parentMsg != nil {
				if parentMsg.ChannelID != expectedAuditKey || parentMsg.ChannelType != req.ChannelType {
					// P2-9: Prevent cross-conversation reply citation leak.
					delete(req.Payload, "reply_to_msg_id")
					delete(req.Payload, "reply_to_tg_msg_id")
					delete(req.Payload, "reply_quote_text")
					delete(req.Payload, "reply_quote_entities")
					delete(req.Payload, "reply_quote_offset")
				} else {
					parentTGID := parentMsg.TGMsgID
					if parentTGID <= 0 {
						if resolvedID, rErr := s.store.GetOrCreateMTProtoMsgID(r.Context(), parentMsg.MessageID); rErr == nil && resolvedID > 0 {
							parentTGID = resolvedID
						}
					}
					if parentTGID > 0 {
						req.Payload["reply_to_tg_msg_id"] = parentTGID
					}
				}
			} else {
				delete(req.Payload, "reply_to_tg_msg_id")
			}
		}
	}

	var expiresAt *time.Time
	effectiveTTL := s.resolveEffectiveAutoDeleteTTL(r.Context(), claims.UID, req.ChannelID, req.ChannelType, req.TTLSec)
	if effectiveTTL > 0 {
		exp := time.Now().Add(time.Duration(effectiveTTL) * time.Second)
		expiresAt = &exp
		req.Payload["expires_at"] = exp.UTC().Format(time.RFC3339)
	}

	payloadBytes, _ := json.Marshal(req.Payload)

	audit := &models.AuditMessage{
		MessageID:       req.MessageID,
		ChannelID:       expectedAuditKey,
		ChannelType:     req.ChannelType,
		TopicID:         req.TopicID,
		FromUID:         claims.UID,
		MsgType:         msgType,
		PayloadJSON:     string(payloadBytes),
		LinkPreviewJSON: linkPreviewJSON,
		ExpiresAt:       expiresAt,
	}
	if err := s.store.SaveAuditMessage(r.Context(), audit); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, http.StatusConflict, "message_id 已被占用")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if mediaTTL > 0 {
		s.markTTLMediaPayloadFiles(r.Context(), claims.UID, req.Payload)
	}
	if audit.TGMsgID > 0 {
		req.Payload["tg_msg_id"] = audit.TGMsgID
		if updatedBytes, mErr := json.Marshal(req.Payload); mErr == nil {
			payloadBytes = updatedBytes
			audit.PayloadJSON = string(updatedBytes)
		}
	}
	if s.messenger != nil {
		if err := s.messenger.SendMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, payloadBytes); err != nil {
			writeErr(w, http.StatusBadGateway, "实时通道投递失败: "+err.Error())
			return
		}
	}
	s.clearUserDraftOnSend(r.Context(), claims.UID, req.ChannelID, req.ChannelType)

	// Auto-record sent GIFs into user_saved_gifs so GIF history syncs across Web/Desktop/Android/iOS.
	if isGIFPayload {
		gifID := strings.TrimSpace(payloadFileID)
		if gifID == "" && strings.TrimSpace(payloadBuiltinGIF) != "" {
			gifID = "builtin_" + strings.TrimSpace(payloadBuiltinGIF)
		}
		gifURL, _ := req.Payload["url"].(string)
		thumbURL, _ := req.Payload["thumb_url"].(string)
		mimeStr, _ := req.Payload["mime_type"].(string)
		wPx := intFromAny(req.Payload["width"])
		hPx := intFromAny(req.Payload["height"])
		var sizeBytes int64
		if attachedMF != nil {
			if gifURL == "" {
				gifURL = attachedMF.URL
			}
			if thumbURL == "" {
				thumbURL = attachedMF.PreviewURL
			}
			if mimeStr == "" {
				mimeStr = attachedMF.MimeType
			}
			if wPx <= 0 {
				wPx = attachedMF.Width
			}
			if hPx <= 0 {
				hPx = attachedMF.Height
			}
			sizeBytes = attachedMF.SizeBytes
		}
		if gifID != "" || gifURL != "" {
			if gifID == "" {
				gifID = "gif_" + randomHex(6)
			}
			if mimeStr == "" {
				mimeStr = "video/mp4"
			}
			if wPx <= 0 {
				wPx = 240
			}
			if hPx <= 0 {
				hPx = 180
			}
			title, _ := req.Payload["file_name"].(string)
			if strings.TrimSpace(title) == "" {
				title = "GIF"
			}
			_ = s.store.SaveUserGIF(r.Context(), &models.SavedGIF{
				UserUID:   claims.UID,
				GifID:     gifID,
				Title:     title,
				URL:       gifURL,
				ThumbURL:  thumbURL,
				MimeType:  mimeStr,
				Width:     wPx,
				Height:    hPx,
				SizeBytes: sizeBytes,
			})
			if s.hub != nil {
				evtPayload, _ := json.Marshal(map[string]any{"gif_id": gifID})
				s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
					Type:      "saved_gifs.updated",
					Payload:   evtPayload,
					Timestamp: time.Now().UnixMilli(),
				})
			}
		}
	}

	// Auto-record sent stickers into recent stickers so recent history stays synced across clients.
	if msgType == models.MsgTypeSticker {
		stickerID, _ := req.Payload["sticker_id"].(string)
		if strings.TrimSpace(stickerID) == "" {
			stickerID, _ = req.Payload["file_id"].(string)
		}
		if strings.TrimSpace(stickerID) != "" {
			setID, _ := req.Payload["pack_id"].(string)
			emoji, _ := req.Payload["emoji"].(string)
			_ = s.store.UpsertUserSticker(r.Context(), &models.UserSticker{
				UserUID:   claims.UID,
				StickerID: strings.TrimSpace(stickerID),
				Kind:      "recent",
				SetID:     strings.TrimSpace(setID),
				Emoji:     strings.TrimSpace(emoji),
			})
			if s.hub != nil {
				evtPayload, _ := json.Marshal(map[string]any{"sticker_id": strings.TrimSpace(stickerID)})
				s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
					Type:      "recent_stickers.updated",
					Payload:   evtPayload,
					Timestamp: time.Now().UnixMilli(),
				})
			}
		}
	}

	// Trigger asynchronous RFC 8291/8292 WebPush delivery (honoring mute settings).
	fromName, _ := req.Payload["from_name"].(string)
	previewText, _ := req.Payload["text"].(string)
	if strings.TrimSpace(previewText) == "" {
		if isGIFPayload {
			previewText = "[动图 GIF]"
		} else {
			switch msgType {
			case models.MsgTypeImage, models.MsgTypeAlbum:
				previewText = "[图片]"
			case models.MsgTypeVoice:
				previewText = "[语音消息]"
			case models.MsgTypeVideoNote:
				previewText = "[视频消息]"
			case models.MsgTypeSticker:
				previewText = "[贴纸]"
			case models.MsgTypeFile:
				previewText = "[文件]"
			default:
				previewText = "您有一条新消息"
			}
		}
	}
	if s.ShouldRedactPushPreview(r.Context(), claims.UID, req.ChannelID, req.ChannelType, req.Payload) {
		previewText = "您有一条新消息"
	}
	if !isSilent {
		s.NotifyWebPushMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, fromName, previewText)
		s.NotifyMessageAPNs(r.Context(), claims.UID, req.ChannelID, req.ChannelType, audit.TGMsgID, fromName, previewText)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message":   audit,
		"tg_msg_id": audit.TGMsgID,
	})
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	default:
		return 0
	}
}

// clearUserDraftOnSend atomically clears the sender's cloud draft for the target chat
// and notifies the sender's other devices so ghost drafts never linger after sending a message.
func (s *Server) clearUserDraftOnSend(ctx context.Context, uid, channelID string, channelType uint8) {
	if s == nil || s.store == nil || uid == "" || channelID == "" {
		return
	}
	if channelType == 0 {
		channelType = models.ChannelTypePerson
	}
	cleared := models.UserDraft{
		UserUID:     uid,
		ChannelID:   channelID,
		ChannelType: channelType,
	}
	_ = s.store.UpsertDraft(ctx, cleared)
	if s.hub != nil {
		payload, _ := json.Marshal(cleared)
		s.hub.PushToUIDs([]string{uid}, wshub.Event{
			Type:        "draft.updated",
			ChannelID:   channelID,
			ChannelType: channelType,
			TargetUID:   uid,
			Payload:     payload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
}

func parseFiniteFloatFromAny(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func firstStringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// validateAndNormalizeStructuredPayload enforces allow_location_share, allow_contact_share, and
// allow_link_preview on REST send/scheduled payloads, validates coordinates, normalizes dual schemas
// for seamless Web A <-> MTProto interoperability, and strips unsafe third-party link_preview images.
func (s *Server) validateAndNormalizeStructuredPayload(w http.ResponseWriter, r *http.Request, claims *Claims, payload map[string]any) (bool, bool, string, bool) {
	if payload == nil {
		return false, false, "", true
	}
	kindLower := strings.ToLower(strings.TrimSpace(firstStringField(payload, "kind", "media_type")))
	mediaKindLower := strings.ToLower(strings.TrimSpace(firstStringField(payload, "media_kind")))

	// 1. Location / Geo / GeoLive / Venue detection & normalization
	rawLocMap, hasLocMap := payload["location"].(map[string]any)
	rawGeoMap, hasGeoMap := payload["geo"].(map[string]any)
	_, hasTopLat := parseFiniteFloatFromAny(payload["lat"])
	if !hasTopLat {
		_, hasTopLat = parseFiniteFloatFromAny(payload["latitude"])
	}
	_, hasTopLng := parseFiniteFloatFromAny(payload["long"])
	if !hasTopLng {
		_, hasTopLng = parseFiniteFloatFromAny(payload["lng"])
	}
	if !hasTopLng {
		_, hasTopLng = parseFiniteFloatFromAny(payload["longitude"])
	}
	isLocation := hasLocMap || hasGeoMap ||
		kindLower == "location" || kindLower == "geo" || kindLower == "geo_live" || kindLower == "venue" ||
		mediaKindLower == "geo" || mediaKindLower == "geo_live" || mediaKindLower == "venue" ||
		(hasTopLat && hasTopLng)
	if isLocation {
		if !s.requireFeature(w, r, "allow_location_share") {
			return false, false, "", false
		}
		src := rawGeoMap
		if src == nil {
			src = rawLocMap
		}
		if src == nil {
			src = payload
		}
		lat, okLat := parseFiniteFloatFromAny(src["lat"])
		if !okLat {
			lat, okLat = parseFiniteFloatFromAny(src["latitude"])
		}
		lng, okLng := parseFiniteFloatFromAny(src["long"])
		if !okLng {
			lng, okLng = parseFiniteFloatFromAny(src["lng"])
		}
		if !okLng {
			lng, okLng = parseFiniteFloatFromAny(src["longitude"])
		}
		if !okLat || !okLng || lat < -90 || lat > 90 || lng < -180 || lng > 180 {
			writeErr(w, http.StatusBadRequest, "无效的位置坐标")
			return false, false, "", false
		}
		geoNorm := map[string]any{
			"lat":  lat,
			"long": lng,
		}
		locNorm := map[string]any{
			"lat":  lat,
			"long": lng,
		}
		for _, k := range []string{"accuracy_radius", "period", "heading", "proximity_notification_radius"} {
			if v, ok := src[k]; ok && v != nil {
				geoNorm[k] = v
				locNorm[k] = v
			} else if rawLocMap != nil {
				if v2, ok2 := rawLocMap[k]; ok2 && v2 != nil {
					geoNorm[k] = v2
					locNorm[k] = v2
				}
			}
		}
		rawVenueMap, _ := payload["venue"].(map[string]any)
		venueTitle := firstStringField(src, "title")
		venueAddr := firstStringField(src, "address")
		if rawVenueMap != nil {
			if t := firstStringField(rawVenueMap, "title"); t != "" {
				venueTitle = t
			}
			if a := firstStringField(rawVenueMap, "address"); a != "" {
				venueAddr = a
			}
		}
		periodVal := intFromAny(geoNorm["period"])
		normMediaKind := "geo"
		if rawVenueMap != nil || venueTitle != "" || venueAddr != "" || mediaKindLower == "venue" || kindLower == "venue" {
			normMediaKind = "venue"
			venueNorm := map[string]any{
				"title":      venueTitle,
				"address":    venueAddr,
				"provider":   firstStringField(src, "provider"),
				"venue_id":   firstStringField(src, "venue_id", "venueId"),
				"venue_type": firstStringField(src, "venue_type", "venueType"),
			}
			if rawVenueMap != nil {
				for _, k := range []string{"provider", "venue_id", "venue_type"} {
					if v := firstStringField(rawVenueMap, k); v != "" {
						venueNorm[k] = v
					}
				}
			}
			payload["venue"] = venueNorm
			locNorm["title"] = venueTitle
			locNorm["address"] = venueAddr
		} else if periodVal > 0 || mediaKindLower == "geo_live" || kindLower == "geo_live" {
			normMediaKind = "geo_live"
		}
		payload["kind"] = "location"
		payload["media_kind"] = normMediaKind
		payload["geo"] = geoNorm
		payload["location"] = locNorm
		delete(payload, "link_preview")
		return true, false, "", true
	}

	// 2. Contact card detection & normalization
	rawContactMap, hasContactMap := payload["contact"].(map[string]any)
	isContact := hasContactMap || kindLower == "contact" || mediaKindLower == "contact"
	if isContact {
		if !s.requireFeature(w, r, "allow_contact_share") {
			return false, false, "", false
		}
		src := rawContactMap
		if src == nil {
			src = payload
		}
		fn := firstStringField(src, "first_name", "firstName", "name")
		ln := firstStringField(src, "last_name", "lastName")
		phone := firstStringField(src, "phone_number", "phoneNumber", "phone")
		vcard := firstStringField(src, "vcard")
		if fn == "" && ln == "" && phone == "" {
			writeErr(w, http.StatusBadRequest, "联系人信息无效")
			return false, false, "", false
		}
		contactNorm := map[string]any{
			"first_name":   fn,
			"last_name":    ln,
			"phone_number": phone,
		}
		if vcard != "" {
			contactNorm["vcard"] = vcard
		}
		if uidVal, ok := src["user_id"]; ok && uidVal != nil {
			contactNorm["user_id"] = uidVal
		} else if uidVal2, ok2 := src["userId"]; ok2 && uidVal2 != nil {
			contactNorm["user_id"] = uidVal2
		}
		if uUID := firstStringField(src, "user_uid", "uid"); uUID != "" {
			contactNorm["user_uid"] = uUID
		}
		payload["kind"] = "contact"
		payload["media_kind"] = "contact"
		payload["contact"] = contactNorm
		delete(payload, "link_preview")
		return true, false, "", true
	}

	// 3. Link Preview feature gate & image URL sanitization (only verified server-cached wpt_* webpage_thumb permitted)
	linkPreviewJSON := ""
	hasLinkPreview := false
	if rawLP, exists := payload["link_preview"]; exists && rawLP != nil {
		if !s.checkFeature(r.Context(), claims, "allow_link_preview") {
			delete(payload, "link_preview")
		} else if lpMap, okMap := rawLP.(map[string]any); okMap && len(lpMap) > 0 {
			rawImg := ""
			if imgURL, okStr := lpMap["image_url"].(string); okStr {
				rawImg = strings.TrimSpace(imgURL)
			} else if _, imgExists := lpMap["image_url"]; imgExists {
				delete(lpMap, "image_url")
			}
			rawFID := ""
			if fidStr, okStr := lpMap["image_file_id"].(string); okStr {
				rawFID = strings.TrimSpace(fidStr)
			} else if _, fidExists := lpMap["image_file_id"]; fidExists {
				delete(lpMap, "image_file_id")
			}
			urlFID, isLocalOrOwn := s.extractLocalLinkPreviewMediaFileID(rawImg)
			if !isLocalOrOwn && rawImg != "" {
				delete(lpMap, "image_url")
			}
			if isLocalOrOwn || rawFID != "" {
				if urlFID != "" && rawFID != "" && urlFID != rawFID {
					writeErr(w, http.StatusForbidden, "无权引用该链接预览缩略图")
					return false, false, "", false
				}
				candFID := urlFID
				if candFID == "" {
					candFID = rawFID
				}
				if !strings.HasPrefix(candFID, "wpt_") || s.store == nil {
					writeErr(w, http.StatusForbidden, "无权引用该链接预览缩略图")
					return false, false, "", false
				}
				mf, mErr := s.store.GetMediaFile(r.Context(), candFID)
				if mErr != nil || mf == nil || !strings.EqualFold(mf.Kind, "webpage_thumb") || !strings.HasPrefix(mf.FileID, "wpt_") {
					writeErr(w, http.StatusForbidden, "无权引用该链接预览缩略图")
					return false, false, "", false
				}
				lpMap["image_url"] = "/api/v1/media/" + mf.FileID
				lpMap["image_file_id"] = mf.FileID
				lpMap["image_width"] = mf.Width
				lpMap["image_height"] = mf.Height
				lpMap["image_size"] = int(mf.SizeBytes)
			}
			if lpBytes, err := json.Marshal(lpMap); err == nil {
				linkPreviewJSON = string(lpBytes)
				hasLinkPreview = true
			}
		} else {
			delete(payload, "link_preview")
		}
	}
	return false, hasLinkPreview, linkPreviewJSON, true
}

func (s *Server) extractLocalLinkPreviewMediaFileID(rawURL string) (string, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", false
	}
	if strings.HasPrefix(trimmed, "/api/v1/media/") {
		fid, _ := extractSignedPathMediaFileID(trimmed)
		return fid, true
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || u.Host == "" {
		return "", false
	}
	if !strings.HasPrefix(u.Path, "/api/v1/media/") {
		return "", false
	}
	ownBases := []string{s.mediaBaseURL(), s.cfg.PublicAPIURL, s.cfg.MediaCDNBaseURL}
	for _, base := range ownBases {
		base = strings.TrimSpace(base)
		if base == "" {
			continue
		}
		bu, bErr := url.Parse(base)
		if bErr == nil && bu != nil && bu.Host != "" && strings.EqualFold(u.Host, bu.Host) {
			fid, _ := extractSignedPathMediaFileID(trimmed)
			return fid, true
		}
	}
	return "", false
}

// isActiveTTLMediaFile checks whether fileID is actively bound to an unburned view-once message.
// Fails closed on unexpected store errors so active view-once media can never be cloned or reused.
func (s *Server) isActiveTTLMediaFile(ctx context.Context, fileID string) bool {
	fid := strings.TrimSpace(fileID)
	if fid == "" || s == nil || s.store == nil {
		return false
	}
	val, err := s.store.GetSystemKV(ctx, "ttl_media_file:"+fid)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false
		}
		return true
	}
	return strings.TrimSpace(val) != ""
}

// markTTLMediaPayloadFiles records ttl_media_file:<fileID> = <ownerUID> for live REST view-once media
// so active unburned view-once files cannot be forwarded, cloned, or deduped across REST or MTProto.
func (s *Server) markTTLMediaPayloadFiles(ctx context.Context, ownerUID string, payload map[string]any) {
	s.markTTLMediaPayloadFilesWithValue(ctx, ownerUID, payload)
}

// markTTLMediaPayloadFilesForScheduled binds ttl_media_file:<fileID> = "sched:<smID>:<ownerUID>"
// for pending scheduled view-once messages so the file is locked while pending yet uniquely authorized for its own dispatch.
func (s *Server) markTTLMediaPayloadFilesForScheduled(ctx context.Context, smID, ownerUID string, payload map[string]any) {
	smID = strings.TrimSpace(smID)
	ownerUID = strings.TrimSpace(ownerUID)
	if smID == "" || ownerUID == "" {
		return
	}
	s.markTTLMediaPayloadFilesWithValue(ctx, "sched:"+smID+":"+ownerUID, payload)
}

func (s *Server) markTTLMediaPayloadFilesWithValue(ctx context.Context, kvVal string, payload map[string]any) {
	kvVal = strings.TrimSpace(kvVal)
	if s == nil || s.store == nil || payload == nil || kvVal == "" {
		return
	}
	if intFromAny(payload["ttl_seconds"]) <= 0 && intFromAny(payload["media_ttl"]) <= 0 {
		return
	}
	mark := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" {
			_ = s.store.SetSystemKV(ctx, "ttl_media_file:"+id, kvVal)
		}
	}
	markMap := func(m map[string]any) {
		if m == nil {
			return
		}
		for _, k := range []string{"file_id", "media_file_id", "thumb_file_id", "video_file_id"} {
			if id, _ := m[k].(string); strings.TrimSpace(id) != "" {
				mark(id)
			}
		}
		for _, k := range []string{"url", "media_url", "thumb_url", "preview_url", "display_url", "poster_url"} {
			if u, _ := m[k].(string); strings.TrimSpace(u) != "" {
				uTrim := strings.TrimSpace(u)
				if id, _ := extractSignedPathMediaFileID(uTrim); id != "" {
					mark(id)
				} else if mf := s.resolveStoryMediaFile(ctx, "", uTrim); mf != nil {
					mark(mf.FileID)
				} else if !strings.Contains(uTrim, "/") && !strings.ContainsAny(uTrim, " \t\r\n") {
					if mf, err := s.store.GetMediaFile(ctx, uTrim); err == nil && mf != nil {
						mark(mf.FileID)
					}
				}
			}
		}
	}
	markMap(payload)
	for _, arrKey := range []string{"items", "media", "attachments"} {
		switch typed := payload[arrKey].(type) {
		case []any:
			for _, elem := range typed {
				if em, ok := elem.(map[string]any); ok {
					markMap(em)
				}
			}
		case map[string]any:
			markMap(typed)
		}
	}
}

type restEditMediaPatch struct {
	FileID       string
	URL          string
	MimeType     string
	FileName     string
	SizeBytes    int64
	Width        int
	Height       int
	MsgType      int
	Kind         string
	IsGIF        bool
	IsAnimated   bool
	NoSound      bool
	ThumbURL     string
	PreviewURL   string
	DisplayURL   string
	PosterURL    string
	ThumbDataURI string
	HasSpoiler   *bool
	Spoiler      *bool
}

func isAllowedEditReplacementMsgType(t int) bool {
	switch t {
	case models.MsgTypeImage, models.MsgTypeFile, models.MsgTypeVoice, models.MsgTypeVideoNote, models.MsgTypeSticker:
		return true
	default:
		return false
	}
}

func (s *Server) validateAndApplyReplacementMedia(
	w http.ResponseWriter,
	r *http.Request,
	claims *Claims,
	payload map[string]any,
	patch restEditMediaPatch,
) (newMsgType int, isGIF bool, ok bool) {
	if strings.TrimSpace(patch.FileID) == "" && strings.TrimSpace(patch.URL) == "" {
		return 0, false, true
	}
	mimeLower := strings.ToLower(strings.TrimSpace(patch.MimeType))
	kindLower := strings.ToLower(strings.TrimSpace(patch.Kind))
	isGIF = patch.IsGIF || patch.IsAnimated || kindLower == "gif" || mimeLower == "image/gif"

	newMsgType = patch.MsgType
	if newMsgType == 0 {
		switch {
		case isGIF:
			newMsgType = models.MsgTypeVideoNote
		case kindLower == "sticker":
			newMsgType = models.MsgTypeSticker
		case kindLower == "voice":
			newMsgType = models.MsgTypeVoice
		case kindLower == "image" || kindLower == "photo" || strings.HasPrefix(mimeLower, "image/"):
			newMsgType = models.MsgTypeImage
		case kindLower == "video" || kindLower == "video_note" || strings.HasPrefix(mimeLower, "video/"):
			newMsgType = models.MsgTypeVideoNote
		default:
			newMsgType = models.MsgTypeFile
		}
	}
	if !isAllowedEditReplacementMsgType(newMsgType) {
		writeErr(w, http.StatusBadRequest, "不支持的替换媒体类型")
		return 0, false, false
	}

	mediaPatch := map[string]any{
		"type": newMsgType,
	}
	if fid := strings.TrimSpace(patch.FileID); fid != "" {
		mediaPatch["file_id"] = fid
	}
	if u := strings.TrimSpace(patch.URL); u != "" {
		mediaPatch["url"] = u
	}
	if patch.ThumbURL != "" {
		mediaPatch["thumb_url"] = patch.ThumbURL
	}
	if patch.PreviewURL != "" {
		mediaPatch["preview_url"] = patch.PreviewURL
	}
	if patch.DisplayURL != "" {
		mediaPatch["display_url"] = patch.DisplayURL
	}
	if patch.PosterURL != "" {
		mediaPatch["poster_url"] = patch.PosterURL
	}
	if patch.MimeType != "" {
		mediaPatch["mime_type"] = patch.MimeType
	}
	if patch.FileName != "" {
		mediaPatch["file_name"] = patch.FileName
	}
	if patch.Kind != "" {
		mediaPatch["kind"] = patch.Kind
	}

	if code, errMsg := s.authorizePayloadMediaRefs(r.Context(), claims, mediaPatch); code != 0 {
		writeErr(w, code, errMsg)
		return 0, false, false
	}

	targetFileID := strings.TrimSpace(patch.FileID)
	if targetFileID == "" && strings.TrimSpace(patch.URL) != "" {
		targetFileID = extractMediaFileIDFromURLAPI(strings.TrimSpace(patch.URL))
	}
	var attachedMF *models.MediaFile
	if targetFileID != "" {
		if burned, bErr := s.store.IsTTLMediaBurned(r.Context(), targetFileID); bErr != nil || burned {
			if bErr != nil {
				writeErr(w, http.StatusInternalServerError, "媒体状态校验失败")
				return 0, false, false
			}
			writeErr(w, http.StatusGone, "该阅后即焚媒体已销毁，无法使用")
			return 0, false, false
		}
		if s.isActiveTTLMediaFile(r.Context(), targetFileID) {
			writeErr(w, http.StatusForbidden, "阅后即焚媒体禁止转发或重复引用")
			return 0, false, false
		}
		if mf, mErr := s.store.GetMediaFile(r.Context(), targetFileID); mErr == nil && mf != nil {
			attachedMF = mf
			if strings.EqualFold(mf.Kind, "gif") {
				isGIF = true
			}
		}
	}
	if code, errMsg := s.validatePayloadMediaKindCompatibility(r.Context(), newMsgType, isGIF, mediaPatch, attachedMF); code != 0 {
		writeErr(w, code, errMsg)
		return 0, false, false
	}

	// Enforce per-type feature flags
	if isGIF {
		if !s.requireFeature(w, r, "allow_stickers_and_gif") {
			return 0, false, false
		}
	} else {
		switch newMsgType {
		case models.MsgTypeImage:
			if !s.requireFeature(w, r, "allow_send_image") {
				return 0, false, false
			}
		case models.MsgTypeVideoNote:
			if !s.requireFeature(w, r, "allow_send_video") {
				return 0, false, false
			}
			if kindLower == "video_note" || (attachedMF != nil && strings.EqualFold(attachedMF.Kind, "video_note")) {
				if !s.requireFeature(w, r, "allow_video_notes") {
					return 0, false, false
				}
			}
		case models.MsgTypeVoice:
			if !s.requireFeature(w, r, "allow_send_voice") {
				return 0, false, false
			}
		case models.MsgTypeSticker:
			if !s.requireFeature(w, r, "allow_stickers_and_gif") {
				return 0, false, false
			}
		case models.MsgTypeFile:
			if !s.requireFeature(w, r, "allow_send_file") {
				return 0, false, false
			}
		}
	}

	// Clear stale media derivative and structured keys before writing authoritative replacement metadata
	for _, staleKey := range []string{
		"thumb_url", "thumb_path", "preview_url", "display_url", "poster_url", "thumb_data_uri",
		"media_url", "media_file_id", "thumb_file_id", "video_file_id",
		"width", "height", "duration_ms", "waveform", "is_round", "round_message", "transcription", "items",
		"link_preview", "media_kind", "geo", "location", "venue", "contact",
		"builtin_gif_id", "gif_id", "sticker_id", "db_sticker_doc_id", "is_tgs", "pack_id", "emoji",
		"ttl_seconds", "media_ttl", "is_gif", "is_animated", "no_sound",
		"has_spoiler", "spoiler",
	} {
		delete(payload, staleKey)
	}
	payload["no_webpage"] = true

	// Apply replacement media fields while preserving immutable message metadata
	payload["type"] = newMsgType
	if targetFileID != "" {
		payload["file_id"] = targetFileID
	} else {
		delete(payload, "file_id")
	}
	if attachedMF != nil {
		s.populateMediaURLs(attachedMF)
		if strings.TrimSpace(patch.URL) != "" {
			payload["url"] = strings.TrimSpace(patch.URL)
		} else if attachedMF.URL != "" {
			payload["url"] = attachedMF.URL
		}
		if patch.MimeType != "" {
			payload["mime_type"] = patch.MimeType
		} else if attachedMF.MimeType != "" {
			payload["mime_type"] = attachedMF.MimeType
		}
		if patch.FileName != "" {
			payload["file_name"] = patch.FileName
		} else if attachedMF.FileName != "" {
			payload["file_name"] = attachedMF.FileName
		}
		if patch.SizeBytes > 0 {
			payload["size_bytes"] = patch.SizeBytes
		} else if attachedMF.SizeBytes > 0 {
			payload["size_bytes"] = attachedMF.SizeBytes
		}
		if patch.Width > 0 {
			payload["width"] = patch.Width
		} else if attachedMF.Width > 0 {
			payload["width"] = attachedMF.Width
		}
		if patch.Height > 0 {
			payload["height"] = patch.Height
		} else if attachedMF.Height > 0 {
			payload["height"] = attachedMF.Height
		}
		if patch.ThumbURL != "" {
			payload["thumb_url"] = patch.ThumbURL
		} else if attachedMF.PreviewURL != "" {
			payload["thumb_url"] = attachedMF.PreviewURL
		}
		if patch.PreviewURL != "" {
			payload["preview_url"] = patch.PreviewURL
		} else if attachedMF.PreviewURL != "" {
			payload["preview_url"] = attachedMF.PreviewURL
		}
		if patch.DisplayURL != "" {
			payload["display_url"] = patch.DisplayURL
		} else if attachedMF.DisplayURL != "" {
			payload["display_url"] = attachedMF.DisplayURL
		}
		if patch.PosterURL != "" {
			payload["poster_url"] = patch.PosterURL
		} else if attachedMF.PosterURL != "" {
			payload["poster_url"] = attachedMF.PosterURL
		}
		if patch.ThumbDataURI != "" {
			payload["thumb_data_uri"] = patch.ThumbDataURI
		} else if attachedMF.ThumbDataURI != "" {
			payload["thumb_data_uri"] = attachedMF.ThumbDataURI
		}
	} else {
		if strings.TrimSpace(patch.URL) != "" {
			payload["url"] = strings.TrimSpace(patch.URL)
		}
		if patch.MimeType != "" {
			payload["mime_type"] = patch.MimeType
		}
		if patch.FileName != "" {
			payload["file_name"] = patch.FileName
		}
		if patch.SizeBytes > 0 {
			payload["size_bytes"] = patch.SizeBytes
		}
		if patch.Width > 0 {
			payload["width"] = patch.Width
		}
		if patch.Height > 0 {
			payload["height"] = patch.Height
		}
		if patch.ThumbURL != "" {
			payload["thumb_url"] = patch.ThumbURL
		}
		if patch.PreviewURL != "" {
			payload["preview_url"] = patch.PreviewURL
		}
		if patch.DisplayURL != "" {
			payload["display_url"] = patch.DisplayURL
		}
		if patch.PosterURL != "" {
			payload["poster_url"] = patch.PosterURL
		}
		if patch.ThumbDataURI != "" {
			payload["thumb_data_uri"] = patch.ThumbDataURI
		}
	}
	if isGIF {
		payload["kind"] = "gif"
		payload["is_gif"] = true
		payload["is_animated"] = true
		payload["no_sound"] = true
	} else {
		if patch.Kind != "" {
			payload["kind"] = patch.Kind
		} else {
			delete(payload, "kind")
		}
		delete(payload, "is_gif")
		delete(payload, "is_animated")
		if patch.NoSound {
			payload["no_sound"] = true
		} else {
			delete(payload, "no_sound")
		}
	}
	if patch.HasSpoiler != nil {
		payload["has_spoiler"] = *patch.HasSpoiler
		payload["spoiler"] = *patch.HasSpoiler
	} else if patch.Spoiler != nil {
		payload["has_spoiler"] = *patch.Spoiler
		payload["spoiler"] = *patch.Spoiler
	}
	return newMsgType, isGIF, true
}

func (s *Server) lookupScheduledForEdit(ctx context.Context, scheduledID, messageID string) (*models.ScheduledMessage, error) {
	cands := make([]string, 0, 12)
	addCand := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		for _, c := range cands {
			if c == id {
				return
			}
		}
		cands = append(cands, id)
	}
	addVariants := func(raw string) {
		v := strings.TrimSpace(raw)
		if v == "" {
			return
		}
		addCand(v)
		if strings.HasPrefix(v, "sched_") {
			addCand(strings.TrimPrefix(v, "sched_"))
		}
		if strings.HasPrefix(v, "sch_") {
			addCand(strings.TrimPrefix(v, "sch_"))
		}
		bare := v
		for {
			if strings.HasPrefix(bare, "sched_") {
				bare = strings.TrimPrefix(bare, "sched_")
			} else if strings.HasPrefix(bare, "sch_") {
				bare = strings.TrimPrefix(bare, "sch_")
			} else {
				break
			}
		}
		if bare != "" {
			addCand("sch_" + bare)
			addCand("sched_" + bare)
			addCand(bare)
		}
	}
	addVariants(scheduledID)
	addVariants(messageID)
	for _, cid := range cands {
		if sm, err := s.store.GetScheduledMessage(ctx, cid); err == nil && sm != nil {
			return sm, nil
		}
	}
	return nil, store.ErrNotFound
}

func (s *Server) handleEditMessage(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_message_edit") {
		return
	}
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		MessageID    string `json:"message_id"`
		ScheduledID  string `json:"scheduled_id"`
		ChannelID    string `json:"channel_id"`
		ChannelType  uint8  `json:"channel_type"`
		NewText      string `json:"new_text"`
		Entities     []any  `json:"entities"`
		SendAt       string `json:"send_at"`
		FileID       string `json:"file_id"`
		URL          string `json:"url"`
		MimeType     string `json:"mime_type"`
		FileName     string `json:"file_name"`
		SizeBytes    int64  `json:"size_bytes"`
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		MsgType      int    `json:"msg_type"`
		Kind         string `json:"kind"`
		IsGIF        bool   `json:"is_gif"`
		IsAnimated   bool   `json:"is_animated"`
		NoSound      bool   `json:"no_sound"`
		ThumbURL     string `json:"thumb_url"`
		PreviewURL   string `json:"preview_url"`
		DisplayURL   string `json:"display_url"`
		PosterURL    string `json:"poster_url"`
		ThumbDataURI string `json:"thumb_data_uri"`
		HasSpoiler   *bool  `json:"has_spoiler"`
		Spoiler      *bool  `json:"spoiler"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	mediaPatch := restEditMediaPatch{
		FileID:       req.FileID,
		URL:          req.URL,
		MimeType:     req.MimeType,
		FileName:     req.FileName,
		SizeBytes:    req.SizeBytes,
		Width:        req.Width,
		Height:       req.Height,
		MsgType:      req.MsgType,
		Kind:         req.Kind,
		IsGIF:        req.IsGIF,
		IsAnimated:   req.IsAnimated,
		NoSound:      req.NoSound,
		ThumbURL:     req.ThumbURL,
		PreviewURL:   req.PreviewURL,
		DisplayURL:   req.DisplayURL,
		PosterURL:    req.PosterURL,
		ThumbDataURI: req.ThumbDataURI,
		HasSpoiler:   req.HasSpoiler,
		Spoiler:      req.Spoiler,
	}
	hasReplacementMedia := strings.TrimSpace(req.FileID) != "" || strings.TrimSpace(req.URL) != ""

	// Branch A (P0-WEB-5): Pending Scheduled Message Edit
	if strings.TrimSpace(req.ScheduledID) != "" ||
		strings.HasPrefix(strings.TrimSpace(req.MessageID), "sched_") ||
		strings.HasPrefix(strings.TrimSpace(req.MessageID), "sch_") {
		if !s.requireFeature(w, r, "allow_scheduled_messages") {
			return
		}
		sm, err := s.lookupScheduledForEdit(r.Context(), req.ScheduledID, req.MessageID)
		if err != nil || sm == nil {
			writeErr(w, http.StatusNotFound, "定时消息不存在")
			return
		}
		if sm.OwnerUID != claims.UID && !models.IsAdminRole(claims.Role) {
			writeErr(w, http.StatusForbidden, "仅可编辑自己的定时消息")
			return
		}
		if sm.Status != "pending" {
			writeErr(w, http.StatusBadRequest, "该定时消息已发送或已取消，无法编辑")
			return
		}
		var newSendAt *time.Time
		if strings.TrimSpace(req.SendAt) != "" {
			ts, pErr := time.Parse(time.RFC3339, strings.TrimSpace(req.SendAt))
			if pErr != nil {
				writeErr(w, http.StatusBadRequest, "invalid send_at RFC3339 timestamp")
				return
			}
			newSendAt = &ts
		}
		var payload map[string]any
		_ = json.Unmarshal([]byte(sm.PayloadJSON), &payload)
		if payload == nil {
			payload = map[string]any{"type": models.MsgTypeText}
		}
		effMsgType := intFromAny(payload["type"])
		if effMsgType == 0 {
			effMsgType = models.MsgTypeText
		}
		isGIF := false
		if hasReplacementMedia {
			var ok bool
			effMsgType, isGIF, ok = s.validateAndApplyReplacementMedia(w, r, claims, payload, mediaPatch)
			if !ok {
				return
			}
		} else if code, errMsg := s.authorizePayloadMediaRefsForScheduled(r.Context(), claims, payload, sm.ID); code != 0 {
			writeErr(w, code, errMsg)
			return
		}
		hasMedia := hasReplacementMedia || (effMsgType != 0 && effMsgType != models.MsgTypeText)
		if code, detail := ValidateMessageLength(req.NewText, hasMedia); code != "" {
			writeValidationErr(w, code, detail)
			return
		}
		if len(req.Entities) > 0 {
			if code, detail := ValidateEntityList(req.Entities, req.NewText); code != "" {
				writeValidationErr(w, code, detail)
				return
			}
		}
		if sm.ChannelType == models.ChannelTypeGroup {
			if g, gErr := s.store.GetGroup(r.Context(), sm.ChannelID); gErr == nil && g != nil {
				if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, g, effMsgType, isGIF, false); code != 0 {
					writeErr(w, code, errMsg)
					return
				}
			}
		}
		payload["text"] = req.NewText
		if len(req.Entities) > 0 {
			payload["entities"] = req.Entities
		} else {
			delete(payload, "entities")
		}
		newPayloadBytes, _ := json.Marshal(payload)
		updated, uErr := s.store.UpdateScheduledMessage(r.Context(), sm.ID, sm.OwnerUID, string(newPayloadBytes), newSendAt)
		if uErr != nil {
			writeErr(w, http.StatusInternalServerError, uErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":       "edited",
			"scheduled":    updated,
			"scheduled_id": updated.ID,
			"message_id":   req.MessageID,
		})
		return
	}

	// Branch B: Regular Sent Message Edit (text/entities + optional replacement media)
	orig, err := s.store.GetAuditMessage(r.Context(), req.MessageID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "message not found")
		return
	}
	if orig.IsRecalled {
		writeErr(w, http.StatusForbidden, "已撤回的消息无法编辑")
		return
	}
	if orig.MsgType == models.MsgTypeService || models.IsScreenshotTakenServiceMessage(orig) {
		writeErr(w, http.StatusForbidden, "系统提醒消息禁止编辑")
		return
	}
	if orig.FromUID != claims.UID && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "仅可编辑自己的消息")
		return
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(orig.PayloadJSON), &payload)
	if payload == nil {
		payload = map[string]any{"type": models.MsgTypeText}
	}

	effMsgType := orig.MsgType
	if emt := intFromAny(payload["edited_msg_type"]); emt > 0 {
		effMsgType = emt
	}
	isGIF := false
	if hasReplacementMedia {
		var ok bool
		effMsgType, isGIF, ok = s.validateAndApplyReplacementMedia(w, r, claims, payload, mediaPatch)
		if !ok {
			return
		}
		delete(payload, "link_preview")
		payload["no_webpage"] = true
		if effMsgType != orig.MsgType {
			payload["edited_msg_type"] = effMsgType
		} else {
			delete(payload, "edited_msg_type")
		}
	}

	hasMedia := hasReplacementMedia || (effMsgType != 0 && effMsgType != models.MsgTypeText)
	if code, detail := ValidateMessageLength(req.NewText, hasMedia); code != "" {
		writeValidationErr(w, code, detail)
		return
	}
	if len(req.Entities) > 0 {
		if code, detail := ValidateEntityList(req.Entities, req.NewText); code != "" {
			writeValidationErr(w, code, detail)
			return
		}
	}
	if orig.ChannelType == models.ChannelTypeGroup {
		if g, gErr := s.store.GetGroup(r.Context(), orig.ChannelID); gErr == nil && g != nil {
			if code, errMsg := s.checkGroupSendRestrictions(r.Context(), claims, g, effMsgType, isGIF, false); code != 0 {
				writeErr(w, code, errMsg)
				return
			}
		}
	}

	nowISO := time.Now().UTC().Format(time.RFC3339)
	var hist []map[string]any
	_ = json.Unmarshal([]byte(orig.EditHistoryJSON), &hist)
	hist = append(hist, map[string]any{
		"old_text":  payload["text"],
		"edited_at": nowISO,
	})
	if len(hist) > MaxEditHistoryEntries {
		hist = hist[len(hist)-MaxEditHistoryEntries:]
	}
	payload["text"] = req.NewText
	payload["edited_at"] = nowISO
	if len(req.Entities) > 0 {
		payload["entities"] = req.Entities
	} else {
		delete(payload, "entities")
	}

	newPayloadBytes, _ := json.Marshal(payload)
	histBytes, _ := json.Marshal(hist)
	if err := s.store.MarkMessageEdited(r.Context(), req.MessageID, string(newPayloadBytes), string(histBytes)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cmdMap := map[string]any{
		"type":              models.MsgTypeEdit,
		"target_msg_id":     req.MessageID,
		"target_message_id": req.MessageID,
		"tg_msg_id":         orig.TGMsgID,
		"new_text":          req.NewText,
		"edited_at":         nowISO,
		"operator_uid":      claims.UID,
	}
	if len(req.Entities) > 0 {
		cmdMap["entities"] = req.Entities
	} else {
		cmdMap["entities"] = []any{}
	}
	if hasReplacementMedia {
		cmdMap["media_replaced"] = true
		cmdMap["edited_msg_type"] = effMsgType
		for _, k := range []string{
			"file_id", "url", "mime_type", "file_name", "size_bytes", "width", "height",
			"thumb_url", "preview_url", "display_url", "poster_url", "thumb_data_uri",
			"kind", "is_gif", "is_animated", "no_sound", "has_spoiler", "spoiler",
		} {
			if v, ok := payload[k]; ok {
				cmdMap[k] = v
			}
		}
	}
	cmdPayload, _ := json.Marshal(cmdMap)
	if s.messenger != nil {
		if orig.ChannelType == models.ChannelTypeGroup {
			_ = s.messenger.SendMessage(r.Context(), claims.UID, orig.ChannelID, models.ChannelTypeGroup, cmdPayload)
		} else if peer := personChannelPeerUID(orig.ChannelID, claims.UID); peer != "" {
			_ = s.messenger.SendMessage(r.Context(), claims.UID, peer, models.ChannelTypePerson, cmdPayload)
		} else if a, b, ok := parsePersonChannelParticipants(orig.ChannelID); ok {
			_ = s.messenger.SendMessage(r.Context(), a, b, models.ChannelTypePerson, cmdPayload)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "edited", "message_id": req.MessageID, "tg_msg_id": orig.TGMsgID})
}

func (s *Server) handleRecallMessage(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		MessageID   string `json:"message_id"`
		ChannelID   string `json:"channel_id"`
		ChannelType uint8  `json:"channel_type"`
		Revoke      *bool  `json:"revoke"` // optional; nil defaults to true (global recall)
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	orig, err := s.store.GetAuditMessage(r.Context(), req.MessageID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "message not found")
		return
	}
	// Verify channel match when ChannelID is supplied to prevent cross-channel recall spoofing.
	if strings.TrimSpace(req.ChannelID) != "" {
		reqChType := req.ChannelType
		if reqChType == 0 {
			reqChType = orig.ChannelType
		}
		expectedKey := auditChannelKey(claims.UID, strings.TrimSpace(req.ChannelID), reqChType)
		if orig.ChannelID != expectedKey && orig.ChannelID != strings.TrimSpace(req.ChannelID) {
			writeErr(w, http.StatusForbidden, "消息不属于指定会话")
			return
		}
	}
	settings, _ := s.store.GetSettings(r.Context())
	mode := models.EffectiveAntiRecallMode(settings)
	isSysAdmin := models.IsAdminRole(claims.Role)
	isGroupMember := true
	canGroupAdminDelete := false
	if orig.ChannelType == models.ChannelTypeGroup {
		isGroupMember = isSysAdmin || s.store.IsGroupMember(r.Context(), orig.ChannelID, claims.UID)
		if isGroupMember {
			if grp, gErr := s.store.GetGroup(r.Context(), orig.ChannelID); gErr == nil && grp != nil && grp.OwnerUID == claims.UID {
				canGroupAdminDelete = true
			} else if info, mErr := s.store.GetGroupMemberInfo(r.Context(), orig.ChannelID, claims.UID); mErr == nil && info != nil {
				if info.Role == "owner" {
					canGroupAdminDelete = true
				} else if info.Role == "admin" {
					// Honor granular delete_messages right (preserve default true for legacy empty AdminRights maps).
					if len(info.AdminRights) == 0 || info.AdminRights["delete_messages"] {
						canGroupAdminDelete = true
					}
				}
			}
		}
	}
	wantRevoke := req.Revoke == nil || *req.Revoke

	// R17-D3: Non-admins cannot delete or recall screenshot_taken service alerts (anti-tampering).
	if !isSysAdmin && models.IsScreenshotTakenServiceMessage(orig) {
		writeErr(w, http.StatusForbidden, "截屏提醒消息禁止普通用户删除或撤回")
		return
	}

	// Local-only delete (!revoke): permitted for BOTH private and group participants without affecting other members.
	if !wantRevoke {
		if orig.ChannelType == models.ChannelTypeGroup {
			if !isGroupMember {
				writeErr(w, http.StatusForbidden, "无权删除此消息")
				return
			}
		} else {
			if !isPersonChannelParticipant(orig.ChannelID, claims.UID) && !isSysAdmin {
				writeErr(w, http.StatusForbidden, "无权删除此消息")
				return
			}
		}
		if err := s.store.HideMessageForUser(r.Context(), claims.UID, orig.ChannelID, orig.MessageID); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		evChannelID := orig.ChannelID
		if orig.ChannelType == models.ChannelTypePerson {
			if peerCh := personChannelPeerUID(orig.ChannelID, claims.UID); peerCh != "" {
				evChannelID = peerCh
			} else if strings.TrimSpace(req.ChannelID) != "" {
				evChannelID = strings.TrimSpace(req.ChannelID)
			}
		}
		if s.hub != nil {
			delMap := map[string]any{
				"message_ids": []string{req.MessageID},
				"tg_msg_id":   orig.TGMsgID,
				"local_only":  true,
			}
			if orig.TGMsgID > 0 {
				delMap["tg_msg_ids"] = []int{orig.TGMsgID}
			}
			payload, _ := json.Marshal(delMap)
			s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
				Type:        "message.deleted",
				ChannelID:   evChannelID,
				ChannelType: orig.ChannelType,
				FromUID:     claims.UID,
				Payload:     payload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":             "deleted_local",
			"message_id":         req.MessageID,
			"tg_msg_id":          orig.TGMsgID,
			"anti_recall_mode":   mode,
			"anti_recall_policy": settings.AntiRecallPolicy,
		})
		return
	}

	if !s.requireFeature(w, r, "allow_message_recall") {
		return
	}
	// P1-SEC-5: Kicked/former group members cannot recall historical group messages (unless system admin).
	if orig.ChannelType == models.ChannelTypeGroup && !isGroupMember {
		writeErr(w, http.StatusForbidden, "您已不在该群组中，无权撤回群消息")
		return
	}
	// Round 10 Problem 7: in hide_member_revoke mode, strictly block non-admin revoke=true and group deletes.
	if mode == models.AntiRecallModeHideMemberRevoke && !isSysAdmin && !canGroupAdminDelete {
		writeErr(w, http.StatusForbidden, "当前防撤回策略禁止普通成员撤回或双向删除消息")
		return
	}
	canRecall := orig.FromUID == claims.UID || isSysAdmin || canGroupAdminDelete
	if !canRecall {
		writeErr(w, http.StatusForbidden, "无权撤回此消息")
		return
	}
	// Permanent server-side audit retention: NEVER delete original payload!
	if err := s.store.MarkMessageRecalled(r.Context(), req.MessageID, claims.UID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if mode == models.AntiRecallModeKeepWithNotice && settings.AntiRecallPolicy != models.PolicyDisabled {
		cmdPayload, _ := json.Marshal(map[string]any{
			"type":               models.MsgTypeRecall,
			"target_msg_id":      req.MessageID,
			"target_message_id":  req.MessageID,
			"tg_msg_id":          orig.TGMsgID,
			"operator_uid":       claims.UID,
			"recalled_at":        time.Now().UTC().Format(time.RFC3339),
			"anti_recall_mode":   mode,
			"anti_recall_policy": settings.AntiRecallPolicy,
		})
		if s.messenger != nil {
			if orig.ChannelType == models.ChannelTypeGroup {
				_ = s.messenger.SendMessage(r.Context(), claims.UID, orig.ChannelID, models.ChannelTypeGroup, cmdPayload)
			} else if peer := personChannelPeerUID(orig.ChannelID, claims.UID); peer != "" {
				_ = s.messenger.SendMessage(r.Context(), claims.UID, peer, models.ChannelTypePerson, cmdPayload)
			} else if a, b, ok := parsePersonChannelParticipants(orig.ChannelID); ok {
				_ = s.messenger.SendMessage(r.Context(), a, b, models.ChannelTypePerson, cmdPayload)
			}
		}
	} else if s.hub != nil {
		delMap := map[string]any{
			"message_ids":      []string{req.MessageID},
			"tg_msg_id":        orig.TGMsgID,
			"operator_uid":     claims.UID,
			"anti_recall_mode": mode,
		}
		if orig.TGMsgID > 0 {
			delMap["tg_msg_ids"] = []int{orig.TGMsgID}
		}
		delPayload, _ := json.Marshal(delMap)
		if orig.ChannelType == models.ChannelTypeGroup {
			s.hub.PushToGroupOnline(orig.ChannelID, "", wshub.Event{
				Type:        "message.deleted",
				ChannelID:   orig.ChannelID,
				ChannelType: models.ChannelTypeGroup,
				FromUID:     claims.UID,
				Payload:     delPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		} else {
			a, b, ok := parsePersonChannelParticipants(orig.ChannelID)
			var targets []string
			if ok {
				targets = append(targets, a)
				if b != a {
					targets = append(targets, b)
				}
			} else {
				targets = append(targets, claims.UID)
			}
			s.hub.PushToUIDs(targets, wshub.Event{
				Type:        "message.deleted",
				ChannelID:   orig.ChannelID,
				ChannelType: models.ChannelTypePerson,
				FromUID:     claims.UID,
				Payload:     delPayload,
				Timestamp:   time.Now().UnixMilli(),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "recalled",
		"message_id":         req.MessageID,
		"tg_msg_id":          orig.TGMsgID,
		"anti_recall_mode":   mode,
		"anti_recall_policy": settings.AntiRecallPolicy,
	})
}

func (s *Server) handleReadReceipt(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	allowReceipts := s.checkFeature(r.Context(), claims, "allow_read_receipts")
	var req struct {
		ChannelID         string   `json:"channel_id"`
		ChannelType       uint8    `json:"channel_type"`
		LastMsgID         string   `json:"last_msg_id"`
		LastReadMessageID string   `json:"last_read_message_id"`
		MessageID         string   `json:"message_id"`
		MessageIDs        []string `json:"message_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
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
	if req.ChannelType == models.ChannelTypeGroup {
		if !models.IsAdminRole(claims.Role) {
			if !s.store.IsGroupMember(r.Context(), req.ChannelID, claims.UID) || s.store.IsGroupBanned(r.Context(), req.ChannelID, claims.UID) {
				writeErr(w, http.StatusForbidden, "仅非封禁群成员可标记该群已读")
				return
			}
		}
	} else if req.ChannelID != claims.UID && !models.IsAdminRole(claims.Role) {
		if s.store.IsBlocked(r.Context(), req.ChannelID, claims.UID) {
			writeErr(w, http.StatusForbidden, "对方已屏蔽您的已读回执")
			return
		}
		if !models.IsSystemUser(req.ChannelID, "") && !s.canInteractWithUser(r.Context(), claims, req.ChannelID) {
			writeErr(w, http.StatusForbidden, "无权访问该私聊已读状态")
			return
		}
	}
	lastMsgID := strings.TrimSpace(req.LastMsgID)
	if lastMsgID == "" {
		lastMsgID = strings.TrimSpace(req.LastReadMessageID)
	}
	if lastMsgID == "" {
		lastMsgID = strings.TrimSpace(req.MessageID)
	}
	if lastMsgID == "" && len(req.MessageIDs) > 0 {
		for i := len(req.MessageIDs) - 1; i >= 0; i-- {
			if mid := strings.TrimSpace(req.MessageIDs[i]); mid != "" {
				lastMsgID = mid
				break
			}
		}
	}

	auditKey := auditChannelKey(claims.UID, req.ChannelID, req.ChannelType)
	msgTS := time.Now().UTC()
	msgSenderUID := ""
	tgMsgID := 0
	if lastMsgID != "" {
		var resolvedMsg *models.AuditMessage
		if msg, err := s.store.GetAuditMessage(r.Context(), lastMsgID); err == nil && msg != nil {
			resolvedMsg = msg
		} else if msg2, err2 := s.store.GetMessageByID(r.Context(), lastMsgID); err2 == nil && msg2 != nil {
			resolvedMsg = msg2
		}
		if resolvedMsg != nil {
			if resolvedMsg.ChannelID != auditKey || resolvedMsg.ChannelType != req.ChannelType {
				writeErr(w, http.StatusForbidden, "消息不属于目标会话")
				return
			}
			msgTS = resolvedMsg.CreatedAt
			msgSenderUID = resolvedMsg.FromUID
			tgMsgID = resolvedMsg.TGMsgID
		}
	} else if req.ChannelID != "" {
		if latest, err := s.store.GetChannelLatestMessage(r.Context(), auditKey, req.ChannelType); err == nil && latest != nil {
			lastMsgID = latest.MessageID
			msgTS = latest.CreatedAt
			msgSenderUID = latest.FromUID
			tgMsgID = latest.TGMsgID
			if tgMsgID == 0 {
				if full, fErr := s.store.GetAuditMessage(r.Context(), lastMsgID); fErr == nil && full != nil {
					tgMsgID = full.TGMsgID
				}
			}
		}
	}

	advancedPeerMax := false
	if req.ChannelID != "" {
		// Always clear manual "mark as unread" badge when user reads the chat!
		if err := s.store.ClearChannelMarkedUnread(r.Context(), claims.UID, req.ChannelID, req.ChannelType); err != nil {
			log.Printf("[read] ClearChannelMarkedUnread uid=%s ch=%s type=%d err=%v", claims.UID, req.ChannelID, req.ChannelType, err)
		}
	}
	if req.ChannelID != "" && lastMsgID != "" {
		// Always update caller's own inbox read watermark so unread badges clear even when read receipts are disabled!
		adv, err := s.store.UpsertChannelReadState(r.Context(), auditKey, req.ChannelType, claims.UID, lastMsgID, msgTS, msgSenderUID)
		if err == nil {
			advancedPeerMax = adv
		}
		if allowReceipts {
			_ = s.store.RecordMessageRead(r.Context(), lastMsgID, req.ChannelID, req.ChannelType, claims.UID)
		}
	}
	if allowReceipts {
		for _, mid := range req.MessageIDs {
			mid = strings.TrimSpace(mid)
			if mid == "" || mid == lastMsgID {
				continue
			}
			if mObj, mErr := s.store.GetMessageByID(r.Context(), mid); mErr == nil && mObj != nil {
				if mObj.ChannelID != auditKey || mObj.ChannelType != req.ChannelType {
					continue
				}
				_ = s.store.RecordMessageRead(r.Context(), mid, req.ChannelID, req.ChannelType, claims.UID)
			}
		}
	}

	shouldBroadcast := allowReceipts && req.ChannelID != "" && lastMsgID != "" && advancedPeerMax
	cmdPayload, _ := json.Marshal(map[string]any{
		"type":                models.MsgTypeRead,
		"channel_id":          req.ChannelID,
		"channel_type":        req.ChannelType,
		"last_msg_id":         lastMsgID,
		"tg_msg_id":           tgMsgID,
		"last_msg_created_at": msgTS.UTC().Format(time.RFC3339Nano),
		"reader_uid":          claims.UID,
		"read_at":             time.Now().UTC().Format(time.RFC3339Nano),
		"advanced":            advancedPeerMax,
	})
	if shouldBroadcast {
		if s.messenger != nil {
			_ = s.messenger.SendMessage(r.Context(), claims.UID, req.ChannelID, req.ChannelType, cmdPayload)
		}
	} else if advancedPeerMax && req.ChannelID != "" && lastMsgID != "" && s.hub != nil {
		// Still sync unread=0 across reader's own devices without fanning out read receipts to peers
		s.hub.PushToUIDs([]string{claims.UID}, wshub.Event{
			Type:        "message.event",
			ChannelID:   req.ChannelID,
			ChannelType: req.ChannelType,
			FromUID:     claims.UID,
			Payload:     cmdPayload,
			Timestamp:   time.Now().UnixMilli(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":              "ok",
		"last_msg_id":         lastMsgID,
		"tg_msg_id":           tgMsgID,
		"last_msg_created_at": msgTS.UTC().Format(time.RFC3339Nano),
		"broadcast":           shouldBroadcast,
	})
}

func (s *Server) handleMessageHistory(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	channelID := r.URL.Query().Get("channel_id")
	chTypeInt, _ := strconv.Atoi(r.URL.Query().Get("channel_type"))
	if chTypeInt == 0 {
		chTypeInt = models.ChannelTypePerson
	}
	if uint8(chTypeInt) == models.ChannelTypePerson && channelID != "" && channelID != claims.UID {
		if !s.canInteractWithUser(r.Context(), claims, channelID) {
			writeErr(w, http.StatusForbidden, "当前暂不支持查看非好友私聊记录")
			return
		}
	} else if uint8(chTypeInt) == models.ChannelTypeGroup && channelID != "" {
		if !s.requireGroupMember(w, r, channelID) {
			return
		}
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	parseTS := func(raw string) *time.Time {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil
		}
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			var t time.Time
			if n > 1e12 {
				t = time.UnixMilli(n)
			} else {
				t = time.Unix(n, 0)
			}
			return &t
		}
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return &t
		}
		return nil
	}
	beforeTS := parseTS(r.URL.Query().Get("before_ts"))
	afterTS := parseTS(r.URL.Query().Get("after_ts"))
	beforeTGID, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("before_tg_msg_id")))
	afterTGID, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("after_tg_msg_id")))
	aroundTGID, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("around_tg_msg_id")))

	auditKey := auditChannelKey(claims.UID, channelID, uint8(chTypeInt))
	topicID := strings.TrimSpace(r.URL.Query().Get("topic_id"))
	settings, _ := s.store.GetSettings(r.Context())
	excludeRecalled := models.EffectiveAntiRecallMode(settings) == models.AntiRecallModeAllowNormal && !models.IsAdminRole(claims.Role)

	var msgs []models.AuditMessage
	var err error
	if beforeTGID > 0 || afterTGID > 0 || aroundTGID > 0 {
		q := models.TGHistoryQuery{
			ChannelID:       auditKey,
			ChannelType:     uint8(chTypeInt),
			ViewerUID:       claims.UID,
			Limit:           limit,
			ExcludeRecalled: excludeRecalled,
		}
		if topicID != "" && uint8(chTypeInt) == models.ChannelTypeGroup {
			q.TopicID = topicID
			q.TopicAliases = normalizeTopicAliasesREST(topicID)
			q.IncludeUntagged = isGeneralTopicIDREST(topicID)
		}
		includeOffset := r.URL.Query().Get("include_offset") == "1" || strings.EqualFold(r.URL.Query().Get("include_offset"), "true")
		switch {
		case aroundTGID > 0:
			q.OffsetID = aroundTGID
			q.AddOffset = -(limit / 2)
		case afterTGID > 0:
			if includeOffset {
				if afterTGID > 1 {
					q.MinID = afterTGID - 1
				}
				q.OffsetID = afterTGID
			} else {
				q.MinID = afterTGID
				q.OffsetID = afterTGID + 1
			}
			q.AddOffset = -limit
		default:
			if includeOffset {
				q.OffsetID = beforeTGID + 1
			} else {
				q.OffsetID = beforeTGID
			}
		}
		var descMsgs []models.AuditMessage
		descMsgs, _, err = s.store.ListChannelMessagesByTGID(r.Context(), q)
		if err == nil {
			// ListChannelMessagesByTGID returns newest-first; REST history returns chronological oldest-first.
			msgs = make([]models.AuditMessage, len(descMsgs))
			for i := range descMsgs {
				msgs[len(descMsgs)-1-i] = descMsgs[i]
			}
		}
	} else if topicID != "" && uint8(chTypeInt) == models.ChannelTypeGroup {
		aliases := normalizeTopicAliasesREST(topicID)
		includeUntagged := isGeneralTopicIDREST(topicID)
		msgs, err = s.store.ListChannelMessagesByTopicKeysetForViewer(r.Context(), claims.UID, auditKey, uint8(chTypeInt), topicID, aliases, includeUntagged, beforeTS, afterTS, limit)
	} else {
		msgs, err = s.store.ListChannelMessagesKeysetForViewer(r.Context(), claims.UID, auditKey, uint8(chTypeInt), beforeTS, afterTS, limit)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rawCount := len(msgs)
	var rawOldestTS int64
	if rawCount > 0 {
		rawOldestTS = msgs[0].CreatedAt.UnixMilli()
	}
	msgs = applyAntiRecallToMessages(msgs, settings, claims.Role)
	s.hydrateAuditMessagesMedia(r.Context(), msgs)
	oldestTS := rawOldestTS
	var oldestTGID, newestTGID int
	if len(msgs) > 0 {
		if oldestTS == 0 || msgs[0].CreatedAt.UnixMilli() < oldestTS {
			oldestTS = msgs[0].CreatedAt.UnixMilli()
		}
		oldestTGID = msgs[0].TGMsgID
		newestTGID = msgs[len(msgs)-1].TGMsgID
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":           msgs,
		"anti_recall_policy": settings.AntiRecallPolicy,
		"anti_recall_mode":   models.EffectiveAntiRecallMode(settings),
		"oldest_ts":          oldestTS,
		"oldest_tg_msg_id":   oldestTGID,
		"newest_tg_msg_id":   newestTGID,
		"has_more":           rawCount == limit,
	})
}

func isGeneralTopicIDREST(topicID string) bool {
	low := strings.ToLower(strings.TrimSpace(topicID))
	return strings.HasPrefix(low, "t_general") || strings.HasPrefix(low, "top_general") || low == "general" || low == "1"
}

func normalizeTopicAliasesREST(topicID string) []string {
	t := strings.TrimSpace(topicID)
	if t == "" {
		return nil
	}
	out := []string{t}
	if strings.HasPrefix(t, "top_") {
		out = append(out, "t_"+strings.TrimPrefix(t, "top_"))
	} else if strings.HasPrefix(t, "t_") {
		out = append(out, "top_"+strings.TrimPrefix(t, "t_"))
	}
	if isGeneralTopicIDREST(t) {
		out = append(out, "t_general", "top_general", "general")
	}
	return out
}

func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	if !s.checkFeature(r.Context(), claims, "allow_chat_folders") {
		writeJSON(w, http.StatusOK, map[string]any{"folders": []models.Folder{}})
		return
	}
	folders, err := s.store.ListFolders(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range folders {
		folders[i].FiltersJSON = folders[i].FilterJSON
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders})
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_chat_folders") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		Name      string              `json:"name"`
		ColorHex  string              `json:"color_hex"`
		IconName  string              `json:"icon_name"`
		SortOrder int                 `json:"sort_order"`
		Items     []models.FolderItem `json:"items"`
		folderFilterParityInput
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeErr(w, http.StatusBadRequest, "分组名称不能为空")
		return
	}
	filterJSON, emo, _ := mergeFolderFiltersJSON("", req.folderFilterParityInput)
	if req.ColorHex == "" {
		req.ColorHex = "#16A34A"
	}
	if req.IconName == "" {
		if emo != "" {
			req.IconName = emo
		} else {
			req.IconName = "folder"
		}
	}
	f := &models.Folder{
		ID:          "fld_" + randomHex(6),
		OwnerUID:    claims.UID,
		Name:        strings.TrimSpace(req.Name),
		ColorHex:    req.ColorHex,
		IconName:    req.IconName,
		SortOrder:   req.SortOrder,
		FilterJSON:  filterJSON,
		FiltersJSON: filterJSON,
		Items:       req.Items,
	}
	if err := s.store.CreateFolder(r.Context(), f); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(req.Items) > 0 {
		_ = s.store.SetFolderItems(r.Context(), claims.UID, f.ID, req.Items)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"folder": f})
}

func (s *Server) handleUpdateFolder(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_chat_folders") {
		return
	}
	claims := getClaims(r.Context())
	folderID := chi.URLParam(r, "folderID")
	var req struct {
		Name      *string              `json:"name"`
		ColorHex  *string              `json:"color_hex"`
		IconName  *string              `json:"icon_name"`
		SortOrder *int                 `json:"sort_order"`
		Items     *[]models.FolderItem `json:"items"`
		folderFilterParityInput
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	folders, err := s.store.ListFolders(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var existing *models.Folder
	for i := range folders {
		if folders[i].ID == folderID {
			cp := folders[i]
			existing = &cp
			break
		}
	}
	if existing == nil {
		writeErr(w, http.StatusNotFound, store.ErrNotFound.Error())
		return
	}
	name := existing.Name
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		name = strings.TrimSpace(*req.Name)
	}
	colorHex := existing.ColorHex
	if req.ColorHex != nil && strings.TrimSpace(*req.ColorHex) != "" {
		colorHex = strings.TrimSpace(*req.ColorHex)
	}
	iconName := existing.IconName
	if req.IconName != nil {
		iconName = strings.TrimSpace(*req.IconName)
	}
	sortOrder := existing.SortOrder
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}
	filterJSON, emo, hasFilterChange := mergeFolderFiltersJSON(existing.FilterJSON, req.folderFilterParityInput)
	if req.IconName == nil && emo != "" {
		iconName = emo
	}
	if err := s.store.UpdateFolder(r.Context(), claims.UID, folderID, name, colorHex, iconName, sortOrder); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if hasFilterChange {
		if err := s.store.UpdateFolderFilterJSON(r.Context(), claims.UID, folderID, filterJSON); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if req.Items != nil {
		if err := s.store.SetFolderItems(r.Context(), claims.UID, folderID, *req.Items); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		existing.Items = *req.Items
	}
	existing.Name = name
	existing.ColorHex = colorHex
	existing.IconName = iconName
	existing.SortOrder = sortOrder
	existing.FilterJSON = filterJSON
	existing.FiltersJSON = filterJSON
	writeJSON(w, http.StatusOK, map[string]any{"status": "updated", "folder": existing})
}

func (s *Server) handleDeleteFolder(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_chat_folders") {
		return
	}
	claims := getClaims(r.Context())
	folderID := chi.URLParam(r, "folderID")
	if err := s.store.DeleteFolder(r.Context(), claims.UID, folderID); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

func (s *Server) handleSetFolderItems(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_chat_folders") {
		return
	}
	claims := getClaims(r.Context())
	folderID := chi.URLParam(r, "folderID")
	var req struct {
		Items []models.FolderItem `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.store.SetFolderItems(r.Context(), claims.UID, folderID, req.Items); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleListQuickReplies(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	items, err := s.store.ListQuickReplies(r.Context(), claims.UID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"quick_replies": items})
}

func (s *Server) handleCreateQuickReply(w http.ResponseWriter, r *http.Request) {
	if !s.requireFeature(w, r, "allow_quick_replies") {
		return
	}
	claims := getClaims(r.Context())
	var req struct {
		Category string `json:"category"`
		Title    string `json:"title"`
		Content  string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Content) == "" {
		writeErr(w, http.StatusBadRequest, "标题和话术内容不能为空")
		return
	}
	if req.Category == "" {
		req.Category = "常用"
	}
	qr := &models.QuickReply{
		ID:       "qr_" + randomHex(6),
		OwnerUID: claims.UID,
		Category: req.Category,
		Title:    strings.TrimSpace(req.Title),
		Content:  req.Content,
	}
	if err := s.store.CreateQuickReply(r.Context(), qr); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"quick_reply": qr})
}

func (s *Server) handleDeleteQuickReply(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	id := chi.URLParam(r, "id")
	if err := s.store.DeleteQuickReply(r.Context(), claims.UID, id); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

type broadcastTargetInput struct {
	ChannelID   string `json:"channel_id"`
	ChannelType uint8  `json:"channel_type"`
	TargetName  string `json:"target_name"`
}

const (
	maxBroadcastTargets    = 500
	maxBroadcastThrottleMS = 10000
)

func (s *Server) broadcastMediaFeatureFlag(msgType int) string {
	switch msgType {
	case models.MsgTypeImage, models.MsgTypeAlbum:
		return "allow_send_image"
	case models.MsgTypeVoice:
		return "allow_send_voice"
	case models.MsgTypeVideoNote:
		return "allow_send_video"
	case models.MsgTypeFile:
		return "allow_send_file"
	case models.MsgTypeSticker:
		return "allow_stickers_and_gif"
	case models.MsgTypePoll:
		return "allow_create_poll"
	case models.MsgTypeTodoList:
		return "allow_todo_lists"
	default:
		return ""
	}
}

func (s *Server) checkBroadcastTargetAllowed(ctx context.Context, claims *Claims, channelID string, channelType uint8, msgType int, isGIF bool) (int, string) {
	if strings.TrimSpace(channelID) == "" {
		return http.StatusBadRequest, "目标频道不能为空"
	}
	if channelType == models.ChannelTypeGroup {
		if !s.store.IsGroupMember(ctx, channelID, claims.UID) {
			return http.StatusForbidden, "您不是目标群组成员"
		}
		grp, err := s.store.GetGroup(ctx, channelID)
		if err != nil || grp == nil {
			return http.StatusNotFound, "目标群组不存在"
		}
		if code, msg := s.checkGroupSendRestrictions(ctx, claims, grp, msgType, isGIF, false); code != 0 {
			return code, msg
		}
		return 0, ""
	}
	if models.IsSystemUser(channelID, "") {
		return http.StatusForbidden, "无法向系统服务账号发送群发消息"
	}
	if !s.canInteractWithUser(ctx, claims, channelID) {
		return http.StatusForbidden, "无权向目标非好友发送群发消息"
	}
	if channelID != claims.UID && (s.store.IsBlocked(ctx, channelID, claims.UID) || s.store.IsBlocked(ctx, claims.UID, channelID)) {
		return http.StatusForbidden, "您与目标用户存在拉黑关系，无法发送消息"
	}
	return 0, ""
}

func (s *Server) handleCreateBroadcastTask(w http.ResponseWriter, r *http.Request) {
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	settings, _ := s.store.GetSettings(r.Context())
	if settings.BroadcastPolicy == models.PolicyAdminsOnly && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "管理员已限制当前仅管理员可使用群发功能")
		return
	}
	var req struct {
		Title        string                 `json:"title"`
		TemplateText string                 `json:"template_text"`
		MediaFileID  string                 `json:"media_file_id"`
		MediaType    int                    `json:"media_type"`
		ThrottleMS   int                    `json:"throttle_ms"`
		Targets      []broadcastTargetInput `json:"targets"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxJSONActionBodySize)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.MediaFileID = strings.TrimSpace(req.MediaFileID)
	req.Title = strings.TrimSpace(req.Title)
	if len([]rune(req.Title)) > 200 {
		writeValidationErr(w, "MESSAGE_TOO_LONG", "群发任务标题不能超过 200 字")
		return
	}
	if strings.TrimSpace(req.TemplateText) == "" && req.MediaFileID == "" {
		writeErr(w, http.StatusBadRequest, "群发内容和附件不能同时为空")
		return
	}
	if code, msg := ValidateMessageLength(req.TemplateText, req.MediaFileID != ""); code != "" {
		writeValidationErr(w, code, msg)
		return
	}
	if len(req.Targets) == 0 {
		writeErr(w, http.StatusBadRequest, "请至少选择一个群发目标")
		return
	}
	if len(req.Targets) > maxBroadcastTargets {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("单次群发目标数量不能超过 %d 个", maxBroadcastTargets))
		return
	}
	if req.ThrottleMS < 0 {
		req.ThrottleMS = 250
	} else if req.ThrottleMS > maxBroadcastThrottleMS {
		req.ThrottleMS = maxBroadcastThrottleMS
	}
	if req.MediaType == 0 {
		req.MediaType = models.MsgTypeText
	}
	if !isClientSendableMsgType(req.MediaType) {
		writeErr(w, http.StatusBadRequest, "不支持的群发消息类型")
		return
	}
	if feat := s.broadcastMediaFeatureFlag(req.MediaType); feat != "" {
		if !s.requireFeature(w, r, feat) {
			return
		}
	}
	isGIF := false
	if req.MediaFileID != "" {
		mf, code, msg := s.authorizeMediaRef(r.Context(), claims, req.MediaFileID, "")
		if code != 0 {
			writeErr(w, code, msg)
			return
		}
		if mf != nil && (strings.EqualFold(mf.Kind, "gif") || strings.EqualFold(mf.MimeType, "image/gif")) {
			isGIF = true
		}
	}
	task := &models.BroadcastTask{
		ID:           "bc_" + randomHex(6),
		OwnerUID:     claims.UID,
		Title:        req.Title,
		TemplateText: req.TemplateText,
		MediaFileID:  req.MediaFileID,
		MediaType:    req.MediaType,
		ThrottleMS:   req.ThrottleMS,
		Status:       "running",
	}
	targets := make([]models.BroadcastTarget, 0, len(req.Targets))
	for _, t := range req.Targets {
		chType := t.ChannelType
		if chType == 0 {
			chType = models.ChannelTypePerson
		}
		if code, msg := s.checkBroadcastTargetAllowed(r.Context(), claims, t.ChannelID, chType, req.MediaType, isGIF); code != 0 {
			writeErr(w, code, msg)
			return
		}
		name := strings.TrimSpace(t.TargetName)
		if name == "" {
			name = t.ChannelID
		}
		if len([]rune(name)) > 120 {
			name = string([]rune(name)[:120])
		}
		rendered := strings.ReplaceAll(req.TemplateText, "{nickname}", name)
		rendered = strings.ReplaceAll(rendered, "{昵称}", name)
		if code, msg := ValidateMessageLength(rendered, req.MediaFileID != ""); code != "" {
			writeValidationErr(w, code, msg)
			return
		}
		targets = append(targets, models.BroadcastTarget{
			ChannelID:    t.ChannelID,
			ChannelType:  chType,
			TargetName:   name,
			RenderedText: rendered,
			Status:       "pending",
		})
	}
	if code, msg := s.tryAcquireBroadcastRun(claims.UID, task.ID); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if err := s.store.CreateBroadcastTask(r.Context(), task, targets); err != nil {
		s.releaseBroadcastRun(claims.UID, task.ID)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Dispatch synchronously if tiny & fast (throttle == 0) or asynchronously with throttle
	if task.ThrottleMS == 0 {
		s.executeBroadcast(s.lifecycleContext(), task)
		updated, _ := s.store.GetBroadcastTask(r.Context(), claims.UID, task.ID)
		writeJSON(w, http.StatusCreated, map[string]any{"task": updated})
		return
	}
	go s.executeBroadcast(s.lifecycleContext(), task)
	writeJSON(w, http.StatusCreated, map[string]any{"task": task})
}

func (s *Server) executeBroadcast(ctx context.Context, task *models.BroadcastTask) {
	defer s.releaseBroadcastRun(task.OwnerUID, task.ID)
	sent := 0
	failed := 0
	evalOwnerState := func() (*models.User, *Claims, string, bool) {
		owner, _ := s.store.GetUserByUID(ctx, task.OwnerUID)
		ownerClaims := &Claims{UID: task.OwnerUID}
		ownerNickname := ""
		if owner != nil {
			ownerClaims.Role = owner.Role
			ownerClaims.Username = owner.Username
			ownerNickname = owner.Nickname
		}
		settings, _ := s.store.GetSettings(ctx)
		blocked := owner == nil || owner.Status != "active" || owner.IsFrozen() || owner.IsMuted(time.Now().UTC()) ||
			(settings.BroadcastPolicy == models.PolicyAdminsOnly && !models.IsAdminRole(ownerClaims.Role)) ||
			!isClientSendableMsgType(task.MediaType)
		if !blocked {
			if feat := s.broadcastMediaFeatureFlag(task.MediaType); feat != "" && !s.checkFeature(ctx, ownerClaims, feat) {
				blocked = true
			}
		}
		return owner, ownerClaims, ownerNickname, blocked
	}

	_, ownerClaims, ownerNickname, ownerMutedOrInactive := evalOwnerState()
	mediaDeniedMsg := ""
	isGIF := false
	if !ownerMutedOrInactive && strings.TrimSpace(task.MediaFileID) != "" {
		mf, code, msg := s.authorizeMediaRef(ctx, ownerClaims, task.MediaFileID, "")
		if code != 0 {
			mediaDeniedMsg = msg
		} else if mf != nil && (strings.EqualFold(mf.Kind, "gif") || strings.EqualFold(mf.MimeType, "image/gif")) {
			isGIF = true
		}
	}
	throttle := task.ThrottleMS
	if throttle > maxBroadcastThrottleMS {
		throttle = maxBroadcastThrottleMS
	}
	interrupted := false
	for i, tg := range task.Targets {
		if tg.Status == "sent" {
			sent++
			continue
		}
		if ctx.Err() != nil {
			interrupted = true
			break
		}
		if i > 0 && throttle > 0 {
			timer := time.NewTimer(time.Duration(throttle) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				interrupted = true
			case <-timer.C:
			}
			if interrupted {
				break
			}
		}
		// Round 25 (R25-SRV-20): Re-check live owner ban/freeze/mute/policy on every target iteration
		// so throttling cannot continue sending after an admin suspends or mutes the sender mid-flight.
		_, ownerClaims, ownerNickname, ownerMutedOrInactive = evalOwnerState()
		if ownerMutedOrInactive {
			failed++
			_ = s.store.UpdateBroadcastTarget(ctx, tg.ID, "failed", "发送方权限受限或已被禁言/封禁")
			_ = s.store.UpdateBroadcastTaskStats(ctx, task.ID, "running", sent, failed, false)
			continue
		}
		if mediaDeniedMsg != "" {
			failed++
			_ = s.store.UpdateBroadcastTarget(ctx, tg.ID, "failed", mediaDeniedMsg)
			_ = s.store.UpdateBroadcastTaskStats(ctx, task.ID, "running", sent, failed, false)
			continue
		}
		if code, msg := s.checkBroadcastTargetAllowed(ctx, ownerClaims, tg.ChannelID, tg.ChannelType, task.MediaType, isGIF); code != 0 {
			failed++
			_ = s.store.UpdateBroadcastTarget(ctx, tg.ID, "failed", msg)
			_ = s.store.UpdateBroadcastTaskStats(ctx, task.ID, "running", sent, failed, false)
			continue
		}
		msgID := uuid.NewString()
		payload := map[string]any{
			"type":         task.MediaType,
			"message_id":   msgID,
			"from_uid":     task.OwnerUID,
			"from_name":    ownerNickname,
			"text":         tg.RenderedText,
			"broadcast_id": task.ID,
			"sent_at":      time.Now().UTC().Format(time.RFC3339),
		}
		if task.MediaFileID != "" {
			payload["file_id"] = task.MediaFileID
			if signed := s.signMediaURL(task.MediaFileID, ""); signed != "" {
				payload["url"] = signed
			} else {
				payload["url"] = strings.TrimRight(s.cfg.PublicAPIURL, "/") + "/api/v1/media/" + task.MediaFileID
			}
		}
		var expiresAt *time.Time
		if effectiveTTL := s.resolveEffectiveAutoDeleteTTL(ctx, task.OwnerUID, tg.ChannelID, tg.ChannelType, 0); effectiveTTL > 0 {
			exp := time.Now().Add(time.Duration(effectiveTTL) * time.Second)
			expiresAt = &exp
			payload["expires_at"] = exp.UTC().Format(time.RFC3339)
		}
		payloadBytes, _ := json.Marshal(payload)
		// Save audit message BEFORE sending so live MTProto bridge / replies can resolve it immediately.
		audit := &models.AuditMessage{
			MessageID:   msgID,
			ChannelID:   auditChannelKey(task.OwnerUID, tg.ChannelID, tg.ChannelType),
			ChannelType: tg.ChannelType,
			FromUID:     task.OwnerUID,
			MsgType:     task.MediaType,
			PayloadJSON: string(payloadBytes),
			ExpiresAt:   expiresAt,
		}
		_ = s.store.SaveAuditMessage(ctx, audit)
		if audit.TGMsgID > 0 {
			payload["tg_msg_id"] = audit.TGMsgID
			if updatedBytes, mErr := json.Marshal(payload); mErr == nil {
				payloadBytes = updatedBytes
			}
		}
		var sendErr error
		if s.messenger != nil {
			sendErr = s.messenger.SendMessage(ctx, task.OwnerUID, tg.ChannelID, tg.ChannelType, payloadBytes)
		}
		if sendErr != nil {
			failed++
			_ = s.store.UpdateBroadcastTarget(ctx, tg.ID, "failed", sendErr.Error())
		} else {
			sent++
			_ = s.store.UpdateBroadcastTarget(ctx, tg.ID, "sent", "")
		}
		_ = s.store.UpdateBroadcastTaskStats(ctx, task.ID, "running", sent, failed, false)
	}
	finalStatus := "completed"
	if interrupted {
		finalStatus = "interrupted"
	} else if failed > 0 && sent == 0 {
		finalStatus = "failed"
	} else if failed > 0 {
		finalStatus = "partial"
	}
	statCtx := ctx
	if statCtx.Err() != nil {
		var cancel context.CancelFunc
		statCtx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	}
	_ = s.store.UpdateBroadcastTaskStats(statCtx, task.ID, finalStatus, sent, failed, true)
}

func (s *Server) handleListBroadcastTasks(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	tasks, err := s.store.ListBroadcastTasks(r.Context(), claims.UID, 30)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (s *Server) handleGetBroadcastTask(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	taskID := chi.URLParam(r, "taskID")
	task, err := s.store.GetBroadcastTask(r.Context(), claims.UID, taskID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (s *Server) handleRetryBroadcastTask(w http.ResponseWriter, r *http.Request) {
	if s.rejectIfMuted(w, r) {
		return
	}
	claims := getClaims(r.Context())
	settings, _ := s.store.GetSettings(r.Context())
	if settings.BroadcastPolicy == models.PolicyAdminsOnly && !models.IsAdminRole(claims.Role) {
		writeErr(w, http.StatusForbidden, "管理员已限制当前仅管理员可使用群发功能")
		return
	}
	taskID := chi.URLParam(r, "taskID")
	task, err := s.store.GetBroadcastTask(r.Context(), claims.UID, taskID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	if feat := s.broadcastMediaFeatureFlag(task.MediaType); feat != "" {
		if !s.requireFeature(w, r, feat) {
			return
		}
	}
	if strings.TrimSpace(task.MediaFileID) != "" {
		if _, code, msg := s.authorizeMediaRef(r.Context(), claims, task.MediaFileID, ""); code != 0 {
			writeErr(w, code, msg)
			return
		}
	}
	if code, msg := s.tryAcquireBroadcastRun(claims.UID, task.ID); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if task.ThrottleMS == 0 {
		s.executeBroadcast(s.lifecycleContext(), task)
		updated, _ := s.store.GetBroadcastTask(r.Context(), claims.UID, taskID)
		writeJSON(w, http.StatusOK, map[string]any{"task": updated})
		return
	}
	go s.executeBroadcast(s.lifecycleContext(), task)
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func sanitizeMediaExt(filename string) string {
	ext := strings.ToLower(strings.TrimSpace(filepath.Ext(filename)))
	if ext == "" || len(ext) > 12 {
		return ""
	}
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return ""
		}
	}
	return ext
}

func (s *Server) handleMediaUpload(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	maxBytes := s.maxUploadBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+(4<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "invalid or oversized multipart form")
		return
	}

	tmpDir := filepath.Join(s.cfg.MediaDir, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	formFields := make(map[string]string, 12)
	var clientPosterBytes []byte
	var tmpPath string
	var origFilename string
	var partContentType string
	var written int64
	var shaHex string
	var hasFile bool

	cleanupTmp := func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
			tmpPath = ""
		}
	}

	for {
		part, pErr := mr.NextPart()
		if errors.Is(pErr, io.EOF) {
			break
		}
		if pErr != nil {
			cleanupTmp()
			var maxErr *http.MaxBytesError
			if errors.As(pErr, &maxErr) {
				writeErr(w, http.StatusRequestEntityTooLarge, "文件超出大小限制")
				return
			}
			writeErr(w, http.StatusRequestEntityTooLarge, "invalid or oversized multipart form")
			return
		}
		name := part.FormName()
		switch name {
		case "file":
			if hasFile {
				_, _ = io.Copy(io.Discard, io.LimitReader(part, 1<<20))
				_ = part.Close()
				continue
			}
			hasFile = true
			origFilename = SanitizeFilename(part.FileName())
			partContentType = strings.TrimSpace(part.Header.Get("Content-Type"))
			tmpPath = filepath.Join(tmpDir, "up_"+randomHex(8))
			dst, cErr := os.Create(tmpPath)
			if cErr != nil {
				_ = part.Close()
				cleanupTmp()
				writeErr(w, http.StatusInternalServerError, cErr.Error())
				return
			}
			h := sha256.New()
			n, copyErr := io.Copy(io.MultiWriter(dst, h), io.LimitReader(part, maxBytes+1))
			closeErr := dst.Close()
			_ = part.Close()
			if copyErr != nil {
				cleanupTmp()
				var maxErr *http.MaxBytesError
				if errors.As(copyErr, &maxErr) {
					writeErr(w, http.StatusRequestEntityTooLarge, "文件超出大小限制")
					return
				}
				writeErr(w, http.StatusInternalServerError, copyErr.Error())
				return
			}
			if closeErr != nil {
				cleanupTmp()
				writeErr(w, http.StatusInternalServerError, closeErr.Error())
				return
			}
			if n > maxBytes {
				cleanupTmp()
				writeErr(w, http.StatusRequestEntityTooLarge, "文件超出大小限制")
				return
			}
			written = n
			shaHex = hex.EncodeToString(h.Sum(nil))
		case "poster":
			if len(clientPosterBytes) == 0 {
				pb, rErr := io.ReadAll(io.LimitReader(part, 2<<20))
				if rErr == nil && len(pb) > 0 {
					clientPosterBytes = pb
				}
			}
			_ = part.Close()
		default:
			if name != "" && len(formFields) < 64 {
				vb, _ := io.ReadAll(io.LimitReader(part, 4096))
				formFields[name] = string(vb)
			}
			_ = part.Close()
		}
	}

	if !hasFile || tmpPath == "" {
		cleanupTmp()
		writeErr(w, http.StatusBadRequest, "missing file field")
		return
	}

	formVal := func(k string) string {
		if v, ok := formFields[k]; ok && v != "" {
			return v
		}
		return r.URL.Query().Get(k)
	}

	if fnOverride := SanitizeFilename(formVal("file_name")); origFilename == "" && fnOverride != "" {
		origFilename = fnOverride
	}

	kind := formVal("kind")
	if kind == "" || strings.EqualFold(strings.TrimSpace(kind), "webpage_thumb") {
		kind = "file"
	}
	kindLower := strings.ToLower(strings.TrimSpace(kind))
	if !s.requireMediaKindFeature(w, r, kindLower) {
		cleanupTmp()
		return
	}
	durationMS, _ := strconv.Atoi(formVal("duration_ms"))

	mimeType := partContentType
	hasImgMagic := false
	if fSniff, err := os.Open(tmpPath); err == nil {
		buf := make([]byte, 512)
		n, _ := fSniff.Read(buf)
		_ = fSniff.Close()
		if n > 0 {
			hasImgMagic = hasImageHeaderMagic(buf[:n])
			if mimeType == "" || mimeType == "application/octet-stream" || hasImgMagic {
				detected := http.DetectContentType(buf[:n])
				if detected != "" && detected != "application/octet-stream" {
					if mimeType == "" || mimeType == "application/octet-stream" || (hasImgMagic && strings.HasPrefix(strings.ToLower(detected), "image/")) {
						mimeType = detected
					}
				}
			}
		}
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	mimeLower := strings.ToLower(mimeType)
	fileName := NormalizeMediaFileNameForMIME(origFilename, mimeType)
	ext := SanitizeMediaExt(fileName, mimeType)

	isFileKind := kindLower == "file"
	isGIFUpload := !isFileKind && (kindLower == "gif" || mimeLower == "image/gif" || ext == ".gif")
	if isGIFUpload {
		kind = "gif"
		kindLower = "gif"
	}
	isVideoAvatarUpload := kindLower == "avatar" && (strings.HasPrefix(mimeLower, "video/") || ext == ".mp4" || ext == ".mov" || ext == ".webm" || ext == ".m4v")
	if isVideoAvatarUpload && !s.requireFeature(w, r, "allow_video_avatar") {
		cleanupTmp()
		return
	}
	hasCustomAvatarCrop := formVal("start_sec") != "" || formVal("end_sec") != "" || formVal("cover_sec") != "" ||
		formVal("crop_x") != "" || formVal("crop_y") != "" || formVal("crop_w") != "" || formVal("crop_h") != ""

	// Layer 1A: Round 25 (R25-SRV-16) — Scope SHA-256 deduplication strictly to the SAME UploaderUID
	// and skip when custom client poster bytes, voice, or custom-cropped video avatars are supplied.
	// This prevents cross-user existence oracles, video poster poisoning, and LocalEvicted desync.
	if !strings.EqualFold(kind, "voice") && !(isVideoAvatarUpload && hasCustomAvatarCrop) && len(clientPosterBytes) == 0 {
		if existing, err := s.store.GetMediaFileBySHA256(r.Context(), shaHex); err == nil && existing != nil &&
			existing.UploaderUID == claims.UID && strings.EqualFold(existing.Kind, kind) {
			if burned, bErr := s.store.IsTTLMediaBurned(r.Context(), existing.FileID); bErr == nil && !burned && !s.isActiveTTLMediaFile(r.Context(), existing.FileID) {
				existingPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(existing.StorageKey))
				_, statErr := os.Stat(existingPath)
				if statErr == nil || existing.OSSSynced {
					cleanupTmp()
					if !existing.OSSSynced && statErr == nil {
						s.SyncMediaFileToOSS(r.Context(), existing)
					}
					// Returning existing preserves existing.LocalEvicted and ownership metadata intact.
					s.populateMediaURLs(existing)
					s.mediaCache.Put(existing)
					writeJSON(w, http.StatusCreated, map[string]any{"file": existing, "deduplicated": true})
					return
				}
			}
		}
	}

	fileID := "f_" + randomHex(8)
	// Always isolate newly written blob paths by fileID so cross-user or cross-kind uploads
	// with identical bytes can never overwrite each other's files or derivative thumbnails/posters.
	blobBaseRel := filepath.ToSlash(filepath.Join("blobs", shaHex[:2], shaHex[2:4], shaHex+"_"+fileID))
	storageKey := blobBaseRel + ext
	dstPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(storageKey))
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		_ = os.Remove(tmpPath)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var thumbKey, previewKey, posterKey, thumbDataURI string
	var width, height int
	var fastStartReady bool
	var needAsyncVideo bool

	isVideoPreCheck := !isFileKind && (strings.HasPrefix(mimeLower, "video/") || ext == ".mp4" || ext == ".mov" || ext == ".m4v" || ext == ".mkv" || kindLower == "video" || kindLower == "video_note")
	isLottiePreCheck := mimeLower == "application/x-tgsticker" || ext == ".tgs"
	isImagePreCheck := !isVideoPreCheck && !isLottiePreCheck && mimeLower != "image/svg+xml" &&
		(isGIFUpload || strings.HasPrefix(mimeLower, "image/") || kindLower == "image" || kindLower == "photo" || kindLower == "avatar" || kindLower == "sticker")
	if hasImgMagic || isImagePreCheck {
		if dimErr := ValidateImageFileDimensions(dstPath); dimErr != nil {
			if errors.Is(dimErr, ErrImageTooLarge) {
				safeCleanupOldMediaPath(r.Context(), s.store, storageKey, dstPath, "", "", fileID)
				writeErr(w, http.StatusBadRequest, "图片尺寸过大，拒绝解码处理")
				return
			}
			if errors.Is(dimErr, ErrImageInvalidHeader) {
				safeCleanupOldMediaPath(r.Context(), s.store, storageKey, dstPath, "", "", fileID)
				writeErr(w, http.StatusBadRequest, "无法解析合法图片尺寸，拒绝上传")
				return
			}
		}
	}

	if isGIFUpload {
		// Transcode GIF -> silent faststart H.264 MP4 + <=320px JPEG thumbnail (graceful fallback if ffmpeg unavailable).
		if rawBytes, err := os.ReadFile(dstPath); err == nil && len(rawBytes) <= 32<<20 {
			res, tErr := TranscodeGIFToMP4AndThumb(rawBytes, ext)
			if tErr == nil && res != nil {
				if len(res.MP4Bytes) > 0 && res.IsMP4 {
					mp4Rel := blobBaseRel + ".mp4"
					mp4Abs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(mp4Rel))
					if err := atomicWriteFile(mp4Abs, res.MP4Bytes); err == nil {
						oldKey, oldAbs := storageKey, dstPath
						storageKey = mp4Rel
						dstPath = mp4Abs
						mimeType = "video/mp4"
						mimeLower = "video/mp4"
						written = int64(len(res.MP4Bytes))
						fastStartReady = true
						if recomputed, _, sErr := FileSHA256(dstPath); sErr == nil && recomputed != "" {
							shaHex = recomputed
						}
						safeCleanupOldMediaPath(r.Context(), s.store, oldKey, oldAbs, storageKey, dstPath, fileID)
					}
				}
				if len(res.ThumbJPEG) > 0 {
					tRel := blobBaseRel + "_m.jpg"
					tAbs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(tRel))
					if err := atomicWriteFile(tAbs, res.ThumbJPEG); err == nil {
						thumbKey = filepath.ToSlash(tRel)
					}
					if uri, tw, th := generateMicroThumbFromBytes(res.ThumbJPEG); uri != "" {
						thumbDataURI = uri
						if res.Width <= 0 && tw > 0 {
							res.Width = tw
						}
						if res.Height <= 0 && th > 0 {
							res.Height = th
						}
					}
				} else if uri, gw, gh := generateMicroThumbFromBytes(rawBytes); uri != "" {
					thumbDataURI = uri
					if res.Width <= 0 && gw > 0 {
						res.Width = gw
					}
					if res.Height <= 0 && gh > 0 {
						res.Height = gh
					}
				}
				if res.Width > 0 {
					width = res.Width
				}
				if res.Height > 0 {
					height = res.Height
				}
				if durationMS <= 0 && res.DurationSec > 0 {
					durationMS = int(res.DurationSec * 1000)
				}
			}
		}
	} else if isVideoAvatarUpload {
		// Dynamic Video Avatar Pipeline: normalize <=10s silent 1:1 <=640x640 30fps H.264 Baseline MP4 + static JPEG poster + _m thumb.
		parseFloat := func(k string) float64 {
			v, _ := strconv.ParseFloat(strings.TrimSpace(formVal(k)), 64)
			return v
		}
		avOpts := VideoAvatarOptions{
			StartSec: parseFloat("start_sec"),
			EndSec:   parseFloat("end_sec"),
			CoverSec: parseFloat("cover_sec"),
			CropX:    parseFloat("crop_x"),
			CropY:    parseFloat("crop_y"),
			CropW:    parseFloat("crop_w"),
			CropH:    parseFloat("crop_h"),
		}
		if nav, navErr := NormalizeVideoAvatar(r.Context(), s.cfg.MediaDir, blobBaseRel, dstPath, avOpts); navErr == nil && nav != nil {
			oldKey, oldAbs := storageKey, dstPath
			storageKey = nav.StorageKey
			dstPath = nav.AbsPath
			mimeType = nav.MimeType
			mimeLower = "video/mp4"
			written = nav.SizeBytes
			if nav.SHA256 != "" {
				shaHex = nav.SHA256
			}
			posterKey = nav.PosterKey
			thumbKey = nav.ThumbKey
			thumbDataURI = nav.ThumbDataURI
			width = nav.Width
			height = nav.Height
			durationMS = nav.DurationMS
			fastStartReady = true
			safeCleanupOldMediaPath(r.Context(), s.store, oldKey, oldAbs, storageKey, dstPath, fileID)
		} else {
			// Graceful fallback if ffmpeg unavailable or synthetic unit test payload
			vres, _ := ProcessUploadedVideoFast(r.Context(), s.cfg.MediaDir, blobBaseRel, storageKey, dstPath, fileName, false)
			if vres != nil {
				storageKey = vres.StorageKey
				dstPath = vres.AbsPath
				if vres.MimeType != "" {
					mimeType = vres.MimeType
				}
				if vres.SizeBytes > 0 {
					written = vres.SizeBytes
				}
				if vres.SHA256 != "" {
					shaHex = vres.SHA256
				}
				fastStartReady = vres.FastStartReady
				posterKey = vres.PosterKey
				thumbDataURI = vres.ThumbDataURI
				if vres.Width > 0 && vres.Height > 0 {
					width, height = vres.Width, vres.Height
				}
				if durationMS <= 0 && vres.DurationMS > 0 {
					durationMS = vres.DurationMS
				}
			}
		}
	} else {
		// Layer 1B: Pure-Go 3-Tier Image Pyramid (micro 32px Base64 + m 480px + x 1280px).
		// Original file at dstPath is NEVER modified; only derivatives (_m.jpg/_x.jpg) are created.
		isVideo := isVideoPreCheck
		isImage := isImagePreCheck && kindLower != "sticker"
		if isImage && mimeLower != "image/svg+xml" {
			tk, pk, uri, wPx, hPx, ok := GenerateImagePyramid(dstPath, s.cfg.MediaDir, blobBaseRel)
			if ok {
				thumbKey = tk
				previewKey = pk
				thumbDataURI = uri
				width = wPx
				height = hPx
			}
		}

		// Layer 1C: Round 10 <1.5s video hot-path (3s ffprobe + 3s poster only if client didn't supply one),
		// offloading large (>4MB) MP4 FastStart & MOV/HEVC transcode to bounded async worker queue!
		if isVideo {
			// Optional client-captured first-frame video poster (written first so server honors it if supplied)
			if len(clientPosterBytes) > 0 && ValidateImageDimensions(clientPosterBytes) == nil {
				pRel := blobBaseRel + "_poster.jpg"
				pAbs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(pRel))
				if err := atomicWriteFile(pAbs, clientPosterBytes); err == nil {
					posterKey = filepath.ToSlash(pRel)
					uri, pw, ph := generateMicroThumbFromBytes(clientPosterBytes)
					if uri != "" {
						thumbDataURI = uri
					}
					if pw > 0 && ph > 0 {
						width, height = pw, ph
					}
				}
			}
			vres, asyncNeeded := ProcessUploadedVideoFast(r.Context(), s.cfg.MediaDir, blobBaseRel, storageKey, dstPath, fileName, posterKey != "")
			needAsyncVideo = asyncNeeded
			if vres != nil {
				storageKey = vres.StorageKey
				dstPath = vres.AbsPath
				if vres.MimeType != "" {
					mimeType = vres.MimeType
					mimeLower = strings.ToLower(mimeType)
				}
				if vres.SizeBytes > 0 {
					written = vres.SizeBytes
				}
				if vres.SHA256 != "" {
					shaHex = vres.SHA256
				}
				fastStartReady = vres.FastStartReady
				if posterKey == "" && vres.PosterKey != "" {
					posterKey = vres.PosterKey
				}
				if thumbDataURI == "" && vres.ThumbDataURI != "" {
					thumbDataURI = vres.ThumbDataURI
				}
				if vres.Width > 0 && vres.Height > 0 {
					width, height = vres.Width, vres.Height
				}
				if durationMS <= 0 && vres.DurationMS > 0 {
					durationMS = vres.DurationMS
				}
			}
		}

		// Layer 1D: Normalize Web voice audio/webm or audio/mp4 -> standard audio/ogg (libopus) for iOS/Android/Windows.
		if strings.EqualFold(kind, "voice") {
			if oggKey, oggAbs, oggMime, oggSize, oggSHA, ok := TranscodeVoiceToOgg(r.Context(), s.cfg.MediaDir, blobBaseRel, dstPath, mimeType, fileName); ok {
				oldKey, oldAbs := storageKey, dstPath
				storageKey = oggKey
				dstPath = oggAbs
				mimeType = oggMime
				mimeLower = oggMime
				written = oggSize
				shaHex = oggSHA
				safeCleanupOldMediaPath(r.Context(), s.store, oldKey, oldAbs, storageKey, dstPath, fileID)
			}
			if durationMS <= 0 {
				if probed := ProbeAudioDurationMS(dstPath); probed > 0 {
					durationMS = probed
				}
			}
		}
	}

	mf := &models.MediaFile{
		FileID:         fileID,
		UploaderUID:    claims.UID,
		Kind:           kind,
		FileName:       fileName,
		MimeType:       mimeType,
		SizeBytes:      written,
		SHA256:         shaHex,
		StorageKey:     storageKey,
		ThumbKey:       thumbKey,
		PreviewKey:     previewKey,
		PosterKey:      posterKey,
		ThumbDataURI:   thumbDataURI,
		Width:          width,
		Height:         height,
		FastStartReady: fastStartReady,
		DurationMS:     durationMS,
	}
	PopulateMediaDerivativeSizes(s.cfg.MediaDir, mf)
	if err := s.store.SaveMediaFile(r.Context(), mf); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.ensureMTProtoFileIDMapped(r.Context(), mf.FileID)
	s.SyncMediaFileToOSS(r.Context(), mf)
	if needAsyncVideo {
		EnqueueVideoPostProcess(VideoPostProcessJob{
			FileID:      mf.FileID,
			MediaDir:    s.cfg.MediaDir,
			BlobBaseRel: blobBaseRel,
			StorageKey:  storageKey,
			AbsPath:     dstPath,
			OrigName:    fileName,
			Store:       s.store,
			OnUpdated: func(updated *models.MediaFile) {
				updated.OSSSynced = false
				_ = s.store.MarkMediaOSSSynced(context.Background(), updated.FileID, false)
				s.populateMediaURLs(updated)
				s.mediaCache.Put(updated)
				BroadcastMediaUpdated(updated)
				s.SyncMediaFileToOSS(context.Background(), updated)
			},
		})
	}
	s.populateMediaURLs(mf)
	s.mediaCache.Put(mf)
	writeJSON(w, http.StatusCreated, map[string]any{"file": mf})
}

func (s *Server) handleMediaDownload(w http.ResponseWriter, r *http.Request) {
	// Always strip Vary: Origin and allow cross-origin CDN/WebClient media loading on /api/v1/media/*
	// so ESA / CDN edge caches never fragment per-Origin!
	w.Header().Del("Vary")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	fileID := chi.URLParam(r, "fileID")
	rawV := chi.URLParam(r, "variant")
	if rawV == "" {
		rawV = r.URL.Query().Get("v")
	}
	if rawV == "" {
		rawV = r.URL.Query().Get("variant")
	}
	variant := normalizeMediaVariant(rawV)

	// Production security: require either a valid HMAC media signature (?sig=...&exp=...)
	// OR a valid Bearer JWT / ?token= session. Bare unauthenticated requests are rejected with 401.
	sig := strings.TrimSpace(r.URL.Query().Get("sig"))
	expStr := strings.TrimSpace(r.URL.Query().Get("exp"))
	hasValidSig := false
	if sig != "" || expStr != "" {
		if !s.verifyMediaSignature(fileID, variant, expStr, sig) {
			writeErr(w, http.StatusForbidden, "invalid or expired media signature")
			return
		}
		hasValidSig = true
	}
	claims, hasValidJWT := s.parseOptionalMediaClaims(r)
	if !hasValidSig && !hasValidJWT {
		writeErr(w, http.StatusUnauthorized, "media authentication required")
		return
	}

	if burned, bErr := s.store.IsTTLMediaBurned(r.Context(), fileID); bErr == nil && burned {
		w.Header().Set("Cache-Control", "no-store")
		writeErr(w, http.StatusGone, "view-once media has expired")
		return
	}

	// Explicit download (?download=1 or ?dl=1) enforces allow_media_download & global_protect_content,
	// while inline preview/bubbles keep working when allow_media_download=false.
	isExplicitDownload := r.URL.Query().Get("download") == "1" || r.URL.Query().Get("dl") == "1"
	if isExplicitDownload {
		allowed := true
		if claims != nil {
			allowed = s.checkFeature(r.Context(), claims, "allow_media_download") && !s.isGlobalProtectContentActive(r.Context(), claims)
		} else if settings, err := s.store.GetSettings(r.Context()); err == nil {
			allowed = settings.Features.AllowMediaDownload && !settings.Features.GlobalProtectContent
		}
		if !allowed {
			writeErr(w, http.StatusForbidden, "管理员已关闭媒体文件下载保存")
			return
		}
	}

	// Layer 3A: 50,000-entry O(1) in-memory LRU cache -> 0 DB hits under 10k concurrency!
	mf, fromCache := s.mediaCache.Get(fileID)
	if fromCache && mf != nil {
		isVid := strings.HasPrefix(strings.ToLower(mf.MimeType), "video/") ||
			strings.EqualFold(mf.Kind, "video") || strings.EqualFold(mf.Kind, "video_note")
		if (isVid && !mf.FastStartReady) || (variant == "faststart" && strings.TrimSpace(mf.TranscodedKey) == "") {
			// Avoid serving a stale pre-transcode cache entry after background faststart finishes.
			fromCache = false
		}
	}
	if !fromCache {
		var err error
		mf, err = s.store.GetMediaFile(r.Context(), fileID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "file not found")
			return
		}
		s.mediaCache.Put(mf)
	}

	// Per-file IDOR protection for JWT-only requests (without valid HMAC signature).
	if !hasValidSig && hasValidJWT && claims != nil {
		authorized := models.IsAdminRole(claims.Role) ||
			isPublicMediaKind(mf.Kind) ||
			(mf.UploaderUID != "" && mf.UploaderUID == claims.UID)
		if !authorized {
			authorized, _ = s.store.CanUserAccessMediaFile(r.Context(), claims.UID, fileID)
		}
		if !authorized {
			writeErr(w, http.StatusForbidden, "无权访问该媒体文件")
			return
		}
	}

	resolveVariant := func(m *models.MediaFile) (relKey, contentType, etagSuffix string, isVideoMedia bool, statusCode int, errMsg string) {
		isVideoMedia = strings.HasPrefix(strings.ToLower(m.MimeType), "video/") ||
			strings.EqualFold(m.Kind, "video") || strings.EqualFold(m.Kind, "video_note")
		relKey = m.StorageKey
		contentType = m.MimeType
		etagSuffix = "orig"
		if variant == "raw" {
			// Explicit "raw" variant ALWAYS serves immutable m.StorageKey, NEVER substituting TranscodedKey,
			// so native MTProto clients verifying byte length against tg.Document.Size match 1:1.
			etagSuffix = "raw"
		} else if (variant == "" || variant == "faststart") && isVideoMedia && strings.TrimSpace(m.TranscodedKey) != "" {
			tKey := filepath.ToSlash(filepath.Clean(strings.TrimSpace(m.TranscodedKey)))
			if !strings.HasPrefix(tKey, "..") && !strings.HasPrefix(tKey, "/") {
				tAbs := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(tKey))
				if _, stErr := os.Stat(tAbs); stErr == nil || m.OSSSynced {
					relKey = tKey
					contentType = "video/mp4"
					etagSuffix = "faststart"
				}
			}
		}
		switch variant {
		case "m":
			if m.ThumbKey != "" {
				relKey = m.ThumbKey
				contentType = "image/jpeg"
				etagSuffix = "m"
			} else if isVideoMedia {
				if m.PosterKey != "" {
					relKey = m.PosterKey
					contentType = "image/jpeg"
					etagSuffix = "poster"
				} else {
					return "", "", "", true, http.StatusNotFound, "video thumbnail not available"
				}
			}
		case "x":
			if (m.Width > 1280 || m.Height > 1280) && m.PreviewKey != "" {
				relKey = m.PreviewKey
				contentType = "image/jpeg"
				etagSuffix = "x"
			} else if isVideoMedia {
				if m.PosterKey != "" {
					relKey = m.PosterKey
					contentType = "image/jpeg"
					etagSuffix = "poster"
				} else {
					return "", "", "", true, http.StatusNotFound, "video preview not available"
				}
			}
		case "poster":
			if m.PosterKey != "" {
				relKey = m.PosterKey
				contentType = "image/jpeg"
				etagSuffix = "poster"
			} else if m.ThumbKey != "" {
				relKey = m.ThumbKey
				contentType = "image/jpeg"
				etagSuffix = "m"
			} else {
				// NEVER fall through missing video poster to full MP4 bytes!
				return "", "", "", isVideoMedia, http.StatusNotFound, "poster not found"
			}
		}
		relKey = filepath.ToSlash(filepath.Clean(relKey))
		if strings.HasPrefix(relKey, "..") || strings.HasPrefix(relKey, "/") {
			return "", "", "", isVideoMedia, http.StatusBadRequest, "invalid media key"
		}
		return relKey, contentType, etagSuffix, isVideoMedia, 0, ""
	}

	relKey, contentType, etagSuffix, isVideoMedia, code, msg := resolveVariant(mf)
	if code != 0 {
		writeErr(w, code, msg)
		return
	}

	var f *os.File
	var ossResp *http.Response
	var ossHeadSize int64
	var ossHeadOK bool
	var ossRange416ContentRange string
	var ossRange416 bool

	xAccelPrefix := strings.TrimRight(strings.TrimSpace(s.cfg.XAccelMediaPrefix), "/")
	bypassAccel := r.Header.Get("X-Bypass-Accel") != "" && s.isTrustedProxyRequest(r)
	useXAccel := xAccelPrefix != "" && !bypassAccel

	// Always verify local disk existence before emitting X-Accel-Redirect so LRU-evicted
	// files cleanly fall back to OSS instead of making Nginx return 404.
	fullPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(relKey))
	if useXAccel {
		if _, stErr := os.Stat(fullPath); stErr != nil {
			if os.IsNotExist(stErr) && fromCache {
				if fresh, dbErr := s.store.GetMediaFile(r.Context(), fileID); dbErr == nil && fresh != nil {
					s.populateMediaURLs(fresh)
					s.mediaCache.Put(fresh)
					mf = fresh
					if rk2, ct2, es2, iv2, c2, m2 := resolveVariant(mf); c2 == 0 {
						relKey, contentType, etagSuffix, isVideoMedia = rk2, ct2, es2, iv2
						fullPath = filepath.Join(s.cfg.MediaDir, filepath.FromSlash(relKey))
						_, stErr = os.Stat(fullPath)
					} else {
						writeErr(w, c2, m2)
						return
					}
				}
			}
			if stErr != nil {
				// Local file missing (e.g., LRU evicted to OSS); fall back to Go direct/OSS streaming.
				useXAccel = false
			}
		}
	}

	if !useXAccel {
		var openErr error
		f, openErr = os.Open(fullPath)
		if openErr != nil && os.IsNotExist(openErr) && fromCache {
			if fresh, dbErr := s.store.GetMediaFile(r.Context(), fileID); dbErr == nil && fresh != nil {
				s.populateMediaURLs(fresh)
				s.mediaCache.Put(fresh)
				mf = fresh
				if rk2, ct2, es2, iv2, c2, m2 := resolveVariant(mf); c2 == 0 {
					relKey, contentType, etagSuffix, isVideoMedia = rk2, ct2, es2, iv2
					fullPath = filepath.Join(s.cfg.MediaDir, filepath.FromSlash(relKey))
					f, openErr = os.Open(fullPath)
				} else {
					writeErr(w, c2, m2)
					return
				}
			}
		}
		// Check OSS BEFORE falling back to local origPath so evicted _m/_x derivatives are served from OSS
		// instead of returning multi-MB originals!
		if openErr != nil && os.IsNotExist(openErr) {
			if ossStore := s.getMediaOSS(); ossStore != nil {
				if r.Method == http.MethodHead {
					if cl, ossCT, exists, hErr := ossStore.HeadObject(r.Context(), relKey); hErr == nil && exists {
						ossHeadSize = cl
						if ossCT != "" {
							contentType = ossCT
						}
						ossHeadOK = true
						openErr = nil
					} else if etagSuffix == "faststart" && mf.StorageKey != "" && mf.StorageKey != relKey {
						if cl2, ossCT2, exists2, hErr2 := ossStore.HeadObject(r.Context(), mf.StorageKey); hErr2 == nil && exists2 {
							ossHeadSize = cl2
							if ossCT2 != "" {
								contentType = ossCT2
							}
							relKey = mf.StorageKey
							etagSuffix = "orig"
							ossHeadOK = true
							openErr = nil
						}
					}
				} else {
					rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
					if resp, gErr := ossStore.GetObject(r.Context(), relKey, rangeHdr); gErr == nil && resp != nil {
						if resp.StatusCode >= 200 && resp.StatusCode < 300 {
							ossResp = resp
							openErr = nil
							// Opportunistically warm local SSD hot cache via singleflight + 8-slot semaphore for <=20MB objects.
							if mf.SizeBytes <= 20<<20 {
								absCopy := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(relKey))
								backfillFID := mf.FileID
								ossStore.TriggerLocalCacheBackfillWithCallback(relKey, absCopy, func() {
									if s.store != nil && backfillFID != "" {
										bctx, bcancel := context.WithTimeout(context.Background(), 3*time.Second)
										_ = s.store.MarkMediaLocalEvicted(bctx, backfillFID, false)
										bcancel()
									}
								})
							}
						} else if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
							ossRange416 = true
							ossRange416ContentRange = resp.Header.Get("Content-Range")
							resp.Body.Close()
							openErr = nil
						} else {
							resp.Body.Close()
						}
					}
					if ossResp == nil && !ossRange416 && etagSuffix == "faststart" && mf.StorageKey != "" && mf.StorageKey != relKey {
						if resp2, gErr2 := ossStore.GetObject(r.Context(), mf.StorageKey, rangeHdr); gErr2 == nil && resp2 != nil {
							if resp2.StatusCode >= 200 && resp2.StatusCode < 300 {
								ossResp = resp2
								openErr = nil
								relKey = mf.StorageKey
								contentType = mf.MimeType
								etagSuffix = "orig"
							} else if resp2.StatusCode == http.StatusRequestedRangeNotSatisfiable {
								ossRange416 = true
								ossRange416ContentRange = resp2.Header.Get("Content-Range")
								resp2.Body.Close()
								openErr = nil
							} else {
								resp2.Body.Close()
							}
						}
					}
				}
			}
		}
		// Only if OSS did not have the evicted _m/_x derivative, fall back to local origPath for non-video images.
		if openErr != nil && os.IsNotExist(openErr) && !isVideoMedia && (variant == "m" || variant == "x") && mf.StorageKey != "" {
			origKey := filepath.ToSlash(filepath.Clean(mf.StorageKey))
			if origKey != relKey && !strings.HasPrefix(origKey, "..") && !strings.HasPrefix(origKey, "/") {
				origPath := filepath.Join(s.cfg.MediaDir, filepath.FromSlash(origKey))
				if fOrig, errOrig := os.Open(origPath); errOrig == nil {
					f = fOrig
					openErr = nil
					relKey = origKey
					contentType = mf.MimeType
					etagSuffix = "orig"
				}
			}
		}
		if openErr != nil {
			writeErr(w, http.StatusNotFound, "media object missing")
			return
		}
		if f != nil {
			defer f.Close()
		}
		if ossResp != nil {
			defer ossResp.Body.Close()
		}
	}

	if ossRange416 {
		if ossRange416ContentRange != "" {
			w.Header().Set("Content-Range", ossRange416ContentRange)
		}
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}

	etagHash := mf.SHA256
	if etagHash == "" {
		etagHash = mf.FileID
	}
	etag := fmt.Sprintf("\"%s-%s\"", etagHash, etagSuffix)

	// Layer 3B: CDN-compliant Cache-Control:
	// - Short 30s TTL for >4MB videos on default/orig variant while async FastStart transcode is pending
	//   so ESA CDN never poisons a 7-day immutable cache with pre-transcode moov-at-end bytes!
	// - 7d immutable for all other signed URLs (including explicit variant="raw" which is immutable forever).
	// - private, no-store for token-only requests to prevent CDN cross-user cache leakage.
	if hasValidSig {
		if variant == "" && isVideoMedia && !mf.FastStartReady && mf.SizeBytes > 4<<20 {
			w.Header().Set("Cache-Control", "public, max-age=30")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
		}
	} else {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Content-SHA256", mf.SHA256)
	w.Header().Set("X-Media-Variant", etagSuffix)
	if isDangerousInlineFile(contentType, mf.FileName) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Content-Disposition", BuildContentDisposition("attachment", mf.FileName))
	} else if isExplicitDownload {
		w.Header().Set("Content-Disposition", BuildContentDisposition("attachment", mf.FileName))
	} else {
		w.Header().Set("Content-Disposition", BuildContentDisposition("inline", mf.FileName))
	}

	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" && (inm == etag || inm == "W/"+etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	// Layer 3C: Optional Nginx X-Accel-Redirect kernel sendfile() zero-copy offloading
	if useXAccel {
		w.Header().Set("X-Accel-Redirect", xAccelPrefix+"/"+strings.TrimLeft(relKey, "/"))
		w.WriteHeader(http.StatusOK)
		return
	}

	// Layer 3D: OSS HEAD fast-path (no GET body fetched from OSS)
	if ossHeadOK {
		if ossHeadSize > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(ossHeadSize, 10))
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	// Layer 3E: Stream directly from OSS when local hot cache was evicted
	if ossResp != nil {
		if cr := ossResp.Header.Get("Content-Range"); cr != "" {
			w.Header().Set("Content-Range", cr)
		}
		if cl := ossResp.Header.Get("Content-Length"); cl != "" {
			w.Header().Set("Content-Length", cl)
		}
		w.WriteHeader(ossResp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, ossResp.Body)
		}
		return
	}

	// Layer 2: Direct HTTP 206 Partial Content Range streaming via http.ServeContent
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	http.ServeContent(w, r, SanitizeFilename(mf.FileName), st.ModTime(), f)
}

func init() {
	_ = mime.AddExtensionType(".wasm", "application/wasm")
	_ = mime.AddExtensionType(".avif", "image/avif")
	_ = mime.AddExtensionType(".tgs", "application/x-tgsticker")
}

// compareSemver returns >0 if remote > current, 0 if equal, <0 if remote < current.
func compareSemver(remote, current string) int {
	parse := func(v string) [3]int {
		v = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V"))
		if idx := strings.IndexAny(v, "-+"); idx >= 0 {
			v = v[:idx]
		}
		var out [3]int
		parts := strings.Split(v, ".")
		for i := 0; i < 3 && i < len(parts); i++ {
			n, _ := strconv.Atoi(strings.TrimSpace(parts[i]))
			out[i] = n
		}
		return out
	}
	a := parse(remote)
	b := parse(current)
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			if a[i] > b[i] {
				return 1
			}
			return -1
		}
	}
	return 0
}

func (s *Server) readWebDistVersion() (string, string) {
	dir := strings.TrimSpace(s.cfg.WebDistDir)
	if dir == "" {
		if info, err := os.Stat("./web_dist"); err == nil && info.IsDir() {
			dir = "./web_dist"
		}
	}
	if dir == "" {
		return "", ""
	}
	raw, err := os.ReadFile(filepath.Join(dir, "fdb-version.json"))
	if err != nil {
		return "", ""
	}
	var meta struct {
		Version   string `json:"version"`
		Changelog string `json:"changelog"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", ""
	}
	return strings.TrimSpace(meta.Version), strings.TrimSpace(meta.Changelog)
}

func (s *Server) handleUpdaterCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	platform := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("platform")))
	if platform == "" {
		platform = "windows"
	}
	curVer := strings.TrimSpace(r.URL.Query().Get("version"))
	curCode, _ := strconv.Atoi(r.URL.Query().Get("version_code"))

	latest, err := s.store.GetLatestRelease(r.Context(), platform)
	if platform == "web" {
		diskVer, diskLog := s.readWebDistVersion()
		if diskVer != "" && (err != nil || latest == nil || compareSemver(diskVer, latest.VersionName) > 0) {
			latest = &models.AppRelease{
				Platform:    "web",
				VersionName: diskVer,
				VersionCode: 0,
				DownloadURL: "/",
				Changelog:   diskLog,
				PublishedAt: time.Now(),
			}
			err = nil
		}
	}
	if err != nil || latest == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"has_update":      false,
			"platform":        platform,
			"current_version": curVer,
		})
		return
	}

	hasUpdate := false
	if curVer != "" && latest.VersionName != "" {
		hasUpdate = compareSemver(latest.VersionName, curVer) > 0
	} else {
		hasUpdate = latest.VersionCode > curCode
	}

	resolvedRelease := *latest
	resolvedRelease.DownloadURL = s.resolvePublicDownloadURL(r, resolvedRelease.DownloadURL)
	if resolvedRelease.FallbackURL != "" {
		resolvedRelease.FallbackURL = s.resolvePublicDownloadURL(r, resolvedRelease.FallbackURL)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"has_update":      hasUpdate,
		"platform":        platform,
		"current_version": curVer,
		"latest":          &resolvedRelease,
		"release":         resolvedRelease,
		"version_name":    resolvedRelease.VersionName,
		"version_code":    resolvedRelease.VersionCode,
		"download_url":    resolvedRelease.DownloadURL,
		"fallback_url":    resolvedRelease.FallbackURL,
		"release_notes":   resolvedRelease.Changelog,
		"sha256":          resolvedRelease.SHA256,
	})
}

func (s *Server) handleAdminListUsers(w http.ResponseWriter, r *http.Request) {
	s.handleAdminListUsersCRM(w, r)
}

func (s *Server) handleAdminCreateUser(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Username       string `json:"username"`
		Phone          string `json:"phone"`
		Nickname       string `json:"nickname"`
		Password       string `json:"password"`
		Role           string `json:"role"`
		Bio            string `json:"bio"`
		BindAdminUID   string `json:"bind_admin_uid"`
		JoinGroupID    string `json:"join_group_id"`
		UsernameLocked bool   `json:"username_locked"`
		AdminRemark    string `json:"admin_remark"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	username := strings.TrimSpace(req.Username)
	password := strings.TrimSpace(req.Password)
	if username == "" || len(password) < 6 {
		writeErr(w, http.StatusBadRequest, "用户名不能为空且密码至少 6 位")
		return
	}
	if !models.IsValidUsername(username) {
		writeErr(w, http.StatusBadRequest, "用户名须以字母开头，长度 5-32 位，仅支持字母、数字和下划线")
		return
	}
	nickname := strings.TrimSpace(req.Nickname)
	if nickname == "" {
		nickname = username
	}
	role := strings.TrimSpace(req.Role)
	switch role {
	case models.RoleSuperAdmin:
		if claims == nil || claims.Role != models.RoleSuperAdmin {
			writeErr(w, http.StatusForbidden, "仅超级管理员可创建超级管理员账号")
			return
		}
	case models.RoleAdmin:
		if claims == nil || claims.Role != models.RoleSuperAdmin {
			writeErr(w, http.StatusForbidden, "仅超级管理员可创建管理员账号")
			return
		}
	default:
		role = models.RoleMember
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	u := &models.User{
		UID:            "u_" + randomHex(6),
		Username:       username,
		Phone:          strings.TrimSpace(req.Phone),
		Nickname:       nickname,
		Bio:            strings.TrimSpace(req.Bio),
		PasswordHash:   string(hash),
		Role:           role,
		Status:         "active",
		OnlinePrivacy:  "everyone",
		UsernameLocked: req.UsernameLocked,
		AdminRemark:    strings.TrimSpace(req.AdminRemark),
	}
	if err := s.store.CreateUser(r.Context(), u); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, http.StatusConflict, "用户名已存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if strings.TrimSpace(req.AdminRemark) != "" {
		rem := strings.TrimSpace(req.AdminRemark)
		_, _ = s.store.AdminUpdateUserExtra(r.Context(), u.UID, models.AdminUserExtraPatch{AdminRemark: &rem})
	}
	if models.IsAdminRole(u.Role) {
		if inv, err := s.store.EnsureAdminInviteCode(r.Context(), u.UID); err == nil && inv != nil {
			u.PersonalInviteCode = inv.Code
		}
	}
	if bindUID := strings.TrimSpace(req.BindAdminUID); bindUID != "" && bindUID != u.UID {
		_ = s.store.AddFriend(r.Context(), u.UID, bindUID, "")
		_ = s.store.AddFriend(r.Context(), bindUID, u.UID, "")
	}
	if gid := strings.TrimSpace(req.JoinGroupID); gid != "" {
		if err := s.store.AddGroupMembers(r.Context(), gid, []string{u.UID}); err == nil {
			if grp, err := s.store.GetGroup(r.Context(), gid); err == nil && grp != nil {
				_ = s.hub.UpsertChannel(r.Context(), gid, models.ChannelTypeGroup, grp.MemberUIDs)
			}
		}
	}
	s.recordAdminAction(r, "create_user", "user", u.UID, map[string]any{
		"username": u.Username, "role": u.Role, "bind_admin_uid": req.BindAdminUID, "join_group_id": req.JoinGroupID,
	})
	writeJSON(w, http.StatusCreated, map[string]any{
		"user":                 u,
		"initial_password":     password,
		"personal_invite_code": u.PersonalInviteCode,
	})
}

func (s *Server) handleAdminListInvites(w http.ResponseWriter, r *http.Request) {
	invs, err := s.store.ListInviteCodes(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invites": invs})
}

func (s *Server) handleAdminCreateInvite(w http.ResponseWriter, r *http.Request) {
	claims := getClaims(r.Context())
	var req struct {
		Code      string `json:"code"`
		OwnerUID  string `json:"owner_uid"`
		MaxUses   int    `json:"max_uses"`
		ValidDays int    `json:"valid_days"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	ownerUID := strings.TrimSpace(req.OwnerUID)
	if ownerUID == "" {
		ownerUID = claims.UID
	}
	owner, err := s.store.GetUserByUID(r.Context(), ownerUID)
	if err != nil || owner == nil || !models.IsAdminRole(owner.Role) {
		writeErr(w, http.StatusForbidden, "仅可为管理员账号生成专属邀请码")
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.Code))
	if code == "" {
		code = randomSixDigits()
	}
	if req.MaxUses <= 0 {
		req.MaxUses = 999999
	}
	var exp *time.Time
	if req.ValidDays > 0 {
		t := time.Now().Add(time.Duration(req.ValidDays) * 24 * time.Hour)
		exp = &t
	}
	inv := &models.InviteCode{
		Code:          code,
		CreatedBy:     owner.UID,
		OwnerUsername: owner.Username,
		OwnerNickname: owner.Nickname,
		MaxUses:       req.MaxUses,
		Enabled:       true,
		ExpiresAt:     exp,
	}
	if err := s.store.CreateInviteCode(r.Context(), inv); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"invite": inv})
}

func (s *Server) handleAdminGetSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": s.adminViewSettings(settings)})
}

func (s *Server) handleAdminUpdateSettings(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	cur, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Merge partial JSON onto current settings so updating policies doesn't zero out features
	var patch struct {
		RegistrationMode            *string         `json:"registration_mode"`
		AntiRecallPolicy            *string         `json:"anti_recall_policy"`
		AntiRecallMode              *string         `json:"anti_recall_mode"`
		BroadcastPolicy             *string         `json:"broadcast_policy"`
		AdminBypassFlags            *bool           `json:"admin_bypass_flags"`
		InviteGreetingTemplate      *string         `json:"invite_greeting_template"`
		Features                    json.RawMessage `json:"features"`
		TranslateAPIURL             *string         `json:"translate_api_url"`
		TranslateAPIKey             *string         `json:"translate_api_key"`
		TranslateModel              *string         `json:"translate_model"`
		GroupMessageRetentionDays   *int            `json:"group_message_retention_days"`
		PrivateMessageRetentionDays *int            `json:"private_message_retention_days"`
		SMSEnabled                  *bool           `json:"sms_enabled"`
		SMSGatewayURL               *string         `json:"sms_gateway_url"`
		SMSStatusURL                *string         `json:"sms_status_url"`
		SMSCallURL                  *string         `json:"sms_call_url"`
		SMSUserID                   *string         `json:"sms_userid"`
		SMSAccount                  *string         `json:"sms_account"`
		SMSPassword                 *string         `json:"sms_password"`
		SMSTemplate                 *string         `json:"sms_template"`
		SMSExtNo                    *string         `json:"sms_extno"`
		LoginLogoTgsURL             *string         `json:"login_logo_tgs_url"`
		VoiceCallPolicy             *string         `json:"voice_call_policy"`
		MediaCDNURLs                *[]string       `json:"media_cdn_urls"`
		MediaCDNDirectOSSEnabled    *bool           `json:"media_cdn_direct_oss_enabled"`
		StoryDailyLimit             *int            `json:"story_daily_limit"`
		StoryMaxVideoSec            *int            `json:"story_max_video_sec"`
		StoryArchiveRetentionDays   *int            `json:"story_archive_retention_days"`
		StoryDefaultNoForwards      *bool           `json:"story_default_noforwards"`
		EnableScreenshotNotify      *bool           `json:"enable_screenshot_notify"`
		DirectOSSUploadEnabled      *bool           `json:"direct_oss_upload_enabled"`
		OSSUploadEndpoint           *string         `json:"oss_upload_endpoint"`
	}
	if err := json.Unmarshal(rawBody, &patch); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if patch.RegistrationMode != nil && *patch.RegistrationMode != "" {
		cur.RegistrationMode = *patch.RegistrationMode
	}
	antiRecallModeExplicit := false
	antiRecallModeSetToAllowNormal := false
	if patch.AntiRecallMode != nil && strings.TrimSpace(*patch.AntiRecallMode) != "" {
		normMode := models.NormalizeAntiRecallMode(*patch.AntiRecallMode)
		cur.AntiRecallMode = normMode
		cur.Features.AntiRecallMode = normMode
		antiRecallModeExplicit = true
		if normMode == models.AntiRecallModeAllowNormal {
			antiRecallModeSetToAllowNormal = true
		}
		if patch.AntiRecallPolicy == nil {
			if normMode == models.AntiRecallModeAllowNormal {
				cur.AntiRecallPolicy = models.PolicyDisabled
			} else if cur.AntiRecallPolicy == models.PolicyDisabled || cur.AntiRecallPolicy == "" {
				cur.AntiRecallPolicy = models.PolicyAllUsers
			}
		}
	}
	if patch.AntiRecallPolicy != nil && *patch.AntiRecallPolicy != "" {
		cur.AntiRecallPolicy = *patch.AntiRecallPolicy
		if !antiRecallModeExplicit {
			if strings.EqualFold(cur.AntiRecallPolicy, models.PolicyDisabled) {
				cur.AntiRecallMode = models.AntiRecallModeAllowNormal
				cur.Features.AntiRecallMode = models.AntiRecallModeAllowNormal
				antiRecallModeSetToAllowNormal = true
			} else if cur.AntiRecallMode == models.AntiRecallModeAllowNormal {
				cur.AntiRecallMode = models.AntiRecallModeKeepWithNotice
				cur.Features.AntiRecallMode = models.AntiRecallModeKeepWithNotice
			}
		}
	}
	if patch.BroadcastPolicy != nil && *patch.BroadcastPolicy != "" {
		cur.BroadcastPolicy = *patch.BroadcastPolicy
	}
	if patch.AdminBypassFlags != nil {
		cur.AdminBypassFlags = *patch.AdminBypassFlags
	}
	if patch.InviteGreetingTemplate != nil && strings.TrimSpace(*patch.InviteGreetingTemplate) != "" {
		cur.InviteGreetingTemplate = strings.TrimSpace(*patch.InviteGreetingTemplate)
	}
	if patch.TranslateAPIURL != nil {
		u, err := s.validateAdminExternalURL(*patch.TranslateAPIURL, "翻译 API 地址")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cur.TranslateAPIURL = u
	}
	if patch.TranslateAPIKey != nil {
		trimmedKey := strings.TrimSpace(*patch.TranslateAPIKey)
		if trimmedKey != "" && !strings.Contains(trimmedKey, "***") {
			cur.TranslateAPIKey = trimmedKey
		}
	}
	if patch.TranslateModel != nil {
		cur.TranslateModel = strings.TrimSpace(*patch.TranslateModel)
	}
	if patch.GroupMessageRetentionDays != nil {
		days := *patch.GroupMessageRetentionDays
		if days < 0 {
			days = 0
		}
		cur.GroupMessageRetentionDays = days
	}
	if patch.PrivateMessageRetentionDays != nil {
		days := *patch.PrivateMessageRetentionDays
		if days < 0 {
			days = 0
		}
		cur.PrivateMessageRetentionDays = days
	}
	if patch.SMSEnabled != nil {
		cur.SMSEnabled = *patch.SMSEnabled
	}
	if patch.SMSGatewayURL != nil {
		u, err := s.validateAdminExternalURL(*patch.SMSGatewayURL, "短信网关地址")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cur.SMSGatewayURL = u
	}
	if patch.SMSStatusURL != nil {
		u, err := s.validateAdminExternalURL(*patch.SMSStatusURL, "短信状态回调地址")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cur.SMSStatusURL = u
	}
	if patch.SMSCallURL != nil {
		u, err := s.validateAdminExternalURL(*patch.SMSCallURL, "语音通知网关地址")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cur.SMSCallURL = u
	}
	if patch.SMSUserID != nil {
		cur.SMSUserID = strings.TrimSpace(*patch.SMSUserID)
	}
	if patch.SMSAccount != nil {
		cur.SMSAccount = strings.TrimSpace(*patch.SMSAccount)
	}
	if patch.SMSPassword != nil && strings.TrimSpace(*patch.SMSPassword) != "" {
		cur.SMSPassword = strings.TrimSpace(*patch.SMSPassword)
	}
	if patch.SMSTemplate != nil {
		cur.SMSTemplate = strings.TrimSpace(*patch.SMSTemplate)
	}
	if patch.SMSExtNo != nil {
		cur.SMSExtNo = strings.TrimSpace(*patch.SMSExtNo)
	}
	if patch.LoginLogoTgsURL != nil {
		cur.LoginLogoTgsURL = strings.TrimSpace(*patch.LoginLogoTgsURL)
	}
	if patch.MediaCDNURLs != nil {
		cur.MediaCDNURLs = normalizeCDNURLs(*patch.MediaCDNURLs)
	}
	if patch.MediaCDNDirectOSSEnabled != nil {
		cur.MediaCDNDirectOSSEnabled = *patch.MediaCDNDirectOSSEnabled
	}
	if patch.DirectOSSUploadEnabled != nil {
		v := *patch.DirectOSSUploadEnabled
		cur.DirectOSSUploadEnabled = &v
	}
	if patch.OSSUploadEndpoint != nil {
		validated, epErr := ValidateOSSUploadEndpoint(*patch.OSSUploadEndpoint)
		if epErr != nil {
			writeErr(w, http.StatusBadRequest, "OSS 直传加速节点无效："+epErr.Error())
			return
		}
		cur.OSSUploadEndpoint = validated
	}
	if patch.StoryDailyLimit != nil {
		cur.StoryDailyLimit = models.ClampStoryDailyLimit(*patch.StoryDailyLimit)
	}
	if patch.StoryMaxVideoSec != nil {
		cur.StoryMaxVideoSec = models.ClampStoryMaxVideoSec(*patch.StoryMaxVideoSec)
	}
	if patch.StoryArchiveRetentionDays != nil {
		cur.StoryArchiveRetentionDays = models.ClampStoryArchiveRetentionDays(*patch.StoryArchiveRetentionDays)
	}
	if patch.StoryDefaultNoForwards != nil {
		cur.StoryDefaultNoForwards = *patch.StoryDefaultNoForwards
	}
	screenshotNotifyExplicit := false
	if patch.EnableScreenshotNotify != nil {
		v := *patch.EnableScreenshotNotify
		cur.EnableScreenshotNotify = &v
		cur.Features.EnableScreenshotNotify = v
		screenshotNotifyExplicit = true
	}
	policyExplicit := false
	if patch.VoiceCallPolicy != nil && strings.TrimSpace(*patch.VoiceCallPolicy) != "" {
		norm := models.NormalizeVoiceCallPolicy(*patch.VoiceCallPolicy)
		cur.VoiceCallPolicy = norm
		cur.Features.VoiceCallPolicy = norm
		cur.Features.AllowVoiceCall = norm == models.VoiceCallPolicyAllUsers
		policyExplicit = true
	}
	allowRecallExplicitFalse := false
	if len(patch.Features) > 0 && string(patch.Features) != "null" {
		mergedFeat := cur.Features
		if err := json.Unmarshal(patch.Features, &mergedFeat); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid features payload")
			return
		}
		var featKeys map[string]json.RawMessage
		_ = json.Unmarshal(patch.Features, &featKeys)
		if rawARecall, hasARecall := featKeys["allow_message_recall"]; hasARecall {
			var explicitRecall bool
			if err := json.Unmarshal(rawARecall, &explicitRecall); err == nil && !explicitRecall {
				allowRecallExplicitFalse = true
			}
		}
		if !policyExplicit {
			if rawPol, hasPol := featKeys["voice_call_policy"]; hasPol && len(rawPol) > 0 && string(rawPol) != `""` && string(rawPol) != "null" {
				norm := models.NormalizeVoiceCallPolicy(mergedFeat.VoiceCallPolicy)
				cur.VoiceCallPolicy = norm
				mergedFeat.VoiceCallPolicy = norm
				mergedFeat.AllowVoiceCall = norm == models.VoiceCallPolicyAllUsers
			} else if _, hasAllow := featKeys["allow_voice_call"]; hasAllow {
				if mergedFeat.AllowVoiceCall {
					cur.VoiceCallPolicy = models.VoiceCallPolicyAllUsers
					mergedFeat.VoiceCallPolicy = models.VoiceCallPolicyAllUsers
				} else if cur.VoiceCallPolicy == models.VoiceCallPolicyAdminToMember {
					// Preserve admin_to_member when unrelated feature toggles re-submit allow_voice_call=false with omitted voice_call_policy.
					mergedFeat.VoiceCallPolicy = models.VoiceCallPolicyAdminToMember
				} else {
					cur.VoiceCallPolicy = models.VoiceCallPolicyDisabled
					mergedFeat.VoiceCallPolicy = models.VoiceCallPolicyDisabled
				}
			}
		} else {
			mergedFeat.VoiceCallPolicy = cur.VoiceCallPolicy
			mergedFeat.AllowVoiceCall = cur.VoiceCallPolicy == models.VoiceCallPolicyAllUsers
		}
		if !antiRecallModeExplicit {
			if rawAR, hasAR := featKeys["anti_recall_mode"]; hasAR && len(rawAR) > 0 && string(rawAR) != `""` && string(rawAR) != "null" {
				normMode := models.NormalizeAntiRecallMode(mergedFeat.AntiRecallMode)
				cur.AntiRecallMode = normMode
				mergedFeat.AntiRecallMode = normMode
				if normMode == models.AntiRecallModeAllowNormal {
					antiRecallModeSetToAllowNormal = true
				}
				if patch.AntiRecallPolicy == nil {
					if normMode == models.AntiRecallModeAllowNormal {
						cur.AntiRecallPolicy = models.PolicyDisabled
					} else if cur.AntiRecallPolicy == "" || strings.EqualFold(cur.AntiRecallPolicy, models.PolicyDisabled) {
						cur.AntiRecallPolicy = models.PolicyAllUsers
					}
				}
			}
		} else {
			mergedFeat.AntiRecallMode = cur.AntiRecallMode
		}
		if !screenshotNotifyExplicit {
			if _, hasSN := featKeys["enable_screenshot_notify"]; hasSN {
				v := mergedFeat.EnableScreenshotNotify
				cur.EnableScreenshotNotify = &v
			} else {
				mergedFeat.EnableScreenshotNotify = models.EffectiveEnableScreenshotNotify(cur)
			}
		} else {
			mergedFeat.EnableScreenshotNotify = models.EffectiveEnableScreenshotNotify(cur)
		}
		cur.Features = mergedFeat
	}
	// Round 26: When anti_recall_mode is explicitly switched back to allow_normal and
	// allow_message_recall was not explicitly set to false in the same request, automatically
	// restore AllowMessageRecall=true so admins are never locked out of normal recall after
	// applying batch-disable presets.
	if antiRecallModeSetToAllowNormal && !allowRecallExplicitFalse {
		cur.Features.AllowMessageRecall = true
	}
	// Ensure anti_recall_policy is never left "disabled" when anti_recall_mode != allow_normal.
	if models.EffectiveAntiRecallMode(cur) != models.AntiRecallModeAllowNormal &&
		(cur.AntiRecallPolicy == "" || strings.EqualFold(cur.AntiRecallPolicy, models.PolicyDisabled)) {
		cur.AntiRecallPolicy = models.PolicyAllUsers
	}
	if err := s.store.UpdateSettings(r.Context(), cur); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated, _ := s.store.GetSettings(r.Context())
	pubSettings := redactedSettings(updated)
	pubSettings.SMSEnabled = resolveSMSConfig(updated, s.cfg).Enabled
	s.recordAdminAction(r, "update_settings", "system", "settings", pubSettings)

	// Push live config.updated to ALL connected clients for <1s real-time UI sync (secrets redacted!)
	s.broadcastConfigUpdated(r.Context(), updated)

	writeJSON(w, http.StatusOK, map[string]any{"settings": s.adminViewSettings(updated)})
}

func (s *Server) handleAdminRecalledAudit(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	channelID := strings.TrimSpace(r.URL.Query().Get("channel_id"))
	msgs, total, err := s.store.ListRecalledMessagesPaginated(r.Context(), q, channelID, limit, offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hydrateAuditMessagesMedia(r.Context(), msgs)
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":          msgs,
		"recalled_messages": msgs,
		"total":             total,
		"limit":             limit,
		"offset":            offset,
	})
}

func (s *Server) handleAdminCreateRelease(w http.ResponseWriter, r *http.Request) {
	var req models.AppRelease
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Platform = strings.ToLower(strings.TrimSpace(req.Platform))
	switch req.Platform {
	case "web", "windows", "macos", "linux", "android", "ios":
	default:
		writeErr(w, http.StatusBadRequest, "platform must be web, windows, macos, linux, android or ios")
		return
	}
	req.VersionName = strings.TrimSpace(req.VersionName)
	req.DownloadURL = s.resolvePublicDownloadURL(r, req.DownloadURL)
	if strings.TrimSpace(req.FallbackURL) != "" {
		req.FallbackURL = s.resolvePublicDownloadURL(r, req.FallbackURL)
	}
	req.SHA256 = strings.TrimSpace(req.SHA256)
	if err := s.store.CreateRelease(r.Context(), &req); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordAdminAction(r, "publish_release", "release", req.Platform+":"+req.VersionName, req)
	if s.hub != nil {
		payload, _ := json.Marshal(map[string]any{
			"platform": req.Platform,
			"release":  req,
		})
		s.hub.BroadcastAll(wshub.Event{
			Type:      "app.update_available",
			Payload:   payload,
			Timestamp: time.Now().UnixMilli(),
		})
	}
	writeJSON(w, http.StatusCreated, map[string]any{"release": req, "broadcasted": true})
}

func dedupStrings(in []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
