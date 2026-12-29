package middleware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/delivery"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/mocking"
	apiKeyModel "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/api_key/model"
	apiKeyMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/api_key/test/mocks"
	authMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/test/mocks"
	authUsecase "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/usecase"
	orgEntity "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/organization/entity"
	orgMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/organization/test/mocks"
	userEntity "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/entity"
	userMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/constants"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/jwt"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/telemetry"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/ws"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redismock/v9"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

type httpMockCasbinEnforcer struct {
	mock.Mock
}

func (m *httpMockCasbinEnforcer) Enforce(rvals ...any) (bool, error) {
	args := m.Called(rvals...)
	return args.Bool(0), args.Error(1)
}

func newDiscardLogger() *logrus.Logger {
	log := logrus.New()
	log.SetOutput(io.Discard)
	return log
}

func TestHTTPRequestIDMiddleware(t *testing.T) {
	mw := HTTPRequestIDMiddleware()

	t.Run("generates request ID when missing", func(t *testing.T) {
		var ctxReqID string
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctxReqID, _ = r.Context().Value(constants.RequestIDKey).(string)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		headerID := w.Header().Get("X-Request-ID")
		assert.NotEmpty(t, headerID)
		assert.Equal(t, headerID, ctxReqID)
	})

	t.Run("preserves existing request ID", func(t *testing.T) {
		var ctxReqID string
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctxReqID, _ = r.Context().Value(constants.RequestIDKey).(string)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set("X-Request-ID", "custom-req-123")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, "custom-req-123", w.Header().Get("X-Request-ID"))
		assert.Equal(t, "custom-req-123", ctxReqID)
	})
}

func TestHTTPRequestLogger(t *testing.T) {
	t.Run("logs route, auth_method, response_bytes, and preserves Flusher and Unwrap", func(t *testing.T) {
		buf := &bytes.Buffer{}
		log := logrus.New()
		log.SetOutput(buf)
		log.SetFormatter(&logrus.JSONFormatter{})

		mux := http.NewServeMux()
		var flusherOK bool
		var unwrappedOK bool

		mux.Handle("GET /api/v1/items/{id}", HTTPRequestLogger(log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, flusherOK = w.(http.Flusher)
			if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
				unwrappedOK = u.Unwrap() != nil
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/items/42", nil)
		ctx := delivery.SetContextValue(req.Context(), delivery.AuthMethodKey, "jwt")
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()

		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusCreated, w.Code)
		assert.True(t, flusherOK, "responseRecorder must satisfy http.Flusher")
		assert.True(t, unwrappedOK, "responseRecorder must satisfy Unwrap")

		var entry map[string]any
		require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
		assert.Equal(t, "http_request", entry["type"])
		assert.Equal(t, "GET /api/v1/items/{id}", entry["route"])
		assert.Equal(t, "jwt", entry["auth_method"])
		assert.Equal(t, float64(http.StatusCreated), entry["status"])
		assert.Equal(t, float64(len(`{"ok":true}`)), entry["response_bytes"])
		assert.Equal(t, float64(len(`{"ok":true}`)), entry["data_length"])
	})

	t.Run("falls back to unknown route and logs 4xx/5xx levels", func(t *testing.T) {
		for _, tc := range []struct {
			code  int
			level string
		}{
			{http.StatusBadRequest, "warning"},
			{http.StatusInternalServerError, "error"},
		} {
			buf := &bytes.Buffer{}
			log := logrus.New()
			log.SetOutput(buf)
			log.SetFormatter(&logrus.JSONFormatter{})

			h := HTTPRequestLogger(log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
			}))

			req := httptest.NewRequest(http.MethodGet, "/direct", nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)

			var entry map[string]any
			require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
			assert.Equal(t, "unknown", entry["route"])
			assert.Equal(t, tc.level, entry["level"])
		}
	})
}

func TestHTTPRecoveryMiddleware(t *testing.T) {
	t.Run("recovers panic before header written and logs with context", func(t *testing.T) {
		buf := &bytes.Buffer{}
		log := logrus.New()
		log.SetOutput(buf)
		log.SetFormatter(&logrus.JSONFormatter{})

		h := delivery.Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("boom")
		}), HTTPRequestIDMiddleware(), HTTPRecoveryMiddleware(log))

		req := httptest.NewRequest(http.MethodGet, "/panic", nil)
		req.Header.Set("X-Request-ID", "panic-req-1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), "internal server error")

		var entry map[string]any
		require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
		assert.Equal(t, "panic_recovery", entry["type"])
		assert.Equal(t, "panic-req-1", entry["request_id"])
	})

	t.Run("does not overwrite response when headers already written before panic", func(t *testing.T) {
		log := newDiscardLogger()
		h := HTTPRecoveryMiddleware(log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("partial"))
			panic("late panic")
		}))

		req := httptest.NewRequest(http.MethodGet, "/late-panic", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusAccepted, w.Code)
		assert.Equal(t, "partial", w.Body.String())
	})
}

func TestHTTPSecurityMiddleware(t *testing.T) {
	h := HTTPSecurityMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/sec", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "DENY", w.Header().Get("X-Frame-Options"))
	assert.Equal(t, "1; mode=block", w.Header().Get("X-XSS-Protection"))
	assert.Equal(t, "max-age=31536000; includeSubDomains", w.Header().Get("Strict-Transport-Security"))
	assert.Equal(t, "strict-origin-when-cross-origin", w.Header().Get("Referrer-Policy"))
	assert.NotEmpty(t, w.Header().Get("Content-Security-Policy"))
	assert.NotEmpty(t, w.Header().Get("Permissions-Policy"))
}

func TestHTTPCORSMiddleware(t *testing.T) {
	t.Run("handles OPTIONS preflight for allowed origin with 204", func(t *testing.T) {
		nextCalled := false
		h := HTTPCORSMiddleware([]string{"https://app.example.com"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nextCalled = true
		}))

		req := httptest.NewRequest(http.MethodOptions, "/api/v1/projects", nil)
		req.Header.Set("Origin", "https://app.example.com")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusNoContent, w.Code)
		assert.False(t, nextCalled)
		assert.Equal(t, "https://app.example.com", w.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "true", w.Header().Get("Access-Control-Allow-Credentials"))
	})

	t.Run("wildcard origin sets star without credentials", func(t *testing.T) {
		h := HTTPCORSMiddleware([]string{"*"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		req.Header.Set("Origin", "https://any.example.com")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
		assert.Empty(t, w.Header().Get("Access-Control-Allow-Credentials"))
	})

	t.Run("disallowed origin omits Access-Control-Allow-Origin", func(t *testing.T) {
		h := HTTPCORSMiddleware([]string{"https://allowed.example.com"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		req.Header.Set("Origin", "https://evil.example.com")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Empty(t, w.Header().Get("Access-Control-Allow-Origin"))
	})
}

func TestHTTPCSRFMiddleware(t *testing.T) {
	log := newDiscardLogger()
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := HTTPCSRFMiddleware(log)(okHandler)

	t.Run("safe method GET bypasses CSRF", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users/me", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("unvalidated raw Authorization header cannot bypass CSRF", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
		req.Header.Set("Authorization", "Bearer forged-or-dummy")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("unvalidated raw X-API-Key header cannot bypass CSRF", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
		req.Header.Set("X-API-Key", "sk_live_unvalidated")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("validated Bearer auth through AuthMiddleware bypasses CSRF", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		authMw := NewAuthMiddleware(mockAuthUC, log, mocking.NewMockTicketManager(t))
		claims := &jwt.Claims{UserID: "u-1", SessionID: "s-1", Role: "role:user", Username: "alice"}
		mockAuthUC.On("ValidateAccessToken", mock.Anything, "valid-bearer").Return(claims, nil).Once()

		chain := delivery.Chain(okHandler, authMw.HTTPValidateToken(), HTTPCSRFMiddleware(log))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", nil)
		req.Header.Set("Authorization", "Bearer valid-bearer")
		w := httptest.NewRecorder()
		chain.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("validated API key through APIKeyMiddleware bypasses CSRF", func(t *testing.T) {
		mockAPIKeyUC := new(apiKeyMocks.MockApiKeyUseCase)
		apiKeyMw := NewAPIKeyMiddleware(mockAPIKeyUC, nil, log)
		mockAPIKeyUC.On("Authenticate", mock.Anything, "sk_live_valid").Return(&apiKeyModel.ApiKeyIdentity{
			ApiKeyID:       "ak-1",
			UserID:         "u-1",
			OrganizationID: "org-1",
			Username:       "bot",
			Scopes:         []string{"project:manage"},
		}, nil).Once()

		chain := delivery.Chain(okHandler, apiKeyMw.HTTPAuthenticate(), HTTPCSRFMiddleware(log))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", nil)
		req.Header.Set("X-API-Key", "sk_live_valid")
		w := httptest.NewRecorder()
		chain.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("dummy Authorization header falling back to cookie still requires CSRF", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		authMw := NewAuthMiddleware(mockAuthUC, log, mocking.NewMockTicketManager(t))
		claims := &jwt.Claims{UserID: "u-1", SessionID: "s-1", Role: "role:user", Username: "alice"}
		mockAuthUC.On("ValidateAccessToken", mock.Anything, "cookie-jwt").Return(claims, nil).Twice()

		chain := delivery.Chain(okHandler, authMw.HTTPValidateToken(), HTTPCSRFMiddleware(log))

		// Without CSRF token -> 403 Forbidden even though Authorization header is non-empty
		reqBlocked := httptest.NewRequest(http.MethodPost, "/api/v1/projects", nil)
		reqBlocked.Header.Set("Authorization", "DummyHeaderValue")
		reqBlocked.AddCookie(&http.Cookie{Name: "access_token", Value: "cookie-jwt"})
		wBlocked := httptest.NewRecorder()
		chain.ServeHTTP(wBlocked, reqBlocked)
		assert.Equal(t, http.StatusForbidden, wBlocked.Code)

		// With matching CSRF cookie + header -> 200 OK
		reqAllowed := httptest.NewRequest(http.MethodPost, "/api/v1/projects", nil)
		reqAllowed.Header.Set("Authorization", "DummyHeaderValue")
		reqAllowed.AddCookie(&http.Cookie{Name: "access_token", Value: "cookie-jwt"})
		reqAllowed.AddCookie(&http.Cookie{Name: "csrf_token", Value: "secret-csrf"})
		reqAllowed.Header.Set("X-CSRF-Token", "secret-csrf")
		wAllowed := httptest.NewRecorder()
		chain.ServeHTTP(wAllowed, reqAllowed)
		assert.Equal(t, http.StatusOK, wAllowed.Code)
	})

	t.Run("matching cookie and header passes CSRF on refresh", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "secret-csrf"})
		req.Header.Set("X-CSRF-Token", "secret-csrf")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("missing or mismatched token returns 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: "csrf_token", Value: "secret-csrf"})
		req.Header.Set("X-CSRF-Token", "wrong-csrf")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})
}

func TestHTTPPrometheusMiddleware(t *testing.T) {
	before := GetTotalRequests()
	var flusherOK bool
	var unwrapOK bool

	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/prom/{id}", HTTPPrometheusMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, flusherOK = w.(http.Flusher)
		if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
			unwrapOK = u.Unwrap() != nil
		}
		w.WriteHeader(http.StatusCreated)
	})))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/prom/99", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusCreated, w.Code)
	assert.True(t, flusherOK)
	assert.True(t, unwrapOK)
	assert.Equal(t, before+1, GetTotalRequests())
}

func TestHTTPRateLimitMiddlewareRedis(t *testing.T) {
	log := newDiscardLogger()

	t.Run("nil redis client passes through", func(t *testing.T) {
		h := HTTPRateLimitMiddlewareRedis(nil, log, LimiterTypeIP, 5, 60)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("localhost is whitelisted", func(t *testing.T) {
		rdb, redMock := redismock.NewClientMock()
		h := HTTPRateLimitMiddlewareRedis(rdb, log, LimiterTypeIP, 1, 60)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		require.NoError(t, redMock.ExpectationsWereMet())
	})

	t.Run("allows within limit and sets headers", func(t *testing.T) {
		rdb, redMock := redismock.NewClientMock()
		redMock.ExpectEvalSha(rateLimitScript.Hash(), []string{"rate_limit:public:ip:203.0.113.10"}, 60).SetVal(int64(2))

		h := HTTPRateLimitMiddlewareRedis(rdb, log, LimiterTypeIP, 10, 60)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.RemoteAddr = "203.0.113.10:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "10", w.Header().Get("X-RateLimit-Limit"))
		assert.Equal(t, "8", w.Header().Get("X-RateLimit-Remaining"))
		require.NoError(t, redMock.ExpectationsWereMet())
	})

	t.Run("blocks over limit with 429 and Retry-After", func(t *testing.T) {
		beforeIPRejections := testutil.ToFloat64(telemetry.RateLimitRejectionsTotal.WithLabelValues("ip"))
		rdb, redMock := redismock.NewClientMock()
		redMock.ExpectEvalSha(rateLimitScript.Hash(), []string{"rate_limit:public:ip:203.0.113.11"}, 60).SetVal(int64(6))

		h := HTTPRateLimitMiddlewareRedis(rdb, log, LimiterTypeIP, 5, 60)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.RemoteAddr = "203.0.113.11:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusTooManyRequests, w.Code)
		assert.Equal(t, "5", w.Header().Get("X-RateLimit-Limit"))
		assert.Equal(t, "0", w.Header().Get("X-RateLimit-Remaining"))
		assert.Equal(t, "60", w.Header().Get("Retry-After"))
		assert.Equal(t, beforeIPRejections+1, testutil.ToFloat64(telemetry.RateLimitRejectionsTotal.WithLabelValues("ip")))
		require.NoError(t, redMock.ExpectationsWereMet())
	})

	t.Run("blocks LimiterTypeUser over limit and records user rejection metric", func(t *testing.T) {
		beforeUserRejections := testutil.ToFloat64(telemetry.RateLimitRejectionsTotal.WithLabelValues("user"))
		rdb, redMock := redismock.NewClientMock()
		redMock.ExpectEvalSha(rateLimitScript.Hash(), []string{"rate_limit:auth:user:user-99"}, 60).SetVal(int64(11))

		h := HTTPRateLimitMiddlewareRedis(rdb, log, LimiterTypeUser, 10, 60)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.RemoteAddr = "203.0.113.14:1234"
		req = req.WithContext(delivery.SetContextValue(req.Context(), delivery.UserIDKey, "user-99"))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusTooManyRequests, w.Code)
		assert.Equal(t, beforeUserRejections+1, testutil.ToFloat64(telemetry.RateLimitRejectionsTotal.WithLabelValues("user")))
		require.NoError(t, redMock.ExpectationsWereMet())
	})

	t.Run("LimiterTypeUser uses user_id from context and falls back to IP", func(t *testing.T) {
		rdb, redMock := redismock.NewClientMock()
		redMock.ExpectEvalSha(rateLimitScript.Hash(), []string{"rate_limit:auth:user:user-42"}, 60).SetVal(int64(1))
		redMock.ExpectEvalSha(rateLimitScript.Hash(), []string{"rate_limit:auth:ip_fallback:203.0.113.12"}, 60).SetVal(int64(1))

		h := HTTPRateLimitMiddlewareRedis(rdb, log, LimiterTypeUser, 100, 60)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req1 := httptest.NewRequest(http.MethodGet, "/test", nil)
		req1.RemoteAddr = "203.0.113.12:1234"
		req1 = req1.WithContext(delivery.SetContextValue(req1.Context(), delivery.UserIDKey, "user-42"))
		w1 := httptest.NewRecorder()
		h.ServeHTTP(w1, req1)
		assert.Equal(t, http.StatusOK, w1.Code)

		req2 := httptest.NewRequest(http.MethodGet, "/test", nil)
		req2.RemoteAddr = "203.0.113.12:1234"
		w2 := httptest.NewRecorder()
		h.ServeHTTP(w2, req2)
		assert.Equal(t, http.StatusOK, w2.Code)

		require.NoError(t, redMock.ExpectationsWereMet())
	})

	t.Run("fails open on redis error for public bucket", func(t *testing.T) {
		rdb, redMock := redismock.NewClientMock()
		redMock.ExpectEvalSha(rateLimitScript.Hash(), []string{"rate_limit:public:ip:203.0.113.13"}, 60).SetErr(errors.New("redis down"))

		h := HTTPRateLimitMiddlewareRedisWithOptions(rdb, log, LimiterTypeIP, 5, 60, RedisRateLimitOptions{
			Bucket:        RateLimitBucketPublic,
			FailurePolicy: RateLimitFailOpen,
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.RemoteAddr = "203.0.113.13:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		require.NoError(t, redMock.ExpectationsWereMet())
	})

	t.Run("fails closed with 503 on redis error for login bucket without leaking error", func(t *testing.T) {
		rdb, redMock := redismock.NewClientMock()
		redMock.ExpectEvalSha(rateLimitScript.Hash(), []string{"rate_limit:login:ip:203.0.113.15"}, 60).SetErr(errors.New("dial tcp 10.0.0.9:6379: connection refused"))

		h := HTTPRateLimitMiddlewareRedisWithOptions(rdb, log, LimiterTypeIP, 5, 60, RedisRateLimitOptions{
			Bucket:        RateLimitBucketLogin,
			FailurePolicy: RateLimitFailClosed,
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("handler must not run when fail-closed limiter errors")
		}))

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "203.0.113.15:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.NotContains(t, w.Body.String(), "10.0.0.9")
		assert.Contains(t, w.Body.String(), `"code":"SERVICE_UNAVAILABLE"`)
		require.NoError(t, redMock.ExpectationsWereMet())
	})

	t.Run("fails closed with 503 when redis client is nil for login bucket", func(t *testing.T) {
		h := HTTPRateLimitMiddlewareRedisWithOptions(nil, log, LimiterTypeIP, 5, 60, RedisRateLimitOptions{
			Bucket:        RateLimitBucketLogin,
			FailurePolicy: RateLimitFailClosed,
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("handler must not run when fail-closed redis client is nil")
		}))

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "203.0.113.16:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	})

	t.Run("public and login buckets are isolated", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		publicMw := HTTPRateLimitMiddlewareRedisWithOptions(rdb, log, LimiterTypeIP, 2, 60, RedisRateLimitOptions{
			Bucket:        RateLimitBucketPublic,
			FailurePolicy: RateLimitFailOpen,
		})(okHandler)
		loginMw := HTTPRateLimitMiddlewareRedisWithOptions(rdb, log, LimiterTypeIP, 2, 60, RedisRateLimitOptions{
			Bucket:        RateLimitBucketLogin,
			FailurePolicy: RateLimitFailClosed,
		})(okHandler)

		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
			req.RemoteAddr = "198.51.100.77:1000"
			w := httptest.NewRecorder()
			publicMw.ServeHTTP(w, req)
			assert.Equal(t, http.StatusOK, w.Code)
		}
		// Public quota exhausted
		reqPubBlocked := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		reqPubBlocked.RemoteAddr = "198.51.100.77:1000"
		wPubBlocked := httptest.NewRecorder()
		publicMw.ServeHTTP(wPubBlocked, reqPubBlocked)
		assert.Equal(t, http.StatusTooManyRequests, wPubBlocked.Code)

		// Login quota is untouched
		reqLogin := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		reqLogin.RemoteAddr = "198.51.100.77:1000"
		wLogin := httptest.NewRecorder()
		loginMw.ServeHTTP(wLogin, reqLogin)
		assert.Equal(t, http.StatusOK, wLogin.Code)
		assert.True(t, mr.Exists("rate_limit:public:ip:198.51.100.77"))
		assert.True(t, mr.Exists("rate_limit:login:ip:198.51.100.77"))
	})
}

func TestHTTPRateLimitMiddlewareMemory(t *testing.T) {
	mw, stop := HTTPRateLimitMiddlewareMemoryWithStop(1, 2)
	defer stop()
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// 2 burst requests succeed
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/mem", nil)
		req.RemoteAddr = "198.51.100.1:1000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "2", w.Header().Get("X-RateLimit-Limit"))
	}

	// 3rd request blocked with 429 and headers
	beforeMemoryRejections := testutil.ToFloat64(telemetry.RateLimitRejectionsTotal.WithLabelValues("memory"))
	req3 := httptest.NewRequest(http.MethodGet, "/mem", nil)
	req3.RemoteAddr = "198.51.100.1:1000"
	w3 := httptest.NewRecorder()
	h.ServeHTTP(w3, req3)
	assert.Equal(t, http.StatusTooManyRequests, w3.Code)
	assert.Equal(t, "0", w3.Header().Get("X-RateLimit-Remaining"))
	assert.Equal(t, "1", w3.Header().Get("Retry-After"))
	assert.Equal(t, beforeMemoryRejections+1, testutil.ToFloat64(telemetry.RateLimitRejectionsTotal.WithLabelValues("memory")))

	// Different IP is isolated and allowed
	reqOther := httptest.NewRequest(http.MethodGet, "/mem", nil)
	reqOther.RemoteAddr = "198.51.100.2:1000"
	wOther := httptest.NewRecorder()
	h.ServeHTTP(wOther, reqOther)
	assert.Equal(t, http.StatusOK, wOther.Code)

	// Localhost is whitelisted
	reqLocal := httptest.NewRequest(http.MethodGet, "/mem", nil)
	reqLocal.RemoteAddr = "127.0.0.1:1000"
	wLocal := httptest.NewRecorder()
	h.ServeHTTP(wLocal, reqLocal)
	assert.Equal(t, http.StatusOK, wLocal.Code)
}

func TestIPRateLimiter_CleanupLifecycle(t *testing.T) {
	limiter := NewIPRateLimiter(rate.Limit(5), 10)
	limiter.GetLimiter("198.51.100.50")

	limiter.mu.Lock()
	limiter.ips["198.51.100.50"].lastSeen = time.Now().Add(-5 * time.Minute)
	limiter.mu.Unlock()

	limiter.StartCleanup(context.Background(), 10*time.Millisecond, 1*time.Minute)
	assert.Eventually(t, func() bool {
		limiter.mu.RLock()
		defer limiter.mu.RUnlock()
		_, exists := limiter.ips["198.51.100.50"]
		return !exists
	}, 500*time.Millisecond, 10*time.Millisecond)

	// Stop must be safe to call multiple times.
	limiter.Stop()
	limiter.Stop()
}

func TestHTTPTrustedProxyMiddleware(t *testing.T) {
	log := newDiscardLogger()
	mw := HTTPTrustedProxyMiddleware([]string{"10.0.0.0/8"}, log)

	var resolvedIP string
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resolvedIP = extractClientIP(r)
		w.WriteHeader(http.StatusOK)
	}))

	t.Run("trusts X-Forwarded-For from trusted proxy", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.0.0.5:4321"
		req.Header.Set("X-Forwarded-For", "198.51.100.20, 10.0.0.2")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, "198.51.100.20", resolvedIP)
	})

	t.Run("ignores spoofed X-Forwarded-For from untrusted peer", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "203.0.113.55:4321"
		req.Header.Set("X-Forwarded-For", "127.0.0.1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, "203.0.113.55", resolvedIP)
	})
}

func TestHTTPIdempotencyMiddleware(t *testing.T) {
	log := newDiscardLogger()

	t.Run("nil redis client passes through", func(t *testing.T) {
		h := HTTPIdempotencyMiddleware(nil, log, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		}))

		req := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewBufferString(`{"a":1}`))
		req.Header.Set("Idempotency-Key", "k1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusCreated, w.Code)
	})

	t.Run("GET requests bypass idempotency", func(t *testing.T) {
		rdb, redMock := redismock.NewClientMock()
		h := HTTPIdempotencyMiddleware(rdb, log, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/items", nil)
		req.Header.Set("Idempotency-Key", "k1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		require.NoError(t, redMock.ExpectationsWereMet())
	})

	t.Run("first POST caches 2xx response with payload_hash and restores body for handler", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		bodyStr := `{"name":"project-a"}`
		sum := sha256.Sum256([]byte(bodyStr))
		payloadHash := hex.EncodeToString(sum[:])
		respBody := `{"id":"p1"}`

		var handlerBody string
		h := HTTPIdempotencyMiddleware(rdb, log, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			handlerBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(respBody))
		}))

		req := httptest.NewRequest(http.MethodPost, "/projects", bytes.NewBufferString(bodyStr))
		req.Header.Set("Idempotency-Key", "idem-1")
		ctx := database.SetOrganizationContext(req.Context(), "org-1")
		ctx = delivery.SetContextValue(ctx, delivery.UserIDKey, "user-1")
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusCreated, w.Code)
		assert.Equal(t, bodyStr, handlerBody)
		assert.Equal(t, respBody, w.Body.String())

		expectedCacheKey := "idempotency:org-1:user-1:POST:/projects:idem-1"
		expectedLockKey := "idempotency_lock:org-1:user-1:POST:/projects:idem-1"
		assert.True(t, mr.Exists(expectedCacheKey))
		assert.False(t, mr.Exists(expectedLockKey), "lock must be released via Lua after handler completes")

		rawCached, err := mr.Get(expectedCacheKey)
		require.NoError(t, err)
		var stored IdempotencyResponse
		require.NoError(t, json.Unmarshal([]byte(rawCached), &stored))
		assert.Equal(t, payloadHash, stored.PayloadHash)
		assert.Equal(t, http.StatusCreated, stored.Status)
		assert.Equal(t, respBody, string(stored.Body))
	})

	t.Run("identical retry runs handler once and replays cached response", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		bodyStr := `{"name":"project-a"}`
		calls := 0
		h := HTTPIdempotencyMiddleware(rdb, log, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"p1"}`))
		}))

		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodPost, "/projects", bytes.NewBufferString(bodyStr))
			req.Header.Set("Idempotency-Key", "idem-2")
			ctx := database.SetOrganizationContext(req.Context(), "org-1")
			ctx = delivery.SetContextValue(ctx, delivery.UserIDKey, "user-1")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req.WithContext(ctx))

			assert.Equal(t, http.StatusCreated, w.Code)
			assert.Equal(t, `{"id":"p1"}`, w.Body.String())
			if i == 1 {
				assert.Equal(t, "HIT - Idempotency Replay", w.Header().Get("X-Cache-Lookup"))
			}
		}
		assert.Equal(t, 1, calls)
	})

	t.Run("returns 409 Conflict on payload mismatch for cached replay", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		calls := 0
		h := HTTPIdempotencyMiddleware(rdb, log, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"p1"}`))
		}))

		req1 := httptest.NewRequest(http.MethodPost, "/projects", bytes.NewBufferString(`{"name":"first"}`))
		req1.Header.Set("Idempotency-Key", "idem-cached-mismatch")
		w1 := httptest.NewRecorder()
		h.ServeHTTP(w1, req1)
		require.Equal(t, http.StatusCreated, w1.Code)

		req2 := httptest.NewRequest(http.MethodPost, "/projects", bytes.NewBufferString(`{"name":"second"}`))
		req2.Header.Set("Idempotency-Key", "idem-cached-mismatch")
		w2 := httptest.NewRecorder()
		h.ServeHTTP(w2, req2)
		assert.Equal(t, http.StatusConflict, w2.Code)
		assert.Equal(t, 1, calls)
	})

	t.Run("returns 409 Conflict on payload mismatch while locked", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		lockKey := "idempotency_lock:anon:anon:POST:/projects:idem-3"
		require.NoError(t, mr.Set(lockKey, "owner-token-1:different-hash"))

		h := HTTPIdempotencyMiddleware(rdb, log, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("handler should not be called")
		}))

		req := httptest.NewRequest(http.MethodPost, "/projects", bytes.NewBufferString(`{"name":"different-payload"}`))
		req.Header.Set("Idempotency-Key", "idem-3")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusConflict, w.Code)
	})

	t.Run("isolates keys across tenants, actors, methods, and routes", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		calls := 0
		h := HTTPIdempotencyMiddleware(rdb, log, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))

		cases := []struct {
			tenant string
			actor  string
			method string
			path   string
		}{
			{"org-1", "user-1", http.MethodPost, "/projects"},
			{"org-2", "user-1", http.MethodPost, "/projects"},
			{"org-1", "user-2", http.MethodPost, "/projects"},
			{"org-1", "user-1", http.MethodPut, "/projects"},
			{"org-1", "user-1", http.MethodPost, "/webhooks"},
		}
		for _, tc := range cases {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(`{"name":"same"}`))
			req.Header.Set("Idempotency-Key", "shared-key")
			ctx := database.SetOrganizationContext(req.Context(), tc.tenant)
			ctx = delivery.SetContextValue(ctx, delivery.UserIDKey, tc.actor)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req.WithContext(ctx))
			assert.Equal(t, http.StatusCreated, w.Code)
		}
		assert.Equal(t, len(cases), calls)
	})

	t.Run("lua lock release does not delete another owner lock", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		lockKey := "idempotency_lock:org-1:user-1:POST:/projects:idem-lua"
		require.NoError(t, mr.Set(lockKey, "owner-B:hash"))

		deleted, err := releaseIdempotencyLockScript.Run(context.Background(), rdb, []string{lockKey}, "owner-A:hash").Int64()
		require.NoError(t, err)
		assert.Equal(t, int64(0), deleted)
		val, err := mr.Get(lockKey)
		require.NoError(t, err)
		assert.Equal(t, "owner-B:hash", val)

		deleted, err = releaseIdempotencyLockScript.Run(context.Background(), rdb, []string{lockKey}, "owner-B:hash").Int64()
		require.NoError(t, err)
		assert.Equal(t, int64(1), deleted)
		assert.False(t, mr.Exists(lockKey))
	})

	t.Run("returns 413 before reading body exceeding limit including chunked requests", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		h := HTTPIdempotencyMiddlewareWithMaxBytes(rdb, log, time.Minute, 16)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("handler must not be called on oversized body")
		}))

		// With explicit Content-Length
		reqLen := httptest.NewRequest(http.MethodPost, "/projects", bytes.NewBufferString(`{"name":"way-too-long-payload"}`))
		reqLen.Header.Set("Idempotency-Key", "idem-big-1")
		wLen := httptest.NewRecorder()
		h.ServeHTTP(wLen, reqLen)
		assert.Equal(t, http.StatusRequestEntityTooLarge, wLen.Code)
		assert.Contains(t, wLen.Body.String(), `"code":"PAYLOAD_TOO_LARGE"`)

		// Chunked without Content-Length (-1)
		reqChunked := httptest.NewRequest(http.MethodPost, "/projects", io.NopCloser(bytes.NewBufferString(`{"name":"way-too-long-chunked"}`)))
		reqChunked.ContentLength = -1
		reqChunked.Header.Set("Idempotency-Key", "idem-big-2")
		wChunked := httptest.NewRecorder()
		h.ServeHTTP(wChunked, reqChunked)
		assert.Equal(t, http.StatusRequestEntityTooLarge, wChunked.Code)
	})
}

func TestHTTPBodyLimitMiddleware(t *testing.T) {
	h := HTTPBodyLimitMiddleware(16)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	}))

	t.Run("allows body within limit and restores body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/x", bytes.NewBufferString(`{"a":1}`))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, `{"a":1}`, w.Body.String())
	})

	t.Run("returns 413 for oversized Content-Length", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/x", bytes.NewBufferString(`{"a":"0123456789abcdef"}`))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	})

	t.Run("returns 413 for oversized chunked request without Content-Length", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/x", io.NopCloser(bytes.NewBufferString(`{"a":"0123456789abcdef"}`)))
		req.ContentLength = -1
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	})
}

func TestHTTPAuthMiddleware(t *testing.T) {
	log := newDiscardLogger()

	t.Run("valid Bearer token performs single lookup and injects context", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		mockTicket := mocking.NewMockTicketManager(t)
		mw := NewAuthMiddleware(mockAuthUC, log, mockTicket)

		claims := &jwt.Claims{UserID: "u-1", SessionID: "s-1", Role: "role:user", Username: "alice"}
		mockAuthUC.On("ValidateAccessToken", mock.Anything, "tok-1").Return(claims, nil).Once()

		var gotUserID, gotMethod, gotSource string
		h := mw.HTTPValidateToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotUserID, _ = delivery.GetContextString(r.Context(), delivery.UserIDKey)
			gotMethod, _ = delivery.GetContextString(r.Context(), delivery.AuthMethodKey)
			gotSource, _ = getValidatedAuthSource(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		req.Header.Set("Authorization", "Bearer tok-1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "u-1", gotUserID)
		assert.Equal(t, "jwt", gotMethod)
		assert.Equal(t, authSourceBearer, gotSource)
		mockAuthUC.AssertNotCalled(t, "Verify", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("missing token returns 401", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		mw := NewAuthMiddleware(mockAuthUC, log, mocking.NewMockTicketManager(t))

		h := mw.HTTPValidateToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("skips validation when already authenticated via API key", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		mw := NewAuthMiddleware(mockAuthUC, log, mocking.NewMockTicketManager(t))

		h := mw.HTTPValidateToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/projects", nil)
		req = req.WithContext(delivery.SetContextValue(req.Context(), delivery.APIKeyIDKey, "key-1"))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("revoked session returns 401", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		mw := NewAuthMiddleware(mockAuthUC, log, mocking.NewMockTicketManager(t))

		mockAuthUC.On("ValidateAccessToken", mock.Anything, "tok-rev").Return(nil, authUsecase.ErrTokenRevoked).Once()

		h := mw.HTTPValidateToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		req.AddCookie(&http.Cookie{Name: "access_token", Value: "tok-rev"})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("suspended or forbidden error returns 403", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		mw := NewAuthMiddleware(mockAuthUC, log, mocking.NewMockTicketManager(t))

		mockAuthUC.On("ValidateAccessToken", mock.Anything, "tok-susp").Return(nil, authUsecase.ErrAccountSuspended).Once()
		mockAuthUC.On("ValidateAccessToken", mock.Anything, "tok-forb").Return(nil, exception.ErrForbidden).Once()

		h := mw.HTTPValidateToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		for _, tok := range []string{"tok-susp", "tok-forb"} {
			req := httptest.NewRequest(http.MethodGet, "/me", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			assert.Equal(t, http.StatusForbidden, w.Code)
		}
	})

	t.Run("redis unavailable or timeout returns 503 instead of 401", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		mw := NewAuthMiddleware(mockAuthUC, log, mocking.NewMockTicketManager(t))

		mockAuthUC.On("ValidateAccessToken", mock.Anything, "tok-redis-down").Return(nil, authUsecase.ErrSessionStoreUnavailable).Once()
		mockAuthUC.On("ValidateAccessToken", mock.Anything, "tok-timeout").Return(nil, context.DeadlineExceeded).Once()

		h := mw.HTTPValidateToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		for _, tok := range []string{"tok-redis-down", "tok-timeout"} {
			req := httptest.NewRequest(http.MethodGet, "/me", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		}
	})
}

func TestHTTPAPIKeyMiddleware(t *testing.T) {
	log := newDiscardLogger()

	t.Run("authenticates valid key, checks scopes, and blocks session-only routes", func(t *testing.T) {
		mockUC := new(apiKeyMocks.MockApiKeyUseCase)
		mockUserRepo := new(userMocks.MockUserRepository)
		mw := NewAPIKeyMiddleware(mockUC, mockUserRepo, log)

		identity := &apiKeyModel.ApiKeyIdentity{
			ApiKeyID:       "ak-1",
			UserID:         "u-1",
			OrganizationID: "org-1",
			Username:       "bot",
			Scopes:         []string{"project:view"},
		}
		mockUC.On("Authenticate", mock.Anything, "sk_live_ok").Return(identity, nil)

		// Scoped read passes
		readHandler := delivery.Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}), mw.HTTPAuthenticate(), mw.HTTPRequireScopes("project:view"))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		req.Header.Set("X-API-Key", "sk_live_ok")
		w := httptest.NewRecorder()
		readHandler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)

		// Missing scope returns 403
		writeHandler := delivery.Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		}), mw.HTTPAuthenticate(), mw.HTTPRequireScopes("project:manage"))

		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/projects", nil)
		req2.Header.Set("X-API-Key", "sk_live_ok")
		w2 := httptest.NewRecorder()
		writeHandler.ServeHTTP(w2, req2)
		assert.Equal(t, http.StatusForbidden, w2.Code)

		// Auto-scope matches GET /api/v1/projects -> project:view
		autoHandler := delivery.Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}), mw.HTTPAuthenticate(), mw.HTTPRequireScopeAuto())

		req3 := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		req3.Header.Set("X-API-Key", "sk_live_ok")
		w3 := httptest.NewRecorder()
		autoHandler.ServeHTTP(w3, req3)
		assert.Equal(t, http.StatusOK, w3.Code)

		// RequireUserSession rejects API key with 403
		sessionOnly := delivery.Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}), mw.HTTPAuthenticate(), mw.HTTPRequireUserSession())

		req4 := httptest.NewRequest(http.MethodGet, "/api/v1/users/me", nil)
		req4.Header.Set("X-API-Key", "sk_live_ok")
		w4 := httptest.NewRecorder()
		sessionOnly.ServeHTTP(w4, req4)
		assert.Equal(t, http.StatusForbidden, w4.Code)
	})

	t.Run("invalid API key returns 401", func(t *testing.T) {
		mockUC := new(apiKeyMocks.MockApiKeyUseCase)
		mw := NewAPIKeyMiddleware(mockUC, nil, log)
		mockUC.On("Authenticate", mock.Anything, "sk_live_bad").Return(nil, errors.New("invalid key"))

		h := mw.HTTPAuthenticate()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		req.Header.Set("X-API-Key", "sk_live_bad")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}

func TestHTTPCasbinMiddleware(t *testing.T) {
	log := newDiscardLogger()

	t.Run("nil enforcer returns 403", func(t *testing.T) {
		h := HTTPCasbinMiddleware(nil, log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("missing user returns 401", func(t *testing.T) {
		enforcer := new(httpMockCasbinEnforcer)
		h := HTTPCasbinMiddleware(enforcer, log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("enforces policy with org domain and allows/denies", func(t *testing.T) {
		enforcer := new(httpMockCasbinEnforcer)
		enforcer.On("Enforce", "u-1", "org-9", "/api/v1/projects", "GET").Return(true, nil)
		enforcer.On("Enforce", "u-1", "org-9", "/api/v1/projects", "DELETE").Return(false, nil)

		h := HTTPCasbinMiddleware(enforcer, log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		ctx := delivery.SetContextValue(httptest.NewRequest(http.MethodGet, "/", nil).Context(), delivery.UserIDKey, "u-1")
		ctx = database.SetOrganizationContext(ctx, "org-9")

		reqAllow := httptest.NewRequest(http.MethodGet, "/api/v1/projects/", nil).WithContext(ctx)
		wAllow := httptest.NewRecorder()
		h.ServeHTTP(wAllow, reqAllow)
		assert.Equal(t, http.StatusOK, wAllow.Code)

		reqDeny := httptest.NewRequest(http.MethodDelete, "/api/v1/projects", nil).WithContext(ctx)
		wDeny := httptest.NewRecorder()
		h.ServeHTTP(wDeny, reqDeny)
		assert.Equal(t, http.StatusForbidden, wDeny.Code)

		enforcer.AssertExpectations(t)
	})
}

func TestHTTPTenantMiddleware(t *testing.T) {
	log := newDiscardLogger()

	t.Run("HTTPRequireOrganization validates membership and sets context", func(t *testing.T) {
		mockOrgRepo := orgMocks.NewMockOrganizationRepository(t)
		mockReader := orgMocks.NewMockIOrganizationReader(t)
		mw := NewTenantMiddleware(mockOrgRepo, mockReader, log)

		mockReader.On("ValidateMembership", mock.Anything, "org-1", "u-1").Return(true, nil)

		var gotOrg string
		h := mw.HTTPRequireOrganization()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotOrg = database.GetOrganizationID(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		req.Header.Set(OrgIDHeader, "org-1")
		req = req.WithContext(delivery.SetContextValue(req.Context(), delivery.UserIDKey, "u-1"))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "org-1", gotOrg)
	})

	t.Run("HTTPRequireOrganization rejects missing org and non-members", func(t *testing.T) {
		mockOrgRepo := orgMocks.NewMockOrganizationRepository(t)
		mockReader := orgMocks.NewMockIOrganizationReader(t)
		mw := NewTenantMiddleware(mockOrgRepo, mockReader, log)

		mockReader.On("ValidateMembership", mock.Anything, "org-2", "u-1").Return(false, nil)

		h := mw.HTTPRequireOrganization()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		// Missing org -> 400
		reqMissing := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqMissing = reqMissing.WithContext(delivery.SetContextValue(reqMissing.Context(), delivery.UserIDKey, "u-1"))
		wMissing := httptest.NewRecorder()
		h.ServeHTTP(wMissing, reqMissing)
		assert.Equal(t, http.StatusBadRequest, wMissing.Code)

		// Non-member -> 403
		reqDeny := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqDeny.Header.Set(OrgIDHeader, "org-2")
		reqDeny = reqDeny.WithContext(delivery.SetContextValue(reqDeny.Context(), delivery.UserIDKey, "u-1"))
		wDeny := httptest.NewRecorder()
		h.ServeHTTP(wDeny, reqDeny)
		assert.Equal(t, http.StatusForbidden, wDeny.Code)
	})

	t.Run("HTTPOptionalOrganization resolves slug when present", func(t *testing.T) {
		mockOrgRepo := orgMocks.NewMockOrganizationRepository(t)
		mockReader := orgMocks.NewMockIOrganizationReader(t)
		mw := NewTenantMiddleware(mockOrgRepo, mockReader, log)

		mockOrgRepo.On("FindBySlug", mock.Anything, "acme").Return(&orgEntity.Organization{ID: "org-acme"}, nil)

		var gotOrg string
		h := mw.HTTPOptionalOrganization()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotOrg = database.GetOrganizationID(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		req.Header.Set(OrgSlugHeader, "acme")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "org-acme", gotOrg)
	})

	t.Run("HTTPRequireOrganization rejects conflicting org sources with 400 and avoids blind resource id fallback", func(t *testing.T) {
		mockOrgRepo := orgMocks.NewMockOrganizationRepository(t)
		mockReader := orgMocks.NewMockIOrganizationReader(t)
		mw := NewTenantMiddleware(mockOrgRepo, mockReader, log)

		mockOrgRepo.On("FindBySlug", mock.Anything, "beta-slug").Return(&orgEntity.Organization{ID: "org-beta", Slug: "beta-slug"}, nil)
		mockReader.On("ValidateMembership", mock.Anything, "org-alpha", "u-1").Return(true, nil)

		h := mw.HTTPRequireOrganization()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		// 1. Header X-Organization-ID conflicts with context orgID (e.g., API key bound to org-alpha) -> 400
		reqHeaderVsCtx := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqHeaderVsCtx.Header.Set(OrgIDHeader, "org-beta")
		ctx := delivery.SetContextValue(reqHeaderVsCtx.Context(), delivery.UserIDKey, "u-1")
		ctx = delivery.SetContextValue(ctx, delivery.OrganizationIDKey, "org-alpha")
		ctx = database.SetOrganizationContext(ctx, "org-alpha")
		w1 := httptest.NewRecorder()
		h.ServeHTTP(w1, reqHeaderVsCtx.WithContext(ctx))
		assert.Equal(t, http.StatusBadRequest, w1.Code)

		// 2. Header X-Organization-ID conflicts with organization path {id} -> 400
		reqHeaderVsPath := httptest.NewRequest(http.MethodPut, "/api/v1/organizations/org-beta", nil)
		reqHeaderVsPath.Header.Set(OrgIDHeader, "org-alpha")
		reqHeaderVsPath.SetPathValue("id", "org-beta")
		reqHeaderVsPath = reqHeaderVsPath.WithContext(delivery.SetContextValue(reqHeaderVsPath.Context(), delivery.UserIDKey, "u-1"))
		w2 := httptest.NewRecorder()
		h.ServeHTTP(w2, reqHeaderVsPath)
		assert.Equal(t, http.StatusBadRequest, w2.Code)

		// 3. Header X-Organization-ID conflicts with resolved X-Organization-Slug -> 400
		reqIDVsSlug := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqIDVsSlug.Header.Set(OrgIDHeader, "org-alpha")
		reqIDVsSlug.Header.Set(OrgSlugHeader, "beta-slug")
		reqIDVsSlug = reqIDVsSlug.WithContext(delivery.SetContextValue(reqIDVsSlug.Context(), delivery.UserIDKey, "u-1"))
		w3 := httptest.NewRecorder()
		h.ServeHTTP(w3, reqIDVsSlug)
		assert.Equal(t, http.StatusBadRequest, w3.Code)

		// 4. Non-org resource path /api/v1/projects/{id} WITHOUT org header must NOT treat project {id} as orgID -> 400
		reqProjectNoHeader := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-999", nil)
		reqProjectNoHeader.SetPathValue("id", "proj-999")
		reqProjectNoHeader = reqProjectNoHeader.WithContext(delivery.SetContextValue(reqProjectNoHeader.Context(), delivery.UserIDKey, "u-1"))
		w4 := httptest.NewRecorder()
		h.ServeHTTP(w4, reqProjectNoHeader)
		assert.Equal(t, http.StatusBadRequest, w4.Code)

		// 5. Non-org resource path /api/v1/projects/{id} WITH valid X-Organization-ID passes (no false conflict with project id) -> 200
		reqProjectWithHeader := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-999", nil)
		reqProjectWithHeader.Header.Set(OrgIDHeader, "org-alpha")
		reqProjectWithHeader.SetPathValue("id", "proj-999")
		reqProjectWithHeader = reqProjectWithHeader.WithContext(delivery.SetContextValue(reqProjectWithHeader.Context(), delivery.UserIDKey, "u-1"))
		w5 := httptest.NewRecorder()
		h.ServeHTTP(w5, reqProjectWithHeader)
		assert.Equal(t, http.StatusOK, w5.Code)

		// 6. Duplicate conflicting X-Organization-ID headers -> 400
		reqDupHeader := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqDupHeader.Header.Add(OrgIDHeader, "org-alpha")
		reqDupHeader.Header.Add(OrgIDHeader, "org-beta")
		reqDupHeader = reqDupHeader.WithContext(delivery.SetContextValue(reqDupHeader.Context(), delivery.UserIDKey, "u-1"))
		wDup := httptest.NewRecorder()
		h.ServeHTTP(wDup, reqDupHeader)
		assert.Equal(t, http.StatusBadRequest, wDup.Code)

		// 7. HTTPOptionalOrganization also rejects conflicting header vs context -> 400
		hOpt := mw.HTTPOptionalOrganization()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		reqOptConflict := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		reqOptConflict.Header.Set(OrgIDHeader, "org-beta")
		reqOptConflict = reqOptConflict.WithContext(database.SetOrganizationContext(reqOptConflict.Context(), "org-alpha"))
		w6 := httptest.NewRecorder()
		hOpt.ServeHTTP(w6, reqOptConflict)
		assert.Equal(t, http.StatusBadRequest, w6.Code)
	})
}

func TestHTTPUserStatusMiddleware(t *testing.T) {
	log := newDiscardLogger()

	t.Run("active passes, suspended and banned return 403", func(t *testing.T) {
		mockRepo := new(userMocks.MockUserRepository)
		mockRepo.On("FindByID", mock.Anything, "u-active").Return(&userEntity.User{ID: "u-active", Status: userEntity.UserStatusActive}, nil)
		mockRepo.On("FindByID", mock.Anything, "u-susp").Return(&userEntity.User{ID: "u-susp", Status: userEntity.UserStatusSuspended}, nil)
		mockRepo.On("FindByID", mock.Anything, "u-ban").Return(&userEntity.User{ID: "u-ban", Status: userEntity.UserStatusBanned}, nil)

		h := HTTPUserStatusMiddleware(mockRepo, log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		for _, tc := range []struct {
			uid  string
			code int
		}{
			{"u-active", http.StatusOK},
			{"u-susp", http.StatusForbidden},
			{"u-ban", http.StatusForbidden},
		} {
			req := httptest.NewRequest(http.MethodGet, "/me", nil)
			req = req.WithContext(delivery.SetContextValue(req.Context(), delivery.UserIDKey, tc.uid))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			assert.Equal(t, tc.code, w.Code)
		}
	})

	t.Run("missing user context returns 401", func(t *testing.T) {
		mockRepo := new(userMocks.MockUserRepository)
		h := HTTPUserStatusMiddleware(mockRepo, log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}

func TestHTTPValidateWebSocketToken(t *testing.T) {
	log := newDiscardLogger()

	t.Run("missing ticket returns 401", func(t *testing.T) {
		mw := NewAuthMiddleware(authMocks.NewMockAuthUseCase(t), log, mocking.NewMockTicketManager(t))
		h := mw.HTTPValidateWebSocketToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/ws", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("valid ticket injects user and org context", func(t *testing.T) {
		mockTicket := mocking.NewMockTicketManager(t)
		mockTicket.On("ValidateTicket", mock.Anything, "ticket-ok").Return(&ws.UserContext{
			UserID:         "u-ws",
			SessionID:      "s-ws",
			Role:           "role:user",
			Username:       "wsuser",
			OrganizationID: "org-ws",
		}, nil)

		mw := NewAuthMiddleware(authMocks.NewMockAuthUseCase(t), log, mockTicket)

		var gotUser, gotOrg string
		h := mw.HTTPValidateWebSocketToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotUser, _ = delivery.GetContextString(r.Context(), delivery.UserIDKey)
			gotOrg = database.GetOrganizationID(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/ws?ticket=ticket-ok", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "u-ws", gotUser)
		assert.Equal(t, "org-ws", gotOrg)
	})

	t.Run("invalid ticket returns 401", func(t *testing.T) {
		mockTicket := mocking.NewMockTicketManager(t)
		mockTicket.On("ValidateTicket", mock.Anything, "bad-ticket").Return(nil, errors.New("invalid ticket"))

		mw := NewAuthMiddleware(authMocks.NewMockAuthUseCase(t), log, mockTicket)
		h := mw.HTTPValidateWebSocketToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/ws?ticket=bad-ticket", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}

func TestScopeFromMethod(t *testing.T) {
	tests := []struct {
		method   string
		expected string
	}{
		{http.MethodGet, "view"},
		{http.MethodHead, "view"},
		{http.MethodPost, "create"},
		{http.MethodPut, "update"},
		{http.MethodPatch, "update"},
		{http.MethodDelete, "delete"},
		{http.MethodOptions, "view"},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			assert.Equal(t, tt.expected, ScopeFromMethod(tt.method))
		})
	}
}

func TestRequiredScopeFromRequest(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		method   string
		expected string
		ok       bool
	}{
		{name: "nested me path", path: "/api/v1/users/me", method: http.MethodGet, expected: "user:view", ok: true},
		{name: "nested avatar path", path: "/api/v1/users/me/avatar", method: http.MethodPatch, expected: "user:update", ok: true},
		{name: "organization scope alias", path: "/api/v1/organizations/org-123", method: http.MethodGet, expected: "org:view", ok: true},
		{name: "trailing slash path", path: "/api/v1/projects/", method: http.MethodGet, expected: "project:view", ok: true},
		{name: "invalid short path", path: "/health", method: http.MethodGet, expected: "", ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scope, ok := requiredScopeFromRequest(tt.path, tt.method)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.expected, scope)
		})
	}
}

func TestHasRequiredScope(t *testing.T) {
	assert.True(t, hasRequiredScope([]string{"*"}, "anything:here"))
	assert.True(t, hasRequiredScope([]string{"project:*"}, "project:manage"))
	assert.True(t, hasRequiredScope([]string{"project:manage"}, "project:delete"))
	assert.True(t, hasRequiredScope([]string{"project:read"}, "project:view"))
	assert.True(t, hasRequiredScope([]string{"project:view"}, "project:read"))
	assert.True(t, hasRequiredScope([]string{"project:view"}))
	assert.False(t, hasRequiredScope([]string{"project:view"}, "project:create"))
	assert.False(t, hasRequiredScope([]string{"invalid-format"}, "project:view"))
}

func TestHTTPMiddlewareEdgeCases(t *testing.T) {
	log := newDiscardLogger()

	t.Run("HTTPAuthMiddleware invalid header format, signature error, and redis outage 503", func(t *testing.T) {
		mockAuthUC := authMocks.NewMockAuthUseCase(t)
		mw := NewAuthMiddleware(mockAuthUC, log, mocking.NewMockTicketManager(t))
		h := mw.HTTPValidateToken()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		// Invalid Authorization header format -> 401
		reqFmt := httptest.NewRequest(http.MethodGet, "/me", nil)
		reqFmt.Header.Set("Authorization", "InvalidToken")
		wFmt := httptest.NewRecorder()
		h.ServeHTTP(wFmt, reqFmt)
		assert.Equal(t, http.StatusUnauthorized, wFmt.Code)

		// Invalid signature -> 401
		mockAuthUC.On("ValidateAccessToken", mock.Anything, "bad-sig").Return(nil, errors.New("invalid signature")).Once()
		reqSig := httptest.NewRequest(http.MethodGet, "/me", nil)
		reqSig.Header.Set("Authorization", "Bearer bad-sig")
		wSig := httptest.NewRecorder()
		h.ServeHTTP(wSig, reqSig)
		assert.Equal(t, http.StatusUnauthorized, wSig.Code)

		// Redis outage -> 503 Service Unavailable (not 401/500)
		mockAuthUC.On("ValidateAccessToken", mock.Anything, "tok-redis-err").Return(nil, authUsecase.ErrSessionStoreUnavailable).Once()
		reqDB := httptest.NewRequest(http.MethodGet, "/me", nil)
		reqDB.Header.Set("Authorization", "Bearer tok-redis-err")
		wDB := httptest.NewRecorder()
		h.ServeHTTP(wDB, reqDB)
		assert.Equal(t, http.StatusServiceUnavailable, wDB.Code)
	})

	t.Run("HTTPAPIKeyMiddleware JWT bypass, RequireScopeAuto short path, and wildcard scope", func(t *testing.T) {
		mockUC := new(apiKeyMocks.MockApiKeyUseCase)
		mw := NewAPIKeyMiddleware(mockUC, nil, log)

		// JWT auth bypasses RequireScopes and RequireUserSession
		hJWT := delivery.Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}), mw.HTTPRequireScopes("admin:manage"), mw.HTTPRequireUserSession())

		reqJWT := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		reqJWT = reqJWT.WithContext(delivery.SetContextValue(reqJWT.Context(), delivery.AuthMethodKey, "jwt"))
		wJWT := httptest.NewRecorder()
		hJWT.ServeHTTP(wJWT, reqJWT)
		assert.Equal(t, http.StatusOK, wJWT.Code)

		// Global wildcard allows arbitrary scope
		hWildcard := mw.HTTPRequireScopes("anything:here")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		reqWild := httptest.NewRequest(http.MethodGet, "/test", nil)
		ctxWild := delivery.SetContextValue(reqWild.Context(), delivery.AuthMethodKey, "api_key")
		ctxWild = delivery.SetContextValue(ctxWild, delivery.ScopesKey, []string{"*"})
		wWild := httptest.NewRecorder()
		hWildcard.ServeHTTP(wWild, reqWild.WithContext(ctxWild))
		assert.Equal(t, http.StatusOK, wWild.Code)

		// RequireScopeAuto denies undeterminable short path
		hAuto := mw.HTTPRequireScopeAuto()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		reqShort := httptest.NewRequest(http.MethodGet, "/health", nil)
		wShort := httptest.NewRecorder()
		hAuto.ServeHTTP(wShort, reqShort.WithContext(ctxWild))
		assert.Equal(t, http.StatusForbidden, wShort.Code)
	})

	t.Run("HTTPCasbinMiddleware global domain fallback and enforcer error", func(t *testing.T) {
		enforcer := new(httpMockCasbinEnforcer)
		enforcer.On("Enforce", "u-1", "global", "/api/v1/users", "GET").Return(true, nil)
		enforcer.On("Enforce", "u-2", "global", "/api/v1/users", "GET").Return(false, errors.New("casbin error"))

		h := HTTPCasbinMiddleware(enforcer, log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		reqOK := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		reqOK = reqOK.WithContext(delivery.SetContextValue(reqOK.Context(), delivery.UserIDKey, "u-1"))
		wOK := httptest.NewRecorder()
		h.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)

		reqErr := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		reqErr = reqErr.WithContext(delivery.SetContextValue(reqErr.Context(), delivery.UserIDKey, "u-2"))
		wErr := httptest.NewRecorder()
		h.ServeHTTP(wErr, reqErr)
		assert.Equal(t, http.StatusInternalServerError, wErr.Code)

		enforcer.AssertExpectations(t)
	})

	t.Run("HTTPTenantMiddleware slug lookup, path param, unauthenticated, error, and cache invalidation", func(t *testing.T) {
		mockOrgRepo := orgMocks.NewMockOrganizationRepository(t)
		mockReader := orgMocks.NewMockIOrganizationReader(t)
		mw := NewTenantMiddleware(mockOrgRepo, mockReader, log)

		mockOrgRepo.On("FindBySlug", mock.Anything, "my-org").Return(&orgEntity.Organization{ID: "org-slug-1", Slug: "my-org"}, nil)
		mockOrgRepo.On("FindBySlug", mock.Anything, "missing-org").Return(nil, nil)
		mockReader.On("ValidateMembership", mock.Anything, "org-slug-1", "u-1").Return(true, nil)
		mockReader.On("ValidateMembership", mock.Anything, "org-path-1", "u-1").Return(true, nil)
		mockReader.On("ValidateMembership", mock.Anything, "org-err", "u-1").Return(false, errors.New("redis down"))
		mockReader.On("InvalidateMembershipCache", mock.Anything, "org-1", "u-1").Return(nil)

		h := mw.HTTPRequireOrganization()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		// Unauthenticated -> 401
		reqNoAuth := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqNoAuth.Header.Set(OrgIDHeader, "org-1")
		wNoAuth := httptest.NewRecorder()
		h.ServeHTTP(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		// Slug lookup -> 200
		reqSlug := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqSlug.Header.Set(OrgSlugHeader, "my-org")
		reqSlug = reqSlug.WithContext(delivery.SetContextValue(reqSlug.Context(), delivery.UserIDKey, "u-1"))
		wSlug := httptest.NewRecorder()
		h.ServeHTTP(wSlug, reqSlug)
		assert.Equal(t, http.StatusOK, wSlug.Code)

		// Missing slug -> 404
		reqNotFound := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqNotFound.Header.Set(OrgSlugHeader, "missing-org")
		reqNotFound = reqNotFound.WithContext(delivery.SetContextValue(reqNotFound.Context(), delivery.UserIDKey, "u-1"))
		wNotFound := httptest.NewRecorder()
		h.ServeHTTP(wNotFound, reqNotFound)
		assert.Equal(t, http.StatusNotFound, wNotFound.Code)

		// PathValue("id") -> 200
		reqPath := httptest.NewRequest(http.MethodGet, "/api/v1/organizations/org-path-1/presence", nil)
		reqPath.SetPathValue("id", "org-path-1")
		reqPath = reqPath.WithContext(delivery.SetContextValue(reqPath.Context(), delivery.UserIDKey, "u-1"))
		wPath := httptest.NewRecorder()
		h.ServeHTTP(wPath, reqPath)
		assert.Equal(t, http.StatusOK, wPath.Code)

		// Reader error -> 500
		reqErr := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		reqErr.Header.Set(OrgIDHeader, "org-err")
		reqErr = reqErr.WithContext(delivery.SetContextValue(reqErr.Context(), delivery.UserIDKey, "u-1"))
		wErr := httptest.NewRecorder()
		h.ServeHTTP(wErr, reqErr)
		assert.Equal(t, http.StatusInternalServerError, wErr.Code)

		// InvalidateMembershipCache
		require.NoError(t, mw.InvalidateMembershipCache(httptest.NewRequest(http.MethodGet, "/", nil).Context(), "org-1", "u-1"))
	})

	t.Run("HTTPUserStatusMiddleware DB error returns 500", func(t *testing.T) {
		mockRepo := new(userMocks.MockUserRepository)
		mockRepo.On("FindByID", mock.Anything, "u-err").Return(nil, errors.New("db error"))

		h := HTTPUserStatusMiddleware(mockRepo, log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		req = req.WithContext(delivery.SetContextValue(req.Context(), delivery.UserIDKey, "u-err"))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})

	t.Run("HTTPCORSMiddleware empty origins omits CORS headers", func(t *testing.T) {
		h := HTTPCORSMiddleware([]string{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		req.Header.Set("Origin", "https://any-origin.example.com")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Empty(t, w.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("HTTPRateLimitMiddlewareRedis exact limit boundary passes", func(t *testing.T) {
		rdb, redMock := redismock.NewClientMock()
		redMock.ExpectEvalSha(rateLimitScript.Hash(), []string{"rate_limit:public:ip:203.0.113.99"}, 60).SetVal(int64(10))

		h := HTTPRateLimitMiddlewareRedis(rdb, log, LimiterTypeIP, 10, 60)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.RemoteAddr = "203.0.113.99:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "0", w.Header().Get("X-RateLimit-Remaining"))
		require.NoError(t, redMock.ExpectationsWereMet())
	})
}
