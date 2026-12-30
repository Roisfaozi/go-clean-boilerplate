package worker_test

import (
	"io"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduler_RegisterAndLifecycle(t *testing.T) {
	t.Run("Positive - Register tasks and start/shutdown gracefully", func(t *testing.T) {
		_, js := startEmbeddedNATS(t)
		logger := logrus.New()
		logger.SetOutput(io.Discard)

		distributor := worker.NewNATSTaskDistributor(js)
		scheduler := worker.NewScheduler(distributor, logger)

		scheduler.RegisterScheduledTasks()

		errCh := make(chan error, 1)
		go func() {
			errCh <- scheduler.Start()
		}()

		time.Sleep(100 * time.Millisecond)
		scheduler.Shutdown()
		// Repeated shutdown must be safe and idempotent.
		scheduler.Shutdown()

		select {
		case err := <-errCh:
			assert.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("scheduler did not stop after Shutdown")
		}
	})

	t.Run("Positive - Nil enqueuer still registers safely", func(t *testing.T) {
		logger := logrus.New()
		logger.SetOutput(io.Discard)
		scheduler := worker.NewScheduler(nil, logger)
		require.NotNil(t, scheduler)
		require.NotPanics(t, func() {
			scheduler.RegisterScheduledTasks()
		})
	})

	t.Run("Edge - Re-registering tasks replaces jobs without panic", func(t *testing.T) {
		_, js := startEmbeddedNATS(t)
		logger := logrus.New()
		logger.SetOutput(io.Discard)
		scheduler := worker.NewScheduler(worker.NewNATSTaskDistributor(js), logger)

		require.NotPanics(t, func() {
			scheduler.RegisterScheduledTasks()
			scheduler.RegisterScheduledTasks()
		})
	})
}
