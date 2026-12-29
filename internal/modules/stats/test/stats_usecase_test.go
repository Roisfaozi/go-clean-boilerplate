package test

import (
	"context"
	"testing"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/stats/model"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/stats/usecase"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	_ "github.com/glebarez/go-sqlite"
	"github.com/jmoiron/sqlx"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupStatsTest(t *testing.T) (*sqlx.DB, usecase.StatsUseCase) {
	db, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(`
		CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT, organization_id TEXT, deleted_at INTEGER DEFAULT 0);
		CREATE TABLE roles (id TEXT PRIMARY KEY, name TEXT, organization_id TEXT, deleted_at INTEGER DEFAULT 0);
		CREATE TABLE audit_logs (id TEXT PRIMARY KEY, action TEXT, organization_id TEXT, created_at INTEGER DEFAULT 0, deleted_at INTEGER DEFAULT 0);
		CREATE TABLE organization_members (id TEXT PRIMARY KEY, organization_id TEXT, user_id TEXT, role_id TEXT);
	`)
	require.NoError(t, err)

	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	uc := usecase.NewStatsUseCase(db, log)
	return db, uc
}

func TestStatsUseCase_TenantMethodsDenyByDefaultWithoutOrgContext(t *testing.T) {
	_, uc := setupStatsTest(t)

	summary, err := uc.GetDashboardSummary(context.Background())
	assert.ErrorIs(t, err, exception.ErrForbidden)
	assert.ErrorIs(t, err, database.ErrOrganizationContextRequired)
	assert.Nil(t, summary)

	activity, err := uc.GetDashboardActivity(context.Background(), 7)
	assert.ErrorIs(t, err, exception.ErrForbidden)
	assert.ErrorIs(t, err, database.ErrOrganizationContextRequired)
	assert.Nil(t, activity)

	insights, err := uc.GetSystemInsights(context.Background())
	assert.ErrorIs(t, err, exception.ErrForbidden)
	assert.ErrorIs(t, err, database.ErrOrganizationContextRequired)
	assert.Nil(t, insights)
}

func TestStatsUseCase_PlatformMethodsDenyByDefaultWithoutPlatformAuth(t *testing.T) {
	_, uc := setupStatsTest(t)

	summary, err := uc.GetPlatformDashboardSummary(context.Background())
	assert.ErrorIs(t, err, exception.ErrForbidden)
	assert.ErrorIs(t, err, database.ErrPlatformReadUnauthorized)
	assert.Nil(t, summary)

	activity, err := uc.GetPlatformDashboardActivity(context.Background(), 7)
	assert.ErrorIs(t, err, exception.ErrForbidden)
	assert.ErrorIs(t, err, database.ErrPlatformReadUnauthorized)
	assert.Nil(t, activity)

	insights, err := uc.GetPlatformSystemInsights(context.Background())
	assert.ErrorIs(t, err, exception.ErrForbidden)
	assert.ErrorIs(t, err, database.ErrPlatformReadUnauthorized)
	assert.Nil(t, insights)
}

func TestStatsUseCase_GetPlatformDashboardSummary_Success(t *testing.T) {
	db, uc := setupStatsTest(t)

	db.MustExec(`INSERT INTO users (id, name, deleted_at) VALUES ('u1', 'Alice', 0)`)
	db.MustExec(`INSERT INTO users (id, name, deleted_at) VALUES ('u2', 'Bob', 0)`)
	db.MustExec(`INSERT INTO roles (id, name, deleted_at) VALUES ('r1', 'admin', 0)`)
	db.MustExec(`INSERT INTO audit_logs (id, action, created_at, deleted_at) VALUES ('a1', 'LOGIN', 1000, 0)`)
	db.MustExec(`INSERT INTO audit_logs (id, action, created_at, deleted_at) VALUES ('a2', 'LOGOUT', 2000, 0)`)
	db.MustExec(`INSERT INTO audit_logs (id, action, created_at, deleted_at) VALUES ('a3', 'LOGIN', 3000, 0)`)
	db.MustExec(`INSERT INTO organization_members (id) VALUES ('m1')`)
	db.MustExec(`INSERT INTO organization_members (id) VALUES ('m2')`)

	platformCtx := database.SetPlatformReadContext(context.Background(), true)
	summary, err := uc.GetPlatformDashboardSummary(platformCtx)

	assert.NoError(t, err)
	assert.NotNil(t, summary)
	assert.Equal(t, int64(2), summary.TotalUsers)
	assert.Equal(t, int64(1), summary.TotalRoles)
	assert.Equal(t, int64(3), summary.TotalAuditLogs)
	assert.Equal(t, int64(2), summary.TotalOrgMembers)
}

func TestStatsUseCase_GetDashboardSummary_EmptyDB(t *testing.T) {
	_, uc := setupStatsTest(t)

	ctx := database.SetOrganizationContext(context.Background(), "org-1")
	summary, err := uc.GetDashboardSummary(ctx)

	assert.NoError(t, err)
	assert.NotNil(t, summary)
	assert.Equal(t, int64(0), summary.TotalUsers)
	assert.Equal(t, int64(0), summary.TotalRoles)
	assert.Equal(t, int64(0), summary.TotalAuditLogs)
	assert.Equal(t, int64(0), summary.TotalOrgMembers)
}

func TestStatsUseCase_GetDashboardSummary_StrictOrgScopeExcludesNullAndOtherOrgs(t *testing.T) {
	db, uc := setupStatsTest(t)

	db.MustExec(`INSERT INTO roles (id, name, organization_id, deleted_at) VALUES ('r-global', 'superadmin', NULL, 0)`)
	db.MustExec(`INSERT INTO roles (id, name, organization_id, deleted_at) VALUES ('r-org1', 'org1-role', 'org-1', 0)`)
	db.MustExec(`INSERT INTO roles (id, name, organization_id, deleted_at) VALUES ('r-org2', 'org2-role', 'org-2', 0)`)
	db.MustExec(`INSERT INTO audit_logs (id, action, organization_id, created_at, deleted_at) VALUES ('a-null', 'LOGIN', NULL, 1000, 0)`)
	db.MustExec(`INSERT INTO audit_logs (id, action, organization_id, created_at, deleted_at) VALUES ('a-org1', 'LOGIN', 'org-1', 1000, 0)`)
	db.MustExec(`INSERT INTO audit_logs (id, action, organization_id, created_at, deleted_at) VALUES ('a-org2', 'LOGIN', 'org-2', 1000, 0)`)
	db.MustExec(`INSERT INTO organization_members (id, organization_id, user_id, role_id) VALUES ('m1', 'org-1', 'u1', 'r-org1')`)
	db.MustExec(`INSERT INTO organization_members (id, organization_id, user_id, role_id) VALUES ('m2', 'org-2', 'u2', 'r-org2')`)

	ctx := database.SetOrganizationContext(context.Background(), "org-1")
	summary, err := uc.GetDashboardSummary(ctx)

	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.TotalUsers)
	assert.Equal(t, int64(1), summary.TotalRoles)
	assert.Equal(t, int64(1), summary.TotalAuditLogs)
	assert.Equal(t, int64(1), summary.TotalOrgMembers)
}

func TestStatsUseCase_GetDashboardActivity_DefaultDays(t *testing.T) {
	_, uc := setupStatsTest(t)
	ctx := database.SetOrganizationContext(context.Background(), "org-1")

	activity, err := uc.GetDashboardActivity(ctx, 0)

	assert.NoError(t, err)
	assert.NotNil(t, activity)
	assert.Len(t, activity.Points, 7)
}

func TestStatsUseCase_GetDashboardActivity_NegativeDays(t *testing.T) {
	_, uc := setupStatsTest(t)
	ctx := database.SetOrganizationContext(context.Background(), "org-1")

	activity, err := uc.GetDashboardActivity(ctx, -5)

	assert.NoError(t, err)
	assert.NotNil(t, activity)
	assert.Len(t, activity.Points, 7)
}

func TestStatsUseCase_GetDashboardActivity_CustomDays(t *testing.T) {
	_, uc := setupStatsTest(t)
	ctx := database.SetOrganizationContext(context.Background(), "org-1")

	activity, err := uc.GetDashboardActivity(ctx, 14)

	assert.NoError(t, err)
	assert.NotNil(t, activity)
	assert.Len(t, activity.Points, 14)
}

func TestStatsUseCase_GetDashboardActivity_SingleDay(t *testing.T) {
	_, uc := setupStatsTest(t)
	ctx := database.SetOrganizationContext(context.Background(), "org-1")

	activity, err := uc.GetDashboardActivity(ctx, 1)

	assert.NoError(t, err)
	assert.NotNil(t, activity)
	assert.Len(t, activity.Points, 1)
	assert.NotEmpty(t, activity.Points[0].Date)
}

func TestStatsUseCase_GetDashboardActivity_PointsHaveDates(t *testing.T) {
	_, uc := setupStatsTest(t)
	ctx := database.SetOrganizationContext(context.Background(), "org-1")

	activity, err := uc.GetDashboardActivity(ctx, 3)

	assert.NoError(t, err)
	require.Len(t, activity.Points, 3)

	for _, point := range activity.Points {
		assert.NotEmpty(t, point.Date)
		assert.GreaterOrEqual(t, point.Audits, int64(0))
		assert.GreaterOrEqual(t, point.Logins, int64(0))
	}
}

func TestStatsUseCase_GetDashboardActivity_PointsAreChronological(t *testing.T) {
	_, uc := setupStatsTest(t)
	ctx := database.SetOrganizationContext(context.Background(), "org-1")

	activity, err := uc.GetDashboardActivity(ctx, 5)

	assert.NoError(t, err)
	require.Len(t, activity.Points, 5)

	for i := 1; i < len(activity.Points); i++ {
		assert.Less(t, activity.Points[i-1].Date, activity.Points[i].Date,
			"Points should be in chronological order")
	}
}

func TestStatsUseCase_GetSystemInsights_Success(t *testing.T) {
	_, uc := setupStatsTest(t)
	ctx := database.SetOrganizationContext(context.Background(), "org-1")

	insights, err := uc.GetSystemInsights(ctx)

	assert.NoError(t, err)
	assert.NotNil(t, insights)
	assert.IsType(t, &model.SystemInsights{}, insights)
	assert.NotEmpty(t, insights.MostActiveRole)
}
