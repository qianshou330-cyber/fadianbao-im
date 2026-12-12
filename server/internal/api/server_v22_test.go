package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fadianbao/server/internal/config"
	"fadianbao/server/internal/models"
	"fadianbao/server/internal/routesign"
	"fadianbao/server/internal/store"
)

func TestV22FeaturesAntiDDoSStickersAlbumAndIdempotency(t *testing.T) {
	tmpDir := t.TempDir()

	// Generate a real signed routes manifest file for /api/v1/cluster/routes
	kp, err := routesign.GenerateKeyPair()
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	signedManifest, err := routesign.Sign(routesign.RoutePayload{
		SchemaVersion: 1,
		ClusterID:     "fdb-cluster-ha-test",
		Revision:      3,
		IssuedAt:      time.Now().UTC().Format(time.RFC3339),
		ExpiresAt:     time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339),
		Endpoints: []routesign.Endpoint{
			{ID: "edge-1", Name: "主线路", APIURL: "https://im1.test", WSURL: "wss://im1.test/ws", Priority: 10},
			{ID: "edge-2", Name: "备线路", APIURL: "https://im2.test", WSURL: "wss://im2.test/ws", Priority: 20},
		},
	}, kp.PrivateKeyB64)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	routesFile := filepath.Join(tmpDir, "routes.signed.json")
	rawRoutes, _ := json.Marshal(signedManifest)
	if err := os.WriteFile(routesFile, rawRoutes, 0o600); err != nil {
		t.Fatalf("write routes file: %v", err)
	}

	st := store.NewMemoryStore()
	cfg := config.Config{
		Port:             "0",
		ClusterID:        "fdb-cluster-ha-test",
		PublicAPIURL:     "https://im1.test",
		PublicWSURL:      "wss://im1.test/ws",
		SignedRoutesFile: routesFile,
		RateLimitEnabled: true,
		JWTSecret:        "test-v22-secret-32-bytes-long-key",
		AdminUsername:    "admin",
		AdminPassword:    "Admin123456!",
		MediaDir:         tmpDir,
		MaxUploadMB:      20,
	}
	srv := NewServer(cfg, st, nil)
	if err := srv.EnsureDefaultAdmin(context.Background()); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Health hides brand/cluster_id anonymously (stealth hardening) & exposes cluster_id with X-Watchdog-Token
	resp, err := http.Get(ts.URL + "/api/v1/health")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security header X-Content-Type-Options")
	}
	var pubHealth map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&pubHealth)
	resp.Body.Close()
	if pubHealth["status"] != "ok" || pubHealth["cluster_id"] != nil {
		t.Fatalf("expected minimal stealth health anonymously, got %+v", pubHealth)
	}
	authHealthReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/health", nil)
	authHealthReq.Header.Set("X-Watchdog-Token", srv.EffectiveWatchdogToken())
	authHealthResp, err := http.DefaultClient.Do(authHealthReq)
	if err != nil {
		t.Fatalf("auth health: %v", err)
	}
	var healthBody map[string]any
	_ = json.NewDecoder(authHealthResp.Body).Decode(&healthBody)
	authHealthResp.Body.Close()
	if healthBody["cluster_id"] != "fdb-cluster-ha-test" {
		t.Fatalf("expected cluster_id fdb-cluster-ha-test with watchdog token, got %v", healthBody["cluster_id"])
	}

	// 2. /api/v1/cluster/routes serves signed manifest that passes Ed25519 Verify
	rResp, err := http.Get(ts.URL + "/api/v1/cluster/routes")
	if err != nil {
		t.Fatalf("cluster routes: %v", err)
	}
	var gotManifest routesign.SignedManifest
	_ = json.NewDecoder(rResp.Body).Decode(&gotManifest)
	rResp.Body.Close()
	verified, err := routesign.Verify(&gotManifest, kp.PublicKeyB64, time.Now().UTC())
	if err != nil || len(verified.Endpoints) != 2 {
		t.Fatalf("expected valid signed manifest with 2 endpoints, err=%v", err)
	}

	// 3. Login returns cluster_id
	loginPayload := []byte(`{"login":"admin","password":"Admin123456!"}`)
	lResp, err := http.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginPayload))
	if err != nil || lResp.StatusCode != 200 {
		t.Fatalf("login failed: err=%v code=%d", err, lResp.StatusCode)
	}
	var loginData map[string]any
	_ = json.NewDecoder(lResp.Body).Decode(&loginData)
	lResp.Body.Close()
	if loginData["cluster_id"] != "fdb-cluster-ha-test" {
		t.Fatalf("login missing cluster_id: %v", loginData)
	}
	jwtTok := loginData["token"].(string)

	authedReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, &buf)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		return res
	}

	// 4. Idempotent /api/v1/messages/send for Sticker (type=7) & Album (type=8)
	s1 := authedReq(http.MethodPost, "/api/v1/messages/send", map[string]any{
		"message_id":   "msg_idemp_001",
		"channel_id":   "u_admin",
		"channel_type": 1,
		"payload": map[string]any{
			"type":       models.MsgTypeSticker,
			"sticker_id": "tg_greeting",
			"emoji":      "👋",
			"text":       "[贴纸] 👋",
			"is_silent":  true,
		},
	})
	if s1.StatusCode != 200 {
		t.Fatalf("first send status %d", s1.StatusCode)
	}
	s1.Body.Close()

	// Replay exact same message_id (simulating Outbox retry after route failover)
	s2 := authedReq(http.MethodPost, "/api/v1/messages/send", map[string]any{
		"message_id":   "msg_idemp_001",
		"channel_id":   "u_admin",
		"channel_type": 1,
		"payload": map[string]any{
			"type":       models.MsgTypeSticker,
			"sticker_id": "tg_greeting",
			"emoji":      "👋",
			"text":       "[贴纸] 👋",
		},
	})
	var s2Data map[string]any
	_ = json.NewDecoder(s2.Body).Decode(&s2Data)
	s2.Body.Close()
	if s2Data["idempotent"] != true {
		t.Fatalf("expected idempotent=true on retry, got %v", s2Data)
	}

	// Verify Album (type=8) + MarkedUnread pref
	aResp := authedReq(http.MethodPost, "/api/v1/messages/send", map[string]any{
		"message_id":   "msg_album_001",
		"channel_id":   "u_admin",
		"channel_type": 1,
		"payload": map[string]any{
			"type":        models.MsgTypeAlbum,
			"text":        "三张高清现场图",
			"has_spoiler": true,
			"album_items": []map[string]any{
				{"file_name": "a.jpg", "media_url": "/api/v1/media/f1"},
				{"file_name": "b.jpg", "media_url": "/api/v1/media/f2"},
			},
		},
	})
	if aResp.StatusCode != 200 {
		t.Fatalf("album send failed: %d", aResp.StatusCode)
	}
	aResp.Body.Close()

	// History should contain exactly 2 unique messages (not 3!)
	hResp := authedReq(http.MethodGet, "/api/v1/messages/history?channel_id=u_admin&channel_type=1", nil)
	var hData struct {
		Messages []models.AuditMessage `json:"messages"`
	}
	_ = json.NewDecoder(hResp.Body).Decode(&hData)
	hResp.Body.Close()
	if len(hData.Messages) != 2 {
		t.Fatalf("expected 2 deduplicated messages, got %d", len(hData.Messages))
	}

	// 5. Custom Sticker Pack CRUD
	spCreate := authedReq(http.MethodPost, "/api/v1/stickers/packs", map[string]any{
		"pack_id":   "custom_brand_pack",
		"title":     "发电报原创动效包",
		"is_public": true,
		"items": []map[string]any{
			{"id": "st_1", "emoji": "🚀", "format": "tgs", "media_url": "/api/v1/media/st1"},
		},
	})
	if spCreate.StatusCode != 201 {
		t.Fatalf("create sticker pack status %d", spCreate.StatusCode)
	}
	spCreate.Body.Close()

	spList := authedReq(http.MethodGet, "/api/v1/stickers/packs", nil)
	var spData struct {
		Packs []models.StickerPack `json:"packs"`
	}
	_ = json.NewDecoder(spList.Body).Decode(&spData)
	spList.Body.Close()
	if len(spData.Packs) != 1 || spData.Packs[0].Title != "发电报原创动效包" {
		t.Fatalf("unexpected sticker packs: %+v", spData.Packs)
	}

	spDel := authedReq(http.MethodDelete, "/api/v1/stickers/packs/custom_brand_pack", nil)
	if spDel.StatusCode != 200 {
		t.Fatalf("delete sticker pack status %d", spDel.StatusCode)
	}
	spDel.Body.Close()

	// 6. ChannelPref MarkedUnread round-trip
	pUp := authedReq(http.MethodPut, "/api/v1/channels/prefs", map[string]any{
		"channel_id":    "u_peer",
		"channel_type":  1,
		"marked_unread": true,
	})
	if pUp.StatusCode != 200 {
		t.Fatalf("upsert pref failed: %d", pUp.StatusCode)
	}
	pUp.Body.Close()

	// 7. Rate limiter triggers 429 on tight bucket burst
	tightRL := NewIPRateLimiter(0.1, 2, "")
	ok1, _ := tightRL.Allow("flood:1.2.3.4")
	ok2, _ := tightRL.Allow("flood:1.2.3.4")
	ok3, wait := tightRL.Allow("flood:1.2.3.4")
	if !ok1 || !ok2 || ok3 || wait < 1 {
		t.Fatalf("expected 3rd burst request to be rate-limited: ok1=%v ok2=%v ok3=%v wait=%d", ok1, ok2, ok3, wait)
	}
}
