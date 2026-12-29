package repository_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/entity"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/model"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/repository"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/util"
	"github.com/alicebob/miniredis/v2"
	_ "github.com/glebarez/go-sqlite"
	"github.com/go-redis/redismock/v9"
	"github.com/jmoiron/sqlx"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func getSessionKey(userID, sessionID string) string {
	return fmt.Sprintf("session:%s:%s", userID, sessionID)
}

func getSessionIndexKey(userID string) string {
	return fmt.Sprintf("session_index:%s", userID)
}

func getAttemptsKey(username string) string {
	return fmt.Sprintf("auth:attempts:%s", username)
}

func getLockedKey(username string) string {
	return fmt.Sprintf("auth:locked:%s", username)
}

func setupTestDB(t *testing.T) *sqlx.DB {
	db, err := sqlx.Open("sqlite", ":memory:")
	assert.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE password_reset_tokens (
			email TEXT PRIMARY KEY,
			token TEXT,
			expires_at INTEGER,
			created_at INTEGER
		);
		CREATE TABLE email_verification_tokens (
			email TEXT PRIMARY KEY,
			token TEXT,
			expires_at INTEGER,
			created_at INTEGER
		);
	`)
	assert.NoError(t, err)
	return db
}

func TestTokenRepository_StoreToken(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	now := time.Now().Round(time.Second)
	mockClock := &util.MockClock{CurrentTime: now}
	repo := repository.NewTokenRepositoryRedis(db, logger, nil, mockClock)

	authData := &model.Auth{
		ID:           "session123",
		UserID:       "user456",
		RefreshToken: "some_refresh_token",
		ExpiresAt:    now.Add(time.Hour),
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	key := getSessionKey(authData.UserID, authData.ID)

	val, err := json.Marshal(authData)
	assert.NoError(t, err)

	// mockClock.Now() is 'now', authData.ExpiresAt is 'now + 1h'. Diff is exactly 1h.
	mock.ExpectSet(key, val, time.Hour).SetVal("OK")
	mock.ExpectSAdd(getSessionIndexKey(authData.UserID), key).SetVal(1)

	err = repo.StoreToken(context.Background(), authData)
	assert.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_StoreToken_RedisError(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	now := time.Now().Round(time.Second)
	mockClock := &util.MockClock{CurrentTime: now}
	repo := repository.NewTokenRepositoryRedis(db, logger, nil, mockClock)

	authData := &model.Auth{
		ID:           "session123",
		UserID:       "user456",
		RefreshToken: "some_refresh_token",
		ExpiresAt:    now.Add(time.Hour),
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	key := getSessionKey(authData.UserID, authData.ID)
	redisErr := errors.New("redis connection failed")

	val, _ := json.Marshal(authData)
	mock.ExpectSet(key, val, time.Hour).SetErr(redisErr)

	err := repo.StoreToken(context.Background(), authData)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), redisErr.Error())
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_Save(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	token := &entity.PasswordResetToken{
		Email:     "test@example.com",
		Token:     "token123",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}

	err := repo.Save(context.Background(), token)
	assert.NoError(t, err)

	var stored entity.PasswordResetToken
	err = db.Get(&stored, "SELECT email, token, expires_at, created_at FROM password_reset_tokens WHERE email = ?", token.Email)
	assert.NoError(t, err)
	assert.Equal(t, token.Token, stored.Token)
}

func TestTokenRepository_FindByToken(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	token := &entity.PasswordResetToken{
		Email:     "test@example.com",
		Token:     "token123",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}
	_, err := db.Exec("INSERT INTO password_reset_tokens (email, token, expires_at, created_at) VALUES (?, ?, ?, ?)", token.Email, token.Token, token.ExpiresAt, token.CreatedAt)
	assert.NoError(t, err)

	result, err := repo.FindByToken(context.Background(), "token123")
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, token.Email, result.Email)

	result, err = repo.FindByToken(context.Background(), "invalid")
	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestTokenRepository_DeleteByEmail(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	token := &entity.PasswordResetToken{
		Email: "test@example.com",
		Token: "token123",
	}
	_, err := db.Exec("INSERT INTO password_reset_tokens (email, token, expires_at, created_at) VALUES (?, ?, ?, ?)", token.Email, token.Token, token.ExpiresAt, token.CreatedAt)
	assert.NoError(t, err)

	err = repo.DeleteByEmail(context.Background(), "test@example.com")
	assert.NoError(t, err)

	var stored entity.PasswordResetToken
	err = db.Get(&stored, "SELECT email, token, expires_at, created_at FROM password_reset_tokens WHERE email = ?", "test@example.com")
	assert.ErrorIs(t, err, sql.ErrNoRows)
}

func TestTokenRepository_GetUserSessions(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})
	userID := "user123"
	indexKey := getSessionIndexKey(userID)

	mock.ExpectSMembers(indexKey).SetErr(errors.New("redis error"))
	sessions, err := repo.GetUserSessions(context.Background(), userID)
	assert.Error(t, err)
	assert.Nil(t, sessions)
	assert.NoError(t, mock.ExpectationsWereMet())

	keys := []string{getSessionKey(userID, "s1"), getSessionKey(userID, "s2")}
	mock.ExpectSMembers(indexKey).SetVal(keys)

	s1 := model.Auth{ID: "s1", UserID: userID}
	s2 := model.Auth{ID: "s2", UserID: userID}
	json1, _ := json.Marshal(s1)
	json2, _ := json.Marshal(s2)

	mock.ExpectGet(keys[0]).SetVal(string(json1))
	mock.ExpectGet(keys[1]).SetVal(string(json2))

	sessions, err = repo.GetUserSessions(context.Background(), userID)
	assert.NoError(t, err)
	assert.Len(t, sessions, 2)
	assert.Equal(t, "s1", sessions[0].ID)
	assert.Equal(t, "s2", sessions[1].ID)
	assert.NoError(t, mock.ExpectationsWereMet())

	mock.ExpectSMembers(indexKey).SetVal(keys)
	mock.ExpectGet(keys[0]).SetErr(errors.New("get error"))
	mock.ExpectGet(keys[1]).SetVal(string(json2))

	sessions, err = repo.GetUserSessions(context.Background(), userID)
	assert.NoError(t, err)
	assert.Len(t, sessions, 1)
	assert.Equal(t, "s2", sessions[0].ID)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_RevokeAllSessions(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})
	userID := "user123"
	indexKey := getSessionIndexKey(userID)

	mock.ExpectSMembers(indexKey).SetErr(errors.New("redis error"))
	err := repo.RevokeAllSessions(context.Background(), userID)
	assert.Error(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())

	mock.ExpectSMembers(indexKey).SetVal([]string{})
	mock.ExpectDel(indexKey).SetVal(1)
	err = repo.RevokeAllSessions(context.Background(), userID)
	assert.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())

	keys := []string{"k1", "k2"}
	mock.ExpectSMembers(indexKey).SetVal(keys)
	mock.ExpectDel(append(keys, indexKey)...).SetVal(3)
	err = repo.RevokeAllSessions(context.Background(), userID)
	assert.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())

	mock.ExpectSMembers(indexKey).SetVal(keys)
	mock.ExpectDel(append(keys, indexKey)...).SetErr(errors.New("del error"))
	err = repo.RevokeAllSessions(context.Background(), userID)
	assert.Error(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_GetToken(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})

	userID := "user456"
	sessionID := "session123"
	key := getSessionKey(userID, sessionID)

	expectedAuth := model.Auth{
		ID:           sessionID,
		UserID:       userID,
		RefreshToken: "expected_refresh_token",
	}
	jsonVal, _ := json.Marshal(expectedAuth)

	mock.ExpectGet(key).SetVal(string(jsonVal))

	resultToken, err := repo.GetToken(context.Background(), userID, sessionID)
	assert.NoError(t, err)
	assert.NotNil(t, resultToken)
	assert.Equal(t, expectedAuth.RefreshToken, resultToken.RefreshToken)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_GetToken_NotFound(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})

	userID := "user456"
	sessionID := "nonexistent_session"
	key := getSessionKey(userID, sessionID)

	mock.ExpectGet(key).SetErr(redis.Nil)

	resultToken, err := repo.GetToken(context.Background(), userID, sessionID)
	assert.NoError(t, err)
	assert.Nil(t, resultToken)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_GetToken_RedisError(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})

	userID := "user456"
	sessionID := "session123"
	key := getSessionKey(userID, sessionID)
	redisErr := errors.New("redis connection failed")

	mock.ExpectGet(key).SetErr(redisErr)

	resultToken, err := repo.GetToken(context.Background(), userID, sessionID)
	assert.Error(t, err)
	assert.ErrorIs(t, err, repository.ErrSessionStoreUnavailable)
	assert.ErrorIs(t, err, redisErr)
	assert.Nil(t, resultToken)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_DeleteToken(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})

	userID := "user456"
	sessionID := "session123"
	key := getSessionKey(userID, sessionID)
	indexKey := getSessionIndexKey(userID)

	mock.ExpectDel(key).SetVal(1)
	mock.ExpectSRem(indexKey, key).SetVal(1)

	err := repo.DeleteToken(context.Background(), userID, sessionID)
	assert.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_DeleteToken_RedisError(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})

	userID := "user456"
	sessionID := "session123"
	key := getSessionKey(userID, sessionID)
	redisErr := errors.New("redis pipeline failed")

	mock.ExpectDel(key).SetErr(redisErr)

	err := repo.DeleteToken(context.Background(), userID, sessionID)
	assert.Error(t, err)
	assert.ErrorIs(t, err, redisErr)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// Account Lockout Tests

func TestTokenRepository_GetLoginAttempts(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})
	username := "testuser"
	key := getAttemptsKey(username)

	mock.ExpectGet(key).SetVal("3")
	attempts, err := repo.GetLoginAttempts(context.Background(), username)
	assert.NoError(t, err)
	assert.Equal(t, 3, attempts)

	mock.ExpectGet(key).SetErr(redis.Nil)
	attempts, err = repo.GetLoginAttempts(context.Background(), username)
	assert.NoError(t, err)
	assert.Equal(t, 0, attempts)

	mock.ExpectGet(key).SetErr(errors.New("redis error"))
	attempts, err = repo.GetLoginAttempts(context.Background(), username)
	assert.Error(t, err)
	assert.Equal(t, 0, attempts)

	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_IncrementLoginAttempts(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})
	username := "testuser"
	key := getAttemptsKey(username)

	mock.ExpectIncr(key).SetVal(1)
	mock.ExpectExpire(key, time.Hour).SetVal(true)

	attempts, err := repo.IncrementLoginAttempts(context.Background(), username)
	assert.NoError(t, err)
	assert.Equal(t, 1, attempts)

	mock.ExpectIncr(key).SetErr(errors.New("redis error"))
	// mock.ExpectExpire(key, time.Hour).SetVal(true)
	attempts, err = repo.IncrementLoginAttempts(context.Background(), username)
	assert.Error(t, err)
	assert.Equal(t, 0, attempts)

	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_ResetLoginAttempts(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})
	username := "testuser"
	key := getAttemptsKey(username)

	mock.ExpectDel(key).SetVal(1)
	err := repo.ResetLoginAttempts(context.Background(), username)
	assert.NoError(t, err)

	mock.ExpectDel(key).SetErr(errors.New("redis error"))
	err = repo.ResetLoginAttempts(context.Background(), username)
	assert.Error(t, err)

	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_LockAccount(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})
	username := "testuser"
	key := getLockedKey(username)
	duration := 30 * time.Minute

	mock.ExpectSet(key, "locked", duration).SetVal("OK")
	err := repo.LockAccount(context.Background(), username, duration)
	assert.NoError(t, err)

	mock.ExpectSet(key, "locked", duration).SetErr(errors.New("redis error"))
	err = repo.LockAccount(context.Background(), username, duration)
	assert.Error(t, err)

	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTokenRepository_IsAccountLocked(t *testing.T) {
	db, mock := redismock.NewClientMock()
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(db, logger, nil, &util.RealClock{})
	username := "testuser"
	key := getLockedKey(username)

	// Locked case
	mock.ExpectTTL(key).SetVal(time.Minute)
	locked, ttl, err := repo.IsAccountLocked(context.Background(), username)
	assert.NoError(t, err)
	assert.True(t, locked)
	assert.Equal(t, time.Minute, ttl)

	// Not locked (key not found)
	mock.ExpectTTL(key).SetVal(-2 * time.Second)
	locked, ttl, err = repo.IsAccountLocked(context.Background(), username)
	assert.NoError(t, err)
	assert.False(t, locked)
	assert.Equal(t, time.Duration(0), ttl) // Assert ttl

	// Redis error
	mock.ExpectTTL(key).SetErr(errors.New("redis error"))
	locked, ttl, err = repo.IsAccountLocked(context.Background(), username)
	assert.Error(t, err)
	assert.False(t, locked)
	assert.Equal(t, time.Duration(0), ttl) // Assert ttl

	assert.NoError(t, mock.ExpectationsWereMet())
}

type NoOpWriter struct{}

func (w *NoOpWriter) Write([]byte) (int, error) { return 0, nil }
func (w *NoOpWriter) Levels() []logrus.Level    { return logrus.AllLevels }

func TestTokenRepository_DeleteExpiredResetTokens(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	expiredToken := &entity.PasswordResetToken{
		Email:     "expired@example.com",
		Token:     "expired123",
		ExpiresAt: time.Now().Add(-1 * time.Hour).UnixMilli(),
	}
	validToken := &entity.PasswordResetToken{
		Email:     "valid@example.com",
		Token:     "valid123",
		ExpiresAt: time.Now().Add(1 * time.Hour).UnixMilli(),
	}
	_, err := db.Exec("INSERT INTO password_reset_tokens (email, token, expires_at, created_at) VALUES (?, ?, ?, ?)", expiredToken.Email, expiredToken.Token, expiredToken.ExpiresAt, expiredToken.CreatedAt)
	assert.NoError(t, err)
	_, err = db.Exec("INSERT INTO password_reset_tokens (email, token, expires_at, created_at) VALUES (?, ?, ?, ?)", validToken.Email, validToken.Token, validToken.ExpiresAt, validToken.CreatedAt)
	assert.NoError(t, err)

	err = repo.DeleteExpiredResetTokens(context.Background())
	assert.NoError(t, err)
	var count int64
	err = db.Get(&count, "SELECT COUNT(*) FROM password_reset_tokens")
	assert.NoError(t, err)
	assert.Equal(t, int64(1), count)
}

func TestTokenRepository_DeleteExpiredResetTokens_Error(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	_, _ = db.Exec("DROP TABLE IF EXISTS password_reset_tokens;")
	err := repo.DeleteExpiredResetTokens(context.Background())
	assert.Error(t, err)
}

func TestTokenRepository_DeleteByEmail_Error(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	_, _ = db.Exec("DROP TABLE IF EXISTS password_reset_tokens;")
	err := repo.DeleteByEmail(context.Background(), "test@example.com")
	assert.Error(t, err)
}

func TestTokenRepository_DeleteExpiredResetTokens_ErrorMock(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})
	_, _ = db.Exec("DROP TABLE IF EXISTS password_reset_tokens;")
	err := repo.DeleteExpiredResetTokens(context.Background())
	assert.Error(t, err)
}

func TestTokenRepository_SaveVerificationToken(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	token := &entity.EmailVerificationToken{
		Email:     "verify@example.com",
		Token:     "verify123",
		ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
	}

	err := repo.SaveVerificationToken(context.Background(), token)
	assert.NoError(t, err)

	var stored entity.EmailVerificationToken
	err = db.Get(&stored, "SELECT email, token, expires_at, created_at FROM email_verification_tokens WHERE email = ?", "verify@example.com")
	assert.NoError(t, err)
	assert.Equal(t, "verify123", stored.Token)
}

func TestTokenRepository_FindVerificationToken(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	token := &entity.EmailVerificationToken{
		Email:     "verify@example.com",
		Token:     "verify123",
		ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
	}
	_, err := db.Exec("INSERT INTO email_verification_tokens (email, token, expires_at, created_at) VALUES (?, ?, ?, ?)", token.Email, token.Token, token.ExpiresAt, token.CreatedAt)
	assert.NoError(t, err)

	result, err := repo.FindVerificationToken(context.Background(), "verify123")
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "verify@example.com", result.Email)

	result, err = repo.FindVerificationToken(context.Background(), "invalid")
	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestTokenRepository_DeleteVerificationTokenByEmail(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	token := &entity.EmailVerificationToken{
		Email:     "verify@example.com",
		Token:     "verify123",
		ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
	}
	_, err := db.Exec("INSERT INTO email_verification_tokens (email, token, expires_at, created_at) VALUES (?, ?, ?, ?)", token.Email, token.Token, token.ExpiresAt, token.CreatedAt)
	assert.NoError(t, err)

	err = repo.DeleteVerificationTokenByEmail(context.Background(), "verify@example.com")
	assert.NoError(t, err)

	var stored entity.EmailVerificationToken
	err = db.Get(&stored, "SELECT email, token, expires_at, created_at FROM email_verification_tokens WHERE email = ?", "verify@example.com")
	assert.ErrorIs(t, err, sql.ErrNoRows)
}

func TestTokenRepository_DeleteVerificationTokenByEmail_Error(t *testing.T) {
	db := setupTestDB(t)
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	repo := repository.NewTokenRepositoryRedis(nil, logger, db, &util.RealClock{})

	_, _ = db.Exec("DROP TABLE IF EXISTS email_verification_tokens;")
	err := repo.DeleteVerificationTokenByEmail(context.Background(), "verify@example.com")
	assert.Error(t, err)
}

func TestTokenRepository_CountActiveSessions(t *testing.T) {
	db, mock := redismock.NewClientMock()
	log := logrus.New()

	repo := repository.NewTokenRepositoryRedis(db, log, nil, &util.RealClock{})

	ctx := context.Background()
	userID := "user123"

	t.Run("Success", func(t *testing.T) {
		indexKey := getSessionIndexKey(userID)

		mock.ExpectSMembers(indexKey).SetVal([]string{"session1", "session2"})
		mock.ExpectGet("session1").SetVal(`{"access_token": "token1"}`)
		mock.ExpectGet("session2").SetVal(`{"access_token": "token2"}`)

		count, err := repo.CountActiveSessions(ctx, userID)
		assert.NoError(t, err)
		assert.Equal(t, 2, count)
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("Error GetUserSessions", func(t *testing.T) {
		indexKey := getSessionIndexKey(userID)
		mock.ExpectSMembers(indexKey).SetErr(errors.New("redis error"))

		count, err := repo.CountActiveSessions(ctx, userID)
		assert.Error(t, err)
		assert.Equal(t, 0, count)
		assert.Contains(t, err.Error(), "failed to get user sessions")
		assert.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestTokenRepository_CountActiveSessions_EdgeAndVuln(t *testing.T) {
	db, mock := redismock.NewClientMock()
	log := logrus.New()

	repo := repository.NewTokenRepositoryRedis(db, log, nil, &util.RealClock{})

	ctx := context.Background()

	t.Run("Edge Case - Empty User ID", func(t *testing.T) {
		userID := ""
		indexKey := getSessionIndexKey(userID)

		mock.ExpectSMembers(indexKey).SetVal([]string{})

		count, err := repo.CountActiveSessions(ctx, userID)
		assert.NoError(t, err)
		assert.Equal(t, 0, count)
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("Vulnerability Case - Malformed User ID (Potential NoSQLi)", func(t *testing.T) {
		// Verify that special characters in User ID don't break the Redis command
		userID := "user123*&^%$#@!"
		indexKey := getSessionIndexKey(userID)

		mock.ExpectSMembers(indexKey).SetVal([]string{})

		count, err := repo.CountActiveSessions(ctx, userID)
		assert.NoError(t, err)
		assert.Equal(t, 0, count)
		assert.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestTokenRepository_RotateSession_AtomicLua(t *testing.T) {
	mr, err := miniredis.Run()
	assert.NoError(t, err)
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	now := time.Now().Round(time.Second)
	clock := &util.MockClock{CurrentTime: now}
	repo := repository.NewTokenRepositoryRedis(rdb, logger, nil, clock)
	ctx := context.Background()

	oldSession := &model.Auth{
		ID:           "sess-old",
		UserID:       "user-1",
		AccessToken:  "acc-hash-old",
		RefreshToken: "ref-hash-old",
		CreatedAt:    now,
		UpdatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
	}
	assert.NoError(t, repo.StoreToken(ctx, oldSession))

	// Mismatched refresh hash must fail and preserve old session.
	newSession := &model.Auth{
		ID:           "sess-new",
		UserID:       "user-1",
		AccessToken:  "acc-hash-new",
		RefreshToken: "ref-hash-new",
		CreatedAt:    now,
		UpdatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
	}
	err = repo.RotateSession(ctx, "user-1", "sess-old", "wrong-hash", newSession)
	assert.ErrorIs(t, err, repository.ErrSessionNotFound)

	stillOld, err := repo.GetToken(ctx, "user-1", "sess-old")
	assert.NoError(t, err)
	assert.NotNil(t, stillOld)

	// Matching hash atomically deletes old session and stores new session.
	err = repo.RotateSession(ctx, "user-1", "sess-old", "ref-hash-old", newSession)
	assert.NoError(t, err)

	gotOld, err := repo.GetToken(ctx, "user-1", "sess-old")
	assert.NoError(t, err)
	assert.Nil(t, gotOld)

	gotNew, err := repo.GetToken(ctx, "user-1", "sess-new")
	assert.NoError(t, err)
	assert.NotNil(t, gotNew)
	assert.Equal(t, "ref-hash-new", gotNew.RefreshToken)

	sessions, err := repo.GetUserSessions(ctx, "user-1")
	assert.NoError(t, err)
	assert.Len(t, sessions, 1)
	assert.Equal(t, "sess-new", sessions[0].ID)

	// Reusing old session ID again fails with ErrSessionNotFound.
	err = repo.RotateSession(ctx, "user-1", "sess-old", "ref-hash-old", &model.Auth{
		ID:           "sess-third",
		UserID:       "user-1",
		AccessToken:  "acc-3",
		RefreshToken: "ref-3",
		ExpiresAt:    now.Add(time.Hour),
	})
	assert.ErrorIs(t, err, repository.ErrSessionNotFound)

	// Closed Redis returns ErrSessionStoreUnavailable (never ErrSessionNotFound).
	mr.Close()
	err = repo.RotateSession(ctx, "user-1", "sess-new", "ref-hash-new", &model.Auth{
		ID:           "sess-down",
		UserID:       "user-1",
		AccessToken:  "acc-down",
		RefreshToken: "ref-down",
		ExpiresAt:    now.Add(time.Hour),
	})
	assert.ErrorIs(t, err, repository.ErrSessionStoreUnavailable)
}
