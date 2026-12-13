package api

import (
	"container/list"
	"fmt"
	"hash/fnv"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	rateLimitShardCount    = 32
	rateLimitMaxTotalItems = 50000
	rateLimitMaxPerShard   = (rateLimitMaxTotalItems + rateLimitShardCount - 1) / rateLimitShardCount
)

type tokenBucket struct {
	key      string
	tokens   float64
	lastRef  time.Time
	lastSeen time.Time
	elem     *list.Element
}

type rateLimitShard struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	lru     *list.List // front = most recently used, back = least recently used
	ops     int
}

// IPRateLimiter provides bounded, sharded LRU token-bucket rate limiting (max 50k entries)
// per client IP with strict TRUSTED_PROXY_CIDRS awareness to prevent CC/botnet memory exhaustion.
type IPRateLimiter struct {
	ratePerSec   float64
	burst        float64
	trustedCIDRs []*net.IPNet
	strictCIDRs  bool
	shards       [rateLimitShardCount]rateLimitShard
}

func parseTrustedProxyCIDRs(trustedCIDRsRaw string) []*net.IPNet {
	var cidrs []*net.IPNet
	for _, raw := range strings.Split(trustedCIDRsRaw, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "/") {
			if strings.Contains(raw, ":") {
				raw += "/128"
			} else {
				raw += "/32"
			}
		}
		if _, ipNet, err := net.ParseCIDR(raw); err == nil {
			cidrs = append(cidrs, ipNet)
		}
	}
	return cidrs
}

func isTrustedProxyIP(remoteIP net.IP, trustedCIDRs []*net.IPNet, strictCIDRs bool) bool {
	if remoteIP == nil {
		return false
	}
	if strictCIDRs {
		for _, c := range trustedCIDRs {
			if c.Contains(remoteIP) {
				return true
			}
		}
		return false
	}
	// When TRUSTED_PROXY_CIDRS is unset, only loopback / RFC1918 local reverse proxies are trusted.
	return remoteIP.IsLoopback() || remoteIP.IsPrivate()
}

func extractClientIP(r *http.Request, trustedCIDRs []*net.IPNet, strictCIDRs bool) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	remoteIP := net.ParseIP(strings.TrimSpace(host))
	if isTrustedProxyIP(remoteIP, trustedCIDRs, strictCIDRs) {
		if ali := strings.TrimSpace(r.Header.Get("Ali-CDN-Real-IP")); ali != "" {
			if first := strings.TrimSpace(strings.Split(ali, ",")[0]); first != "" {
				return first
			}
		}
		if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
			return cf
		}
		if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
			return realIP
		}
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			// Right-to-left walk: skip trusted proxies to select the rightmost untrusted client hop.
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if cand == "" {
					continue
				}
				if ip := net.ParseIP(cand); ip != nil {
					if isTrustedProxyIP(ip, trustedCIDRs, strictCIDRs) {
						continue
					}
					return ip.String()
				}
				return cand
			}
			if first := strings.TrimSpace(parts[0]); first != "" {
				return first
			}
		}
	}
	if remoteIP != nil {
		return remoteIP.String()
	}
	return host
}

func NewIPRateLimiter(ratePerSec, burst float64, trustedCIDRsRaw string) *IPRateLimiter {
	cidrs := parseTrustedProxyCIDRs(trustedCIDRsRaw)
	rl := &IPRateLimiter{
		ratePerSec:   ratePerSec,
		burst:        burst,
		trustedCIDRs: cidrs,
		strictCIDRs:  len(cidrs) > 0,
	}
	for i := range rl.shards {
		rl.shards[i].buckets = make(map[string]*tokenBucket, 64)
		rl.shards[i].lru = list.New()
	}
	return rl
}

func (rl *IPRateLimiter) isTrustedProxy(remoteIP net.IP) bool {
	return isTrustedProxyIP(remoteIP, rl.trustedCIDRs, rl.strictCIDRs)
}

func (rl *IPRateLimiter) clientIP(r *http.Request) string {
	return extractClientIP(r, rl.trustedCIDRs, rl.strictCIDRs)
}

func (rl *IPRateLimiter) shardFor(key string) *rateLimitShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &rl.shards[h.Sum32()%rateLimitShardCount]
}

// EntryCount returns the current total number of tracked buckets across all shards.
func (rl *IPRateLimiter) EntryCount() int {
	total := 0
	for i := range rl.shards {
		sh := &rl.shards[i]
		sh.mu.Lock()
		total += len(sh.buckets)
		sh.mu.Unlock()
	}
	return total
}

func (rl *IPRateLimiter) Allow(key string) (bool, int) {
	now := time.Now()
	sh := rl.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	sh.ops++
	if sh.ops%512 == 0 {
		cutoff := now.Add(-10 * time.Minute)
		for back := sh.lru.Back(); back != nil; {
			prev := back.Prev()
			tb := back.Value.(*tokenBucket)
			if tb.lastSeen.Before(cutoff) {
				sh.lru.Remove(back)
				delete(sh.buckets, tb.key)
				back = prev
			} else {
				break
			}
		}
	}

	b, ok := sh.buckets[key]
	if !ok {
		for len(sh.buckets) >= rateLimitMaxPerShard {
			oldest := sh.lru.Back()
			if oldest == nil {
				break
			}
			evicted := oldest.Value.(*tokenBucket)
			sh.lru.Remove(oldest)
			delete(sh.buckets, evicted.key)
		}
		b = &tokenBucket{
			key:      key,
			tokens:   rl.burst,
			lastRef:  now,
			lastSeen: now,
		}
		b.elem = sh.lru.PushFront(b)
		sh.buckets[key] = b
	} else if b.elem != nil {
		sh.lru.MoveToFront(b.elem)
	}
	elapsed := now.Sub(b.lastRef).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(rl.burst, b.tokens+elapsed*rl.ratePerSec)
		b.lastRef = now
	}
	b.lastSeen = now
	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}
	waitSec := int(math.Ceil((1.0 - b.tokens) / rl.ratePerSec))
	if waitSec < 1 {
		waitSec = 1
	}
	return false, waitSec
}

func (rl *IPRateLimiter) Middleware(scope string) func(http.Handler) http.Handler {
	return rl.MiddlewareWithExempt(scope, nil)
}

func (rl *IPRateLimiter) MiddlewareWithExempt(scope string, exempt func(*http.Request) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodOptions || (exempt != nil && exempt(r)) {
				next.ServeHTTP(w, r)
				return
			}
			key := scope + ":" + rl.clientIP(r)
			ok, retryAfter := rl.Allow(key)
			if !ok {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
				writeErr(w, http.StatusTooManyRequests, "请求过于频繁，请稍后重试")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func maxBodyBytesMiddleware(limitBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil &&
				!strings.HasPrefix(r.URL.Path, "/api/v1/media/upload") &&
				!strings.HasSuffix(r.URL.Path, "/upload-package") {
				r.Body = http.MaxBytesReader(w, r.Body, limitBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}
