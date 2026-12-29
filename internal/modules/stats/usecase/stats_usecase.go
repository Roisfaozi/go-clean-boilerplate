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
	_ = u.getDB(ctx).GetContext(ctx, &count, query, args...)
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
	_ = u.getDB(ctx).GetContext(ctx, &count, query, args...)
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
	_ = u.getDB(ctx).GetContext(ctx, &totalUsers, queryUsers, orgArgs...)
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
	_ = u.getDB(ctx).GetContext(ctx, &totalOrgMembers, queryMem, orgArgs...)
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
		_ = u.getDB(ctx).GetContext(ctx, &totalUsers, query, orgArgs...)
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
	_ = u.getDB(ctx).GetContext(ctx, &totalOrgMembers, queryMem, memArgs...)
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
		days = 7
	}

	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.UTC
	}

	points := make([]model.ActivityPoint, days)
	now := time.Now().In(loc)

	for i := 0; i < days; i++ {
		date := now.AddDate(0, 0, -i)
		dateStr := date.Format("2006-01-02")

		startOfDay := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, loc).UnixMilli()
		endOfDay := time.Date(date.Year(), date.Month(), date.Day(), 23, 59, 59, 999, loc).UnixMilli()

		whereClauses := []string{"deleted_at = 0", "created_at >= ?", "created_at <= ?"}
		args := []any{startOfDay, endOfDay}

		if orgClause != "" {
			whereClauses = append(whereClauses, orgClause)
			args = append(args, orgArgs...)
		}

		whereSQL := strings.Join(whereClauses, " AND ")

		var auditCount int64
		qAudit := fmt.Sprintf(`SELECT COUNT(*) FROM audit_logs WHERE %s`, whereSQL)
		_ = u.getDB(ctx).GetContext(ctx, &auditCount, qAudit, args...)

		var loginCount int64
		loginArgs := append([]any{"LOGIN"}, args...)
		qLogin := fmt.Sprintf(`SELECT COUNT(*) FROM audit_logs WHERE action = ? AND %s`, whereSQL)
		_ = u.getDB(ctx).GetContext(ctx, &loginCount, qLogin, loginArgs...)

		points[days-1-i] = model.ActivityPoint{
			Date:   dateStr,
			Audits: auditCount,
			Logins: loginCount,
		}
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
		u.log.WithError(err).Warn("Failed to fetch most active role insight")
	}

	return &model.SystemInsights{
		MostActiveRole: mostActive,
	}, nil
}
