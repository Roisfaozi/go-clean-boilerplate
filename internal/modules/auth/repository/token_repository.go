package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/entity"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/model"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/tx"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/util"
	"github.com/jmoiron/sqlx"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

var (
	// ErrSessionStoreUnavailable signals a transient session backend (Redis) outage or timeout.
	ErrSessionStoreUnavailable = errors.New("session store unavailable")
	// ErrSessionNotFound signals that the target session does not exist or does not match expected credentials.
	ErrSessionNotFound = errors.New("session not found or mismatched")
)

const sessionIndexTTL = 30 * 24 * time.Hour

// rotateSessionScript atomically verifies the old session's refresh token hash, removes the old
// session key and index entry, and stores the rotated session + index entry in a single Redis op.
// Returns 1 on success, 0 when the session is missing or mismatched, and -1 on corrupt JSON.
var rotateSessionScript = redis.NewScript(`
local current = redis.call("GET", KEYS[1])
if not current then
	return 0
end

local ok, decoded = pcall(cjson.decode, current)
if not ok or type(decoded) ~= "table" then
	return -1
end

if decoded["refresh_token"] ~= ARGV[1] then
	return 0
end

redis.call("DEL", KEYS[1])
redis.call("SREM", KEYS[3], KEYS[1])
redis.call("SET", KEYS[2], ARGV[2], "PX", tonumber(ARGV[3]))
redis.call("SADD", KEYS[3], KEYS[2])
redis.call("EXPIRE", KEYS[3], tonumber(ARGV[4]))
return 1
`)

type tokenRepositoryRedis struct {
	client *redis.Client
	log    *logrus.Logger
	db     *sqlx.DB
	clock  util.Clock
}

func NewTokenRepositoryRedis(client *redis.Client, log *logrus.Logger, db *sqlx.DB, clock util.Clock) TokenRepository {
	return &tokenRepositoryRedis{
		client: client,
		log:    log,
		db:     db,
		clock:  clock,
	}
}

func (r *tokenRepositoryRedis) getDB(ctx context.Context) tx.DBTX {
	if dbtx, ok := tx.DBTXFromContext(ctx); ok {
		return dbtx
	}
	return r.db
}

func (r *tokenRepositoryRedis) Save(ctx context.Context, token *entity.PasswordResetToken) error {
	now := time.Now().UnixMilli()
	if token.CreatedAt == 0 {
		token.CreatedAt = now
	}
	query := `
		INSERT INTO password_reset_tokens (email, token, expires_at, created_at)
		VALUES (?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE token = VALUES(token), expires_at = VALUES(expires_at), created_at = VALUES(created_at)
	`
	_, err := r.getDB(ctx).ExecContext(ctx, query, token.Email, token.Token, token.ExpiresAt, token.CreatedAt)
	if err != nil {
		// SQLite compatibility for testing
		sqliteQuery := `
			INSERT INTO password_reset_tokens (email, token, expires_at, created_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(email) DO UPDATE SET token = excluded.token, expires_at = excluded.expires_at, created_at = excluded.created_at
		`
		_, err = r.getDB(ctx).ExecContext(ctx, sqliteQuery, token.Email, token.Token, token.ExpiresAt, token.CreatedAt)
	}
	return err
}

func (r *tokenRepositoryRedis) FindByToken(ctx context.Context, token string) (*entity.PasswordResetToken, error) {
	query := `
		SELECT email, token, expires_at, created_at
		FROM password_reset_tokens
		WHERE token = ?
		LIMIT 1
	`
	var resetToken entity.PasswordResetToken
	err := r.getDB(ctx).GetContext(ctx, &resetToken, query, token)
	if err != nil {
		return nil, err
	}
	return &resetToken, nil
}

func (r *tokenRepositoryRedis) DeleteByEmail(ctx context.Context, email string) error {
	query := `DELETE FROM password_reset_tokens WHERE email = ?`
	_, err := r.getDB(ctx).ExecContext(ctx, query, email)
	if err != nil {
		r.log.WithContext(ctx).WithError(err).Error("Failed to delete reset token by email")
		return err
	}
	return nil
}

func (r *tokenRepositoryRedis) DeleteExpiredResetTokens(ctx context.Context) error {
	now := time.Now().UnixMilli()
	query := `DELETE FROM password_reset_tokens WHERE expires_at < ?`
	_, err := r.getDB(ctx).ExecContext(ctx, query, now)
	if err != nil {
		r.log.WithContext(ctx).WithError(err).Error("Failed to delete expired reset tokens")
		return err
	}
	return nil
}

func (r *tokenRepositoryRedis) StoreToken(ctx context.Context, session *model.Auth) error {
	if r.client == nil {
		return fmt.Errorf("%w: redis client is not configured", ErrSessionStoreUnavailable)
	}
	key := r.getSessionKey(session.UserID, session.ID)

	sessionJSON, err := json.Marshal(session)
	if err != nil {
		r.log.WithError(err).Error("Failed to marshal session to JSON")
		return fmt.Errorf("failed to store session: %w", err)
	}

	expiration := session.ExpiresAt.Sub(r.clock.Now())
	err = r.client.Set(ctx, key, sessionJSON, expiration).Err()
	if err != nil {
		r.log.WithError(err).Error("Failed to store session in Redis")
		return fmt.Errorf("%w: failed to store session: %w", ErrSessionStoreUnavailable, err)
	}

	indexKey := r.getUserSessionIndexKey(session.UserID)
	if err := r.client.SAdd(ctx, indexKey, key).Err(); err != nil {
		r.log.WithError(err).Error("Failed to index session in Redis")
		return fmt.Errorf("%w: failed to store session: %w", ErrSessionStoreUnavailable, err)
	}
	_ = r.client.Expire(ctx, indexKey, sessionIndexTTL).Err()

	return nil
}

func (r *tokenRepositoryRedis) GetToken(ctx context.Context, userID, sessionID string) (*model.Auth, error) {
	if r.client == nil {
		return nil, fmt.Errorf("%w: redis client is not configured", ErrSessionStoreUnavailable)
	}
	key := r.getSessionKey(userID, sessionID)
	sessionJSON, err := r.client.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	} else if err != nil {
		r.log.WithError(err).Error("Failed to get session from Redis")
		return nil, fmt.Errorf("%w: failed to get session: %w", ErrSessionStoreUnavailable, err)
	}

	var session model.Auth
	if err := json.Unmarshal([]byte(sessionJSON), &session); err != nil {
		r.log.WithError(err).Error("Failed to unmarshal session from JSON")
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	return &session, nil
}

func (r *tokenRepositoryRedis) DeleteToken(ctx context.Context, userID, sessionID string) error {
	if r.client == nil {
		return fmt.Errorf("%w: redis client is not configured", ErrSessionStoreUnavailable)
	}
	key := r.getSessionKey(userID, sessionID)
	indexKey := r.getUserSessionIndexKey(userID)

	pipe := r.client.Pipeline()
	pipe.Del(ctx, key)
	pipe.SRem(ctx, indexKey, key)
	_, err := pipe.Exec(ctx)
	if err != nil {
		r.log.WithError(err).Error("Failed to delete session from Redis")
		return fmt.Errorf("%w: failed to delete session: %w", ErrSessionStoreUnavailable, err)
	}
	return nil
}

func (r *tokenRepositoryRedis) RotateSession(ctx context.Context, userID, oldSessionID, expectedRefreshHash string, newSession *model.Auth) error {
	if r.client == nil {
		return fmt.Errorf("%w: redis client is not configured", ErrSessionStoreUnavailable)
	}
	if newSession == nil || userID == "" || oldSessionID == "" || newSession.ID == "" || newSession.UserID != userID {
		return fmt.Errorf("invalid session rotation parameters")
	}

	sessionJSON, err := json.Marshal(newSession)
	if err != nil {
		r.log.WithError(err).Error("Failed to marshal rotated session to JSON")
		return fmt.Errorf("failed to rotate session: %w", err)
	}

	ttlMs := newSession.ExpiresAt.Sub(r.clock.Now()).Milliseconds()
	if ttlMs <= 0 {
		return fmt.Errorf("failed to rotate session: non-positive expiration")
	}

	oldKey := r.getSessionKey(userID, oldSessionID)
	newKey := r.getSessionKey(newSession.UserID, newSession.ID)
	indexKey := r.getUserSessionIndexKey(userID)

	res, err := rotateSessionScript.Run(
		ctx,
		r.client,
		[]string{oldKey, newKey, indexKey},
		expectedRefreshHash,
		string(sessionJSON),
		ttlMs,
		int64(sessionIndexTTL.Seconds()),
	).Int()
	if err != nil {
		r.log.WithError(err).Error("Failed to execute atomic session rotation in Redis")
		return fmt.Errorf("%w: failed to rotate session: %w", ErrSessionStoreUnavailable, err)
	}

	if res != 1 {
		return ErrSessionNotFound
	}
	return nil
}

func (r *tokenRepositoryRedis) GetUserSessions(ctx context.Context, userID string) ([]*model.Auth, error) {
	if r.client == nil {
		return nil, fmt.Errorf("%w: redis client is not configured", ErrSessionStoreUnavailable)
	}
	keys, err := r.client.SMembers(ctx, r.getUserSessionIndexKey(userID)).Result()
	if err != nil {
		r.log.WithError(err).Error("Failed to get user session keys")
		return nil, fmt.Errorf("%w: failed to get user sessions: %w", ErrSessionStoreUnavailable, err)
	}

	var sessions []*model.Auth
	var staleKeys []string
	for _, key := range keys {
		sessionJSON, err := r.client.Get(ctx, key).Result()
		if err != nil {
			if err == redis.Nil {
				staleKeys = append(staleKeys, key)
				continue
			}
			r.log.WithError(err).WithField("key", key).Warn("Failed to get session data for key")
			continue
		}

		var session model.Auth
		if err := json.Unmarshal([]byte(sessionJSON), &session); err != nil {
			r.log.WithError(err).WithField("key", key).Warn("Failed to unmarshal session data")
			continue
		}
		sessions = append(sessions, &session)
	}

	if len(staleKeys) > 0 {
		staleMembers := make([]interface{}, len(staleKeys))
		for i, key := range staleKeys {
			staleMembers[i] = key
		}
		_ = r.client.SRem(ctx, r.getUserSessionIndexKey(userID), staleMembers...).Err()
	}

	return sessions, nil
}

func (r *tokenRepositoryRedis) CountActiveSessions(ctx context.Context, userID string) (int, error) {
	sessions, err := r.GetUserSessions(ctx, userID)
	if err != nil {
		return 0, err
	}
	return len(sessions), nil
}

func (r *tokenRepositoryRedis) RevokeAllSessions(ctx context.Context, userID string) error {
	if r.client == nil {
		return fmt.Errorf("%w: redis client is not configured", ErrSessionStoreUnavailable)
	}
	indexKey := r.getUserSessionIndexKey(userID)
	keys, err := r.client.SMembers(ctx, indexKey).Result()
	if err != nil {
		r.log.WithError(err).Error("Failed to get user sessions for revocation")
		return fmt.Errorf("%w: failed to get user sessions for revocation: %w", ErrSessionStoreUnavailable, err)
	}

	delTargets := append([]string{}, keys...)
	delTargets = append(delTargets, indexKey)
	if len(delTargets) > 0 {
		if err := r.client.Del(ctx, delTargets...).Err(); err != nil {
			r.log.WithError(err).Error("Failed to revoke user sessions")
			return fmt.Errorf("%w: failed to revoke user sessions: %w", ErrSessionStoreUnavailable, err)
		}
	}

	return nil
}

func (r *tokenRepositoryRedis) getSessionKey(userID, sessionID string) string {
	return fmt.Sprintf("session:%s:%s", userID, sessionID)
}

func (r *tokenRepositoryRedis) getUserSessionIndexKey(userID string) string {
	return fmt.Sprintf("session_index:%s", userID)
}

// Email Verification Token Methods

func (r *tokenRepositoryRedis) SaveVerificationToken(ctx context.Context, token *entity.EmailVerificationToken) error {
	now := time.Now().UnixMilli()
	if token.CreatedAt == 0 {
		token.CreatedAt = now
	}
	query := `
		INSERT INTO email_verification_tokens (email, token, expires_at, created_at)
		VALUES (?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE token = VALUES(token), expires_at = VALUES(expires_at), created_at = VALUES(created_at)
	`
	_, err := r.getDB(ctx).ExecContext(ctx, query, token.Email, token.Token, token.ExpiresAt, token.CreatedAt)
	if err != nil {
		sqliteQuery := `
			INSERT INTO email_verification_tokens (email, token, expires_at, created_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(email) DO UPDATE SET token = excluded.token, expires_at = excluded.expires_at, created_at = excluded.created_at
		`
		_, err = r.getDB(ctx).ExecContext(ctx, sqliteQuery, token.Email, token.Token, token.ExpiresAt, token.CreatedAt)
	}
	return err
}

func (r *tokenRepositoryRedis) FindVerificationToken(ctx context.Context, token string) (*entity.EmailVerificationToken, error) {
	query := `
		SELECT email, token, expires_at, created_at
		FROM email_verification_tokens
		WHERE token = ?
		LIMIT 1
	`
	var verificationToken entity.EmailVerificationToken
	err := r.getDB(ctx).GetContext(ctx, &verificationToken, query, token)
	if err != nil {
		return nil, err
	}
	return &verificationToken, nil
}

func (r *tokenRepositoryRedis) DeleteVerificationTokenByEmail(ctx context.Context, email string) error {
	query := `DELETE FROM email_verification_tokens WHERE email = ?`
	_, err := r.getDB(ctx).ExecContext(ctx, query, email)
	if err != nil {
		r.log.WithContext(ctx).WithError(err).Error("Failed to delete verification token by email")
		return err
	}
	return nil
}

// Account Lockout Methods

func (r *tokenRepositoryRedis) getAttemptsKey(username string) string {
	return fmt.Sprintf("auth:attempts:%s", username)
}

func (r *tokenRepositoryRedis) getLockedKey(username string) string {
	return fmt.Sprintf("auth:locked:%s", username)
}

func (r *tokenRepositoryRedis) GetLoginAttempts(ctx context.Context, username string) (int, error) {
	key := r.getAttemptsKey(username)
	val, err := r.client.Get(ctx, key).Int()
	if err == redis.Nil {
		return 0, nil
	}
	if err != nil {
		r.log.WithContext(ctx).WithError(err).Error("Failed to get login attempts")
		return 0, err
	}
	return val, nil
}

func (r *tokenRepositoryRedis) IncrementLoginAttempts(ctx context.Context, username string) (int, error) {
	key := r.getAttemptsKey(username)
	pipe := r.client.Pipeline()
	incr := pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, 1*time.Hour)
	_, err := pipe.Exec(ctx)
	if err != nil {
		r.log.WithContext(ctx).WithError(err).Error("Failed to increment login attempts")
		return 0, err
	}
	return int(incr.Val()), nil
}

func (r *tokenRepositoryRedis) ResetLoginAttempts(ctx context.Context, username string) error {
	key := r.getAttemptsKey(username)
	if err := r.client.Del(ctx, key).Err(); err != nil {
		r.log.WithContext(ctx).WithError(err).Error("Failed to reset login attempts")
		return err
	}
	return nil
}

func (r *tokenRepositoryRedis) LockAccount(ctx context.Context, username string, duration time.Duration) error {
	key := r.getLockedKey(username)
	err := r.client.Set(ctx, key, "locked", duration).Err()
	if err != nil {
		r.log.WithContext(ctx).WithError(err).Error("Failed to lock account")
		return err
	}
	return nil
}

func (r *tokenRepositoryRedis) IsAccountLocked(ctx context.Context, username string) (bool, time.Duration, error) {
	key := r.getLockedKey(username)
	ttl, err := r.client.TTL(ctx, key).Result()
	if err != nil {
		r.log.WithContext(ctx).WithError(err).Error("Failed to check account lock status")
		return false, 0, err
	}
	if ttl > 0 {
		return true, ttl, nil
	}
	return false, 0, nil
}
