//go:build integration
// +build integration

package modules

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	auditMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/test/mocks"
	authMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/test/mocks"
	userMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/handlers"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/tasks"
	"github.com/Roisfaozi/go-clean-boilerplate/tests/integration/setup"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newSilentLogger() *logrus.Logger {
	log := logrus.New()
	log.SetOutput(io.Discard)
	return log
}

func TestWorkerIntegration_EmailTask_EnqueueAndInspect(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	distributor := worker.NewNATSTaskDistributor(env.JetStream)
	inspector := worker.NewNATSInspector(env.JetStream)

	payload := &tasks.SendEmailPayload{
		To:      "integration-test@example.com",
		Subject: "Integration Test - Email Enqueue",
		Body:    "<h1>Test Email Body</h1>",
	}

	ctx := context.Background()
	err := distributor.DistributeTaskSendEmail(ctx, payload, tasks.MaxRetry(3), tasks.Queue("default"))
	require.NoError(t, err)

	pendingTasks, err := inspector.ListPendingTasks(ctx, "default", 10)
	require.NoError(t, err)

	var foundTask *worker.TaskInfo
	for _, task := range pendingTasks {
		if task.Type == tasks.TypeSendEmail {
			foundTask = task
			break
		}
	}

	require.NotNil(t, foundTask, "SendEmail task not found in pending queue")

	var actualPayload tasks.SendEmailPayload
	require.NoError(t, json.Unmarshal(foundTask.Payload, &actualPayload))
	assert.Equal(t, payload.To, actualPayload.To)
	assert.Equal(t, payload.Subject, actualPayload.Subject)
	assert.Equal(t, payload.Body, actualPayload.Body)
	assert.Equal(t, 3, foundTask.MaxRetry)
}

func TestWorkerIntegration_CleanupExpiredTokens(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	log := newSilentLogger()
	authRepo := new(authMocks.MockTokenRepository)
	userRepo := new(userMocks.MockUserRepository)
	auditRepo := new(auditMocks.MockAuditRepository)

	done := make(chan struct{})
	authRepo.On("DeleteExpiredResetTokens", mock.Anything).Run(func(mock.Arguments) {
		close(done)
	}).Return(nil).Once()

	cleanupHandler := handlers.NewCleanupTaskHandler(authRepo, userRepo, auditRepo, log)
	processor := worker.NewNATSTaskProcessor(env.JetStream, log, cleanupHandler, nil, nil, nil, worker.WorkerConfig{})
	require.NoError(t, processor.Start())
	defer processor.Shutdown()

	distributor := worker.NewNATSTaskDistributor(env.JetStream)
	require.NoError(t, distributor.EnqueueTask(context.Background(), tasks.NewTask(tasks.TypeCleanupExpiredTokens, nil), tasks.Queue("default")))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cleanup expired tokens task")
	}

	authRepo.AssertExpectations(t)
}

func TestWorkerIntegration_CleanupSoftDeletedUsers(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	log := newSilentLogger()
	authRepo := new(authMocks.MockTokenRepository)
	userRepo := new(userMocks.MockUserRepository)
	auditRepo := new(auditMocks.MockAuditRepository)

	done := make(chan struct{})
	userRepo.On("HardDeleteSoftDeletedUsers", mock.Anything, 30).Run(func(mock.Arguments) {
		close(done)
	}).Return(nil).Once()

	cleanupHandler := handlers.NewCleanupTaskHandler(authRepo, userRepo, auditRepo, log)
	processor := worker.NewNATSTaskProcessor(env.JetStream, log, cleanupHandler, nil, nil, nil, worker.WorkerConfig{})
	require.NoError(t, processor.Start())
	defer processor.Shutdown()

	payload := tasks.CleanupSoftDeletedEntitiesPayload{RetentionDays: 30}
	jsonPayload, err := json.Marshal(payload)
	require.NoError(t, err)

	distributor := worker.NewNATSTaskDistributor(env.JetStream)
	require.NoError(t, distributor.EnqueueTask(context.Background(), tasks.NewTask(tasks.TypeCleanupSoftDeletedEntities, jsonPayload), tasks.Queue("default")))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cleanup soft-deleted users task")
	}

	userRepo.AssertExpectations(t)
}

func TestWorkerIntegration_PruneAuditLogs(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	log := newSilentLogger()
	authRepo := new(authMocks.MockTokenRepository)
	userRepo := new(userMocks.MockUserRepository)
	auditRepo := new(auditMocks.MockAuditRepository)

	done := make(chan struct{})
	auditRepo.On("DeleteLogsOlderThan", mock.Anything, mock.MatchedBy(func(cutoff int64) bool {
		expected := time.Now().AddDate(0, 0, -180).UnixMilli()
		return cutoff >= expected-10000 && cutoff <= expected+10000
	})).Run(func(mock.Arguments) {
		close(done)
	}).Return(nil).Once()

	cleanupHandler := handlers.NewCleanupTaskHandler(authRepo, userRepo, auditRepo, log)
	processor := worker.NewNATSTaskProcessor(env.JetStream, log, cleanupHandler, nil, nil, nil, worker.WorkerConfig{})
	require.NoError(t, processor.Start())
	defer processor.Shutdown()

	payload := tasks.PruneAuditLogsPayload{RetentionDays: 180}
	jsonPayload, err := json.Marshal(payload)
	require.NoError(t, err)

	distributor := worker.NewNATSTaskDistributor(env.JetStream)
	require.NoError(t, distributor.EnqueueTask(context.Background(), tasks.NewTask(tasks.TypePruneAuditLogs, jsonPayload), tasks.Queue("default")))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prune audit logs task")
	}

	auditRepo.AssertExpectations(t)
}

func TestWorkerIntegration_TaskRetry_OnTransientFailure(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	log := newSilentLogger()
	var callCount int32

	processor := worker.NewNATSTaskProcessor(env.JetStream, log, nil, nil, nil, nil, worker.WorkerConfig{})
	processor.SetRetryDelayFunc(func(int, error, *tasks.Task) time.Duration {
		return 200 * time.Millisecond
	})
	processor.RegisterHandler("test:retry", func(ctx context.Context, task *tasks.Task) error {
		if atomic.AddInt32(&callCount, 1) <= 1 {
			return errors.New("transient error - will retry")
		}
		return nil
	})

	require.NoError(t, processor.Start())
	defer processor.Shutdown()

	distributor := worker.NewNATSTaskDistributor(env.JetStream)
	require.NoError(t, distributor.EnqueueTask(context.Background(), tasks.NewTask("test:retry", nil), tasks.MaxRetry(5), tasks.Queue("default")))

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&callCount) >= 2
	}, 5*time.Second, 50*time.Millisecond, "Handler should be called at least 2 times (1 fail + 1 success)")
}

func TestWorkerIntegration_TaskFailure_DeadLetterQueue(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	log := newSilentLogger()
	var callCount int32

	processor := worker.NewNATSTaskProcessor(env.JetStream, log, nil, nil, nil, nil, worker.WorkerConfig{})
	processor.SetRetryDelayFunc(func(int, error, *tasks.Task) time.Duration {
		return 200 * time.Millisecond
	})
	processor.RegisterHandler("test:always-fail", func(ctx context.Context, task *tasks.Task) error {
		atomic.AddInt32(&callCount, 1)
		return errors.New("permanent failure - cannot process")
	})

	require.NoError(t, processor.Start())
	defer processor.Shutdown()

	distributor := worker.NewNATSTaskDistributor(env.JetStream)
	require.NoError(t, distributor.EnqueueTask(context.Background(), tasks.NewTask("test:always-fail", []byte(`{"test":"data"}`)), tasks.MaxRetry(1), tasks.Queue("default")))

	inspector := worker.NewNATSInspector(env.JetStream)
	var foundArchived *worker.TaskInfo
	require.Eventually(t, func() bool {
		archivedTasks, err := inspector.ListArchivedTasks(context.Background(), "default", 10)
		if err != nil {
			return false
		}
		for _, at := range archivedTasks {
			if at.Type == "test:always-fail" {
				foundArchived = at
				return true
			}
		}
		return false
	}, 5*time.Second, 50*time.Millisecond)

	assert.Equal(t, int32(2), atomic.LoadInt32(&callCount), "Handler should be called exactly 2 times (initial + 1 retry)")
	require.NotNil(t, foundArchived)
	assert.Equal(t, "test:always-fail", foundArchived.Type)
	assert.Contains(t, foundArchived.LastErr, "permanent failure")
}

func TestWorkerIntegration_SchedulerRegistration(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	log := newSilentLogger()
	scheduler := worker.NewScheduler(worker.NewNATSTaskDistributor(env.JetStream), log)
	scheduler.RegisterScheduledTasks()

	errCh := make(chan error, 1)
	go func() {
		errCh <- scheduler.Start()
	}()

	time.Sleep(300 * time.Millisecond)
	scheduler.Shutdown()

	select {
	case err := <-errCh:
		assert.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not shut down cleanly")
	}
}

func TestWorkerIntegration_MultipleTaskEnqueue(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	distributor := worker.NewNATSTaskDistributor(env.JetStream)
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		payload := &tasks.SendEmailPayload{
			To:      "batch-test@example.com",
			Subject: "Batch Test",
			Body:    "Body",
		}
		require.NoError(t, distributor.DistributeTaskSendEmail(ctx, payload, tasks.Queue("default")))
	}

	inspector := worker.NewNATSInspector(env.JetStream)
	pendingTasks, err := inspector.ListPendingTasks(ctx, "default", 20)
	require.NoError(t, err)

	emailTaskCount := 0
	for _, task := range pendingTasks {
		if task.Type == tasks.TypeSendEmail {
			emailTaskCount++
		}
	}

	assert.Equal(t, 5, emailTaskCount, "Should have 5 email tasks in pending queue")
}

func TestWorkerIntegration_ProcessorStartShutdown(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()
	env.PurgeWorkerStreams(t)

	log := newSilentLogger()
	authRepo := new(authMocks.MockTokenRepository)
	userRepo := new(userMocks.MockUserRepository)
	auditRepo := new(auditMocks.MockAuditRepository)

	cleanupHandler := handlers.NewCleanupTaskHandler(authRepo, userRepo, auditRepo, log)
	cfg := worker.WorkerConfig{
		SMTP: worker.SMTPConfig{
			Host:       "localhost",
			Port:       1025,
			Username:   "test",
			Password:   "test",
			FromSender: "Test",
			FromEmail:  "test@example.com",
		},
	}

	processor := worker.NewNATSTaskProcessor(env.JetStream, log, cleanupHandler, nil, nil, auditRepo, cfg)
	require.NoError(t, processor.Start())
	time.Sleep(150 * time.Millisecond)
	processor.Shutdown()
}
