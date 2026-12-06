package routesign

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestEd25519RouteSignAndVerify(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}

	payload := RoutePayload{
		SchemaVersion: 1,
		ClusterID:     "fdb-prod-01",
		Revision:      7,
		IssuedAt:      time.Now().UTC().Format(time.RFC3339),
		ExpiresAt:     time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339),
		Endpoints: []Endpoint{
			{ID: "backup", Name: "备用线路", APIURL: "https://im2.example.net", WSURL: "wss://im2.example.net/ws", Priority: 20},
			{ID: "primary", Name: "主线路", APIURL: "https://im1.example.com", WSURL: "wss://im1.example.com/ws", Priority: 10},
		},
		BeaconURLs:  []string{"https://github.com/qianshou330-cyber/fadianbao-im/releases/latest/download/routes.signed.json"},
		DoHTXTHosts: []string{"_fdb-routes.example.com"},
	}

	signed, err := Sign(payload, kp.PrivateKeyB64)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	// Verify endpoints sorted by priority
	if signed.Payload.Endpoints[0].ID != "primary" {
		t.Fatalf("expected primary endpoint first, got %s", signed.Payload.Endpoints[0].ID)
	}

	// 1. Valid verification passes
	verified, err := Verify(signed, kp.PublicKeyB64, time.Now().UTC())
	if err != nil {
		t.Fatalf("verify valid failed: %v", err)
	}
	if verified.ClusterID != "fdb-prod-01" || verified.Revision != 7 {
		t.Fatalf("unexpected verified payload: %+v", verified)
	}

	// 2. Tampered payload_b64 must fail verification
	rawDecoded, _ := base64.StdEncoding.DecodeString(signed.PayloadB64)
	tampered := strings.ReplaceAll(string(rawDecoded), "im1.example.com", "evil.attacker.xyz")
	tamperedManifest := *signed
	tamperedManifest.PayloadB64 = base64.StdEncoding.EncodeToString([]byte(tampered))
	if _, err := Verify(&tamperedManifest, kp.PublicKeyB64, time.Now().UTC()); err == nil {
		t.Fatalf("expected tampered manifest verification to fail")
	}

	// 3. Wrong public key must fail verification
	otherKP, _ := GenerateKeyPair()
	if _, err := Verify(signed, otherKP.PublicKeyB64, time.Now().UTC()); err == nil {
		t.Fatalf("expected wrong public key to fail verification")
	}

	// 4. Expired manifest must be rejected
	if _, err := Verify(signed, kp.PublicKeyB64, time.Now().UTC().Add(72*time.Hour)); err == nil {
		t.Fatalf("expected expired manifest to fail verification")
	}
}
