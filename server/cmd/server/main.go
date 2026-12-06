package main

import (
	"context"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"fadianbao/server/internal/api"
	"fadianbao/server/internal/config"
	"fadianbao/server/internal/store"
	"fadianbao/server/internal/wukong"
)

func main() {
	cfg := config.Load()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var st store.Store
	if cfg.DatabaseURL != "" {
		pg, err := store.NewPostgresStore(ctx, cfg.DatabaseURL)
		if err != nil {
			log.Fatalf("connect postgres failed: %v", err)
		}
		st = pg
	} else {
		log.Println("DATABASE_URL not set; running with in-memory store (dev mode)")
		st = store.NewMemoryStore()
	}
	defer st.Close()

	if err := st.InitSchema(ctx); err != nil {
		log.Fatalf("init schema failed: %v", err)
	}

	wk := wukong.NewClient(cfg.WuKongAPIURL)
	srv := api.NewServer(cfg, st, wk)
	if err := srv.EnsureDefaultAdmin(ctx); err != nil {
		log.Fatalf("ensure default admin failed: %v", err)
	}

	httpSrv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	go srv.StartScheduler(ctx)

	go func() {
		log.Printf("发电报 im-api v2.2.0 listening on :%s (Cluster=%s WuKongIM=%s RateLimit=%v)",
			cfg.Port, cfg.ClusterID, cfg.WuKongAPIURL, cfg.RateLimitEnabled)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}
