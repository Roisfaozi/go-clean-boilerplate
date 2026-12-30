package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	auditModel "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/model"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/tasks"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// ErrDuplicateTask is returned when a task with tasks.Unique(ttl) is already active within its TTL window.
var ErrDuplicateTask = errors.New("duplicate task within unique TTL")

// TaskDistributor defines the domain-level enqueue interface used by application modules.
type TaskDistributor interface {
	DistributeTaskSendEmail(ctx context.Context, payload *tasks.SendEmailPayload, opts ...tasks.Option) error
	DistributeTaskAuditLog(ctx context.Context, payload auditModel.CreateAuditLogRequest, opts ...tasks.Option) error
	DistributeTaskAuditOutboxSync(ctx context.Context, opts ...tasks.Option) error
	DistributeTaskAuditLogExport(ctx context.Context, payload auditModel.AuditLogExportPayload, opts ...tasks.Option) error
	DistributeTaskWebhookTrigger(ctx context.Context, payload tasks.WebhookTriggerPayload, opts ...tasks.Option) error
}

// TaskEnqueuer enqueues arbitrary tasks (used by Scheduler and tests).
type TaskEnqueuer interface {
	EnqueueTask(ctx context.Context, task *tasks.Task, opts ...tasks.Option) error
}

type uniqueLease struct {
	ExpiresAt int64 `json:"expires_at"`
}

// NATSTaskDistributor publishes background jobs onto NATS JetStream with optional KV-backed unique deduplication.
type NATSTaskDistributor struct {
	js       jetstream.JetStream
	mu       sync.Mutex
	uniqueKV jetstream.KeyValue
	ready    bool
}

// NewNATSTaskDistributor creates a NATSTaskDistributor backed by the given JetStream handle.
// Stream and KV topology are provisioned lazily on first publish if not already initialized.
func NewNATSTaskDistributor(js jetstream.JetStream) *NATSTaskDistributor {
	return &NATSTaskDistributor{js: js}
}

func (d *NATSTaskDistributor) ensureReady(ctx context.Context) (jetstream.KeyValue, error) {
	if d == nil || d.js == nil {
		return nil, fmt.Errorf("nats jetstream is not configured")
	}

	d.mu.Lock()
	if d.ready && d.uniqueKV != nil {
		kv := d.uniqueKV
		d.mu.Unlock()
		return kv, nil
	}
	d.mu.Unlock()

	kv, err := EnsureTopology(ctx, d.js)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	d.uniqueKV = kv
	d.ready = true
	d.mu.Unlock()

	return kv, nil
}

func uniqueKeyForTask(queue string, task *tasks.Task) string {
	sum := sha256.Sum256(append([]byte(queue+"\x00"+task.Type()+"\x00"), task.Payload()...))
	return hex.EncodeToString(sum[:])
}

func (d *NATSTaskDistributor) claimUnique(ctx context.Context, kv jetstream.KeyValue, key string, ttl time.Duration) error {
	nowMs := time.Now().UTC().UnixMilli()
	leaseBytes, err := json.Marshal(uniqueLease{
		ExpiresAt: nowMs + ttl.Milliseconds(),
	})
	if err != nil {
		return fmt.Errorf("failed to marshal unique lease: %w", err)
	}

	const maxCASAttempts = 5
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		entry, err := kv.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			if _, createErr := kv.Create(ctx, key, leaseBytes); createErr != nil {
				if errors.Is(createErr, jetstream.ErrKeyExists) {
					continue
				}
				return fmt.Errorf("failed to create unique key: %w", createErr)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to check unique key: %w", err)
		}

		var existing uniqueLease
		if unmarshalErr := json.Unmarshal(entry.Value(), &existing); unmarshalErr == nil && existing.ExpiresAt > nowMs {
			return ErrDuplicateTask
		}

		if _, updateErr := kv.Update(ctx, key, leaseBytes, entry.Revision()); updateErr != nil {
			// Concurrent writer won the revision; re-check so only one caller succeeds.
			continue
		}
		return nil
	}

	return ErrDuplicateTask
}

func (d *NATSTaskDistributor) releaseUnique(ctx context.Context, kv jetstream.KeyValue, key string) {
	if kv == nil || key == "" {
		return
	}
	releaseCtx := ctx
	if releaseCtx == nil || releaseCtx.Err() != nil {
		releaseCtx = context.Background()
	}
	_ = kv.Delete(releaseCtx, key)
}

// EnqueueTask publishes a task onto the WORKER_JOBS JetStream stream using the resolved options.
func (d *NATSTaskDistributor) EnqueueTask(ctx context.Context, task *tasks.Task, opts ...tasks.Option) error {
	if task == nil {
		return fmt.Errorf("task is nil")
	}

	kv, err := d.ensureReady(ctx)
	if err != nil {
		return err
	}

	resolved := tasks.ResolveOptions(opts...)
	queue := normalizeQueue(resolved.Queue)

	var uniqueKey string
	if resolved.UniqueTTL > 0 {
		uniqueKey = uniqueKeyForTask(queue, task)
		if err := d.claimUnique(ctx, kv, uniqueKey, resolved.UniqueTTL); err != nil {
			return err
		}
	}

	msgID := resolved.TaskID
	if msgID == "" {
		msgID = uuid.NewString()
	}

	header := make(nats.Header)
	header.Set(headerMsgID, msgID)
	header.Set(headerTaskType, task.Type())
	header.Set(headerQueue, queue)
	header.Set(headerMaxRetry, strconv.Itoa(resolved.MaxRetry))

	msg := &nats.Msg{
		Subject: jobSubject(queue, task.Type()),
		Header:  header,
		Data:    task.Payload(),
	}

	if _, err := d.js.PublishMsg(ctx, msg); err != nil {
		d.releaseUnique(ctx, kv, uniqueKey)
		return fmt.Errorf("failed to publish task %s: %w", task.Type(), err)
	}

	return nil
}

func (d *NATSTaskDistributor) DistributeTaskWebhookTrigger(ctx context.Context, payload tasks.WebhookTriggerPayload, opts ...tasks.Option) error {
	task, err := tasks.NewWebhookTriggerTask(payload)
	if err != nil {
		return fmt.Errorf("failed to create webhook trigger task: %w", err)
	}

	if err := d.EnqueueTask(ctx, task, opts...); err != nil {
		return fmt.Errorf("failed to enqueue webhook trigger task: %w", err)
	}

	return nil
}

func (d *NATSTaskDistributor) DistributeTaskSendEmail(ctx context.Context, payload *tasks.SendEmailPayload, opts ...tasks.Option) error {
	task, err := tasks.NewSendEmailTaskWithPayload(payload)
	if err != nil {
		return fmt.Errorf("failed to create email task: %w", err)
	}

	if err := d.EnqueueTask(ctx, task, opts...); err != nil {
		return fmt.Errorf("failed to enqueue email task: %w", err)
	}

	return nil
}

func (d *NATSTaskDistributor) DistributeTaskAuditLog(ctx context.Context, payload auditModel.CreateAuditLogRequest, opts ...tasks.Option) error {
	task, err := tasks.NewAuditLogCreateTask(payload)
	if err != nil {
		return fmt.Errorf("failed to create audit log task: %w", err)
	}

	if err := d.EnqueueTask(ctx, task, opts...); err != nil {
		return fmt.Errorf("failed to enqueue audit log task: %w", err)
	}

	return nil
}

func (d *NATSTaskDistributor) DistributeTaskAuditOutboxSync(ctx context.Context, opts ...tasks.Option) error {
	task := tasks.NewAuditOutboxSyncTask()
	return d.EnqueueTask(ctx, task, opts...)
}

func (d *NATSTaskDistributor) DistributeTaskAuditLogExport(ctx context.Context, payload auditModel.AuditLogExportPayload, opts ...tasks.Option) error {
	task, err := tasks.NewAuditLogExportTask(payload)
	if err != nil {
		return fmt.Errorf("failed to create audit log export task: %w", err)
	}

	if err := d.EnqueueTask(ctx, task, opts...); err != nil {
		return fmt.Errorf("failed to enqueue audit log export task: %w", err)
	}

	return nil
}
