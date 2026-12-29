package usecase

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/stats/model"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/tx"
	"github.com/jmoiron/sqlx"
	"github.com/sirupsen/logrus"
)

type StatsUseCase interface {
	GetDashboardSummary(ctx context.Context) (*model.DashboardSummary, error)
	GetDashboardActivity(ctx context.Context, days int) (*model.DashboardActivity, error)
	GetSystemInsights(ctx context.Context) (*model.SystemInsights, error)
	GetPlatformDashboardSummary(ctx context.Context) (*model.DashboardSummary, error)
	GetPlatformDashboardActivity(ctx context.Context, days int) (*model.DashboardActivity, error)
	GetPlatformSystemInsights(ctx context.Context) (*model.SystemInsights, error)
}

type statsUseCase struct {
	db  *sqlx.DB
	log *logrus.Logger
}

func NewStatsUseCase(db *sqlx.DB, log *logrus.Logger) StatsUseCase {
	return &statsUseCase{
		db:  db,
		log: log,
	}
}

func (u *statsUseCase) getDB(ctx context.Context) tx.DBTX {
	if dbtx, ok := tx.DBTXFromContext(ctx); ok {
		return dbtx
	}
	return u.db
}

const (
	defaultActivityDays = 7
	maxActivityDays     = 90
	millisPerDay        = int64(24 * time.Hour / time.Millisecond)
)

type activityBucketRow struct {
	DayBucket int64 `db:"day_bucket"`
	Audits    int64 `db:"audits"`
	Logins    int64 `db:"logins"`
}

func (u *statsUseCase) countWithStrictOrg(ctx context.Context, table string, col string) (int64, error) {
	whereClauses := []string{fmt.Sprintf("%s.deleted_at = 0", table)}
	var args []any

	orgClause, orgArgs, err := database.SQLStrictOrganizationClause(ctx, fmt.Sprintf("%s.%s", table, col))
	if err != nil {
		return 0, fmt.Errorf("%w: %w", exception.ErrForbidden, err)
	}
	whereClauses = append(whereClauses, orgClause)
	args = append(args, orgArgs...)

	query := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s`, table, strings.Join(whereClauses, " AND "))
	var count int64
	if err := u.getDB(ctx).GetContext(ctx, &count, query, args...); err != nil {
		return 0, fmt.Errorf("count %s: %w", table, err)
	}
	return count, nil
}

func (u *statsUseCase) countWithPlatformScope(ctx context.Context, table string, col string) (int64, error) {
	whereClauses := []string{fmt.Sprintf("%s.deleted_at = 0", table)}
	var args []any

	orgClause, orgArgs, err := database.SQLPlatformOrganizationClause(ctx, fmt.Sprintf("%s.%s", table, col))
	if err != nil {
		return 0, fmt.Errorf("%w: %w", exception.ErrForbidden, err)
	}
	if orgClause != "" {
		whereClauses = append(whereClauses, orgClause)
		args = append(args, orgArgs...)
	}

	query := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s`, table, strings.Join(whereClauses, " AND "))
	var count int64
	if err := u.getDB(ctx).GetContext(ctx, &count, query, args...); err != nil {
		return 0, fmt.Errorf("count platform %s: %w", table, err)
	}
	return count, nil
}

func (u *statsUseCase) GetDashboardSummary(ctx context.Context) (*model.DashboardSummary, error) {
	orgClause, orgArgs, err := database.SQLStrictOrganizationClause(ctx, "organization_id")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", exception.ErrForbidden, err)
	}

	var summary model.DashboardSummary

	var totalUsers int64
	queryUsers := fmt.Sprintf(`SELECT COUNT(DISTINCT user_id) FROM organization_members WHERE %s`, orgClause)
	if err := u.getDB(ctx).GetContext(ctx, &totalUsers, queryUsers, orgArgs...); err != nil {
		return nil, fmt.Errorf("count organization users: %w", err)
	}
	summary.TotalUsers = totalUsers

	summary.TotalRoles, err = u.countWithStrictOrg(ctx, "roles", "organization_id")
	if err != nil {
		return nil, err
	}
	summary.TotalAuditLogs, err = u.countWithStrictOrg(ctx, "audit_logs", "organization_id")
	if err != nil {
		return nil, err
	}

	queryMem := fmt.Sprintf(`SELECT COUNT(*) FROM organization_members WHERE %s`, orgClause)
	var totalOrgMembers int64
	if err := u.getDB(ctx).GetContext(ctx, &totalOrgMembers, queryMem, orgArgs...); err != nil {
		return nil, fmt.Errorf("count organization members: %w", err)
	}
	summary.TotalOrgMembers = totalOrgMembers

	return &summary, nil
}

func (u *statsUseCase) GetPlatformDashboardSummary(ctx context.Context) (*model.DashboardSummary, error) {
	orgClause, orgArgs, err := database.SQLPlatformOrganizationClause(ctx, "organization_id")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", exception.ErrForbidden, err)
	}

	var summary model.DashboardSummary

	if orgClause != "" {
		var totalUsers int64
		query := fmt.Sprintf(`SELECT COUNT(DISTINCT user_id) FROM organization_members WHERE %s`, orgClause)
		if err := u.getDB(ctx).GetContext(ctx, &totalUsers, query, orgArgs...); err != nil {
			return nil, fmt.Errorf("count platform organization users: %w", err)
		}
		summary.TotalUsers = totalUsers
	} else {
		summary.TotalUsers, err = u.countWithPlatformScope(ctx, "users", "organization_id")
		if err != nil {
			return nil, err
		}
	}

	summary.TotalRoles, err = u.countWithPlatformScope(ctx, "roles", "organization_id")
	if err != nil {
		return nil, err
	}
	summary.TotalAuditLogs, err = u.countWithPlatformScope(ctx, "audit_logs", "organization_id")
	if err != nil {
		return nil, err
	}

	whereClauses := []string{"1=1"}
	var memArgs []any
	if orgClause != "" {
		whereClauses = append(whereClauses, orgClause)
		memArgs = append(memArgs, orgArgs...)
	}
	queryMem := fmt.Sprintf(`SELECT COUNT(*) FROM organization_members WHERE %s`, strings.Join(whereClauses, " AND "))
	var totalOrgMembers int64
	if err := u.getDB(ctx).GetContext(ctx, &totalOrgMembers, queryMem, memArgs...); err != nil {
		return nil, fmt.Errorf("count platform organization members: %w", err)
	}
	summary.TotalOrgMembers = totalOrgMembers

	return &summary, nil
}

func (u *statsUseCase) GetDashboardActivity(ctx context.Context, days int) (*model.DashboardActivity, error) {
	orgClause, orgArgs, err := database.SQLStrictOrganizationClause(ctx, "organization_id")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", exception.ErrForbidden, err)
	}
	return u.queryDashboardActivity(ctx, days, orgClause, orgArgs)
}

func (u *statsUseCase) GetPlatformDashboardActivity(ctx context.Context, days int) (*model.DashboardActivity, error) {
	orgClause, orgArgs, err := database.SQLPlatformOrganizationClause(ctx, "organization_id")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", exception.ErrForbidden, err)
	}
	return u.queryDashboardActivity(ctx, days, orgClause, orgArgs)
}

func (u *statsUseCase) queryDashboardActivity(ctx context.Context, days int, orgClause string, orgArgs []any) (*model.DashboardActivity, error) {
	if days <= 0 {
		days = defaultActivityDays
	}
	if days > maxActivityDays {
		days = maxActivityDays
	}

	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.UTC
	}

	now := time.Now().In(loc)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	windowStart := todayStart.AddDate(0, 0, -(days - 1))
	windowEnd := todayStart.AddDate(0, 0, 1)

	points := make([]model.ActivityPoint, days)
	for i := 0; i < days; i++ {
		date := windowStart.AddDate(0, 0, i)
		points[i] = model.ActivityPoint{
			Date: date.Format("2006-01-02"),
		}
	}

	startMs := windowStart.UnixMilli()
	endMs := windowEnd.UnixMilli()

	// Half-open [windowStart, windowEnd) keeps 23:59:59.999 in day N and
	// 00:00:00.000 of the next day in day N+1.
	whereClauses := []string{"deleted_at = 0", "created_at >= ?", "created_at < ?"}
	args := []any{startMs, "LOGIN", startMs, endMs}

	if orgClause != "" {
		whereClauses = append(whereClauses, orgClause)
		args = append(args, orgArgs...)
	}

	query := fmt.Sprintf(`
		SELECT
			FLOOR((created_at - ?) / %d) AS day_bucket,
			COUNT(*) AS audits,
			COALESCE(SUM(CASE WHEN action = ? THEN 1 ELSE 0 END), 0) AS logins
		FROM audit_logs
		WHERE %s
		GROUP BY day_bucket
	`, millisPerDay, strings.Join(whereClauses, " AND "))

	var rows []activityBucketRow
	if err := u.getDB(ctx).SelectContext(ctx, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("query dashboard activity: %w", err)
	}

	for _, row := range rows {
		if row.DayBucket < 0 || row.DayBucket >= int64(days) {
			continue
		}
		points[row.DayBucket].Audits = row.Audits
		points[row.DayBucket].Logins = row.Logins
	}

	return &model.DashboardActivity{Points: points}, nil
}

func (u *statsUseCase) GetSystemInsights(ctx context.Context) (*model.SystemInsights, error) {
	orgClause, orgArgs, err := database.SQLStrictOrganizationClause(ctx, "om.organization_id")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", exception.ErrForbidden, err)
	}
	return u.querySystemInsights(ctx, orgClause, orgArgs)
}

func (u *statsUseCase) GetPlatformSystemInsights(ctx context.Context) (*model.SystemInsights, error) {
	orgClause, orgArgs, err := database.SQLPlatformOrganizationClause(ctx, "om.organization_id")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", exception.ErrForbidden, err)
	}
	return u.querySystemInsights(ctx, orgClause, orgArgs)
}

func (u *statsUseCase) querySystemInsights(ctx context.Context, orgClause string, orgArgs []any) (*model.SystemInsights, error) {
	whereClauses := []string{"1=1"}
	var args []any

	if orgClause != "" {
		whereClauses = append(whereClauses, orgClause)
		args = append(args, orgArgs...)
	}

	query := fmt.Sprintf(`
		SELECT r.name
		FROM organization_members om
		INNER JOIN roles r ON r.id = om.role_id
		WHERE %s
		GROUP BY r.name
		ORDER BY COUNT(*) DESC
		LIMIT 1
	`, strings.Join(whereClauses, " AND "))

	var roleName string
	mostActive := "none"
	err := u.getDB(ctx).GetContext(ctx, &roleName, query, args...)
	if err == nil && roleName != "" {
		mostActive = roleName
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if u.log != nil {
			u.log.WithError(err).Warn("Failed to fetch most active role insight")
		}
		return nil, fmt.Errorf("query system insights: %w", err)
	}

	return &model.SystemInsights{
		MostActiveRole: mostActive,
	}, nil
}
