package middleware

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/delivery"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/response"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

const (
	DefaultMaxJSONBodyBytes    int64 = 1 << 20   // 1 MiB
	DefaultMaxWebhookBodyBytes int64 = 256 << 10 // 256 KiB
	DefaultMaxAvatarBodyBytes  int64 = 4 << 20   // 4 MiB (2 MiB file + multipart overhead)

	idempotencyLockTTL = 10 * time.Second
)

// releaseIdempotencyLockScript atomically deletes the lock only when its value matches the owner token.
var releaseIdempotencyLockScript = redis.NewScript(`
	if redis.call("GET", KEYS[1]) == ARGV[1] then
		return redis.call("DEL", KEYS[1])
	end
	return 0
`)

var idempotencySegmentReplacer = strings.NewReplacer(
	"%", "%25",
	":", "%3A",
	" ", "%20",
)

type IdempotencyResponse struct {
	PayloadHash string            `json:"payload_hash"`
	Status      int               `json:"status"`
	Headers     map[string]string `json:"headers"`
	Body        []byte            `json:"body"`
}

type idempotencyResponseRecorder struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
	body        *bytes.Buffer
}

func (w *idempotencyResponseRecorder) WriteHeader(code int) {
	if !w.wroteHeader {
		w.statusCode = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *idempotencyResponseRecorder) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.statusCode = http.StatusOK
		w.wroteHeader = true
	}
	w.body.Write(b)
	return w.ResponseWriter.Write(b)
}

func (w *idempotencyResponseRecorder) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *idempotencyResponseRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack not supported")
	}
	return hj.Hijack()
}

func (w *idempotencyResponseRecorder) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func writePayloadTooLarge(w http.ResponseWriter) {
	response.WriteError(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"), "request body exceeds maximum allowed size")
}

func readAndCheckBodyLimit(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxJSONBodyBytes
	}
	if r.ContentLength > maxBytes {
		writePayloadTooLarge(w)
		return nil, false
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil, true
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writePayloadTooLarge(w)
			return nil, false
		}
		response.WriteError(w, http.StatusBadRequest, exception.ErrBadRequest, "failed to read request body")
		return nil, false
	}

	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	r.ContentLength = int64(len(bodyBytes))
	return bodyBytes, true
}

// HTTPBodyLimitMiddleware enforces a maximum request body size before downstream readers run,
// returning 413 Request Entity Too Large for both oversized Content-Length and chunked bodies.
func HTTPBodyLimitMiddleware(maxBytes int64) delivery.Middleware {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxJSONBodyBytes
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := readAndCheckBodyLimit(w, r, maxBytes); !ok {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func sanitizeIdempotencySegment(segment string) string {
	return idempotencySegmentReplacer.Replace(segment)
}

func buildIdempotencyKeys(r *http.Request, idempotencyKey string) (cacheKey, lockKey string) {
	tenantID := database.GetOrganizationID(r.Context())
	if tenantID == "" {
		tenantID, _ = delivery.GetContextString(r.Context(), delivery.OrganizationIDKey)
	}
	if tenantID == "" {
		tenantID = "anon"
	}

	actorID, _ := delivery.GetContextString(r.Context(), delivery.UserIDKey)
	if actorID == "" {
		actorID, _ = delivery.GetContextString(r.Context(), delivery.APIKeyIDKey)
	}
	if actorID == "" {
		actorID = "anon"
	}

	route := r.Pattern
	if route == "" {
		route = r.URL.Path
	} else if _, pattern, ok := strings.Cut(route, " "); ok {
		route = pattern
	}

	suffix := fmt.Sprintf("%s:%s:%s:%s:%s",
		sanitizeIdempotencySegment(tenantID),
		sanitizeIdempotencySegment(actorID),
		r.Method,
		sanitizeIdempotencySegment(route),
		sanitizeIdempotencySegment(idempotencyKey),
	)
	return "idempotency:" + suffix, "idempotency_lock:" + suffix
}

func newIdempotencyLockValue(payloadHash string) string {
	var token [16]byte
	_, _ = rand.Read(token[:])
	return hex.EncodeToString(token[:]) + ":" + payloadHash
}

func extractLockPayloadHash(lockValue string) string {
	if _, hash, ok := strings.Cut(lockValue, ":"); ok {
		return hash
	}
	return lockValue
}

func writeIdempotencyReplayOrConflict(w http.ResponseWriter, cachedResp *IdempotencyResponse, payloadHash string) {
	if cachedResp.PayloadHash != payloadHash {
		response.WriteError(w, http.StatusConflict, exception.ErrConflict, "payload mismatch for same idempotency key")
		return
	}
	for k, v := range cachedResp.Headers {
		w.Header().Set(k, v)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.Header().Set("X-Cache-Lookup", "HIT - Idempotency Replay")
	status := cachedResp.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(cachedResp.Body)
}

// HTTPIdempotencyMiddleware deduplicates mutating requests (POST, PUT, PATCH) keyed by
// (tenant, actor, method, route, Idempotency-Key) using DefaultMaxJSONBodyBytes as body limit.
func HTTPIdempotencyMiddleware(rdb *redis.Client, log *logrus.Logger, ttl time.Duration) delivery.Middleware {
	return HTTPIdempotencyMiddlewareWithMaxBytes(rdb, log, ttl, DefaultMaxJSONBodyBytes)
}

// HTTPIdempotencyMiddlewareWithMaxBytes deduplicates mutating requests with an explicit body size limit.
func HTTPIdempotencyMiddlewareWithMaxBytes(rdb *redis.Client, log *logrus.Logger, ttl time.Duration, maxBytes int64) delivery.Middleware {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxJSONBodyBytes
	}

	return func(next http.Handler) http.Handler {
		if rdb == nil {
			return next
		}

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch {
				next.ServeHTTP(w, r)
				return
			}

			key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
			if key == "" {
				next.ServeHTTP(w, r)
				return
			}

			bodyBytes, ok := readAndCheckBodyLimit(w, r, maxBytes)
			if !ok {
				return
			}

			sum := sha256.Sum256(bodyBytes)
			payloadHash := hex.EncodeToString(sum[:])

			redisKey, lockKey := buildIdempotencyKeys(r, key)
			lockValue := newIdempotencyLockValue(payloadHash)

			acquired, err := rdb.SetNX(r.Context(), lockKey, lockValue, idempotencyLockTTL).Result()
			if err != nil {
				if log != nil {
					log.WithError(err).Error("Idempotency middleware: failed to acquire lock")
				}
				next.ServeHTTP(w, r)
				return
			}

			if !acquired {
				existingLockVal, lockErr := rdb.Get(r.Context(), lockKey).Result()
				if lockErr == nil && existingLockVal != "" {
					if extractLockPayloadHash(existingLockVal) != payloadHash {
						response.WriteError(w, http.StatusConflict, exception.ErrConflict, "payload mismatch for same idempotency key")
						return
					}
				}

				deadline := time.Now().Add(2 * time.Second)
				ticker := time.NewTicker(50 * time.Millisecond)
				defer ticker.Stop()

				for time.Now().Before(deadline) {
					cachedData, cacheErr := rdb.Get(r.Context(), redisKey).Result()
					if cacheErr == nil && cachedData != "" {
						var cachedResp IdempotencyResponse
						if err := json.Unmarshal([]byte(cachedData), &cachedResp); err == nil {
							writeIdempotencyReplayOrConflict(w, &cachedResp, payloadHash)
							return
						}
					}

					select {
					case <-r.Context().Done():
						response.WriteError(w, http.StatusRequestTimeout, errors.New("idempotency wait cancelled"), "request cancelled while waiting for idempotent replay")
						return
					case <-ticker.C:
					}
				}

				response.WriteError(w, http.StatusConflict, exception.ErrConflict, "original request still processing")
				return
			}

			defer func() {
				_ = releaseIdempotencyLockScript.Run(context.WithoutCancel(r.Context()), rdb, []string{lockKey}, lockValue).Err()
			}()

			cachedData, err := rdb.Get(r.Context(), redisKey).Result()
			if err == nil && cachedData != "" {
				var cachedResp IdempotencyResponse
				if err := json.Unmarshal([]byte(cachedData), &cachedResp); err == nil {
					writeIdempotencyReplayOrConflict(w, &cachedResp, payloadHash)
					return
				}
			}

			rec := &idempotencyResponseRecorder{
				ResponseWriter: w,
				statusCode:     http.StatusOK,
				body:           bytes.NewBuffer(nil),
			}

			next.ServeHTTP(rec, r)

			if rec.statusCode >= 200 && rec.statusCode < 300 {
				headers := make(map[string]string)
				if contentType := rec.Header().Get("Content-Type"); contentType != "" {
					headers["Content-Type"] = contentType
				}

				respToCache := IdempotencyResponse{
					PayloadHash: payloadHash,
					Status:      rec.statusCode,
					Headers:     headers,
					Body:        rec.body.Bytes(),
				}

				cachedBytes, err := json.Marshal(respToCache)
				if err == nil {
					cacheCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
					defer cancel()
					_ = rdb.Set(cacheCtx, redisKey, cachedBytes, ttl).Err()
				}
			}
		})
	}
}
