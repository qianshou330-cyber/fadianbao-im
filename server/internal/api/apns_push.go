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
	"fadianbao/server/internal/models"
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
		},
		"type":         "incoming_call",
		"call_id":      callID,
		"caller_name":  callerName,
		"admin_wakeup": isAdminWakeup,
	}
	return a.send(ctx, deviceToken, "alert", a.bundleID, exp, payload, sandbox)
}

// AndroidPushMessage carries normalized push payload for future Phase 3 China OEM push channels (HMS/MiPush/OPPO/vivo/Honor).
type AndroidPushMessage struct {
	RecipientUID string
	Title        string
	Body         string
	ChannelID    string
	ChannelType  uint8
	TGMsgID      int
	Silent       bool
	ThreadID     string
}

// AndroidPushSender is the Phase 3 pluggable abstraction for China OEM push providers (EMAS / GeTui / JPush).
type AndroidPushSender interface {
	Name() string
	Enabled() bool
	SendMessagePush(ctx context.Context, tokens []models.PushDeviceToken, msg AndroidPushMessage) error
}

// SetAndroidPushSender attaches an optional Phase 3 Android OEM push sender to the server.
func (s *Server) SetAndroidPushSender(sender AndroidPushSender) {
	if s == nil {
		return
	}
	s.androidPushSender = sender
}

// APNSNotifyOptions configures per-message push options such as silent delivery.
type APNSNotifyOptions struct {
	Silent bool
}

// APNSMessageAlert carries the structured fields for an iOS APNs plaintext message alert push.
type APNSMessageAlert struct {
	Title         string
	Body          string
	IsGroup       bool
	PeerTGID      int64  // DM: sender TG user ID ("from_id"); Group: TG channel ID ("channel_id")
	TGMsgID       int    // MTProto monotonic message ID ("msg_id")
	RecipientTGID int64  // Recipient TG user ID ("userId", JSON integer)
	Silent        bool   // When true, omit "sound" so iOS delivers quietly without ringing
	Badge         int    // Total unread badge count (> 0 writes aps.badge)
	ThreadID      string // Conversation collapse key ("dm_<uid>" or "grp_<gid>")
}

// SendMessageAlertPush dispatches a plaintext iOS APNs alert notification obeying all 3 client iron rules:
//  1. NEVER includes "mutable-content": 1 (prevents 30s NSE hang on plaintext alerts).
//  2. "from_id" (DM), "channel_id" (group, NEVER "chat_id"), and "msg_id" are strictly JSON strings.
//  3. "userId" is strictly a JSON integer matching AppDelegate's `as? Int`.
func (a *APNSSender) SendMessageAlertPush(ctx context.Context, deviceToken string, sandbox bool, msg APNSMessageAlert) error {
	exp := time.Now().UTC().Add(24 * time.Hour).Unix()
	title := strings.TrimSpace(msg.Title)
	if title == "" {
		title = "发电报"
	}
	body := strings.TrimSpace(msg.Body)
	if body == "" {
		body = "您有一条新消息"
	}
	aps := map[string]any{
		"alert": map[string]any{
			"title": title,
			"body":  body,
		},
	}
	if !msg.Silent {
		aps["sound"] = "default"
	}
	if msg.Badge > 0 {
		aps["badge"] = msg.Badge
	}
	if tid := strings.TrimSpace(msg.ThreadID); tid != "" {
		aps["thread-id"] = tid
	}
	payload := map[string]any{
		"aps":    aps,
		"msg_id": strconv.Itoa(msg.TGMsgID),
		"userId": msg.RecipientTGID,
	}
	if msg.IsGroup {
		payload["channel_id"] = strconv.FormatInt(msg.PeerTGID, 10)
	} else {
		payload["from_id"] = strconv.FormatInt(msg.PeerTGID, 10)
	}
	return a.send(ctx, deviceToken, "alert", a.bundleID, exp, payload, sandbox)
}

// apnsMsgWorkerSem bounds concurrent APNs alert fanout goroutines on large groups.
var apnsMsgWorkerSem = make(chan struct{}, 16)

// NotifyMessageAPNs asynchronously sends iOS APNs alert pushes to offline, unmuted recipients.
func (s *Server) NotifyMessageAPNs(ctx context.Context, fromUID, targetChannelID string, channelType uint8, tgMsgID int, title, body string) {
	s.NotifyMessageAPNsWithOptions(ctx, fromUID, targetChannelID, channelType, tgMsgID, title, body, APNSNotifyOptions{})
}

// NotifyMessageAPNsWithOptions asynchronously sends iOS APNs (and optional Android OEM) pushes with options such as Silent.
func (s *Server) NotifyMessageAPNsWithOptions(ctx context.Context, fromUID, targetChannelID string, channelType uint8, tgMsgID int, title, body string, opts APNSNotifyOptions) {
	if s == nil || (s.apnsSender == nil && s.androidPushSender == nil) || s.store == nil || strings.TrimSpace(targetChannelID) == "" {
		return
	}
	isGroup := channelType == models.ChannelTypeGroup
	if !isGroup {
		if targetChannelID == fromUID || models.IsSystemUser(targetChannelID, "") {
			return
		}
	}
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		s.notifyMessageAPNsSyncWithOptions(bgCtx, fromUID, targetChannelID, channelType, tgMsgID, title, body, opts)
	}()
}

// notifyMessageAPNsSync executes APNs alert delivery synchronously (used by NotifyMessageAPNs and deterministic unit tests).
func (s *Server) notifyMessageAPNsSync(ctx context.Context, fromUID, targetChannelID string, channelType uint8, tgMsgID int, title, body string) {
	s.notifyMessageAPNsSyncWithOptions(ctx, fromUID, targetChannelID, channelType, tgMsgID, title, body, APNSNotifyOptions{})
}

func (s *Server) notifyMessageAPNsSyncWithOptions(ctx context.Context, fromUID, targetChannelID string, channelType uint8, tgMsgID int, title, body string, opts APNSNotifyOptions) {
	if s == nil || (s.apnsSender == nil && s.androidPushSender == nil) || s.store == nil || strings.TrimSpace(targetChannelID) == "" {
		return
	}
	isGroup := channelType == models.ChannelTypeGroup
	var recipients []string
	var peerForMute string
	if isGroup {
		peerForMute = targetChannelID
		if memberUIDs, err := s.store.ListGroupMemberUIDs(ctx, targetChannelID); err == nil {
			recipients = make([]string, 0, len(memberUIDs))
			for _, mUID := range memberUIDs {
				if mUID != "" && mUID != fromUID && !models.IsSystemUser(mUID, "") {
					recipients = append(recipients, mUID)
				}
			}
		}
	} else {
		if targetChannelID == fromUID || models.IsSystemUser(targetChannelID, "") {
			return
		}
		peerForMute = fromUID
		recipients = []string{targetChannelID}
	}
	if len(recipients) == 0 {
		return
	}

	tokensByUser, err := s.store.ListPushDeviceTokensByUsers(ctx, recipients)
	if err != nil || len(tokensByUser) == 0 {
		return
	}

	finalTitle := strings.TrimSpace(title)
	isBroadcastChannel := false
	if isGroup {
		if grp, gErr := s.store.GetGroup(ctx, targetChannelID); gErr == nil && grp != nil {
			if grp.Kind == models.GroupKindChannel {
				isBroadcastChannel = true
			}
			if finalTitle == "" && strings.TrimSpace(grp.Name) != "" {
				finalTitle = grp.Name
			}
		}
	}
	if finalTitle == "" {
		if !isGroup {
			if u, uErr := s.store.GetUserByUID(ctx, fromUID); uErr == nil && u != nil && strings.TrimSpace(u.Nickname) != "" {
				finalTitle = u.Nickname
			}
		}
		if strings.TrimSpace(finalTitle) == "" {
			finalTitle = "发电报"
		}
	}
	finalBody := strings.TrimSpace(body)
	if finalBody == "" {
		finalBody = "您有一条新消息"
	}
	if len([]rune(finalBody)) > 140 {
		finalBody = string([]rune(finalBody)[:140]) + "…"
	}

	var peerTGID int64
	threadID := ""
	if isGroup {
		peerTGID = s.resolveTGGroupID(ctx, targetChannelID)
		threadID = "grp_" + targetChannelID
	} else {
		peerTGID = s.resolveTGUserID(ctx, fromUID)
		threadID = "dm_" + fromUID
	}

	now := time.Now().UTC()
	nowUnix := int(now.Unix())
	type apnsTask struct {
		uid   string
		tok   models.PushDeviceToken
		alert APNSMessageAlert
	}
	var tasks []apnsTask
	for uid, toks := range tokensByUser {
		if len(toks) == 0 {
			continue
		}
		if recipUser, uErr := s.store.GetUserByUID(ctx, uid); uErr == nil && recipUser != nil {
			if recipUser.Status != "" && recipUser.Status != "active" {
				continue
			}
			if recipUser.IsFrozen() {
				continue
			}
		}
		if !isGroup && s.store.IsBlocked(ctx, uid, fromUID) {
			continue
		}
		// Per-channel mute check
		muted := false
		if prefs, pErr := s.store.ListChannelPrefs(ctx, uid); pErr == nil {
			for _, p := range prefs {
				if p.ChannelType != channelType {
					continue
				}
				if p.ChannelID == peerForMute || (!isGroup && p.ChannelID == canonicalPersonChannel(uid, peerForMute)) {
					if p.IsMuted && (p.MuteUntil == nil || p.MuteUntil.After(now)) {
						muted = true
					}
					break
				}
			}
		}
		if muted {
			continue
		}
		// Global scope mute & ShowPreviews check
		showPreviews := true
		if ns, nErr := s.store.GetUserNotificationSettings(ctx, uid); nErr == nil {
			scope := ns.Private
			if isGroup {
				if isBroadcastChannel {
					scope = ns.Channels
				} else {
					scope = ns.Group
				}
			}
			if scope.Silent || scope.MuteUntil > nowUnix {
				continue
			}
			showPreviews = scope.ShowPreviews
		}
		bodyForUser := finalBody
		if !showPreviews {
			bodyForUser = "您有一条新消息"
		}

		// Phase 3 optional China OEM Android push dispatch (if attached).
		if s.androidPushSender != nil && s.androidPushSender.Enabled() {
			_ = s.androidPushSender.SendMessagePush(ctx, toks, AndroidPushMessage{
				RecipientUID: uid,
				Title:        finalTitle,
				Body:         bodyForUser,
				ChannelID:    targetChannelID,
				ChannelType:  channelType,
				TGMsgID:      tgMsgID,
				Silent:       opts.Silent,
				ThreadID:     threadID,
			})
		}

		if s.apnsSender == nil {
			continue
		}
		// R18-D4 + R19-M2: Only suppress iOS APNs when an active FOREGROUND (!clientOffline) iOS MTProto session is online
		// (NEVER suppress iOS lock-screen push simply because Web/Desktop is online or iOS socket is lingering after lock).
		if s.isIOSClientOnline(uid) {
			continue
		}
		badge, _ := s.store.CountUserTotalUnread(ctx, uid)
		if badge <= 0 {
			badge = 1
		}
		recipientTGID := s.resolveTGUserID(ctx, uid)
		for _, tok := range toks {
			if tok.TokenType != apnsTokenTypeAlert || strings.TrimSpace(tok.Token) == "" {
				continue
			}
			tasks = append(tasks, apnsTask{
				uid: uid,
				tok: tok,
				alert: APNSMessageAlert{
					Title:         finalTitle,
					Body:          bodyForUser,
					IsGroup:       isGroup,
					PeerTGID:      peerTGID,
					TGMsgID:       tgMsgID,
					RecipientTGID: recipientTGID,
					Silent:        opts.Silent,
					Badge:         badge,
					ThreadID:      threadID,
				},
			})
		}
	}
	if len(tasks) == 0 {
		return
	}

	var wg sync.WaitGroup
	for _, t := range tasks {
		task := t
		select {
		case apnsMsgWorkerSem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-apnsMsgWorkerSem }()
			pushCtx, pCancel := context.WithTimeout(ctx, 8*time.Second)
			sendErr := s.apnsSender.SendMessageAlertPush(pushCtx, task.tok.Token, task.tok.AppSandbox, task.alert)
			pCancel()
			if sendErr != nil {
				log.Printf("[apns] message alert push uid=%s failed: %v", task.uid, sendErr)
				var apnsErr *APNSError
				if errors.As(sendErr, &apnsErr) && apnsErr.ShouldRemoveToken() {
					_ = s.store.DeletePushDeviceToken(context.Background(), task.uid, task.tok.TokenType, task.tok.Token)
				}
			}
		}()
	}
	wg.Wait()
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
