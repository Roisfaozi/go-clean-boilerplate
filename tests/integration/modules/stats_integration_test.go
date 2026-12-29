//go:build integration
// +build integration

package modules

import (
	"context"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/stats/usecase"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	"github.com/Roisfaozi/go-clean-boilerplate/tests/integration/setup"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupStatsIntegration(env *setup.TestEnvironment) usecase.StatsUseCase {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)
	return usecase.NewStatsUseCase(env.DB, log)
}

func TestStatsIntegration_DashboardSummary_RealCounts(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()

	statsUC := setupStatsIntegration(env)

	// Create additional test users
	setup.CreateTestUser(t, env.DB, "stats_alice", "alice_stats@test.com", "Pass123!")
	setup.CreateTestUser(t, env.DB, "stats_bob", "bob_stats@test.com", "Pass123!")

	// Tenant-scoped endpoint must fail closed without organization context.
	_, err := statsUC.GetDashboardSummary(context.Background())
	require.ErrorIs(t, err, exception.ErrForbidden)

	platformCtx := database.SetPlatformReadContext(context.Background(), true)
	summary, err := statsUC.GetPlatformDashboardSummary(platformCtx)

	require.NoError(t, err)
	assert.NotNil(t, summary)
	assert.GreaterOrEqual(t, summary.TotalUsers, int64(2), "Should have at least 2 users")
	assert.GreaterOrEqual(t, summary.TotalRoles, int64(1), "Should have at least seed roles")
}

func TestStatsIntegration_DashboardActivity_WithAuditLogs(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()

	statsUC := setupStatsIntegration(env)

	// Seed audit logs for today in UTC so day-bucket grouping matches stats_usecase.go.
	now := time.Now().UTC()
	todayNoon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.UTC)

	for i := 0; i < 3; i++ {
		_, err := env.SQLXDB.Exec(
			"INSERT INTO audit_logs (id, user_id, action, entity, entity_id, created_at, deleted_at) VALUES (?, ?, ?, ?, ?, ?, 0)",
			uuid.NewString(), "test-user", "LOGIN", "Auth", uuid.NewString(), todayNoon.Add(time.Duration(i)*time.Minute).UnixMilli(),
		)
		require.NoError(t, err)
	}

	// Add a non-login audit log
	_, err := env.SQLXDB.Exec(
		"INSERT INTO audit_logs (id, user_id, action, entity, entity_id, created_at, deleted_at) VALUES (?, ?, ?, ?, ?, ?, 0)",
		uuid.NewString(), "test-user", "VIEWED_DASHBOARD", "Stats", uuid.NewString(), todayNoon.Add(10*time.Minute).UnixMilli(),
	)
	require.NoError(t, err)

	// Tenant-scoped activity must fail closed without organization context.
	_, err = statsUC.GetDashboardActivity(context.Background(), 7)
	require.ErrorIs(t, err, exception.ErrForbidden)

	platformCtx := database.SetPlatformReadContext(context.Background(), true)
	activity, err := statsUC.GetPlatformDashboardActivity(platformCtx, 7)

	require.NoError(t, err)
	assert.NotNil(t, activity)
	assert.Len(t, activity.Points, 7)

	var totalAudits, totalLogins int64
	for _, point := range activity.Points {
		assert.NotEmpty(t, point.Date)
		assert.GreaterOrEqual(t, point.Audits, int64(0))
		assert.GreaterOrEqual(t, point.Logins, int64(0))
		totalAudits += point.Audits
		totalLogins += point.Logins
	}
	assert.GreaterOrEqual(t, totalAudits, int64(4))
	assert.GreaterOrEqual(t, totalLogins, int64(3))
}

func TestStatsIntegration_DashboardActivity_EmptyData(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()

	statsUC := setupStatsIntegration(env)

	// No extra audit logs seeded - should still return points with zero counts
	platformCtx := database.SetPlatformReadContext(context.Background(), true)
	activity, err := statsUC.GetPlatformDashboardActivity(platformCtx, 3)

	require.NoError(t, err)
	assert.Len(t, activity.Points, 3)
	for _, point := range activity.Points {
		assert.NotEmpty(t, point.Date)
		assert.GreaterOrEqual(t, point.Audits, int64(0))
		assert.GreaterOrEqual(t, point.Logins, int64(0))
	}
}

func TestStatsIntegration_SystemInsights(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()

	statsUC := setupStatsIntegration(env)

	// Tenant-scoped insights must fail closed without organization context.
	_, err := statsUC.GetSystemInsights(context.Background())
	require.ErrorIs(t, err, exception.ErrForbidden)

	platformCtx := database.SetPlatformReadContext(context.Background(), true)
	insights, err := statsUC.GetPlatformSystemInsights(platformCtx)

	require.NoError(t, err)
	assert.NotNil(t, insights)
	assert.NotEmpty(t, insights.MostActiveRole)
}

func TestStatsIntegration_OrganizationScoping(t *testing.T) {
	env := setup.SetupIntegrationEnvironment(t)
	defer env.Cleanup()

	statsUC := setupStatsIntegration(env)

	// Missing org context fails closed for tenant-scoped summary.
	_, err := statsUC.GetDashboardSummary(context.Background())
	require.ErrorIs(t, err, exception.ErrForbidden)

	// Explicit platform read context returns global counts.
	platformCtx := database.SetPlatformReadContext(context.Background(), true)
	globalSummary, err := statsUC.GetPlatformDashboardSummary(platformCtx)
	require.NoError(t, err)

	// With org scope = strictly filtered counts (zero for non-existent org).
	ctx := database.SetOrganizationContext(context.Background(), "non-existent-org")
	scopedSummary, err := statsUC.GetDashboardSummary(ctx)
	require.NoError(t, err)

	assert.Equal(t, int64(0), scopedSummary.TotalUsers)
	assert.LessOrEqual(t, scopedSummary.TotalUsers, globalSummary.TotalUsers)
}
