package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/nats-io/nats.go/jetstream"
)

// TaskInfo describes a pending or archived task retrieved from JetStream streams.
type TaskInfo struct {
	ID       string
	Type     string
	Queue    string
	Payload  []byte
	MaxRetry int
	Attempts int
	LastErr  string
	FailedAt int64
}

// ArchivedTaskRecord is the JSON envelope persisted in WORKER_DLQ when retries are exhausted.
type ArchivedTaskRecord struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Queue    string `json:"queue"`
	Payload  []byte `json:"payload"`
	MaxRetry int    `json:"max_retry"`
	Attempts int    `json:"attempts"`
	LastErr  string `json:"last_err"`
	FailedAt int64  `json:"failed_at"`
}

// NATSInspector provides read-only inspection of pending and archived tasks in JetStream.
type NATSInspector struct {
	js jetstream.JetStream
}

// NewNATSInspector creates a new inspector backed by JetStream.
func NewNATSInspector(js jetstream.JetStream) *NATSInspector {
	return &NATSInspector{js: js}
}

// ListPendingTasks returns up to limit pending tasks in the given queue from WORKER_JOBS.
func (i *NATSInspector) ListPendingTasks(ctx context.Context, queue string, limit int) ([]*TaskInfo, error) {
	if i == nil || i.js == nil {
		return nil, fmt.Errorf("jetstream context is nil")
	}
	if limit <= 0 {
		limit = 20
	}
	targetQueue := normalizeQueue(queue)

	stream, err := i.js.Stream(ctx, JobsStreamName)
	if err != nil {
		return nil, fmt.Errorf("failed to open jobs stream %s: %w", JobsStreamName, err)
	}

	info, err := stream.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch stream info for %s: %w", JobsStreamName, err)
	}
	if info.State.Msgs == 0 || info.State.LastSeq == 0 {
		return []*TaskInfo{}, nil
	}

	result := make([]*TaskInfo, 0)
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq && len(result) < limit; seq++ {
		rawMsg, err := stream.GetMsg(ctx, seq)
		if err != nil {
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				continue
			}
			return nil, fmt.Errorf("failed to read message seq %d: %w", seq, err)
		}

		msgQueue := normalizeQueue(rawMsg.Header.Get(headerQueue))
		if msgQueue != targetQueue {
			continue
		}

		maxRetry, _ := strconv.Atoi(rawMsg.Header.Get(headerMaxRetry))
		result = append(result, &TaskInfo{
			ID:       rawMsg.Header.Get(headerMsgID),
			Type:     rawMsg.Header.Get(headerTaskType),
			Queue:    msgQueue,
			Payload:  rawMsg.Data,
			MaxRetry: maxRetry,
		})
	}

	return result, nil
}

// ListArchivedTasks returns up to limit archived (DLQ) tasks for the given queue from WORKER_DLQ, newest first.
func (i *NATSInspector) ListArchivedTasks(ctx context.Context, queue string, limit int) ([]*TaskInfo, error) {
	if i == nil || i.js == nil {
		return nil, fmt.Errorf("jetstream context is nil")
	}
	if limit <= 0 {
		limit = 20
	}
	targetQueue := normalizeQueue(queue)

	stream, err := i.js.Stream(ctx, DLQStreamName)
	if err != nil {
		return nil, fmt.Errorf("failed to open DLQ stream %s: %w", DLQStreamName, err)
	}

	info, err := stream.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch stream info for %s: %w", DLQStreamName, err)
	}
	if info.State.Msgs == 0 || info.State.LastSeq == 0 {
		return []*TaskInfo{}, nil
	}

	result := make([]*TaskInfo, 0)
	for seq := info.State.LastSeq; seq >= info.State.FirstSeq && len(result) < limit; seq-- {
		rawMsg, err := stream.GetMsg(ctx, seq)
		if err != nil {
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				continue
			}
			return nil, fmt.Errorf("failed to read DLQ message seq %d: %w", seq, err)
		}

		var rec ArchivedTaskRecord
		if err := json.Unmarshal(rawMsg.Data, &rec); err != nil {
			continue
		}
		if normalizeQueue(rec.Queue) != targetQueue {
			continue
		}

		result = append(result, &TaskInfo{
			ID:       rec.ID,
			Type:     rec.Type,
			Queue:    normalizeQueue(rec.Queue),
			Payload:  rec.Payload,
			MaxRetry: rec.MaxRetry,
			Attempts: rec.Attempts,
			LastErr:  rec.LastErr,
			FailedAt: rec.FailedAt,
		})

		if seq == info.State.FirstSeq {
			break
		}
	}

	return result, nil
}
