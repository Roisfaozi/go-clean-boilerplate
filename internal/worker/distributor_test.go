package worker_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/model"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/tasks"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type distributorTestDeps struct {
	nc          *nats.Conn
	distributor *worker.NATSTaskDistributor
	inspector   *worker.NATSInspector
}

func setupDistributorTest(t *testing.T) *distributorTestDeps {
	t.Helper()
	nc, js := startEmbeddedNATS(t)
	return &distributorTestDeps{
		nc:          nc,
		distributor: worker.NewNATSTaskDistributor(js),
		inspector:   worker.NewNATSInspector(js),
	}
}

func TestNATSTaskDistributor_DistributeTaskWebhookTrigger(t *testing.T) {
	t.Run("Positive - Enqueue Webhook Trigger", func(t *testing.T) {
		deps := setupDistributorTest(t)
		payload := tasks.WebhookTriggerPayload{
			EventType: "user.created",
			Payload:   `{"id": "123"}`,
		}

		err := deps.distributor.DistributeTaskWebhookTrigger(context.Background(), payload, tasks.MaxRetry(3))
		require.NoError(t, err)

		pending, err := deps.inspector.ListPendingTasks(context.Background(), "default", 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, tasks.TypeWebhookTrigger, pending[0].Type)
		assert.Equal(t, 3, pending[0].MaxRetry)
	})

	t.Run("Negative - Closed Connection", func(t *testing.T) {
		deps := setupDistributorTest(t)
		deps.nc.Close()

		payload := tasks.WebhookTriggerPayload{
			EventType: "user.deleted",
		}

		err := deps.distributor.DistributeTaskWebhookTrigger(context.Background(), payload)
		assert.Error(t, err)
	})

	t.Run("Edge - Empty Payload", func(t *testing.T) {
		deps := setupDistributorTest(t)
		err := deps.distributor.DistributeTaskWebhookTrigger(context.Background(), tasks.WebhookTriggerPayload{})
		assert.NoError(t, err)
	})
}

func TestNATSTaskDistributor_DistributeTaskSendEmail(t *testing.T) {
	t.Run("Positive - Enqueue Send Email", func(t *testing.T) {
		deps := setupDistributorTest(t)
		payload := &tasks.SendEmailPayload{
			To:      "test@example.com",
			Subject: "Welcome",
			Body:    "Hello World",
		}

		err := deps.distributor.DistributeTaskSendEmail(context.Background(), payload, tasks.Queue("critical"))
		require.NoError(t, err)

		pending, err := deps.inspector.ListPendingTasks(context.Background(), "critical", 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, tasks.TypeSendEmail, pending[0].Type)
		assert.Equal(t, "critical", pending[0].Queue)

		var decoded tasks.SendEmailPayload
		require.NoError(t, json.Unmarshal(pending[0].Payload, &decoded))
		assert.Equal(t, *payload, decoded)
	})

	t.Run("Negative - Nil Payload", func(t *testing.T) {
		deps := setupDistributorTest(t)
		err := deps.distributor.DistributeTaskSendEmail(context.Background(), nil)
		assert.Error(t, err)
	})

	t.Run("Negative - Closed Connection", func(t *testing.T) {
		deps := setupDistributorTest(t)
		deps.nc.Close()

		err := deps.distributor.DistributeTaskSendEmail(context.Background(), &tasks.SendEmailPayload{})
		assert.Error(t, err)
	})
}

func TestNATSTaskDistributor_DistributeTaskAuditLog(t *testing.T) {
	t.Run("Positive - Enqueue Audit Log", func(t *testing.T) {
		deps := setupDistributorTest(t)
		payload := model.CreateAuditLogRequest{
			UserID: "user-123",
			Action: "LOGIN",
		}

		err := deps.distributor.DistributeTaskAuditLog(context.Background(), payload)
		require.NoError(t, err)

		pending, err := deps.inspector.ListPendingTasks(context.Background(), "default", 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, tasks.TypeAuditLogCreate, pending[0].Type)
	})

	t.Run("Negative - Closed Connection", func(t *testing.T) {
		deps := setupDistributorTest(t)
		deps.nc.Close()

		err := deps.distributor.DistributeTaskAuditLog(context.Background(), model.CreateAuditLogRequest{})
		assert.Error(t, err)
	})
}

func TestNATSTaskDistributor_DistributeTaskAuditOutboxSync(t *testing.T) {
	t.Run("Positive - Enqueue Outbox Sync", func(t *testing.T) {
		deps := setupDistributorTest(t)
		err := deps.distributor.DistributeTaskAuditOutboxSync(context.Background())
		require.NoError(t, err)

		pending, err := deps.inspector.ListPendingTasks(context.Background(), "default", 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, tasks.TypeAuditOutboxSync, pending[0].Type)
	})

	t.Run("Positive - Unique Deduplication Suppresses Duplicate And Allows After TTL", func(t *testing.T) {
		deps := setupDistributorTest(t)
		ctx := context.Background()

		require.NoError(t, deps.distributor.DistributeTaskAuditOutboxSync(ctx, tasks.Unique(150*time.Millisecond)))

		err := deps.distributor.DistributeTaskAuditOutboxSync(ctx, tasks.Unique(150*time.Millisecond))
		assert.ErrorIs(t, err, worker.ErrDuplicateTask)

		time.Sleep(200 * time.Millisecond)

		require.NoError(t, deps.distributor.DistributeTaskAuditOutboxSync(ctx, tasks.Unique(150*time.Millisecond)))

		pending, err := deps.inspector.ListPendingTasks(ctx, "default", 10)
		require.NoError(t, err)
		assert.Len(t, pending, 2)
	})
}

func TestNATSTaskDistributor_DistributeTaskAuditLogExport(t *testing.T) {
	t.Run("Positive - Enqueue Export Task", func(t *testing.T) {
		deps := setupDistributorTest(t)
		payload := model.AuditLogExportPayload{
			UserID:   "user-1",
			FromDate: "2026-01-01",
			ToDate:   "2026-01-31",
		}

		err := deps.distributor.DistributeTaskAuditLogExport(context.Background(), payload, tasks.Queue("low"))
		require.NoError(t, err)

		pending, err := deps.inspector.ListPendingTasks(context.Background(), "low", 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, tasks.TypeAuditLogExport, pending[0].Type)
	})
}
