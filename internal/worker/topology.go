package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	// JobsStreamName stores active work-queue tasks consumed once and removed on Ack.
	JobsStreamName = "WORKER_JOBS"
	// DLQStreamName stores permanently failed or retry-exhausted task records for inspection/replay.
	DLQStreamName = "WORKER_DLQ"
	// UniqueKVBucket stores cross-instance deduplication leases for tasks.Unique(ttl).
	UniqueKVBucket = "WORKER_UNIQUE"

	jobsSubjectPrefix  = "worker.jobs"
	dlqSubjectPrefix   = "worker.dlq"
	jobsDuplicatesTTL  = 2 * time.Minute
	dlqRetentionMaxAge = 30 * 24 * time.Hour

	headerTaskType = "X-Worker-Task-Type"
	headerQueue    = "X-Worker-Queue"
	headerMaxRetry = "X-Worker-Max-Retry"
	headerMsgID    = "Nats-Msg-Id"

	consumerCriticalName = "worker-critical"
	consumerDefaultName  = "worker-default"
	consumerLowName      = "worker-low"

	consumerCriticalWeight = 6
	consumerDefaultWeight  = 3
	consumerLowWeight      = 1
)

var subjectTokenReplacer = strings.NewReplacer(
	".", "_",
	" ", "_",
	"\t", "_",
	"*", "_",
	">", "_",
)

func sanitizeSubjectToken(s string) string {
	cleaned := strings.TrimSpace(subjectTokenReplacer.Replace(s))
	if cleaned == "" {
		return "unknown"
	}
	return cleaned
}

func normalizeQueue(q string) string {
	switch strings.ToLower(strings.TrimSpace(q)) {
	case queueNameCritical:
		return queueNameCritical
	case queueNameLow:
		return queueNameLow
	default:
		return queueNameDefault
	}
}

func jobSubject(queue, taskType string) string {
	return fmt.Sprintf("%s.%s.%s", jobsSubjectPrefix, normalizeQueue(queue), sanitizeSubjectToken(taskType))
}

func dlqSubject(queue, taskType string) string {
	return fmt.Sprintf("%s.%s.%s", dlqSubjectPrefix, normalizeQueue(queue), sanitizeSubjectToken(taskType))
}

func queueFilterSubject(queue string) string {
	return fmt.Sprintf("%s.%s.*", jobsSubjectPrefix, normalizeQueue(queue))
}

func consumerNameForQueue(queue string) string {
	switch normalizeQueue(queue) {
	case queueNameCritical:
		return consumerCriticalName
	case queueNameLow:
		return consumerLowName
	default:
		return consumerDefaultName
	}
}

// EnsureTopology idempotently provisions JetStream streams and KV bucket required by the worker subsystem.
func EnsureTopology(ctx context.Context, js jetstream.JetStream) (jetstream.KeyValue, error) {
	if js == nil {
		return nil, fmt.Errorf("jetstream context is nil")
	}

	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: JobsStreamName,
		Subjects: []string{
			queueFilterSubject(queueNameCritical),
			queueFilterSubject(queueNameDefault),
			queueFilterSubject(queueNameLow),
		},
		Retention:  jetstream.WorkQueuePolicy,
		Storage:    jetstream.FileStorage,
		Duplicates: jobsDuplicatesTTL,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to ensure jobs stream %s: %w", JobsStreamName, err)
	}

	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: DLQStreamName,
		Subjects: []string{
			fmt.Sprintf("%s.%s.*", dlqSubjectPrefix, queueNameCritical),
			fmt.Sprintf("%s.%s.*", dlqSubjectPrefix, queueNameDefault),
			fmt.Sprintf("%s.%s.*", dlqSubjectPrefix, queueNameLow),
		},
		Retention: jetstream.LimitsPolicy,
		Storage:   jetstream.FileStorage,
		MaxAge:    dlqRetentionMaxAge,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to ensure DLQ stream %s: %w", DLQStreamName, err)
	}

	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:  UniqueKVBucket,
		Storage: jetstream.FileStorage,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to ensure unique KV bucket %s: %w", UniqueKVBucket, err)
	}

	return kv, nil
}
