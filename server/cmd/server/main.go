package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/mtproto"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wukong"

	"github.com/coder/websocket"
)

// realIPNetConn wraps websocket.NetConn so MTProto handlers see the true client IP
// extracted via trusted proxy headers instead of 127.0.0.1 / proxy loopback.
type realIPNetConn struct {
	net.Conn
	remoteAddr net.Addr
}

func (c *realIPNetConn) RemoteAddr() net.Addr {
	if c.remoteAddr != nil {
		return c.remoteAddr
	}
	return c.Conn.RemoteAddr()
}

type staticIPAddr string

func (a staticIPAddr) Network() string { return "tcp" }
func (a staticIPAddr) String() string  { return string(a) }

func main() {
	cfg := config.Load()
	if strings.TrimSpace(cfg.JWTSecret) == "" || cfg.JWTSecret == "fadianbao-dev-secret-change-in-production" {
		log.Println("WARNING: JWT_SECRET is using the built-in development default! Set a strong random JWT_SECRET in production.")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var st store.Store
	var memStore *store.MemoryStore
	if cfg.DatabaseURL != "" {
		pg, err := store.NewPostgresStore(ctx, cfg.DatabaseURL)
		if err != nil {
			log.Fatalf("connect postgres failed: %v", err)
		}
		st = pg
		log.Println("Connected to PostgreSQL storage")
	} else {
		memStore = store.NewMemoryStore()
		if cfg.DataFile != "" {
			if err := memStore.EnableSnapshot(cfg.DataFile); err != nil {
				log.Printf("warn: load snapshot %s failed: %v", cfg.DataFile, err)
			} else {
				log.Printf("Using atomic snapshot persistence at %s", cfg.DataFile)
			}
			go memStore.StartSnapshotLoop(ctx)
		} else {
			log.Println("DATABASE_URL/DATA_FILE not set; running in-memory store")
		}
		st = memStore
	}
	defer st.Close()

	if err := st.InitSchema(ctx); err != nil {
		log.Fatalf("init schema failed: %v", err)
	}

	var wk wukong.Messenger
	if cfg.WuKongAPIURL != "" {
		wk = wukong.NewClient(cfg.WuKongAPIURL)
	}
	srv := api.NewServer(cfg, st, wk)
	srv.SetBuiltinStickers(mtproto.BuiltinStickersFS(), mtproto.BuiltinStickerPacksForAPI)
	if apns := api.NewAPNSSender(cfg); apns != nil {
		srv.SetAPNSSender(apns)
		log.Println("Apple APNs HTTP/2 VoIP/Alert push sender initialized")
	}
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		log.Fatalf("ensure default admin failed: %v", err)
	}
	if err := srv.EnsureTestAccounts(ctx); err != nil {
		log.Fatalf("ensure test accounts failed: %v", err)
	}

	var mtGW *mtproto.Gateway
	if cfg.MTProtoListenAddr != "" {
		gw, err := mtproto.NewGateway(cfg, st, srv.Hub(), srv, nil)
		if err != nil {
			log.Fatalf("init MTProto 2.0 gateway failed: %v", err)
		}
		mtGW = gw
		srv.SetMTProtoOnlineCounter(gw.OnlineUserCount)
		srv.SetQRLoginBridge(gw)
		srv.SetInspectorHooks(api.InspectorHooks{
			CheckBuiltinStickers:     gw.CheckBuiltinStickersIntegrity,
			ReloadIDMap:              gw.ReloadIDMap,
			RefreshRoutes:            gw.ReloadSignedRoutesNow,
			SweepUploadTemps:         gw.SweepStaleUploadsNow,
			DeterministicFileID:      mtproto.DeterministicFileID,
			ProbeMTProtoFraming:      mtproto.ProbeMTProtoFramingLoopback,
			ProbeTextParity:          gw.ProbeTextParity,
			ProbeReconnectDeviceMeta: gw.ProbeReconnectDeviceMeta,
		})
		srv.SetMTProtoWSHandler(func(w http.ResponseWriter, r *http.Request) {
			clientIP := srv.ClientIPFromRequest(r)
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				InsecureSkipVerify: true,
			})
			if err != nil {
				return
			}
			c.SetReadLimit(8 << 20)
			var netConn net.Conn = websocket.NetConn(ctx, c, websocket.MessageBinary)
			if clientIP != "" {
				addrStr := clientIP
				if strings.Contains(clientIP, ":") && !strings.HasPrefix(clientIP, "[") {
					addrStr = "[" + clientIP + "]"
				}
				netConn = &realIPNetConn{Conn: netConn, remoteAddr: staticIPAddr(addrStr + ":0")}
			}
			gw.HandleRawConn(ctx, netConn)
		})
		go gw.StartRouteReloader(ctx)
		go func() {
			if err := gw.ListenAndServe(ctx, cfg.MTProtoListenAddr); err != nil {
				log.Fatalf("MTProto 2.0 gateway error: %v", err)
			}
		}()
	}

	httpSrv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	go srv.StartScheduler(ctx)
	go srv.StartExpirySweeper(ctx)
	go srv.StartInspectorLoop(ctx)
	go srv.StartHousekeepingLoop(ctx)
	go srv.StartLocalMediaCacheEvictionLoop(ctx)
	go srv.StartOSSRetryLoop(ctx)

	go func() {
		engine := "builtin-ws"
		if cfg.WuKongAPIURL != "" {
			engine = "wukongim:" + cfg.WuKongAPIURL
		}
		log.Printf("发电报 im-api v%s listening on :%s (Cluster=%s Engine=%s MTProto=%s AdminUI=/admin/ WS=/ws MTProtoWS=/mtproto-ws SeedTests=%v)",
			models.ServerVersion, cfg.Port, cfg.ClusterID, engine, cfg.MTProtoListenAddr, cfg.SeedTestAccounts)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	srv.Shutdown()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	if mtGW != nil {
		mtGW.Close()
	}
}
