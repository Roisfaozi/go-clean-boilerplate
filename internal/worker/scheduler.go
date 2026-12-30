package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/tasks"
	"github.com/go-co-op/gocron/v2"
	"github.com/sirupsen/logrus"
)

type scheduledTaskSpec struct {
	cronspec  string
	taskType  string
	uniqueTTL time.Duration
	buildTask func() (*tasks.Task, error)
}

func (sp scheduledTaskSpec) options() []tasks.Option {
	if sp.uniqueTTL > 0 {
		return []tasks.Option{tasks.Unique(sp.uniqueTTL)}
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
			buildTask: func() (*tasks.Task, error) {
				return tasks.NewTask(tasks.TypeCleanupExpiredTokens, nil), nil
			},
		},
		{
			// 2. Hard Delete Soft-Deleted Entities (daily at 03:00 AM, 30-day retention)
			cronspec:  cleanupScheduleDaily3am,
			taskType:  tasks.TypeCleanupSoftDeletedEntities,
			uniqueTTL: cleanupSoftDeletedUniqueTTL,
			buildTask: func() (*tasks.Task, error) {
				payload, err := json.Marshal(tasks.CleanupSoftDeletedEntitiesPayload{RetentionDays: 30})
				if err != nil {
					return nil, err
				}
				return tasks.NewTask(tasks.TypeCleanupSoftDeletedEntities, payload), nil
			},
		},
		{
			// 3. Prune Old Audit Logs (weekly Sunday at 04:00 AM, 180-day retention)
			cronspec:  pruneAuditScheduleWeekly4am,
			taskType:  tasks.TypePruneAuditLogs,
			uniqueTTL: pruneAuditLogsUniqueTTL,
			buildTask: func() (*tasks.Task, error) {
				payload, err := json.Marshal(tasks.PruneAuditLogsPayload{RetentionDays: 180})
				if err != nil {
					return nil, err
				}
				return tasks.NewTask(tasks.TypePruneAuditLogs, payload), nil
			},
		},
		{
			// 4. Audit Outbox Sync (every 5 seconds)
			cronspec:  outboxSyncScheduleEvery5s,
			taskType:  tasks.TypeAuditOutboxSync,
			uniqueTTL: outboxSyncUniqueTTL,
			buildTask: func() (*tasks.Task, error) {
				return tasks.NewAuditOutboxSyncTask(), nil
			},
		},
	}
}

func parseJobDefinition(cronspec string) (gocron.JobDefinition, error) {
	trimmed := strings.TrimSpace(cronspec)
	if strings.HasPrefix(trimmed, "@every ") {
		durStr := strings.TrimSpace(strings.TrimPrefix(trimmed, "@every "))
		d, err := time.ParseDuration(durStr)
		if err != nil {
			return nil, fmt.Errorf("invalid @every duration %q: %w", cronspec, err)
		}
		return gocron.DurationJob(d), nil
	}
	return gocron.CronJob(trimmed, false), nil
}

// Scheduler triggers periodic background tasks via gocron/v2 and enqueues them onto NATS JetStream.
type Scheduler struct {
	scheduler gocron.Scheduler
	enqueuer  TaskEnqueuer
	logger    *logrus.Logger

	mu      sync.Mutex
	started bool
	stopCh  chan struct{}
	jobs    map[string]gocron.Job
}

// NewScheduler creates a new gocron/v2 scheduler configured with the Asia/Jakarta location.
func NewScheduler(enqueuer TaskEnqueuer, logger *logrus.Logger) *Scheduler {
	location, err := time.LoadLocation(schedulerLocationName)
	if err != nil || location == nil {
		location = time.UTC
	}

	s, err := gocron.NewScheduler(gocron.WithLocation(location))
	if err != nil && logger != nil {
		logger.WithError(err).Error("Failed to initialize gocron scheduler")
	}

	return &Scheduler{
		scheduler: s,
		enqueuer:  enqueuer,
		logger:    logger,
		jobs:      make(map[string]gocron.Job),
	}
}

// RegisterScheduledTasks registers all periodic tasks with JetStream KV Unique deduplication
// so overlapping instances (e.g. during blue-green rollout) enqueue at most one task per window.
func (s *Scheduler) RegisterScheduledTasks() {
	if s == nil || s.scheduler == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, spec := range scheduledTaskSpecs() {
		if existing, exists := s.jobs[spec.taskType]; exists {
			if err := s.scheduler.RemoveJob(existing.ID()); err != nil && s.logger != nil {
				s.logger.WithError(err).Warnf("Failed to replace existing scheduled job %s", spec.taskType)
			}
			delete(s.jobs, spec.taskType)
		}

		jobDef, err := parseJobDefinition(spec.cronspec)
		if err != nil {
			if s.logger != nil {
				s.logger.Errorf("Failed to parse schedule for %s: %v", spec.taskType, err)
			}
			continue
		}

		specCopy := spec
		job, err := s.scheduler.NewJob(
			jobDef,
			gocron.NewTask(func() {
				s.enqueueScheduledSpec(specCopy)
			}),
			gocron.WithName(spec.taskType),
		)
		if err != nil {
			if s.logger != nil {
				s.logger.Errorf("Failed to register task %s: %v", spec.taskType, err)
			}
			continue
		}
		s.jobs[spec.taskType] = job
	}

	if s.logger != nil {
		s.logger.Info("Scheduled tasks registered successfully")
	}
}

func (s *Scheduler) enqueueScheduledSpec(spec scheduledTaskSpec) {
	if s.enqueuer == nil {
		return
	}
	task, err := spec.buildTask()
	if err != nil {
		if s.logger != nil {
			s.logger.Errorf("Failed to build task %s: %v", spec.taskType, err)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := s.enqueuer.EnqueueTask(ctx, task, spec.options()...); err != nil {
		if errors.Is(err, ErrDuplicateTask) {
			if s.logger != nil {
				s.logger.Debugf("Skipped duplicate scheduled task %s within unique TTL", spec.taskType)
			}
			return
		}
		if s.logger != nil {
			s.logger.WithError(err).Errorf("Failed to enqueue scheduled task %s", spec.taskType)
		}
	}
}

// Start starts the scheduler and blocks until Shutdown is called.
func (s *Scheduler) Start() error {
	if s == nil || s.scheduler == nil {
		return nil
	}

	s.mu.Lock()
	if s.started {
		stopCh := s.stopCh
		s.mu.Unlock()
		if stopCh != nil {
			<-stopCh
		}
		return nil
	}
	s.started = true
	stopCh := make(chan struct{})
	s.stopCh = stopCh
	s.mu.Unlock()

	s.scheduler.Start()
	<-stopCh
	return nil
}

// Shutdown stops the scheduler gracefully and is safe to call multiple times.
func (s *Scheduler) Shutdown() {
	if s == nil || s.scheduler == nil {
		return
	}

	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	s.started = false
	stopCh := s.stopCh
	s.stopCh = nil
	s.mu.Unlock()

	if err := s.scheduler.Shutdown(); err != nil && s.logger != nil {
		s.logger.WithError(err).Warn("Failed to shutdown scheduler cleanly")
	}
	if stopCh != nil {
		close(stopCh)
	}
}
