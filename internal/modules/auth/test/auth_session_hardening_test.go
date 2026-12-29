package test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mocking "github.com/Roisfaozi/go-clean-boilerplate/internal/mocking"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/model"
	authRepo "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/repository"
	mock_auth "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/usecase"
	mock_org "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/organization/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/entity"
	mock_user "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/jwt"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/sso"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/util"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newMultiReplicaAuthService(t *testing.T, rdb *redis.Client, user *entity.User) (usecase.AuthUseCase, authRepo.TokenRepository) {
	t.Helper()

	log := logrus.New()
	log.SetOutput(io.Discard)

	jwtManager := jwt.NewJWTManager(TestAccessSecret, TestRefreshSecret, 15*time.Minute, 24*time.Hour)
	tokenRepo := authRepo.NewTokenRepositoryRedis(rdb, log, nil, &util.RealClock{})
	userRepo := mock_user.NewMockUserRepository(t)
	userRepo.On("FindByID", mock.Anything, user.ID).Return(user, nil).Maybe()

	authz := mock_auth.NewMockAuthzManager(t)
	authz.On("GetRolesForUser", mock.Anything, user.ID, "").Return([]string{TestRole}, nil).Maybe()

	svc := usecase.NewAuthUsecase(
		5,
		30*time.Minute,
		3,
		jwtManager,
		tokenRepo,
		userRepo,
		mock_org.NewMockOrganizationRepository(t),
		mocking.NewMockWithTransactionManager(t),
		log,
		mock_auth.NewMockNotificationPublisher(t),
		authz,
		nil,
		mocking.NewMockTicketManager(t),
		make(map[string]sso.Provider),
		TestFrontendURL,
	)
	return svc, tokenRepo
}

func seedRedisSession(t *testing.T, tokenRepo authRepo.TokenRepository, user *entity.User, sessionID string) (string, string) {
	t.Helper()

	jwtManager := jwt.NewJWTManager(TestAccessSecret, TestRefreshSecret, 15*time.Minute, 24*time.Hour)
	accessTok, refreshTok, err := jwtManager.GenerateTokenPair(jwt.UserContext{
		UserID:    user.ID,
		SessionID: sessionID,
		Role:      TestRole,
		Username:  user.Username,
	})
	require.NoError(t, err)

	accHash := sha256.Sum256([]byte(accessTok))
	refHash := sha256.Sum256([]byte(refreshTok))
	now := time.Now()
	err = tokenRepo.StoreToken(context.Background(), &model.Auth{
		ID:           sessionID,
		UserID:       user.ID,
		AccessToken:  hex.EncodeToString(accHash[:]),
		RefreshToken: hex.EncodeToString(refHash[:]),
		CreatedAt:    now,
		UpdatedAt:    now,
		ExpiresAt:    now.Add(24 * time.Hour),
	})
	require.NoError(t, err)
	return accessTok, refreshTok
}

func TestRefreshToken_MultiReplicaConcurrent_SingleWinnerNoOrphans(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	user := &entity.User{ID: TestUserID, Username: TestUsername, Status: entity.UserStatusActive}

	const replicas = 6
	services := make([]usecase.AuthUseCase, replicas)
	var sharedRepo authRepo.TokenRepository
	for i := 0; i < replicas; i++ {
		svc, repo := newMultiReplicaAuthService(t, rdb, user)
		services[i] = svc
		if sharedRepo == nil {
			sharedRepo = repo
		}
	}

	_, initialRefresh := seedRedisSession(t, sharedRepo, user, "session-initial")

	start := make(chan struct{})
	var wg sync.WaitGroup
	var winners atomic.Int32
	var revoked atomic.Int32
	var unexpectedErrs atomic.Int32
	var winningAccess string
	var winMu sync.Mutex

	for i := 0; i < replicas; i++ {
		wg.Add(1)
		go func(svc usecase.AuthUseCase) {
			defer wg.Done()
			<-start
			resp, newRT, err := svc.RefreshToken(context.Background(), initialRefresh)
			if err == nil {
				winners.Add(1)
				assert.NotNil(t, resp)
				assert.NotEmpty(t, newRT)
				winMu.Lock()
				winningAccess = resp.AccessToken
				winMu.Unlock()
				return
			}
			if errors.Is(err, usecase.ErrTokenRevoked) {
				revoked.Add(1)
				return
			}
			unexpectedErrs.Add(1)
		}(services[i])
	}

	close(start)
	wg.Wait()

	assert.Equal(t, int32(1), winners.Load(), "exactly one replica must win atomic refresh rotation")
	assert.Equal(t, int32(replicas-1), revoked.Load(), "all losing replicas must fail with ErrTokenRevoked")
	assert.Equal(t, int32(0), unexpectedErrs.Load())

	sessions, err := sharedRepo.GetUserSessions(context.Background(), user.ID)
	require.NoError(t, err)
	require.Len(t, sessions, 1, "must leave exactly 1 active session with zero orphans")
	assert.NotEqual(t, "session-initial", sessions[0].ID)

	// Winning access token validates cleanly on any replica.
	claims, err := services[replicas-1].ValidateAccessToken(context.Background(), winningAccess)
	require.NoError(t, err)
	assert.Equal(t, sessions[0].ID, claims.SessionID)
}

func TestRefreshToken_RaceWithLogout_NoResurrectedOrphanSession(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	user := &entity.User{ID: TestUserID, Username: TestUsername, Status: entity.UserStatusActive}

	svcRefresh, sharedRepo := newMultiReplicaAuthService(t, rdb, user)
	svcLogout, _ := newMultiReplicaAuthService(t, rdb, user)

	_, initialRefresh := seedRedisSession(t, sharedRepo, user, "session-race")

	// Case 1: Logout commits right before RefreshToken runs RotateSession.
	require.NoError(t, svcLogout.RevokeToken(context.Background(), user.ID, "session-race"))

	resp, newRT, err := svcRefresh.RefreshToken(context.Background(), initialRefresh)
	assert.ErrorIs(t, err, usecase.ErrTokenRevoked)
	assert.Nil(t, resp)
	assert.Empty(t, newRT)

	sessions, err := sharedRepo.GetUserSessions(context.Background(), user.ID)
	require.NoError(t, err)
	assert.Empty(t, sessions, "refresh after logout must never resurrect a session")

	// Case 2: Concurrent Refresh vs Logout across two instances always yields a consistent state (0 or 1 active session, old session always gone).
	for iter := 0; iter < 5; iter++ {
		sid := "session-concurrent-" + string(rune('a'+iter))
		_, rt := seedRedisSession(t, sharedRepo, user, sid)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var refreshErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _, refreshErr = svcRefresh.RefreshToken(context.Background(), rt)
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = svcLogout.RevokeToken(context.Background(), user.ID, sid)
		}()
		close(start)
		wg.Wait()

		oldSess, err := sharedRepo.GetToken(context.Background(), user.ID, sid)
		require.NoError(t, err)
		assert.Nil(t, oldSess, "old session must always be removed")

		active, err := sharedRepo.GetUserSessions(context.Background(), user.ID)
		require.NoError(t, err)
		if refreshErr != nil {
			assert.ErrorIs(t, refreshErr, usecase.ErrTokenRevoked)
			assert.Empty(t, active, "when refresh loses to logout, zero active sessions must remain")
		} else {
			assert.Len(t, active, 1, "when refresh wins, exactly one rotated session must exist")
			require.NoError(t, sharedRepo.RevokeAllSessions(context.Background(), user.ID))
		}
	}
}

func TestAuthSession_RedisFailurePreservesUnavailableErrorAndPropagatesContext(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)

	rdb := redis.NewClient(&redis.Options{
		Addr:         mr.Addr(),
		MaxRetries:   0,
		DialTimeout:  200 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: 200 * time.Millisecond,
	})
	defer func() { _ = rdb.Close() }()

	user := &entity.User{ID: TestUserID, Username: TestUsername, Status: entity.UserStatusActive}
	svc, repo := newMultiReplicaAuthService(t, rdb, user)
	accessTok, refreshTok := seedRedisSession(t, repo, user, "session-redis-fail")

	// Request context cancellation/deadline propagates through ValidateAccessToken (proves context.Background is gone).
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = svc.ValidateAccessToken(canceledCtx, accessTok)
	assert.ErrorIs(t, err, usecase.ErrSessionStoreUnavailable)
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, usecase.ErrTokenRevoked)

	// Redis outage returns ErrSessionStoreUnavailable (HTTP 503), NOT ErrTokenRevoked (HTTP 401).
	mr.Close()

	_, err = svc.ValidateAccessToken(context.Background(), accessTok)
	assert.ErrorIs(t, err, usecase.ErrSessionStoreUnavailable)
	assert.NotErrorIs(t, err, usecase.ErrTokenRevoked)

	_, _, err = svc.RefreshToken(context.Background(), refreshTok)
	assert.ErrorIs(t, err, usecase.ErrSessionStoreUnavailable)
	assert.NotErrorIs(t, err, usecase.ErrTokenRevoked)
}
