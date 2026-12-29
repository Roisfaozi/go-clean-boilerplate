package test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/middleware"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/mocking"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/access"
	accessHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/access/delivery/http"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/api_key"
	apiKeyHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/api_key/delivery/http"
	apiKeyMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/api_key/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit"
	auditHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/delivery/http"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth"
	authHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/delivery/http"
	authMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/auth/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/organization"
	orgHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/organization/delivery/http"
	orgMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/organization/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/permission"
	permHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/permission/delivery/http"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/project"
	projectHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/project/delivery/http"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/role"
	roleHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/role/delivery/http"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/stats"
	statsModel "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/stats/model"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user"
	userHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/delivery/http"
	userEntity "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/entity"
	userMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/webhook"
	webhookHttp "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/webhook/delivery/http"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/router"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/database"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/jwt"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/sse"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/ws"
	"github.com/casbin/casbin/v3"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestStatsTenantIsolationMatrix verifies tenant vs platform isolation across:
//   - 2 organizations (org-alpha, org-beta) + global NULL rows
//   - 1 dual-member user (member of both org-alpha and org-beta, non-platform-admin)
//   - 1 non-member user (member of neither org, non-platform-admin)
//   - 1 platform admin (role:superadmin in global domain)
//   - empty / unauthenticated context
func TestStatsTenantIsolationMatrix(t *testing.T) {
	db, _ := setupStatsTest(t)

	// Seed 2 organizations + global/NULL rows so any cross-tenant or NULL leak is immediately observable.
	db.MustExec(`
		INSERT INTO users (id, name, organization_id, deleted_at) VALUES
			('u-dual', 'Dual Member', NULL, 0),
			('u-nonmember', 'Non Member', NULL, 0),
			('u-admin', 'Platform Admin', NULL, 0),
			('u-alpha-only', 'Alpha Only', 'org-alpha', 0),
			('u-beta-1', 'Beta One', 'org-beta', 0),
			('u-beta-2', 'Beta Two', 'org-beta', 0);

		INSERT INTO roles (id, name, organization_id, deleted_at) VALUES
			('r-global', 'role:superadmin', NULL, 0),
			('r-alpha-1', 'alpha-admin', 'org-alpha', 0),
			('r-beta-1', 'beta-member', 'org-beta', 0),
			('r-beta-2', 'beta-editor', 'org-beta', 0);

		INSERT INTO organization_members (id, organization_id, user_id, role_id) VALUES
			('om-1', 'org-alpha', 'u-dual', 'r-alpha-1'),
			('om-2', 'org-alpha', 'u-alpha-only', 'r-alpha-1'),
			('om-3', 'org-beta', 'u-dual', 'r-beta-1'),
			('om-4', 'org-beta', 'u-beta-1', 'r-beta-1'),
			('om-5', 'org-beta', 'u-beta-2', 'r-beta-2');

		INSERT INTO audit_logs (id, action, organization_id, created_at, deleted_at) VALUES
			('al-global', 'SYSTEM_BOOT', NULL, 1000, 0),
			('al-a1', 'LOGIN', 'org-alpha', 1000, 0),
			('al-b1', 'LOGIN', 'org-beta', 1000, 0),
			('al-b2', 'CREATE', 'org-beta', 2000, 0),
			('al-b3', 'UPDATE', 'org-beta', 3000, 0);
	`)

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	modelPath := filepath.Join("..", "..", "..", "config", "casbin_model.conf")
	enforcer, err := casbin.NewSyncedEnforcer(modelPath)
	require.NoError(t, err)

	// Dual member has tenant stats permissions in org-alpha and org-beta, plus wildcard in org-alpha
	// to prove an org-scoped admin role cannot escalate onto /api/v1/stats/platform/*.
	_, err = enforcer.AddGroupingPolicy("u-dual", "role:org-alpha-admin", "org-alpha")
	require.NoError(t, err)
	_, err = enforcer.AddPolicy("role:org-alpha-admin", "org-alpha", "*", "*")
	require.NoError(t, err)

	_, err = enforcer.AddGroupingPolicy("u-dual", "role:org-beta-viewer", "org-beta")
	require.NoError(t, err)
	_, err = enforcer.AddPolicy("role:org-beta-viewer", "org-beta", "/api/v1/stats/summary", "GET")
	require.NoError(t, err)
	_, err = enforcer.AddPolicy("role:org-beta-viewer", "org-beta", "/api/v1/stats/insights", "GET")
	require.NoError(t, err)

	// Platform admin has explicit global permission.
	_, err = enforcer.AddGroupingPolicy("u-admin", "role:superadmin", "global")
	require.NoError(t, err)
	_, err = enforcer.AddPolicy("role:superadmin", "global", "*", "*")
	require.NoError(t, err)

	authUC := authMocks.NewMockAuthUseCase(t)
	authUC.On("ValidateAccessToken", mock.Anything, "tok-dual").Return(&jwt.Claims{
		UserID: "u-dual", SessionID: "s-dual", Role: "role:user", Username: "dual",
	}, nil).Maybe()
	authUC.On("ValidateAccessToken", mock.Anything, "tok-nonmember").Return(&jwt.Claims{
		UserID: "u-nonmember", SessionID: "s-non", Role: "role:user", Username: "nonmember",
	}, nil).Maybe()
	authUC.On("ValidateAccessToken", mock.Anything, "tok-admin").Return(&jwt.Claims{
		UserID: "u-admin", SessionID: "s-admin", Role: "role:superadmin", Username: "admin",
	}, nil).Maybe()

	userRepo := new(userMocks.MockUserRepository)
	for _, uid := range []string{"u-dual", "u-nonmember", "u-admin"} {
		userRepo.On("FindByID", mock.Anything, uid).Return(&userEntity.User{
			ID: uid, Status: userEntity.UserStatusActive,
		}, nil).Maybe()
	}

	orgRepo := orgMocks.NewMockOrganizationRepository(t)
	orgReader := orgMocks.NewMockIOrganizationReader(t)
	// Membership matrix:
	// u-dual: member of org-alpha AND org-beta
	orgReader.On("ValidateMembership", mock.Anything, "org-alpha", "u-dual").Return(true, nil).Maybe()
	orgReader.On("ValidateMembership", mock.Anything, "org-beta", "u-dual").Return(true, nil).Maybe()
	// u-nonmember: member of NEITHER
	orgReader.On("ValidateMembership", mock.Anything, "org-alpha", "u-nonmember").Return(false, nil).Maybe()
	orgReader.On("ValidateMembership", mock.Anything, "org-beta", "u-nonmember").Return(false, nil).Maybe()
	// u-admin (platform admin): not a tenant member of org-alpha/org-beta
	orgReader.On("ValidateMembership", mock.Anything, "org-alpha", "u-admin").Return(false, nil).Maybe()
	orgReader.On("ValidateMembership", mock.Anything, "org-beta", "u-admin").Return(false, nil).Maybe()

	apiKeyUC := new(apiKeyMocks.MockApiKeyUseCase)
	statsMod := stats.NewStatsModule(db, logger)

	sseMgr := sse.NewManager()
	defer sseMgr.Stop()

	handler := router.SetupStdRouter(
		router.StdRouterConfig{},
		&auth.AuthModule{AuthController: &authHttp.AuthController{}},
		&user.UserModule{UserController: &userHttp.UserController{}, UserRepo: userRepo},
		&permission.PermissionModule{PermissionController: &permHttp.PermissionController{}},
		&access.AccessModule{AccessController: &accessHttp.AccessController{}},
		&role.RoleModule{RoleController: &roleHttp.RoleController{}},
		&organization.OrganizationModule{OrganizationController: &orgHttp.OrganizationController{}},
		&audit.AuditModule{AuditController: &auditHttp.AuditController{}},
		statsMod,
		&project.ProjectModule{ProjectController: &projectHttp.ProjectController{}},
		&api_key.ApiKeyModule{Controller: &apiKeyHttp.ApiKeyController{}},
		&webhook.WebhookModule{Controller: &webhookHttp.WebhookController{}},
		middleware.NewAuthMiddleware(authUC, logger, mocking.NewMockTicketManager(t)),
		middleware.NewAPIKeyMiddleware(apiKeyUC, userRepo, logger),
		enforcer,
		middleware.NewTenantMiddleware(orgRepo, orgReader, logger),
		&ws.WebSocketController{},
		sseMgr,
		db,
		nil,
		nil,
		logger,
	)

	doGet := func(path, token, orgID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if orgID != "" {
			req.Header.Set(middleware.OrgIDHeader, orgID)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	decodeSummary := func(t *testing.T, body []byte) statsModel.DashboardSummary {
		t.Helper()
		var env struct {
			Data statsModel.DashboardSummary `json:"data"`
		}
		require.NoError(t, json.Unmarshal(body, &env))
		return env.Data
	}

	t.Run("dual-member reads org-alpha stats isolated from org-beta and NULL rows", func(t *testing.T) {
		w := doGet("/api/v1/stats/summary", "tok-dual", "org-alpha")
		require.Equal(t, http.StatusOK, w.Code)
		s := decodeSummary(t, w.Body.Bytes())
		assert.Equal(t, int64(2), s.TotalUsers)
		assert.Equal(t, int64(1), s.TotalRoles)
		assert.Equal(t, int64(1), s.TotalAuditLogs)
		assert.Equal(t, int64(2), s.TotalOrgMembers)
	})

	t.Run("dual-member reads org-beta stats isolated from org-alpha and NULL rows", func(t *testing.T) {
		w := doGet("/api/v1/stats/summary", "tok-dual", "org-beta")
		require.Equal(t, http.StatusOK, w.Code)
		s := decodeSummary(t, w.Body.Bytes())
		assert.Equal(t, int64(3), s.TotalUsers)
		assert.Equal(t, int64(2), s.TotalRoles)
		assert.Equal(t, int64(3), s.TotalAuditLogs)
		assert.Equal(t, int64(3), s.TotalOrgMembers)

		wInsights := doGet("/api/v1/stats/insights", "tok-dual", "org-beta")
		require.Equal(t, http.StatusOK, wInsights.Code)
		assert.Contains(t, wInsights.Body.String(), `"beta-member"`)
	})

	t.Run("dual-member denied org stats without X-Organization-ID (400)", func(t *testing.T) {
		w := doGet("/api/v1/stats/summary", "tok-dual", "")
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("dual-member denied platform stats both without org header and with org-admin header (403)", func(t *testing.T) {
		wNoOrg := doGet("/api/v1/stats/platform/summary", "tok-dual", "")
		assert.Equal(t, http.StatusForbidden, wNoOrg.Code)

		// Even though u-dual has wildcard policy inside org-alpha, platform stats must reject org-scoped header!
		wWithOrg := doGet("/api/v1/stats/platform/summary", "tok-dual", "org-alpha")
		assert.Equal(t, http.StatusForbidden, wWithOrg.Code)
	})

	t.Run("non-member denied org-alpha, org-beta, missing-org, and platform stats", func(t *testing.T) {
		assert.Equal(t, http.StatusForbidden, doGet("/api/v1/stats/summary", "tok-nonmember", "org-alpha").Code)
		assert.Equal(t, http.StatusForbidden, doGet("/api/v1/stats/summary", "tok-nonmember", "org-beta").Code)
		assert.Equal(t, http.StatusBadRequest, doGet("/api/v1/stats/summary", "tok-nonmember", "").Code)
		assert.Equal(t, http.StatusForbidden, doGet("/api/v1/stats/platform/summary", "tok-nonmember", "").Code)
	})

	t.Run("platform admin accesses platform stats across all orgs and global rows", func(t *testing.T) {
		w := doGet("/api/v1/stats/platform/summary", "tok-admin", "")
		require.Equal(t, http.StatusOK, w.Code)
		s := decodeSummary(t, w.Body.Bytes())
		assert.Equal(t, int64(6), s.TotalUsers)
		assert.Equal(t, int64(4), s.TotalRoles)
		assert.Equal(t, int64(5), s.TotalAuditLogs)
		assert.Equal(t, int64(5), s.TotalOrgMembers)

		wActivity := doGet("/api/v1/stats/platform/activity?days=3", "tok-admin", "")
		assert.Equal(t, http.StatusOK, wActivity.Code)

		wInsights := doGet("/api/v1/stats/platform/insights", "tok-admin", "")
		assert.Equal(t, http.StatusOK, wInsights.Code)
	})

	t.Run("platform admin without tenant membership cannot query tenant stats endpoints", func(t *testing.T) {
		assert.Equal(t, http.StatusBadRequest, doGet("/api/v1/stats/summary", "tok-admin", "").Code)
		assert.Equal(t, http.StatusForbidden, doGet("/api/v1/stats/summary", "tok-admin", "org-alpha").Code)
	})

	t.Run("empty context rejected at both HTTP (401) and UseCase (fail-closed) layers", func(t *testing.T) {
		assert.Equal(t, http.StatusUnauthorized, doGet("/api/v1/stats/summary", "", "org-alpha").Code)
		assert.Equal(t, http.StatusUnauthorized, doGet("/api/v1/stats/platform/summary", "", "").Code)

		_, err := statsMod.UseCase.GetDashboardSummary(context.Background())
		assert.ErrorIs(t, err, database.ErrOrganizationContextRequired)

		_, err = statsMod.UseCase.GetPlatformDashboardSummary(context.Background())
		assert.ErrorIs(t, err, database.ErrPlatformReadUnauthorized)
	})
}
