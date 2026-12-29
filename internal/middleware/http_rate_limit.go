package middleware

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/delivery"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/response"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/telemetry"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

type LimiterType string

const (
	LimiterTypeIP   LimiterType = "ip"
	LimiterTypeUser LimiterType = "user"
)

type RateLimitFailurePolicy string

const (
	RateLimitFailOpen   RateLimitFailurePolicy = "fail_open"
	RateLimitFailClosed RateLimitFailurePolicy = "fail_closed"
)

const (
	RateLimitBucketPublic = "public"
	RateLimitBucketLogin  = "login"
	RateLimitBucketAuth   = "auth"
)

// RedisRateLimitOptions configures the Redis key bucket namespace and outage behavior.
type RedisRateLimitOptions struct {
	Bucket        string
	FailurePolicy RateLimitFailurePolicy
}

// rateLimitScript is a Lua script to atomically increment and set expiry if needed.
// KEYS[1]: rate limit key
// ARGV[1]: window in seconds
var rateLimitScript = redis.NewScript(`
	local current = redis.call("INCR", KEYS[1])
	if current == 1 then
		redis.call("EXPIRE", KEYS[1], ARGV[1])
	end
	return current
`)

type clientLimiter struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

type IPRateLimiter struct {
	ips    map[string]*clientLimiter
	mu     *sync.RWMutex
	r      rate.Limit
	b      int
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewIPRateLimiter(r rate.Limit, b int) *IPRateLimiter {
	return &IPRateLimiter{
		ips: make(map[string]*clientLimiter),
		mu:  &sync.RWMutex{},
		r:   r,
		b:   b,
	}
}

func (i *IPRateLimiter) GetLimiter(ip string) *rate.Limiter {
	i.mu.Lock()
	defer i.mu.Unlock()

	entry, exists := i.ips[ip]
	if !exists {
		entry = &clientLimiter{
			limiter: rate.NewLimiter(i.r, i.b),
		}
		i.ips[ip] = entry
	}
	entry.lastSeen = time.Now()

	return entry.limiter
}

// StartCleanup starts a background goroutine that removes idle entries until ctx is cancelled or Stop is called.
func (i *IPRateLimiter) StartCleanup(ctx context.Context, interval, maxIdle time.Duration) {
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = 1 * time.Minute
	}
	if maxIdle <= 0 {
		maxIdle = 3 * time.Minute
	}

	cleanupCtx, cancel := context.WithCancel(ctx)
	i.mu.Lock()
	if i.cancel != nil {
		i.mu.Unlock()
		cancel()
		return
	}
	i.cancel = cancel
	i.wg.Add(1)
	i.mu.Unlock()

	go func() {
		defer i.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-cleanupCtx.Done():
				return
			case <-ticker.C:
				i.cleanupExpired(maxIdle)
			}
		}
	}()
}

func (i *IPRateLimiter) cleanupExpired(maxIdle time.Duration) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for ip, client := range i.ips {
		if time.Since(client.lastSeen) > maxIdle {
			delete(i.ips, ip)
		}
	}
}

// Stop cancels the cleanup goroutine if running and waits for it to exit.
func (i *IPRateLimiter) Stop() {
	i.mu.Lock()
	cancel := i.cancel
	i.cancel = nil
	i.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	i.wg.Wait()
}

type clientIPCtxKey struct{}

// HTTPTrustedProxyMiddleware resolves the real client IP from X-Forwarded-For or X-Real-IP
// only when the immediate peer address matches one of the configured trusted proxy IPs/CIDRs.
func HTTPTrustedProxyMiddleware(trustedProxies []string, log *logrus.Logger) delivery.Middleware {
	var prefixes []netip.Prefix
	for _, entry := range trustedProxies {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				if log != nil {
					log.WithError(err).Warnf("Ignoring invalid trusted proxy CIDR: %s", entry)
				}
				continue
			}
			prefixes = append(prefixes, p.Masked())
		} else {
			addr, err := netip.ParseAddr(entry)
			if err != nil {
				if log != nil {
					log.WithError(err).Warnf("Ignoring invalid trusted proxy IP: %s", entry)
				}
				continue
			}
			addr = addr.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}

	if len(prefixes) == 0 {
		return func(next http.Handler) http.Handler {
			return next
		}
	}

	isTrusted := func(ipStr string) bool {
		addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
		if err != nil {
			return false
		}
		addr = addr.Unmap()
		for _, p := range prefixes {
			if p.Contains(addr) {
				return true
			}
		}
		return false
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			remoteIP := remoteHostIP(r.RemoteAddr)
			if remoteIP != "" && isTrusted(remoteIP) {
				resolved := ""
				if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
					parts := strings.Split(xff, ",")
					for i := len(parts) - 1; i >= 0; i-- {
						candidate := strings.TrimSpace(parts[i])
						if candidate == "" {
							continue
						}
						if !isTrusted(candidate) {
							resolved = candidate
							break
						}
					}
					if resolved == "" && len(parts) > 0 {
						resolved = strings.TrimSpace(parts[0])
					}
				} else if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
					resolved = xri
				}

				if resolved != "" {
					ctx := context.WithValue(r.Context(), clientIPCtxKey{}, resolved)
					r = r.WithContext(ctx)
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func remoteHostIP(remoteAddr string) string {
	addr := strings.TrimSpace(remoteAddr)
	if addr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

func extractClientIP(r *http.Request) string {
	if resolved, ok := r.Context().Value(clientIPCtxKey{}).(string); ok && resolved != "" {
		return resolved
	}
	return remoteHostIP(r.RemoteAddr)
}

func isLocalhostIP(ip string) bool {
	return ip == "127.0.0.1" || ip == "::1"
}

func defaultRateLimitBucket(limiterType LimiterType) string {
	if limiterType == LimiterTypeUser {
		return RateLimitBucketAuth
	}
	return RateLimitBucketPublic
}

func buildRateLimitKey(bucket string, limiterType LimiterType, r *http.Request, clientIP string) (key, identifier string) {
	if bucket == "" {
		bucket = defaultRateLimitBucket(limiterType)
	}
	if limiterType == LimiterTypeUser {
		if userID, ok := delivery.GetContextString(r.Context(), delivery.UserIDKey); ok {
			return fmt.Sprintf("rate_limit:%s:user:%s", bucket, userID), userID
		}
		return fmt.Sprintf("rate_limit:%s:ip_fallback:%s", bucket, clientIP), clientIP
	}
	return fmt.Sprintf("rate_limit:%s:%s:%s", bucket, limiterType, clientIP), clientIP
}

// HTTPRateLimitMiddlewareRedis implements a Redis-backed fixed-window rate limiter with default tier options.
func HTTPRateLimitMiddlewareRedis(rdb *redis.Client, log *logrus.Logger, limiterType LimiterType, limit int, windowSeconds int) delivery.Middleware {
	return HTTPRateLimitMiddlewareRedisWithOptions(rdb, log, limiterType, limit, windowSeconds, RedisRateLimitOptions{
		Bucket:        defaultRateLimitBucket(limiterType),
		FailurePolicy: RateLimitFailOpen,
	})
}

// HTTPRateLimitMiddlewareRedisWithOptions implements a Redis-backed fixed-window rate limiter
// with an isolated bucket namespace and explicit fail-open or fail-closed outage behavior.
func HTTPRateLimitMiddlewareRedisWithOptions(rdb *redis.Client, log *logrus.Logger, limiterType LimiterType, limit int, windowSeconds int, opts RedisRateLimitOptions) delivery.Middleware {
	if limit < 1 {
		limit = 1
	}
	if windowSeconds < 1 {
		windowSeconds = 60
	}
	bucket := strings.TrimSpace(opts.Bucket)
	if bucket == "" {
		bucket = defaultRateLimitBucket(limiterType)
	}
	failurePolicy := opts.FailurePolicy
	if failurePolicy == "" {
		failurePolicy = RateLimitFailOpen
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clientIP := extractClientIP(r)
			if isLocalhostIP(clientIP) {
				next.ServeHTTP(w, r)
				return
			}

			if rdb == nil {
				if failurePolicy == RateLimitFailClosed {
					if log != nil {
						log.Errorf("Rate limit redis client is nil for fail-closed bucket %s", bucket)
					}
					response.WriteError(w, http.StatusServiceUnavailable, errors.New("rate limiter unavailable"), "service temporarily unavailable")
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			key, identifier := buildRateLimitKey(bucket, limiterType, r, clientIP)

			count, err := rateLimitScript.Run(r.Context(), rdb, []string{key}, windowSeconds).Int64()
			if err != nil {
				if log != nil {
					log.Errorf("Rate limit redis error (bucket=%s, policy=%s): %v", bucket, failurePolicy, err)
				}
				if failurePolicy == RateLimitFailClosed {
					response.WriteError(w, http.StatusServiceUnavailable, errors.New("rate limiter unavailable"), "service temporarily unavailable")
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			remaining := int64(limit) - count
			if remaining < 0 {
				remaining = 0
			}
			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
			w.Header().Set("X-RateLimit-Remaining", strconv.FormatInt(remaining, 10))

			if count > int64(limit) {
				telemetry.RecordRateLimitRejection(string(limiterType))
				w.Header().Set("Retry-After", strconv.Itoa(windowSeconds))
				if log != nil {
					log.Warnf("Rate limit exceeded for bucket=%s %s: %s (Count: %d, Limit: %d)", bucket, limiterType, identifier, count, limit)
				}
				response.WriteError(w, http.StatusTooManyRequests, exception.ErrTooManyRequests, "Too many requests, please try again later.")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// HTTPRateLimitMiddlewareMemoryWithLimiter wraps an externally managed IPRateLimiter as middleware.
func HTTPRateLimitMiddlewareMemoryWithLimiter(limiter *IPRateLimiter) delivery.Middleware {
	return func(next http.Handler) http.Handler {
		if limiter == nil {
			return next
		}
		rps := float64(limiter.r)
		burst := limiter.b

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := extractClientIP(r)
			if isLocalhostIP(ip) {
				next.ServeHTTP(w, r)
				return
			}

			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(burst))

			ipLimiter := limiter.GetLimiter(ip)
			if !ipLimiter.Allow() {
				telemetry.RecordRateLimitRejection("memory")
				retryAfter := 1
				if rps > 0 && rps < 1 {
					retryAfter = int(math.Ceil(1.0 / rps))
				}
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				response.WriteError(w, http.StatusTooManyRequests, exception.ErrTooManyRequests, "rate limit exceeded")
				return
			}

			remaining := int(ipLimiter.Tokens())
			if remaining < 0 {
				remaining = 0
			}
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))

			next.ServeHTTP(w, r)
		})
	}
}

// HTTPRateLimitMiddlewareMemoryWithStop creates a memory rate limiter, starts its cleanup goroutine,
// and returns the middleware along with an idempotent Stop function.
func HTTPRateLimitMiddlewareMemoryWithStop(rps float64, burst int) (delivery.Middleware, func()) {
	limiter := NewIPRateLimiter(rate.Limit(rps), burst)
	limiter.StartCleanup(context.Background(), 1*time.Minute, 3*time.Minute)
	return HTTPRateLimitMiddlewareMemoryWithLimiter(limiter), limiter.Stop
}

// HTTPRateLimitMiddlewareMemory implements an in-memory per-IP token bucket rate limiter for net/http.
func HTTPRateLimitMiddlewareMemory(rps float64, burst int) delivery.Middleware {
	mw, _ := HTTPRateLimitMiddlewareMemoryWithStop(rps, burst)
	return mw
}
