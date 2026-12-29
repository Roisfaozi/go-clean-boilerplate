package worker

import (
	"encoding/json"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/tasks"
	"github.com/hibiken/asynq"
	"github.com/sirupsen/logrus"
)

type scheduledTaskSpec struct {
	cronspec  string
	taskType  string
	uniqueTTL time.Duration
	buildTask func() (*asynq.Task, error)
}

func (sp scheduledTaskSpec) options() []asynq.Option {
	if sp.uniqueTTL > 0 {
		return []asynq.Option{asynq.Unique(sp.uniqueTTL)}
	}
	return nil
}

func scheduledTaskSpecs() []scheduledTaskSpec {
	return []scheduledTaskSpec{
		{
			// 1. Cleanup Expired Reset Tokens (every 6 hours)
			cronspec:  cleanupScheduleEvery6h,
			taskType:  tasks.TypeCleanupExpiredTokens,
			uniqueTTL: cleanupExpiredTokensUniqueTTL,
			buildTask: func() (*asynq.Task, error) {
				return asynq.NewTask(tasks.TypeCleanupExpiredTokens, nil), nil
			},
		},
		{
			// 2. Hard Delete Soft-Deleted Entities (daily at 03:00 AM, 30-day retention)
			cronspec:  cleanupScheduleDaily3am,
			taskType:  tasks.TypeCleanupSoftDeletedEntities,
			uniqueTTL: cleanupSoftDeletedUniqueTTL,
			buildTask: func() (*asynq.Task, error) {
				payload, err := json.Marshal(tasks.CleanupSoftDeletedEntitiesPayload{RetentionDays: 30})
				if err != nil {
					return nil, err
				}
				return asynq.NewTask(tasks.TypeCleanupSoftDeletedEntities, payload), nil
			},
		},
		{
			// 3. Prune Old Audit Logs (weekly Sunday at 04:00 AM, 180-day retention)
			cronspec:  pruneAuditScheduleWeekly4am,
			taskType:  tasks.TypePruneAuditLogs,
			uniqueTTL: pruneAuditLogsUniqueTTL,
			buildTask: func() (*asynq.Task, error) {
				payload, err := json.Marshal(tasks.PruneAuditLogsPayload{RetentionDays: 180})
				if err != nil {
					return nil, err
				}
				return asynq.NewTask(tasks.TypePruneAuditLogs, payload), nil
			},
		},
		{
			// 4. Audit Outbox Sync (every 5 seconds)
			cronspec:  outboxSyncScheduleEvery5s,
			taskType:  tasks.TypeAuditOutboxSync,
			uniqueTTL: outboxSyncUniqueTTL,
			buildTask: func() (*asynq.Task, error) {
				return tasks.NewAuditOutboxSyncTask(), nil
			},
		},
	}
}

type Scheduler struct {
	scheduler *asynq.Scheduler
	logger    *logrus.Logger
}

func NewScheduler(redisOpt asynq.RedisClientOpt, logger *logrus.Logger) *Scheduler {
	location, _ := time.LoadLocation(schedulerLocationName)

	scheduler := asynq.NewScheduler(
		redisOpt,
		&asynq.SchedulerOpts{
			Location: location,
			Logger:   NewAsynqLogger(logger),
		},
	)

	return &Scheduler{
		scheduler: scheduler,
		logger:    logger,
	}
}

// RegisterScheduledTasks registers all periodic tasks with asynq.Unique deduplication
// so overlapping instances (e.g. during blue-green rollout) enqueue at most one task per window.
func (s *Scheduler) RegisterScheduledTasks() {
	for _, spec := range scheduledTaskSpecs() {
		task, err := spec.buildTask()
		if err != nil {
			s.logger.Errorf("Failed to build task %s: %v", spec.taskType, err)
			continue
		}
		if _, err := s.scheduler.Register(spec.cronspec, task, spec.options()...); err != nil {
			s.logger.Errorf("Failed to register task %s: %v", spec.taskType, err)
		}
	}

	s.logger.Info("Scheduled tasks registered successfully")
}

// Start starts the scheduler. This is a blocking call, so run it in a goroutine.
func (s *Scheduler) Start() error {
	return s.scheduler.Run()
}

// Shutdown stops the scheduler
func (s *Scheduler) Shutdown() {
	s.scheduler.Shutdown()
}
