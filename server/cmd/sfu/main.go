package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fadianbao/server/internal/sfu"
)

func envString(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("warn: invalid %s=%q, using default %d", key, v, fallback)
		return fallback
	}
	return n
}

func main() {
	controlAddr := envString("SFU_CONTROL_ADDR", sfu.DefaultControlAddr)
	mediaPort := envInt("SFU_MEDIA_PORT", sfu.DefaultMediaPort)
	publicIP := strings.TrimSpace(os.Getenv("SFU_PUBLIC_IP"))
	sharedSecret := strings.TrimSpace(os.Getenv("SFU_SHARED_SECRET"))
	maxVoice := envInt("SFU_MAX_VOICE_PER_ROOM", sfu.DefaultMaxVoicePerRoom)
	maxVideo := envInt("SFU_MAX_VIDEO_PER_ROOM", sfu.DefaultMaxVideoPerRoom)
	eventWebhookURL := strings.TrimSpace(os.Getenv("SFU_EVENT_WEBHOOK_URL"))

	if sharedSecret == "" {
		log.Println("WARNING: SFU_SHARED_SECRET is empty! Set a strong random SFU_SHARED_SECRET in production.")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	webhook := sfu.NewEventWebhookDispatcher(ctx, sfu.EventWebhookConfig{
		URL:          eventWebhookURL,
		SharedSecret: sharedSecret,
	})

	engine, err := sfu.NewEngine(sfu.EngineConfig{
		MediaPort:       mediaPort,
		PublicIP:        publicIP,
		MaxVoicePerRoom: maxVoice,
		MaxVideoPerRoom: maxVideo,
		OnPeerEvent: func(ev sfu.PeerEvent) {
			log.Printf("sfu event: type=%s room=%s peer=%s muted=%v speaking=%v video=%v pres=%v reason=%s",
				ev.Type, ev.RoomID, ev.PeerID, ev.Muted, ev.Speaking, ev.HasVideo, ev.HasPresentation, ev.Reason)
			if webhook != nil {
				webhook.Dispatch(ev)
			}
		},
	})
	if err != nil {
		if webhook != nil {
			webhook.Close(0)
		}
		log.Fatalf("init fadianbao-sfu engine failed: %v", err)
	}

	httpCtrl := sfu.NewHTTPServer(engine, sfu.HTTPServerConfig{
		SharedSecret: sharedSecret,
	})

	srv := &http.Server{
		Addr:              controlAddr,
		Handler:           httpCtrl.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("fadianbao-sfu v%s listening control=%s media_udp=%d media_tcp=%d public_ip=%q max_voice=%d max_video=%d webhook=%v",
			sfu.Version, controlAddr, engine.UDPPort(), engine.TCPPort(), publicIP, maxVoice, maxVideo, webhook != nil)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		log.Println("fadianbao-sfu shutting down gracefully...")
	case err := <-errCh:
		if err != nil {
			log.Printf("fadianbao-sfu http server error: %v", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("warn: http shutdown error: %v", err)
	}
	if err := engine.Close(); err != nil {
		log.Printf("warn: sfu engine close error: %v", err)
	}
	if webhook != nil {
		webhook.Close(2 * time.Second)
	}
	log.Println("fadianbao-sfu stopped cleanly")
}
