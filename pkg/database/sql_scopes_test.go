package database_test

import (
	"context"
	"testing"

	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSQLStrictOrganizationClause(t *testing.T) {
	t.Run("fails closed when organization context is empty", func(t *testing.T) {
		clause, args, err := database.SQLStrictOrganizationClause(context.Background(), "projects.organization_id")
		assert.ErrorIs(t, err, database.ErrOrganizationContextRequired)
		assert.Equal(t, "1 = 0", clause)
		assert.Nil(t, args)
	})

	t.Run("fails closed when organization ID is whitespace", func(t *testing.T) {
		ctx := database.SetOrganizationContext(context.Background(), "   ")
		clause, args, err := database.SQLStrictOrganizationClause(ctx, "")
		assert.ErrorIs(t, err, database.ErrOrganizationContextRequired)
		assert.Equal(t, "1 = 0", clause)
		assert.Nil(t, args)
	})

	t.Run("fails closed even with platform read flag if org ID is missing", func(t *testing.T) {
		ctx := database.SetPlatformReadContext(context.Background(), true)
		clause, args, err := database.SQLStrictOrganizationClause(ctx, "projects.organization_id")
		assert.ErrorIs(t, err, database.ErrOrganizationContextRequired)
		assert.Equal(t, "1 = 0", clause)
		assert.Nil(t, args)
	})

	t.Run("filters strictly by organization without OR IS NULL", func(t *testing.T) {
		ctx := database.SetOrganizationContext(context.Background(), "org-123")
		clause, args, err := database.SQLStrictOrganizationClause(ctx, "projects.organization_id")
		require.NoError(t, err)
		assert.Equal(t, "projects.organization_id = ?", clause)
		assert.NotContains(t, clause, "IS NULL")
		assert.Equal(t, []any{"org-123"}, args)
	})

	t.Run("defaults column name to organization_id", func(t *testing.T) {
		ctx := database.SetOrganizationContext(context.Background(), "org-123")
		clause, args, err := database.SQLStrictOrganizationClause(ctx, "")
		require.NoError(t, err)
		assert.Equal(t, "organization_id = ?", clause)
		assert.Equal(t, []any{"org-123"}, args)
	})
}

func TestSQLSharedOrganizationClause(t *testing.T) {
	t.Run("fails closed when organization context is empty", func(t *testing.T) {
		clause, args, err := database.SQLSharedOrganizationClause(context.Background(), "roles.organization_id")
		assert.ErrorIs(t, err, database.ErrOrganizationContextRequired)
		assert.Equal(t, "1 = 0", clause)
		assert.Nil(t, args)
	})

	t.Run("includes tenant and shared NULL rows when org context is present", func(t *testing.T) {
		ctx := database.SetOrganizationContext(context.Background(), "org-123")
		clause, args, err := database.SQLSharedOrganizationClause(ctx, "roles.organization_id")
		require.NoError(t, err)
		assert.Equal(t, "(roles.organization_id = ? OR roles.organization_id IS NULL)", clause)
		assert.Equal(t, []any{"org-123"}, args)
	})
}

func TestSQLPlatformOrganizationClause(t *testing.T) {
	t.Run("fails closed without explicit platform read authorization", func(t *testing.T) {
		clause, args, err := database.SQLPlatformOrganizationClause(context.Background(), "audit_logs.organization_id")
		assert.ErrorIs(t, err, database.ErrPlatformReadUnauthorized)
		assert.Equal(t, "1 = 0", clause)
		assert.Nil(t, args)
	})

	t.Run("fails closed when platform read is explicitly false", func(t *testing.T) {
		ctx := database.SetPlatformReadContext(context.Background(), false)
		clause, args, err := database.SQLPlatformOrganizationClause(ctx, "audit_logs.organization_id")
		assert.ErrorIs(t, err, database.ErrPlatformReadUnauthorized)
		assert.Equal(t, "1 = 0", clause)
		assert.Nil(t, args)
	})

	t.Run("allows unfiltered global read when explicitly authorized", func(t *testing.T) {
		ctx := database.SetPlatformReadContext(context.Background(), true)
		assert.True(t, database.CanReadPlatformData(ctx))

		clause, args, err := database.SQLPlatformOrganizationClause(ctx, "audit_logs.organization_id")
		require.NoError(t, err)
		assert.Empty(t, clause)
		assert.Nil(t, args)
	})

	t.Run("narrows to specific org when platform read also sets org context", func(t *testing.T) {
		ctx := database.SetPlatformReadContext(context.Background(), true)
		ctx = database.SetOrganizationContext(ctx, "org-999")

		clause, args, err := database.SQLPlatformOrganizationClause(ctx, "audit_logs.organization_id")
		require.NoError(t, err)
		assert.Equal(t, "audit_logs.organization_id = ?", clause)
		assert.Equal(t, []any{"org-999"}, args)
	})
}

func TestSQLOrganizationClause(t *testing.T) {
	ctx := context.Background()

	// Empty context
	clause, args := database.SQLOrganizationClause(ctx, "organization_id")
	assert.Empty(t, clause)
	assert.Nil(t, args)

	// Context with org ID
	ctx = database.SetOrganizationContext(ctx, "org-123")
	clause, args = database.SQLOrganizationClause(ctx, "organization_id")
	assert.Equal(t, "(organization_id = ? OR organization_id IS NULL)", clause)
	assert.Equal(t, []any{"org-123"}, args)

	// Custom column
	clause, args = database.SQLOrganizationClause(ctx, "projects.organization_id")
	assert.Equal(t, "(projects.organization_id = ? OR projects.organization_id IS NULL)", clause)
	assert.Equal(t, []any{"org-123"}, args)
}

func TestSQLOrganizationVisibilityClause(t *testing.T) {
	ctx := context.Background()

	clause, args := database.SQLOrganizationVisibilityClause(ctx, "projects.organization_id")
	assert.Contains(t, clause, "NOT EXISTS (SELECT 1 FROM organizations")
	assert.Nil(t, args)

	// With allow deleted
	ctx = database.SetAllowDeletedOrganizations(ctx, true)
	clause, args = database.SQLOrganizationVisibilityClause(ctx, "projects.organization_id")
	assert.Empty(t, clause)
	assert.Nil(t, args)
}
