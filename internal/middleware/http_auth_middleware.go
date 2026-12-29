package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/delivery"
	authUsecase "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/usecase"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/authcontext"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/response"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/ws"
	"github.com/sirupsen/logrus"
)

const (
	headerAuthorization = "Authorization"
	authSchemeBearer    = "bearer"
	cookieAccessToken   = "access_token"
)

type validatedAuthSourceKey struct{}

const (
	authSourceBearer = "bearer"
	authSourceCookie = "cookie"
)

func withValidatedAuthSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, validatedAuthSourceKey{}, source)
}

func getValidatedAuthSource(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	source, ok := ctx.Value(validatedAuthSourceKey{}).(string)
	return source, ok && source != ""
}

type AuthMiddleware struct {
	AuthUseCase   authUsecase.AuthUseCase
	Log           *logrus.Logger
	TicketManager ws.TicketManager
}

func NewAuthMiddleware(authUseCase authUsecase.AuthUseCase, log *logrus.Logger, ticketManager ws.TicketManager) *AuthMiddleware {
	return &AuthMiddleware{
		AuthUseCase:   authUseCase,
		Log:           log,
		TicketManager: ticketManager,
	}
}

// HTTPValidateToken verifies Bearer token or cookie on incoming HTTP requests
// using a single request-scoped session validation lookup.
func (m *AuthMiddleware) HTTPValidateToken() delivery.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Skip if already authenticated via API Key
			if _, isAPIKey := delivery.GetContextString(r.Context(), delivery.APIKeyIDKey); isAPIKey {
				next.ServeHTTP(w, r)
				return
			}

			token := ""
			authSource := ""
			authHeader := strings.TrimSpace(r.Header.Get(headerAuthorization))
			if authHeader != "" {
				parts := strings.Fields(authHeader)
				if len(parts) == 2 && strings.EqualFold(parts[0], authSchemeBearer) {
					token = parts[1]
					authSource = authSourceBearer
				}
			}

			if token == "" {
				if cookie, err := r.Cookie(cookieAccessToken); err == nil && cookie.Value != "" {
					token = cookie.Value
					authSource = authSourceCookie
				}
			}

			if token == "" {
				response.WriteError(w, http.StatusUnauthorized, errors.New("token is required"), "unauthorized")
				return
			}

			claims, err := m.AuthUseCase.ValidateAccessToken(r.Context(), token)
			if err != nil {
				switch {
				case errors.Is(err, authUsecase.ErrSessionStoreUnavailable), errors.Is(err, context.DeadlineExceeded):
					if m.Log != nil {
						m.Log.WithError(err).Warn("Session store unavailable during token validation")
					}
					response.WriteError(w, http.StatusServiceUnavailable, err, "service unavailable")
				case errors.Is(err, authUsecase.ErrAccountSuspended), errors.Is(err, exception.ErrForbidden):
					if m.Log != nil {
						m.Log.WithError(err).Warn("Token validation forbidden")
					}
					response.WriteError(w, http.StatusForbidden, err, "forbidden")
				default:
					if m.Log != nil {
						m.Log.WithError(err).Warn("Token validation failed")
					}
					response.WriteError(w, http.StatusUnauthorized, err, "unauthorized")
				}
				return
			}
			if claims == nil {
				response.WriteError(w, http.StatusUnauthorized, errors.New("invalid or expired session"), "unauthorized")
				return
			}

			ctx := authcontext.WithUserID(r.Context(), claims.UserID)
			ctx = authcontext.WithSessionID(ctx, claims.SessionID)
			ctx = authcontext.WithRole(ctx, claims.Role)
			ctx = authcontext.WithUsername(ctx, claims.Username)
			ctx = delivery.SetContextValue(ctx, delivery.UserIDKey, claims.UserID)
			ctx = delivery.SetContextValue(ctx, delivery.SessionIDKey, claims.SessionID)
			ctx = delivery.SetContextValue(ctx, delivery.RoleKey, claims.Role)
			ctx = delivery.SetContextValue(ctx, delivery.UsernameKey, claims.Username)
			ctx = delivery.SetContextValue(ctx, delivery.AuthMethodKey, "jwt")
			ctx = withValidatedAuthSource(ctx, authSource)

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
