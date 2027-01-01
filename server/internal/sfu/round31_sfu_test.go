package sfu

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRound31_SFU_SRV15_SecretMiddlewareFailClosed(t *testing.T) {
	if Version != "4.6.23" {
		t.Fatalf("expected sfu.Version=4.6.23, got %q", Version)
	}

	eng := newTestEngine(t, nil)

	// 1. Default empty SharedSecret MUST fail closed (HTTP 401) on /internal/* while keeping /healthz open.
	emptySrv := NewHTTPServer(eng, HTTPServerConfig{SharedSecret: ""})
	emptyTS := httptest.NewServer(emptySrv.Handler())
	defer emptyTS.Close()

	resp, err := http.Get(emptyTS.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected GET /healthz 200 even with empty secret, got %d", resp.StatusCode)
	}

	cEmpty := NewClient(emptyTS.URL, "")
	if _, err := cEmpty.CreateRoom(context.Background(), CreateRoomRequest{RoomID: "r31-empty-fail-closed"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("SRV-R31-15 REGRESSION: empty SharedSecret MUST fail closed with ErrUnauthorized, got %v", err)
	}
	cWithHeader := NewClient(emptyTS.URL, "any-secret")
	if _, err := cWithHeader.CreateRoom(context.Background(), CreateRoomRequest{RoomID: "r31-empty-fail-closed-2"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("SRV-R31-15 REGRESSION: empty SharedSecret with header MUST fail closed, got %v", err)
	}

	// 2. Whitespace-only SharedSecret MUST also fail closed.
	wsSrv := NewHTTPServer(eng, HTTPServerConfig{SharedSecret: "   \t  "})
	wsTS := httptest.NewServer(wsSrv.Handler())
	defer wsTS.Close()
	cWS := NewClient(wsTS.URL, "   \t  ")
	if _, err := cWS.CreateRoom(context.Background(), CreateRoomRequest{RoomID: "r31-ws-fail-closed"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("SRV-R31-15 REGRESSION: whitespace SharedSecret MUST fail closed, got %v", err)
	}

	// 3. Explicit test-only opt-in AllowEmptySecretForTest allows empty secret in unit tests.
	optInSrv := NewHTTPServer(eng, HTTPServerConfig{SharedSecret: "", AllowEmptySecretForTest: true})
	optInTS := httptest.NewServer(optInSrv.Handler())
	defer optInTS.Close()
	cOptIn := NewClient(optInTS.URL, "")
	room, err := cOptIn.CreateRoom(context.Background(), CreateRoomRequest{RoomID: "r31-optin-ok"})
	if err != nil || room == nil || room.RoomID != "r31-optin-ok" {
		t.Fatalf("expected AllowEmptySecretForTest=true to allow CreateRoom, got room=%+v err=%v", room, err)
	}
	if _, err := cOptIn.DeleteRoom(context.Background(), "r31-optin-ok"); err != nil {
		t.Fatalf("DeleteRoom cleanup failed: %v", err)
	}

	// 4. Configured SharedSecret rejects wrong/missing secret and accepts exact secret.
	const goodSecret = "r31-configured-secret-xyz"
	authSrv := NewHTTPServer(eng, HTTPServerConfig{SharedSecret: goodSecret})
	authTS := httptest.NewServer(authSrv.Handler())
	defer authTS.Close()

	if _, err := NewClient(authTS.URL, "wrong").CreateRoom(context.Background(), CreateRoomRequest{RoomID: "r31-bad"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected wrong secret to return ErrUnauthorized, got %v", err)
	}
	cGood := NewClient(authTS.URL, goodSecret)
	if _, err := cGood.CreateRoom(context.Background(), CreateRoomRequest{RoomID: "r31-good"}); err != nil {
		t.Fatalf("expected matching secret to succeed, got %v", err)
	}
	_, _ = cGood.DeleteRoom(context.Background(), "r31-good")
}
