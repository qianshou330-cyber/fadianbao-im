package mtproto

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"fadianbao/server/internal/routesign"

	"github.com/gotd/td/proto"
	"github.com/gotd/td/tg"
)

var errRequestCanceled = errors.New("mtproto request canceled")

const (
	defaultKickFlushDelay    = 350 * time.Millisecond
	sessionTouchInterval     = 5 * time.Minute
	maxDHExchangesPerIPMin   = 240
	revokedEntryTTL          = 24 * time.Hour
	routeReloadCheckInterval = 5 * time.Second
)

// mtSessionIDForPermKey returns the canonical user_sessions.session_id for a permanent MTProto auth key.
func mtSessionIDForPermKey(permAuthKeyID int64) string {
	if permAuthKeyID == 0 {
		return ""
	}
	return fmt.Sprintf("mt_%016x", uint64(permAuthKeyID))
}

// parsePermAuthKeyIDFromSessionID extracts permAuthKeyID from "mt_<16-hex>" if present.
func parsePermAuthKeyIDFromSessionID(sid string) (int64, bool) {
	if !strings.HasPrefix(sid, "mt_") {
		return 0, false
	}
	hexPart := strings.TrimPrefix(sid, "mt_")
	if len(hexPart) == 0 || len(hexPart) > 16 {
		return 0, false
	}
	v, err := strconv.ParseUint(hexPart, 16, 64)
	if err != nil {
		return 0, false
	}
	return int64(v), true
}

func parseTrustedCIDRs(raw string) []*net.IPNet {
	var out []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if strings.Contains(p, "/") {
			if _, ipnet, err := net.ParseCIDR(p); err == nil {
				out = append(out, ipnet)
			}
		} else if ip := net.ParseIP(p); ip != nil {
			maskBits := 128
			if ip.To4() != nil {
				ip = ip.To4()
				maskBits = 32
			}
			out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(maskBits, maskBits)})
		}
	}
	return out
}

func (g *Gateway) isTrustedProxyAddr(addr net.Addr) bool {
	if addr == nil || len(g.trustedProxyNets) == 0 {
		return false
	}
	host := addr.String()
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}
	for _, n := range g.trustedProxyNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func remoteIPFromAddr(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	raw := addr.String()
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return host
	}
	return raw
}

func (g *Gateway) acquireConnSlot(ip string) bool {
	g.connGuardMu.Lock()
	defer g.connGuardMu.Unlock()
	if g.maxConns > 0 && g.activeConns >= g.maxConns {
		return false
	}
	if ip != "" && g.maxConnsPerIP > 0 && g.activeConnsByIP[ip] >= g.maxConnsPerIP {
		return false
	}
	g.activeConns++
	if ip != "" {
		g.activeConnsByIP[ip]++
	}
	return true
}

// acquirePreHandshakeSlot reserves the global slot immediately on TCP accept, and reserves
// an IP slot immediately for non-proxy peers (trusted proxies defer IP accounting until PROXY v2
// yields the real client IP, then call migrateConnSlot).
func (g *Gateway) acquirePreHandshakeSlot(rawIP string, isTrustedProxy bool) (trackedIP string, ok bool) {
	ip := rawIP
	if isTrustedProxy {
		ip = ""
	}
	if !g.acquireConnSlot(ip) {
		return "", false
	}
	return ip, true
}

// migrateConnSlot transfers an already-acquired connection's per-IP slot from oldIP to newIP
// (keeping the global activeConns slot untouched). If newIP exceeds maxConnsPerIP, oldIP is
// untouched and ok is false so the caller's deferred releaseConnSlot(oldIP) cleans up cleanly.
func (g *Gateway) migrateConnSlot(oldIP, newIP string) bool {
	if oldIP == newIP {
		return true
	}
	g.connGuardMu.Lock()
	defer g.connGuardMu.Unlock()
	if newIP != "" && g.maxConnsPerIP > 0 && g.activeConnsByIP[newIP] >= g.maxConnsPerIP {
		return false
	}
	if oldIP != "" {
		if cur := g.activeConnsByIP[oldIP]; cur <= 1 {
			delete(g.activeConnsByIP, oldIP)
		} else {
			g.activeConnsByIP[oldIP] = cur - 1
		}
	}
	if newIP != "" {
		g.activeConnsByIP[newIP]++
	}
	return true
}

func (g *Gateway) releaseConnSlot(ip string) {
	g.connGuardMu.Lock()
	defer g.connGuardMu.Unlock()
	if g.activeConns > 0 {
		g.activeConns--
	}
	if ip != "" {
		if cur := g.activeConnsByIP[ip]; cur <= 1 {
			delete(g.activeConnsByIP, ip)
		} else {
			g.activeConnsByIP[ip] = cur - 1
		}
	}
}

func (g *Gateway) allowDHExchange(ip string) bool {
	if ip == "" {
		return true
	}
	if g.dhLimiter != nil {
		return g.dhLimiter.Allow(ip, time.Minute, maxDHExchangesPerIPMin)
	}
	return true
}

func (g *Gateway) markRevoked(permKeyID int64, dbSessionID string) {
	now := time.Now()
	g.revokedMu.Lock()
	defer g.revokedMu.Unlock()
	if permKeyID != 0 {
		g.revokedPermKeys[permKeyID] = now
	}
	if dbSessionID != "" {
		g.revokedSessions[dbSessionID] = now
	}
	if len(g.revokedPermKeys) > 10000 {
		cutoff := now.Add(-revokedEntryTTL)
		for k, t := range g.revokedPermKeys {
			if t.Before(cutoff) {
				delete(g.revokedPermKeys, k)
			}
		}
	}
	if len(g.revokedSessions) > 10000 {
		cutoff := now.Add(-revokedEntryTTL)
		for k, t := range g.revokedSessions {
			if t.Before(cutoff) {
				delete(g.revokedSessions, k)
			}
		}
	}
	if dbSessionID != "" {
		g.InvalidateAuthCacheForSession(dbSessionID)
	}
	if permKeyID != 0 {
		g.InvalidateAuthCacheForSession(mtSessionIDForPermKey(permKeyID))
	}
}

func (g *Gateway) clearRevoked(permKeyID int64, dbSessionID string) {
	g.revokedMu.Lock()
	defer g.revokedMu.Unlock()
	if permKeyID != 0 {
		delete(g.revokedPermKeys, permKeyID)
	}
	if dbSessionID != "" {
		delete(g.revokedSessions, dbSessionID)
	}
}

func (g *Gateway) isRevokedInMemory(permKeyID, authKeyID int64, dbSessionID string) bool {
	g.revokedMu.RLock()
	defer g.revokedMu.RUnlock()
	if permKeyID != 0 {
		if _, ok := g.revokedPermKeys[permKeyID]; ok {
			return true
		}
	}
	if authKeyID != 0 {
		if _, ok := g.revokedPermKeys[authKeyID]; ok {
			return true
		}
	}
	if dbSessionID != "" {
		if _, ok := g.revokedSessions[dbSessionID]; ok {
			return true
		}
	}
	return false
}

func (g *Gateway) permKeyForAuthKey(authKeyID int64) int64 {
	if authKeyID == 0 {
		return 0
	}
	g.mu.RLock()
	e := g.authKeys[authKeyID]
	if e == nil && g.unboundAuthKeys != nil {
		e, _ = g.unboundAuthKeys.GetReadLocked(authKeyID)
	}
	g.mu.RUnlock()
	if e != nil && e.PermAuthKeyID != 0 {
		return e.PermAuthKeyID
	}
	return authKeyID
}

func (g *Gateway) touchSessionThrottled(ctx context.Context, dbSessionID string) {
	if dbSessionID == "" || g.store == nil {
		return
	}
	now := time.Now()
	g.sessionTouchMu.Lock()
	last := g.sessionLastTouch[dbSessionID]
	if !last.IsZero() && now.Sub(last) < sessionTouchInterval {
		g.sessionTouchMu.Unlock()
		return
	}
	if len(g.sessionLastTouch) > 50000 {
		cutoff := now.Add(-sessionTouchInterval)
		for k, t := range g.sessionLastTouch {
			if t.Before(cutoff) {
				delete(g.sessionLastTouch, k)
			}
		}
	}
	g.sessionLastTouch[dbSessionID] = now
	g.sessionTouchMu.Unlock()

	tctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = g.store.TouchSession(tctx, dbSessionID)
}

// IsUserOnline reports whether uid has at least one live MTProto session.
func (g *Gateway) IsUserOnline(uid string) bool {
	if uid == "" {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.sessionsByUser[uid]) > 0
}

// pushUpdatesTooLong nudges a victim session so native clients immediately issue
// updates.getDifference and observe 401 SESSION_REVOKED within <200ms.
func (g *Gateway) pushUpdatesTooLong(sess *liveSession) {
	if sess == nil || sess.getConn() == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = g.sendEncrypted(ctx, sess, proto.MessageFromServer, true, &tg.UpdatesTooLong{})
}

func (g *Gateway) effectiveKickFlushDelay() time.Duration {
	if g.kickFlushDelay > 0 {
		return g.kickFlushDelay
	}
	return defaultKickFlushDelay
}

// retryDBOnce retries a transient database write once after 50ms and logs failures cleanly.
func retryDBOnce(opName string, fn func() error) {
	if err := fn(); err != nil {
		time.Sleep(50 * time.Millisecond)
		if err2 := fn(); err2 != nil {
			log.Printf("[mtproto] %s failed after retry: %v", opName, err2)
		}
	}
}

// loadSignedRoutesFile reloads SIGNED_ROUTES_FILE when mtime changes, returning true if updated.
func (g *Gateway) loadSignedRoutesFile() bool {
	return g.loadSignedRoutesFileForce(false)
}

func (g *Gateway) loadSignedRoutesFileForce(force bool) bool {
	path := strings.TrimSpace(g.cfg.SignedRoutesFile)
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	g.routesMu.RLock()
	same := !force && !g.routesMtime.IsZero() && st.ModTime().Equal(g.routesMtime)
	g.routesMu.RUnlock()
	if same {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return false
	}
	var manifest routesign.SignedManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false
	}
	var endpoints []routesign.Endpoint
	pubKey := strings.TrimSpace(g.cfg.RouteSignPublicKey)
	requireEd25519 := false
	if pubKey != "" {
		if dec, dErr := base64.StdEncoding.DecodeString(pubKey); dErr == nil && len(dec) == ed25519.PublicKeySize {
			requireEd25519 = true
		}
	}
	if requireEd25519 {
		// P0-7: Fail CLOSED whenever a valid 32-byte Ed25519 RouteSignPublicKey is configured.
		// Never fall through to unverified manifest.Payload.Endpoints if signature is missing or invalid!
		if strings.TrimSpace(manifest.PayloadB64) == "" || strings.TrimSpace(manifest.SignatureB64) == "" {
			log.Printf("[mtproto] routesign fail-closed: missing payload_b64 or signature_b64 in %s", path)
			return false
		}
		verified, vErr := routesign.Verify(&manifest, pubKey, time.Now().UTC())
		if vErr != nil || verified == nil || len(verified.Endpoints) == 0 {
			log.Printf("[mtproto] routesign fail-closed: signature verification failed for %s: %v", path, vErr)
			return false
		}
		endpoints = verified.Endpoints
	} else {
		if pubKey != "" && manifest.PayloadB64 != "" && manifest.SignatureB64 != "" {
			if verified, vErr := routesign.Verify(&manifest, pubKey, time.Now().UTC()); vErr == nil && verified != nil {
				endpoints = verified.Endpoints
			}
		}
		if len(endpoints) == 0 && len(manifest.Payload.Endpoints) > 0 {
			endpoints = manifest.Payload.Endpoints
		}
	}
	if len(endpoints) == 0 {
		return false
	}
	g.routesMu.Lock()
	hadPrev := !g.routesMtime.IsZero()
	g.routesMtime = st.ModTime()
	g.routesEndpoints = endpoints
	g.routesMu.Unlock()
	return force || hadPrev
}

func (g *Gateway) currentRouteEndpoints() []routesign.Endpoint {
	g.routesMu.RLock()
	out := append([]routesign.Endpoint(nil), g.routesEndpoints...)
	g.routesMu.RUnlock()
	return out
}

// StartRouteReloader watches SIGNED_ROUTES_FILE for mtime changes and pushes tg.UpdateConfig
// to all connected MTProto clients so they pick up updated DC options without relogin.
func (g *Gateway) StartRouteReloader(ctx context.Context) {
	if strings.TrimSpace(g.cfg.SignedRoutesFile) == "" {
		return
	}
	g.loadSignedRoutesFile()
	ticker := time.NewTicker(routeReloadCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if g.loadSignedRoutesFile() {
				g.broadcastUpdateConfig()
			}
		}
	}
}

func (g *Gateway) broadcastUpdateConfig() {
	g.mu.RLock()
	targets := make([]*liveSession, 0, len(g.liveSessions))
	for _, ls := range g.liveSessions {
		if ls != nil && ls.getUserUID() != "" && ls.getConn() != nil && !ls.withoutUpdates.Load() {
			targets = append(targets, ls)
		}
	}
	g.mu.RUnlock()
	upd := &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateConfig{}},
		Date:    int(time.Now().Unix()),
	}
	const maxConcurrentConfigPushes = 32
	sem := make(chan struct{}, maxConcurrentConfigPushes)
	for _, ls := range targets {
		sem <- struct{}{}
		go func(s *liveSession) {
			defer func() { <-sem }()
			pctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = g.sendEncrypted(pctx, s, proto.MessageFromServer, true, upd)
		}(ls)
	}
}
