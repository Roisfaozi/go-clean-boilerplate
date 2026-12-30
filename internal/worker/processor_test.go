package worker_test

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/tasks"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstrumentTaskHandler(t *testing.T) {
	t.Run("records metrics on success", func(t *testing.T) {
		handler := worker.InstrumentTaskHandler("test.task", func(ctx context.Context, task *tasks.Task) error {
			return nil
		})

		err := handler(context.Background(), tasks.NewTask("test.task", nil))
		assert.NoError(t, err)
	})

	t.Run("records metrics on error and propagates error", func(t *testing.T) {
		expectedErr := errors.New("task failed")
		handler := worker.InstrumentTaskHandler("test.task", func(ctx context.Context, task *tasks.Task) error {
			return expectedErr
		})

		err := handler(context.Background(), tasks.NewTask("test.task", nil))
		assert.ErrorIs(t, err, expectedErr)
	})
}

func TestNATSTaskProcessor_SetRedisClient(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	proc := worker.NewNATSTaskProcessor(nil, logger, nil, nil, nil, nil, worker.WorkerConfig{})
	rdb := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
	defer func() { _ = rdb.Close() }()

	require.NotPanics(t, func() {
		proc.SetRedisClient(rdb)
	})
}

func TestNATSTaskProcessor_RetryAndRecovery(t *testing.T) {
	_, js := startEmbeddedNATS(t)
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	proc := worker.NewNATSTaskProcessor(js, logger, nil, nil, nil, nil, worker.WorkerConfig{})
	proc.SetRetryDelayFunc(func(int, error, *tasks.Task) time.Duration {
		return 50 * time.Millisecond
	})

	var calls atomic.Int32
	proc.RegisterHandler("test:retry", func(ctx context.Context, task *tasks.Task) error {
		if calls.Add(1) == 1 {
			return errors.New("transient error")
		}
		return nil
	})

	require.NoError(t, proc.Start())
	defer proc.Shutdown()

	dist := worker.NewNATSTaskDistributor(js)
	require.NoError(t, dist.EnqueueTask(context.Background(), tasks.NewTask("test:retry", []byte(`{"ok":true}`)), tasks.MaxRetry(3)))

	require.Eventually(t, func() bool {
		return calls.Load() == 2
	}, 5*time.Second, 25*time.Millisecond)

	inspector := worker.NewNATSInspector(js)
	archived, err := inspector.ListArchivedTasks(context.Background(), "default", 10)
	require.NoError(t, err)
	assert.Empty(t, archived)
}

func TestNATSTaskProcessor_RetryExhaustionArchivesToDLQ(t *testing.T) {
	_, js := startEmbeddedNATS(t)
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	proc := worker.NewNATSTaskProcessor(js, logger, nil, nil, nil, nil, worker.WorkerConfig{})
	proc.SetRetryDelayFunc(func(int, error, *tasks.Task) time.Duration {
		return 50 * time.Millisecond
	})

	var calls atomic.Int32
	proc.RegisterHandler("test:always-fail", func(ctx context.Context, task *tasks.Task) error {
		calls.Add(1)
		return errors.New("permanent failure")
	})

	require.NoError(t, proc.Start())
	defer proc.Shutdown()

	dist := worker.NewNATSTaskDistributor(js)
	require.NoError(t, dist.EnqueueTask(context.Background(), tasks.NewTask("test:always-fail", []byte(`{"test":"data"}`)), tasks.MaxRetry(1)))

	inspector := worker.NewNATSInspector(js)
	require.Eventually(t, func() bool {
		archived, err := inspector.ListArchivedTasks(context.Background(), "default", 10)
		return err == nil && len(archived) == 1
	}, 5*time.Second, 25*time.Millisecond)

	assert.Equal(t, int32(2), calls.Load(), "expected 1 initial attempt + 1 retry")

	archived, err := inspector.ListArchivedTasks(context.Background(), "default", 10)
	require.NoError(t, err)
	require.Len(t, archived, 1)
	assert.Equal(t, "test:always-fail", archived[0].Type)
	assert.Equal(t, 2, archived[0].Attempts)
	assert.Contains(t, archived[0].LastErr, "permanent failure")
	assert.Greater(t, archived[0].FailedAt, int64(0))
}
