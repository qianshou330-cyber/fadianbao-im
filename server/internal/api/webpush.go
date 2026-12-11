package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"fadianbao/server/internal/models"
)

func decodeFlexibleBase64(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty base64")
	}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.StdEncoding.DecodeString(s)
}

func hkdfExtractSHA256(salt, ikm []byte) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

func hkdfExpandSHA256(prk, info []byte, length int) []byte {
	var out []byte
	var prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{counter})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}

// EncryptWebPushPayload encrypts plaintext using RFC 8291 (aes128gcm content encoding)
// for a subscriber's P-256 public key (p256dh) and 16-byte authentication secret (auth).
func EncryptWebPushPayload(p256dhB64, authB64 string, plaintext []byte) ([]byte, error) {
	receiverPubBytes, err := decodeFlexibleBase64(p256dhB64)
	if err != nil {
		return nil, fmt.Errorf("decode p256dh: %w", err)
	}
	if len(receiverPubBytes) != 65 || receiverPubBytes[0] != 0x04 {
		return nil, errors.New("invalid p256dh uncompressed P-256 public key")
	}
	authSecret, err := decodeFlexibleBase64(authB64)
	if err != nil {
		return nil, fmt.Errorf("decode auth secret: %w", err)
	}
	if len(authSecret) < 16 {
		return nil, errors.New("invalid auth secret length")
	}

	curve := ecdh.P256()
	receiverPub, err := curve.NewPublicKey(receiverPubBytes)
	if err != nil {
		return nil, fmt.Errorf("parse receiver p256dh: %w", err)
	}
	ephemeralPriv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral ecdh key: %w", err)
	}
	senderPubBytes := ephemeralPriv.PublicKey().Bytes() // 65 bytes uncompressed
	ecdhSecret, err := ephemeralPriv.ECDH(receiverPub)
	if err != nil {
		return nil, fmt.Errorf("ecdh shared secret: %w", err)
	}

	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}

	// RFC 8291 §3.3 Key Derivation
	prkKey := hkdfExtractSHA256(authSecret, ecdhSecret)
	keyInfo := make([]byte, 0, len("WebPush: info\x00")+len(receiverPubBytes)+len(senderPubBytes))
	keyInfo = append(keyInfo, []byte("WebPush: info\x00")...)
	keyInfo = append(keyInfo, receiverPubBytes...)
	keyInfo = append(keyInfo, senderPubBytes...)
	ikm := hkdfExpandSHA256(prkKey, keyInfo, 32)

	prk := hkdfExtractSHA256(salt, ikm)
	cek := hkdfExpandSHA256(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdfExpandSHA256(prk, []byte("Content-Encoding: nonce\x00"), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	// Final record delimiter 0x02 per RFC 8188 §2
	padded := make([]byte, len(plaintext)+1)
	copy(padded, plaintext)
	padded[len(plaintext)] = 0x02
	ciphertext := gcm.Seal(nil, nonce, padded, nil)

	// RFC 8188 header: salt(16) || rs(4) || idlen(1) || keyid(65)
	const recordSize uint32 = 4096
	header := make([]byte, 16+4+1+len(senderPubBytes))
	copy(header[0:16], salt)
	binary.BigEndian.PutUint32(header[16:20], recordSize)
	header[20] = byte(len(senderPubBytes))
	copy(header[21:], senderPubBytes)

	out := make([]byte, len(header)+len(ciphertext))
	copy(out, header)
	copy(out[len(header):], ciphertext)
	return out, nil
}

// BuildVAPIDAuthHeader constructs an RFC 8292 ES256 VAPID Authorization header for endpoint.
func BuildVAPIDAuthHeader(endpoint, subject, vapidPubB64, vapidPrivB64 string, now time.Time) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("invalid push endpoint URL")
	}
	aud := parsed.Scheme + "://" + parsed.Host

	privBytes, err := decodeFlexibleBase64(vapidPrivB64)
	if err != nil || len(privBytes) == 0 {
		return "", errors.New("invalid vapid private key")
	}
	pubBytes, err := decodeFlexibleBase64(vapidPubB64)
	if err != nil || len(pubBytes) != 65 || pubBytes[0] != 0x04 {
		return "", errors.New("invalid vapid public key")
	}

	curve := elliptic.P256()
	privKey := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: curve,
			X:     new(big.Int).SetBytes(pubBytes[1:33]),
			Y:     new(big.Int).SetBytes(pubBytes[33:65]),
		},
		D: new(big.Int).SetBytes(privBytes),
	}

	if subject == "" {
		subject = "mailto:push@fadianbao.local"
	}
	headerJSON, _ := json.Marshal(map[string]string{
		"typ": "JWT",
		"alg": "ES256",
	})
	claimsJSON, _ := json.Marshal(map[string]any{
		"aud": aud,
		"exp": now.Add(12 * time.Hour).Unix(),
		"sub": subject,
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))

	rSig, sSig, err := ecdsa.Sign(rand.Reader, privKey, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	rSig.FillBytes(sig[0:32])
	sSig.FillBytes(sig[32:64])
	jwtToken := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	pubNorm := base64.RawURLEncoding.EncodeToString(pubBytes)
	return fmt.Sprintf("vapid t=%s, k=%s", jwtToken, pubNorm), nil
}

// SetWebPushHTTPClient allows tests to override the HTTP client used for WebPush delivery.
func (s *Server) SetWebPushHTTPClient(c *http.Client) {
	s.webPushMu.Lock()
	s.webPushHTTPClient = c
	s.webPushMu.Unlock()
}

func (s *Server) getWebPushHTTPClient() *http.Client {
	s.webPushMu.RLock()
	c := s.webPushHTTPClient
	s.webPushMu.RUnlock()
	if c != nil {
		return c
	}
	return &http.Client{Timeout: 5 * time.Second}
}

func (s *Server) ensureVAPIDKeypair(ctx context.Context) (pubB64, privB64 string, ok bool) {
	pubB64 = s.ensureVAPIDPublicKey(ctx)
	if pubB64 == "" {
		return "", "", false
	}
	privB64, err := s.store.GetSystemKV(ctx, "vapid_private_key")
	if err != nil || strings.TrimSpace(privB64) == "" {
		return "", "", false
	}
	return pubB64, privB64, true
}

// SendWebPush encrypts payloadBytes with RFC 8291 and dispatches an RFC 8292 VAPID-signed POST to sub.Endpoint.
func (s *Server) SendWebPush(ctx context.Context, sub models.WebPushSubscription, payloadBytes []byte) (int, error) {
	pubB64, privB64, ok := s.ensureVAPIDKeypair(ctx)
	if !ok {
		return 0, errors.New("vapid keypair unavailable")
	}
	encrypted, err := EncryptWebPushPayload(sub.P256DH, sub.AuthSecret, payloadBytes)
	if err != nil {
		return 0, err
	}
	authHeader, err := BuildVAPIDAuthHeader(sub.Endpoint, "mailto:push@fadianbao.local", pubB64, privB64, time.Now().UTC())
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(encrypted))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", "86400")
	req.Header.Set("Urgency", "high")

	resp, err := s.getWebPushHTTPClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("webpush endpoint returned status %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

func (s *Server) isWebPushMutedForUser(ctx context.Context, uid, peerChannelID string, channelType uint8) bool {
	now := time.Now().UTC()
	nowUnix := int(now.Unix())

	// 1. Check per-channel mute preference
	if prefs, err := s.store.ListChannelPrefs(ctx, uid); err == nil {
		for _, p := range prefs {
			if p.ChannelType != channelType {
				continue
			}
			if p.ChannelID == peerChannelID || (channelType == models.ChannelTypePerson && p.ChannelID == canonicalPersonChannel(uid, peerChannelID)) {
				if p.IsMuted {
					if p.MuteUntil == nil || p.MuteUntil.After(now) {
						return true
					}
				}
				break
			}
		}
	}

	// 2. Check global scope notification settings
	if ns, err := s.store.GetUserNotificationSettings(ctx, uid); err == nil {
		var scope models.NotificationScopeSetting
		if channelType == models.ChannelTypeGroup {
			scope = ns.Group
		} else {
			scope = ns.Private
		}
		if scope.Silent || scope.MuteUntil > nowUnix {
			return true
		}
	}
	return false
}

// NotifyWebPushMessage asynchronously dispatches RFC 8291/8292 encrypted WebPush notifications
// to recipients of a DM, group message, or 777000 service notification (respecting mute settings).
func (s *Server) NotifyWebPushMessage(ctx context.Context, fromUID, targetChannelID string, channelType uint8, title, body string) {
	if s.store == nil || strings.TrimSpace(targetChannelID) == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var recipients []string
	var peerForMute string
	if channelType == models.ChannelTypeGroup {
		peerForMute = targetChannelID
		if memberUIDs, err := s.store.ListGroupMemberUIDs(ctx, targetChannelID); err == nil {
			for _, mUID := range memberUIDs {
				if mUID != "" && mUID != fromUID && !models.IsSystemUser(mUID, "") {
					recipients = append(recipients, mUID)
				}
			}
		}
	} else {
		// DM: targetChannelID is the recipient UID (skip Saved Messages self-send).
		if targetChannelID == fromUID || models.IsSystemUser(targetChannelID, "") {
			return
		}
		peerForMute = fromUID
		recipients = []string{targetChannelID}
	}
	if len(recipients) == 0 {
		return
	}

	if strings.TrimSpace(title) == "" {
		if u, err := s.store.GetUserByUID(ctx, fromUID); err == nil && u != nil {
			title = u.Nickname
		}
		if strings.TrimSpace(title) == "" {
			title = "发电报"
		}
	}
	if strings.TrimSpace(body) == "" {
		body = "您有一条新消息"
	}
	if len([]rune(body)) > 140 {
		body = string([]rune(body)[:140]) + "…"
	}

	// Snapshot subscriptions synchronously so short-lived request contexts don't cancel DB lookups,
	// then dispatch HTTP calls asynchronously so message sending is never slowed down.
	type pushTask struct {
		uid string
		sub models.WebPushSubscription
	}
	var tasks []pushTask
	for _, uid := range recipients {
		subs, err := s.store.ListWebPushSubscriptions(ctx, uid)
		if err != nil || len(subs) == 0 {
			continue
		}
		if s.isWebPushMutedForUser(ctx, uid, peerForMute, channelType) {
			continue
		}
		for _, sub := range subs {
			if strings.TrimSpace(sub.Endpoint) == "" || strings.TrimSpace(sub.P256DH) == "" || strings.TrimSpace(sub.AuthSecret) == "" {
				continue
			}
			tasks = append(tasks, pushTask{uid: uid, sub: sub})
		}
	}
	if len(tasks) == 0 {
		return
	}

	payloadJSON, _ := json.Marshal(map[string]any{
		"title":        title,
		"body":         body,
		"from_uid":     fromUID,
		"channel_id":   peerForMute,
		"channel_type": channelType,
		"ts":           time.Now().UnixMilli(),
	})

	go func() {
		for _, t := range tasks {
			pushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			status, err := s.SendWebPush(pushCtx, t.sub, payloadJSON)
			cancel()
			if err != nil && (status == http.StatusNotFound || status == http.StatusGone) {
				_ = s.store.DeleteWebPushSubscription(context.Background(), t.uid, t.sub.Endpoint)
			}
		}
	}()
}
