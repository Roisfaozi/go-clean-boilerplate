package database

import (
	"context"
	"errors"
	"strings"
)

const (
	// PlatformReadKey marks a context as explicitly authorized for cross-tenant platform-wide reads.
	PlatformReadKey ContextKey = "allow_platform_read"
)

var (
	// ErrOrganizationContextRequired is returned when a tenant-scoped query runs without an organization ID.
	ErrOrganizationContextRequired = errors.New("organization context is required")

	// ErrPlatformReadUnauthorized is returned when a platform-wide query runs without explicit platform authorization.
	ErrPlatformReadUnauthorized = errors.New("explicit platform read authorization is required")
)

// SetPlatformReadContext explicitly grants or revokes platform-wide read authorization on ctx.
func SetPlatformReadContext(ctx context.Context, allow bool) context.Context {
	return context.WithValue(ctx, PlatformReadKey, allow)
}

// CanReadPlatformData reports whether ctx carries explicit authorization for platform-wide reads.
func CanReadPlatformData(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	allowed, ok := ctx.Value(PlatformReadKey).(bool)
	return ok && allowed
}

func normalizeOrgColumn(col string) string {
	col = strings.TrimSpace(col)
	if col == "" {
		return "organization_id"
	}
	return col
}

// SQLStrictOrganizationClause returns a fail-closed WHERE fragment for private tenant resources.
// It rejects empty organization context (returning "1 = 0" and ErrOrganizationContextRequired)
// and never implicitly includes rows with organization_id IS NULL.
func SQLStrictOrganizationClause(ctx context.Context, col string) (string, []any, error) {
	orgID := strings.TrimSpace(GetOrganizationID(ctx))
	if orgID == "" {
		return "1 = 0", nil, ErrOrganizationContextRequired
	}
	col = normalizeOrgColumn(col)
	return col + " = ?", []any{orgID}, nil
}

// SQLSharedOrganizationClause returns a fail-closed WHERE fragment for tenant resources
// that explicitly share global default rows (organization_id IS NULL), such as system roles.
// It still fails closed when organization context is missing.
func SQLSharedOrganizationClause(ctx context.Context, col string) (string, []any, error) {
	orgID := strings.TrimSpace(GetOrganizationID(ctx))
	if orgID == "" {
		return "1 = 0", nil, ErrOrganizationContextRequired
	}
	col = normalizeOrgColumn(col)
	return "(" + col + " = ? OR " + col + " IS NULL)", []any{orgID}, nil
}

// SQLPlatformOrganizationClause returns an optional WHERE fragment for platform/global reads.
// Callers must carry explicit platform read authorization via SetPlatformReadContext(ctx, true);
// otherwise it fails closed with "1 = 0" and ErrPlatformReadUnauthorized.
func SQLPlatformOrganizationClause(ctx context.Context, col string) (string, []any, error) {
	if !CanReadPlatformData(ctx) {
		return "1 = 0", nil, ErrPlatformReadUnauthorized
	}
	orgID := strings.TrimSpace(GetOrganizationID(ctx))
	if orgID == "" {
		return "", nil, nil
	}
	col = normalizeOrgColumn(col)
	return col + " = ?", []any{orgID}, nil
}

// SQLOrganizationClause returns the legacy WHERE SQL fragment and args for organization isolation.
// Deprecated: Prefer SQLStrictOrganizationClause for private tenant data,
// SQLSharedOrganizationClause for tenant+shared defaults, or SQLPlatformOrganizationClause
// for explicitly authorized platform-wide reads.
func SQLOrganizationClause(ctx context.Context, col string) (string, []any) {
	orgID := GetOrganizationID(ctx)
	if orgID == "" {
		return "", nil
	}
	col = normalizeOrgColumn(col)
	return "(" + col + " = ? OR " + col + " IS NULL)", []any{orgID}
}

// SQLOrganizationVisibilityClause returns the SQL fragment ensuring parent organization is active.
func SQLOrganizationVisibilityClause(ctx context.Context, orgCol string) (string, []any) {
	if orgCol == "" || CanAccessDeletedOrganizations(ctx) {
		return "", nil
	}
	sql := "(" + orgCol + " IS NULL OR NOT EXISTS (SELECT 1 FROM organizations WHERE organizations.id = " + orgCol + " AND organizations.deleted_at IS NOT NULL AND organizations.deleted_at <> 0))"
	return sql, nil
}
