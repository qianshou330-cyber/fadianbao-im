package routesign

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Endpoint describes a single edge ingress (Cloudflare Tunnel, EdgeOne,
// WireGuard edge relay, etc.) reachable by clients.
type Endpoint struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	APIURL          string `json:"api_url"`
	WSURL           string `json:"ws_url"`
	MTProtoHost     string `json:"mtproto_host,omitempty"`
	MTProtoPort     int    `json:"mtproto_port,omitempty"`
	UpdateURLPrefix string `json:"update_url_prefix,omitempty"`
	Priority        int    `json:"priority"`
	Region          string `json:"region,omitempty"`
}

// RoutePayload is the canonical unsigned body signed by the operator's offline
// Ed25519 private key.
type RoutePayload struct {
	SchemaVersion int        `json:"schema_version"`
	ClusterID     string     `json:"cluster_id"`
	Revision      int64      `json:"revision"`
	IssuedAt      string     `json:"issued_at"`
	ExpiresAt     string     `json:"expires_at"`
	Endpoints     []Endpoint `json:"endpoints"`
	BeaconURLs    []string   `json:"beacon_urls,omitempty"`
	DoHTXTHosts   []string   `json:"doh_txt_hosts,omitempty"`
}

// SignedManifest wraps the canonical JSON payload alongside its Ed25519
// signature (base64). Signing the exact `payload_b64` bytes guarantees cross-
// language canonical verification between Go and Dart with zero JSON key-order
// ambiguity!
type SignedManifest struct {
	Payload      RoutePayload `json:"payload"`
	PayloadB64   string       `json:"payload_b64"`
	SignatureB64 string       `json:"signature_b64"`
}

// KeyPair holds base64-encoded Ed25519 public and private keys.
type KeyPair struct {
	PublicKeyB64  string `json:"public_key_b64"`
	PrivateKeyB64 string `json:"private_key_b64"`
}

func GenerateKeyPair() (*KeyPair, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &KeyPair{
		PublicKeyB64:  base64.StdEncoding.EncodeToString(pub),
		PrivateKeyB64: base64.StdEncoding.EncodeToString(priv),
	}, nil
}

func Sign(payload RoutePayload, privateKeyB64 string) (*SignedManifest, error) {
	privBytes, err := base64.StdEncoding.DecodeString(privateKeyB64)
	if err != nil {
		return nil, fmt.Errorf("decode private key: %w", err)
	}
	if len(privBytes) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid ed25519 private key length %d", len(privBytes))
	}
	if payload.SchemaVersion == 0 {
		payload.SchemaVersion = 1
	}
	if payload.IssuedAt == "" {
		payload.IssuedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if payload.ExpiresAt == "" {
		payload.ExpiresAt = time.Now().UTC().Add(365 * 24 * time.Hour).Format(time.RFC3339)
	}
	sort.SliceStable(payload.Endpoints, func(i, j int) bool {
		return payload.Endpoints[i].Priority < payload.Endpoints[j].Priority
	})
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(ed25519.PrivateKey(privBytes), rawBytes)
	return &SignedManifest{
		Payload:      payload,
		PayloadB64:   base64.StdEncoding.EncodeToString(rawBytes),
		SignatureB64: base64.StdEncoding.EncodeToString(sig),
	}, nil
}

func Verify(manifest *SignedManifest, publicKeyB64 string, now time.Time) (*RoutePayload, error) {
	if manifest == nil {
		return nil, errors.New("nil manifest")
	}
	pubBytes, err := base64.StdEncoding.DecodeString(publicKeyB64)
	if err != nil {
		return nil, fmt.Errorf("decode public key: %w", err)
	}
	if len(pubBytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid ed25519 public key length %d", len(pubBytes))
	}
	rawBytes, err := base64.StdEncoding.DecodeString(manifest.PayloadB64)
	if err != nil {
		return nil, fmt.Errorf("decode payload_b64: %w", err)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(manifest.SignatureB64)
	if err != nil {
		return nil, fmt.Errorf("decode signature_b64: %w", err)
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), rawBytes, sigBytes) {
		return nil, errors.New("ed25519 signature verification failed")
	}
	var parsed RoutePayload
	if err := json.Unmarshal(rawBytes, &parsed); err != nil {
		return nil, fmt.Errorf("unmarshal verified payload: %w", err)
	}
	if parsed.ExpiresAt != "" {
		exp, err := time.Parse(time.RFC3339, parsed.ExpiresAt)
		if err != nil {
			return nil, fmt.Errorf("invalid expires_at: %w", err)
		}
		if now.After(exp) {
			return nil, errors.New("route manifest expired")
		}
	}
	if len(parsed.Endpoints) == 0 {
		return nil, errors.New("route manifest has no endpoints")
	}
	return &parsed, nil
}
