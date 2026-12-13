package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"fadianbao/server/internal/config"
)

const (
	apnsProductionBase = "https://api.push.apple.com"
	apnsSandboxBase    = "https://api.sandbox.push.apple.com"
	apnsTokenTypeAlert = 1 // Telegram account.registerDevice APNs alert token
	apnsTokenTypeVoIP  = 9 // Telegram account.registerDevice Apple PushKit VoIP token
)

// APNSSender implements a zero-dependency HTTP/2 Apple Push Notification service client
// using ES256 (.p8) provider authentication tokens, supporting both CallKit VoIP pushes
// (non-CN builds) and Time-Sensitive 30-second ringtone alert pushes (CN-compliant builds).
type APNSSender struct {
	keyID        string
	teamID       string
	bundleID     string
	sandbox      bool
	privKey      *ecdsa.PrivateKey
	httpClient   *http.Client
	endpointBase string // optional override for testing

	mu          sync.Mutex
	cachedJWT   string
	jwtIssuedAt time.Time
}

// NewAPNSSender loads an Apple .p8 ECDSA private key from cfg when configured.
// Returns nil quietly when APNs credentials are not configured.
func NewAPNSSender(cfg config.Config) *APNSSender {
	keyPath := strings.TrimSpace(cfg.APNSKeyPath)
	keyID := strings.TrimSpace(cfg.APNSKeyID)
	teamID := strings.TrimSpace(cfg.APNSTeamID)
	bundleID := strings.TrimSpace(cfg.APNSBundleID)
	if keyPath == "" || keyID == "" || teamID == "" || bundleID == "" {
		return nil
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		log.Printf("[apns] failed to read APNS_KEY_PATH %q: %v", keyPath, err)
		return nil
	}
	sender, err := NewAPNSSenderFromPEM(raw, keyID, teamID, bundleID, cfg.APNSSandbox, nil)
	if err != nil {
		log.Printf("[apns] invalid .p8 key: %v", err)
		return nil
	}
	return sender
}

// NewAPNSSenderFromPEM constructs an APNSSender from in-memory PEM bytes (also useful for tests).
func NewAPNSSenderFromPEM(pemBytes []byte, keyID, teamID, bundleID string, sandbox bool, client *http.Client) (*APNSSender, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("apns: failed to decode PEM block")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if ecKey, ecErr := x509.ParseECPrivateKey(block.Bytes); ecErr == nil {
			parsed = ecKey
		} else {
			return nil, fmt.Errorf("apns: parse private key: %w", err)
		}
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("apns: private key is not ECDSA")
	}
	if client == nil {
		tr := &http.Transport{
			ForceAttemptHTTP2: true,
			MaxIdleConns:      16,
			IdleConnTimeout:   90 * time.Second,
		}
		client = &http.Client{
			Transport: tr,
			Timeout:   10 * time.Second,
		}
	}
	return &APNSSender{
		keyID:      strings.TrimSpace(keyID),
		teamID:     strings.TrimSpace(teamID),
		bundleID:   strings.TrimSpace(bundleID),
		sandbox:    sandbox,
		privKey:    ecKey,
		httpClient: client,
	}, nil
}

// SetEndpointBase overrides the APNs base URL (used in unit tests with httptest.Server).
func (a *APNSSender) SetEndpointBase(base string) {
	a.endpointBase = strings.TrimRight(strings.TrimSpace(base), "/")
}

// SignToken returns a cached or freshly signed ES256 provider JWT valid for Apple APNs.
func (a *APNSSender) SignToken(now time.Time) (string, error) {
	if a == nil || a.privKey == nil {
		return "", errors.New("apns sender not initialized")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cachedJWT != "" && now.Sub(a.jwtIssuedAt) < 45*time.Minute && !now.Before(a.jwtIssuedAt) {
		return a.cachedJWT, nil
	}
	headerJSON, _ := json.Marshal(map[string]string{
		"alg": "ES256",
		"kid": a.keyID,
	})
	claimsJSON, _ := json.Marshal(map[string]any{
		"iss": a.teamID,
		"iat": now.UTC().Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, a.privKey, digest[:])
	if err != nil {
		return "", err
	}
	// ES256 (P-256) JWS signature is raw 64-byte big-endian R || S.
	sig := make([]byte, 64)
	r.FillBytes(sig[0:32])
	s.FillBytes(sig[32:64])

	tok := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	a.cachedJWT = tok
	a.jwtIssuedAt = now
	return tok, nil
}

func (a *APNSSender) baseURL(sandbox bool) string {
	if a.endpointBase != "" {
		return a.endpointBase
	}
	if sandbox || a.sandbox {
		return apnsSandboxBase
	}
	return apnsProductionBase
}

// APNSError captures an Apple APNs HTTP error response status and body for token invalidation.
type APNSError struct {
	StatusCode int
	Body       string
}

func (e *APNSError) Error() string {
	return fmt.Sprintf("apns status %d: %s", e.StatusCode, e.Body)
}

func (e *APNSError) ShouldRemoveToken() bool {
	if e == nil {
		return false
	}
	if e.StatusCode == http.StatusGone {
		return true
	}
	if e.StatusCode == http.StatusBadRequest {
		low := strings.ToLower(e.Body)
		return strings.Contains(low, "baddevicetoken") || strings.Contains(low, "unregistered") || strings.Contains(low, "devicetokennotfortopic")
	}
	return false
}

// IsValidAPNsHexToken validates that token is a clean hex-encoded APNs device token (64..256 hex chars).
func IsValidAPNsHexToken(token string) bool {
	tok := strings.TrimSpace(token)
	if len(tok) < 32 || len(tok) > 256 || len(tok)%2 != 0 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (a *APNSSender) send(ctx context.Context, deviceToken, pushType, topic string, expirationUnix int64, payload map[string]any, sandbox bool) error {
	cleanTok := strings.TrimSpace(deviceToken)
	if !IsValidAPNsHexToken(cleanTok) {
		return &APNSError{StatusCode: http.StatusBadRequest, Body: "BadDeviceToken"}
	}
	jwtTok, err := a.SignToken(time.Now().UTC())
	if err != nil {
		return err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := a.baseURL(sandbox) + "/3/device/" + cleanTok
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "bearer "+jwtTok)
	req.Header.Set("apns-push-type", pushType)
	req.Header.Set("apns-topic", topic)
	req.Header.Set("apns-priority", "10")
	req.Header.Set("apns-expiration", strconv.FormatInt(expirationUnix, 10))
	req.Header.Set("content-type", "application/json")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return &APNSError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(respBody))}
}

// SendVoIPPush dispatches a PushKit VoIP wake push for non-CN CallKit builds.
func (a *APNSSender) SendVoIPPush(ctx context.Context, deviceToken, callerName string, callID int64, isAdminWakeup, sandbox bool) error {
	exp := time.Now().UTC().Add(30 * time.Second).Unix()
	payload := map[string]any{
		"aps": map[string]any{
			"content-available": 1,
		},
		"type":         "incoming_call",
		"call_id":      callID,
		"caller_name":  callerName,
		"admin_wakeup": isAdminWakeup,
	}
	return a.send(ctx, deviceToken, "voip", a.bundleID+".voip", exp, payload, sandbox)
}

// SendCallAlertPush dispatches a CN-compliant Time-Sensitive APNs alert push with a 30s ringtone.
func (a *APNSSender) SendCallAlertPush(ctx context.Context, deviceToken, callerName string, callID int64, isAdminWakeup, sandbox bool) error {
	exp := time.Now().UTC().Add(45 * time.Second).Unix()
	title := "发电报语音来电"
	if isAdminWakeup {
		title = "管理员语音来电"
	}
	body := fmt.Sprintf("%s 正在呼叫您，点击立即接听", callerName)
	if strings.TrimSpace(callerName) == "" {
		body = "您有一通新的语音来电，点击立即接听"
	}
	payload := map[string]any{
		"aps": map[string]any{
			"alert": map[string]any{
				"title": title,
				"body":  body,
			},
			"sound":              "fdb_ringtone_30s.caf",
			"interruption-level": "time-sensitive",
			"mutable-content":    1,
		},
		"type":         "incoming_call",
		"call_id":      callID,
		"caller_name":  callerName,
		"admin_wakeup": isAdminWakeup,
	}
	return a.send(ctx, deviceToken, "alert", a.bundleID, exp, payload, sandbox)
}

// NotifyIncomingCallAPNs wakes up all registered iOS devices of calleeUID for an incoming voice call.
func (s *Server) NotifyIncomingCallAPNs(ctx context.Context, calleeUID, callerName string, callID int64, isAdminWakeup bool) {
	if s == nil || s.apnsSender == nil || s.store == nil || strings.TrimSpace(calleeUID) == "" {
		return
	}
	tokens, err := s.store.ListPushDeviceTokens(ctx, calleeUID)
	if err != nil || len(tokens) == 0 {
		return
	}
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		for _, tok := range tokens {
			var sendErr error
			switch tok.TokenType {
			case apnsTokenTypeVoIP:
				sendErr = s.apnsSender.SendVoIPPush(bgCtx, tok.Token, callerName, callID, isAdminWakeup, tok.AppSandbox)
			case apnsTokenTypeAlert:
				sendErr = s.apnsSender.SendCallAlertPush(bgCtx, tok.Token, callerName, callID, isAdminWakeup, tok.AppSandbox)
			default:
				continue
			}
			if sendErr != nil {
				log.Printf("[apns] push type=%d uid=%s failed: %v", tok.TokenType, calleeUID, sendErr)
				var apnsErr *APNSError
				if errors.As(sendErr, &apnsErr) && apnsErr.ShouldRemoveToken() {
					_ = s.store.DeletePushDeviceToken(bgCtx, calleeUID, tok.TokenType, tok.Token)
				}
			}
		}
	}()
}
