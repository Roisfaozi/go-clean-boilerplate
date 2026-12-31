package tasks

import (
	"fmt"
	"strings"
	"time"
)

const (
	DefaultQueue    = "default"
	DefaultMaxRetry = 5
)

// Task represents a broker-agnostic background job payload.
type Task struct {
	typename string
	payload  []byte
}

// NewTask creates a new Task with the given type name and serialized payload.
func NewTask(typename string, payload []byte) *Task {
	return &Task{
		typename: typename,
		payload:  payload,
	}
}

// Type returns the task type identifier.
func (t *Task) Type() string {
	if t == nil {
		return ""
	}
	return t.typename
}

// Payload returns the raw serialized payload bytes.
func (t *Task) Payload() []byte {
	if t == nil {
		return nil
	}
	return t.payload
}

// OptionType identifies the kind of enqueue option.
type OptionType int

const (
	QueueOpt OptionType = iota + 1
	MaxRetryOpt
	UniqueOpt
	TaskIDOpt
)

// TaskOptions holds resolved enqueue options for a task.
type TaskOptions struct {
	Queue     string
	MaxRetry  int
	UniqueTTL time.Duration
	TaskID    string
}

// Option configures how a task is enqueued by a TaskDistributor.
type Option interface {
	apply(*TaskOptions)
	Type() OptionType
	Value() any
	String() string
}

type queueOption string

func (o queueOption) apply(opts *TaskOptions) {
	if trimmed := strings.TrimSpace(string(o)); trimmed != "" {
		opts.Queue = trimmed
	}
}
func (o queueOption) Type() OptionType { return QueueOpt }
func (o queueOption) Value() any       { return string(o) }
func (o queueOption) String() string   { return fmt.Sprintf("Queue(%q)", string(o)) }

// Queue sets the target priority queue name ("critical", "default", or "low").
func Queue(name string) Option {
	return queueOption(name)
}

type maxRetryOption int

func (o maxRetryOption) apply(opts *TaskOptions) {
	if o >= 0 {
		opts.MaxRetry = int(o)
	}
}
func (o maxRetryOption) Type() OptionType { return MaxRetryOpt }
func (o maxRetryOption) Value() any       { return int(o) }
func (o maxRetryOption) String() string   { return fmt.Sprintf("MaxRetry(%d)", int(o)) }

// MaxRetry sets the maximum number of retries after the initial attempt fails.
func MaxRetry(n int) Option {
	return maxRetryOption(n)
}

type uniqueOption time.Duration

func (o uniqueOption) apply(opts *TaskOptions) {
	opts.UniqueTTL = time.Duration(o)
}
func (o uniqueOption) Type() OptionType { return UniqueOpt }
func (o uniqueOption) Value() any       { return time.Duration(o) }
func (o uniqueOption) String() string   { return fmt.Sprintf("Unique(%s)", time.Duration(o)) }

// Unique ensures at most one task with the same type and payload is enqueued within ttl.
func Unique(ttl time.Duration) Option {
	return uniqueOption(ttl)
}

type taskIDOption string

func (o taskIDOption) apply(opts *TaskOptions) {
	opts.TaskID = strings.TrimSpace(string(o))
}
func (o taskIDOption) Type() OptionType { return TaskIDOpt }
func (o taskIDOption) Value() any       { return string(o) }
func (o taskIDOption) String() string   { return fmt.Sprintf("TaskID(%q)", string(o)) }

// TaskID sets an explicit identifier used for message deduplication and tracing.
func TaskID(id string) Option {
	return taskIDOption(id)
}

// ResolveOptions applies options on top of repository defaults.
func ResolveOptions(opts ...Option) TaskOptions {
	resolved := TaskOptions{
		Queue:    DefaultQueue,
		MaxRetry: DefaultMaxRetry,
	}
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&resolved)
		}
	}
	if resolved.Queue == "" {
		resolved.Queue = DefaultQueue
	}
	if resolved.MaxRetry < 0 {
		resolved.MaxRetry = 0
	}
	return resolved
}
