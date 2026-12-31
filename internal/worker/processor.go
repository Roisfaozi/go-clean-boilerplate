package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	auditUseCase "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/usecase"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/handlers"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/tasks"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/telemetry"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

const (
	defaultConsumerAckWait = 2 * time.Minute
	defaultMaxRetryDelay   = 10 * time.Minute
	defaultBaseRetryDelay  = 2 * time.Second
)

// TaskProcessor defines the lifecycle contract for background worker processors.
type TaskProcessor interface {
	Start() error
	Shutdown()
}

// HandlerFunc processes a broker-agnostic task payload.
type HandlerFunc func(ctx context.Context, task *tasks.Task) error

// RetryDelayFunc computes the delay before retrying a failed task after attempt n (1-based).
type RetryDelayFunc func(n int, err error, task *tasks.Task) time.Duration

func defaultRetryDelay(n int, _ error, _ *tasks.Task) time.Duration {
	if n <= 0 {
		n = 1
	}
	if n > 10 {
		return defaultMaxRetryDelay
	}
	delay := time.Duration(1<<(n-1)) * defaultBaseRetryDelay
	if delay > defaultMaxRetryDelay {
		return defaultMaxRetryDelay
	}
	return delay
}

// NATSTaskProcessor consumes tasks from NATS JetStream weighted queue consumers,
// retries failures with NakWithDelay, and archives exhausted tasks into WORKER_DLQ.
type NATSTaskProcessor struct {
	js             jetstream.JetStream
	logger         *logrus.Logger
	cleanupHandler *handlers.CleanupTaskHandler
	webhookHandler *handlers.WebhookHandler
	auditUC        auditUseCase.AuditUseCase
	auditRepo      auditUseCase.AuditRepository
	redisClient    *redis.Client
	cfg            WorkerConfig
	retryDelayFn   RetryDelayFunc

	mu          sync.Mutex
	handlersMap map[string]HandlerFunc
	consumeCtxs []jetstream.ConsumeContext
	wg          sync.WaitGroup
	started     bool
	stopCh      chan struct{}
}

// NewNATSTaskProcessor creates a new JetStream-backed worker processor.
func NewNATSTaskProcessor(
	js jetstream.JetStream,
	logger *logrus.Logger,
	cleanupHandler *handlers.CleanupTaskHandler,
	webhookHandler *handlers.WebhookHandler,
	auditUC auditUseCase.AuditUseCase,
	auditRepo auditUseCase.AuditRepository,
	cfg WorkerConfig,
) *NATSTaskProcessor {
	return &NATSTaskProcessor{
		js:             js,
		logger:         logger,
		cleanupHandler: cleanupHandler,
		webhookHandler: webhookHandler,
		auditUC:        auditUC,
		auditRepo:      auditRepo,
		cfg:            cfg,
		retryDelayFn:   defaultRetryDelay,
		handlersMap:    make(map[string]HandlerFunc),
	}
}

// SetRedisClient configures the Redis client used for cross-instance handler deduplication.
func (p *NATSTaskProcessor) SetRedisClient(rdb *redis.Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.redisClient = rdb
}

// SetRetryDelayFunc overrides the retry backoff calculation (primarily for tests).
func (p *NATSTaskProcessor) SetRetryDelayFunc(fn RetryDelayFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if fn != nil {
		p.retryDelayFn = fn
	}
}

// RegisterHandler registers or overrides an instrumented handler for the given task type.
func (p *NATSTaskProcessor) RegisterHandler(taskType string, fn HandlerFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handlersMap[taskType] = InstrumentTaskHandler(taskType, fn)
}

func (p *NATSTaskProcessor) registerDefaultHandlers(redisClient *redis.Client) {
	registerIfAbsent := func(taskType string, fn HandlerFunc) {
		if _, exists := p.handlersMap[taskType]; !exists {
			p.handlersMap[taskType] = InstrumentTaskHandler(taskType, fn)
		}
	}

	smtpCfg := handlers.SMTPConfig{
		Host:       p.cfg.SMTP.Host,
		Port:       p.cfg.SMTP.Port,
		Username:   p.cfg.SMTP.Username,
		Password:   p.cfg.SMTP.Password,
		FromSender: p.cfg.SMTP.FromSender,
		FromEmail:  p.cfg.SMTP.FromEmail,
	}

	emailHandler := handlers.NewEmailTaskHandlerWithDedupe(p.logger, smtpCfg, redisClient)
	registerIfAbsent(tasks.TypeSendEmail, emailHandler.ProcessTaskSendEmail)

	if p.auditUC != nil {
		auditHandler := handlers.NewAuditTaskHandler(p.logger, p.auditUC)
		registerIfAbsent(tasks.TypeAuditLogCreate, auditHandler.ProcessTaskAuditLog)
		registerIfAbsent(tasks.TypeAuditLogExport, auditHandler.ProcessTaskAuditLogExport)
	}

	if p.auditRepo != nil {
		outboxHandler := handlers.NewOutboxTaskHandler(p.auditRepo, p.logger)
		registerIfAbsent(tasks.TypeAuditOutboxSync, outboxHandler.ProcessAuditOutbox)
	}

	if p.webhookHandler != nil {
		registerIfAbsent(tasks.TypeWebhookTrigger, p.webhookHandler.ProcessTaskWebhookTrigger)
	}

	if p.cleanupHandler != nil {
		registerIfAbsent(tasks.TypeCleanupExpiredTokens, p.cleanupHandler.ProcessCleanupExpiredTokens)
		registerIfAbsent(tasks.TypeCleanupSoftDeletedEntities, p.cleanupHandler.ProcessCleanupSoftDeletedEntities)
		registerIfAbsent(tasks.TypePruneAuditLogs, p.cleanupHandler.ProcessPruneAuditLogs)
	}
}

func (p *NATSTaskProcessor) Start() error {
	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return nil
	}
	if p.js == nil {
		p.mu.Unlock()
		return fmt.Errorf("jetstream context is nil")
	}
	p.started = true
	p.stopCh = make(chan struct{})
	redisClient := p.redisClient
	p.registerDefaultHandlers(redisClient)
	p.mu.Unlock()

	setupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := EnsureTopology(setupCtx, p.js); err != nil {
		p.resetStarted()
		return err
	}

	queues := []struct {
		name   string
		weight int
	}{
		{name: queueNameCritical, weight: consumerCriticalWeight},
		{name: queueNameDefault, weight: consumerDefaultWeight},
		{name: queueNameLow, weight: consumerLowWeight},
	}

	startedConsumers := make([]jetstream.ConsumeContext, 0, len(queues))
	for _, q := range queues {
		consumer, err := p.js.CreateOrUpdateConsumer(setupCtx, JobsStreamName, jetstream.ConsumerConfig{
			Durable:       consumerNameForQueue(q.name),
			FilterSubject: queueFilterSubject(q.name),
			AckPolicy:     jetstream.AckExplicitPolicy,
			AckWait:       defaultConsumerAckWait,
			MaxDeliver:    -1,
			MaxAckPending: q.weight * 4,
		})
		if err != nil {
			for _, cc := range startedConsumers {
				cc.Stop()
			}
			p.resetStarted()
			return fmt.Errorf("failed to ensure consumer for queue %s: %w", q.name, err)
		}

		sem := make(chan struct{}, q.weight)
		queueName := q.name

		cc, err := consumer.Consume(func(msg jetstream.Msg) {
			sem <- struct{}{}
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				defer func() { <-sem }()
				p.handleMessage(queueName, msg)
			}()
		})
		if err != nil {
			for _, existing := range startedConsumers {
				existing.Stop()
			}
			p.resetStarted()
			return fmt.Errorf("failed to start consumer for queue %s: %w", q.name, err)
		}
		startedConsumers = append(startedConsumers, cc)
	}

	p.mu.Lock()
	p.consumeCtxs = startedConsumers
	p.mu.Unlock()

	return nil
}

func (p *NATSTaskProcessor) resetStarted() {
	p.mu.Lock()
	p.started = false
	p.stopCh = nil
	p.mu.Unlock()
}

func (p *NATSTaskProcessor) handleMessage(defaultQueue string, msg jetstream.Msg) {
	headers := msg.Headers()
	taskType := headers.Get(headerTaskType)
	queue := normalizeQueue(headers.Get(headerQueue))
	if headers.Get(headerQueue) == "" {
		queue = defaultQueue
	}
	msgID := headers.Get(headerMsgID)

	maxRetry := tasks.DefaultMaxRetry
	if raw := headers.Get(headerMaxRetry); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			maxRetry = parsed
		}
	}

	task := tasks.NewTask(taskType, msg.Data())

	p.mu.Lock()
	handler, exists := p.handlersMap[taskType]
	retryDelayFn := p.retryDelayFn
	p.mu.Unlock()

	attempt := 1
	if meta, err := msg.Metadata(); err == nil && meta != nil && meta.NumDelivered > 0 {
		if meta.NumDelivered > math.MaxInt {
			attempt = math.MaxInt
		} else {
			attempt = int(meta.NumDelivered)
		}
	}

	if !exists {
		err := fmt.Errorf("no handler registered for task type %s", taskType)
		p.logErrorf("Failed to process task type %s: %v", taskType, err)
		p.archiveToDLQ(msgID, queue, task, maxRetry, attempt, err)
		_ = msg.Ack()
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultConsumerAckWait)
	defer cancel()

	err := handler(ctx, task)
	if err == nil {
		_ = msg.Ack()
		return
	}

	p.logErrorf("Failed to process task type %s: %v", taskType, err)

	maxAttempts := maxRetry + 1
	if attempt < maxAttempts {
		delay := retryDelayFn(attempt, err, task)
		_ = msg.NakWithDelay(delay)
		return
	}

	p.archiveToDLQ(msgID, queue, task, maxRetry, attempt, err)
	_ = msg.Ack()
}

func (p *NATSTaskProcessor) archiveToDLQ(msgID, queue string, task *tasks.Task, maxRetry, attempts int, lastErr error) {
	rec := ArchivedTaskRecord{
		ID:       msgID,
		Type:     task.Type(),
		Queue:    normalizeQueue(queue),
		Payload:  task.Payload(),
		MaxRetry: maxRetry,
		Attempts: attempts,
		LastErr:  lastErr.Error(),
		FailedAt: time.Now().UTC().UnixMilli(),
	}

	data, err := json.Marshal(rec)
	if err != nil {
		p.logErrorf("Failed to marshal DLQ record for task %s: %v", task.Type(), err)
		return
	}

	dlqCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := p.js.Publish(dlqCtx, dlqSubject(queue, task.Type()), data); err != nil {
		p.logErrorf("Failed to publish task %s to DLQ: %v", task.Type(), err)
	}
}

func (p *NATSTaskProcessor) logErrorf(format string, args ...any) {
	if p.logger != nil {
		p.logger.Errorf(format, args...)
	}
}

func (p *NATSTaskProcessor) Shutdown() {
	p.mu.Lock()
	if !p.started {
		p.mu.Unlock()
		return
	}
	p.started = false
	consumeCtxs := p.consumeCtxs
	p.consumeCtxs = nil
	stopCh := p.stopCh
	p.stopCh = nil
	p.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	for _, cc := range consumeCtxs {
		cc.Stop()
	}
	p.wg.Wait()
}

// InstrumentTaskHandler records Prometheus task count and duration metrics around a handler.
func InstrumentTaskHandler(taskType string, fn HandlerFunc) HandlerFunc {
	return func(ctx context.Context, task *tasks.Task) error {
		start := time.Now()
		err := fn(ctx, task)
		duration := time.Since(start).Seconds()

		status := "success"
		if err != nil {
			status = "failed"
		}

		telemetry.WorkerTasksTotal.WithLabelValues(taskType, status).Inc()
		telemetry.WorkerTaskDuration.WithLabelValues(taskType, status).Observe(duration)

		return err
	}
}
