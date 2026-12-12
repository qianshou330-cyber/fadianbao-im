package api

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type tokenBucket struct {
	tokens   float64
	lastRef  time.Time
	lastSeen time.Time
}

// IPRateLimiter provides lightweight zero-dependency token-bucket rate limiting
// per client IP with trusted-proxy CIDR awareness and automatic stale cleanup.
type IPRateLimiter struct {
	ratePerSec   float64
	burst        float64
	trustedCIDRs []*net.IPNet

	mu      sync.Mutex
	buckets map[string]*tokenBucket
	ops     int
}

func NewIPRateLimiter(ratePerSec, burst float64, trustedCIDRsRaw string) *IPRateLimiter {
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
	return &IPRateLimiter{
		ratePerSec:   ratePerSec,
		burst:        burst,
		trustedCIDRs: cidrs,
		buckets:      make(map[string]*tokenBucket),
	}
}

func (rl *IPRateLimiter) isTrustedProxy(remoteIP net.IP) bool {
	if remoteIP == nil {
		return false
	}
	if remoteIP.IsLoopback() || remoteIP.IsPrivate() {
		return true
	}
	for _, c := range rl.trustedCIDRs {
		if c.Contains(remoteIP) {
			return true
		}
	}
	return false
}

func (rl *IPRateLimiter) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	remoteIP := net.ParseIP(strings.TrimSpace(host))
	if rl.isTrustedProxy(remoteIP) {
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

func (rl *IPRateLimiter) Allow(key string) (bool, int) {
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rl.ops++
	if rl.ops%512 == 0 {
		cutoff := now.Add(-10 * time.Minute)
		for k, b := range rl.buckets {
			if b.lastSeen.Before(cutoff) {
				delete(rl.buckets, k)
			}
		}
	}

	b, ok := rl.buckets[key]
	if !ok {
		b = &tokenBucket{
			tokens:   rl.burst,
			lastRef:  now,
			lastSeen: now,
		}
		rl.buckets[key] = b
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
