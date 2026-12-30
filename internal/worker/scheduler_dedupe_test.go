package worker

import (
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker/tasks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduledTaskSpecs_UniqueDeduplication(t *testing.T) {
	specs := scheduledTaskSpecs()
	require.Len(t, specs, 4)

	expected := map[string]struct {
		cronspec  string
		uniqueTTL time.Duration
	}{
		tasks.TypeCleanupExpiredTokens: {
			cronspec:  cleanupScheduleEvery6h,
			uniqueTTL: 5 * time.Hour,
		},
		tasks.TypeCleanupSoftDeletedEntities: {
			cronspec:  cleanupScheduleDaily3am,
			uniqueTTL: 23 * time.Hour,
		},
		tasks.TypePruneAuditLogs: {
			cronspec:  pruneAuditScheduleWeekly4am,
			uniqueTTL: 6 * 24 * time.Hour,
		},
		tasks.TypeAuditOutboxSync: {
			cronspec:  outboxSyncScheduleEvery5s,
			uniqueTTL: 4 * time.Second,
		},
	}

	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		exp, ok := expected[spec.taskType]
		require.True(t, ok, "unexpected scheduled task type: %s", spec.taskType)
		assert.Equal(t, exp.cronspec, spec.cronspec)
		assert.Equal(t, exp.uniqueTTL, spec.uniqueTTL)
		assert.False(t, seen[spec.taskType], "duplicate scheduled task type: %s", spec.taskType)
		seen[spec.taskType] = true

		task, err := spec.buildTask()
		require.NoError(t, err)
		require.NotNil(t, task)
		assert.Equal(t, spec.taskType, task.Type())

		opts := spec.options()
		require.Len(t, opts, 1, "task %s must specify tasks.Unique option", spec.taskType)
		assert.Equal(t, tasks.UniqueOpt, opts[0].Type())
		assert.Equal(t, exp.uniqueTTL, opts[0].Value())

		jobDef, err := parseJobDefinition(spec.cronspec)
		require.NoError(t, err)
		assert.NotNil(t, jobDef)
	}

	assert.Len(t, seen, len(expected))
}
