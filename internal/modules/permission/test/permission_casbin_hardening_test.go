package test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	accessMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/access/test/mocks"
	auditModel "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/model"
	auditRepo "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/repository"
	auditMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/test/mocks"
	auditUseCase "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/usecase"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/permission/usecase"
	roleEntity "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/role/entity"
	roleMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/role/test/mocks"
	userEntity "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/entity"
	userMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/user/test/mocks"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/authcontext"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/casbinadapter"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/tx"
	"github.com/casbin/casbin/v3"
	_ "github.com/glebarez/go-sqlite"
	"github.com/jmoiron/sqlx"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type spySyncedEnforcer struct {
	*casbin.SyncedEnforcer
	notifyCalls atomic.Int32
}

func (s *spySyncedEnforcer) NotifyPolicyUpdated() error {
	s.notifyCalls.Add(1)
	return nil
}

type failOnAddGroupingEnforcer struct {
	usecase.IEnforcer
	failRole string
}

func (e *failOnAddGroupingEnforcer) WithContext(ctx context.Context) usecase.IEnforcer {
	return &failOnAddGroupingEnforcer{
		IEnforcer: e.IEnforcer.WithContext(ctx),
		failRole:  e.failRole,
	}
}

func (e *failOnAddGroupingEnforcer) AddGroupingPolicy(params ...interface{}) (bool, error) {
	if len(params) >= 2 {
		if role, ok := params[1].(string); ok && role == e.failRole {
			return false, errors.New("simulated step-2 add grouping failure")
		}
	}
	return e.IEnforcer.AddGroupingPolicy(params...)
}

func (e *failOnAddGroupingEnforcer) NotifyPolicyUpdated() error {
	if n, ok := e.IEnforcer.(usecase.PolicyUpdateNotifier); ok {
		return n.NotifyPolicyUpdated()
	}
	return nil
}

func (e *failOnAddGroupingEnforcer) TransactionManager() tx.WithTransactionManager {
	if p, ok := e.IEnforcer.(usecase.TransactionManagerProvider); ok {
		return p.TransactionManager()
	}
	return nil
}

func setupCasbinSQLiteDB(t *testing.T) (*sqlx.DB, string, *spySyncedEnforcer, usecase.IEnforcer) {
	t.Helper()

	db, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(`
		CREATE TABLE casbin_rule (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ptype TEXT NOT NULL,
			v0 TEXT,
			v1 TEXT,
			v2 TEXT,
			v3 TEXT,
			v4 TEXT,
			v5 TEXT
		);
		CREATE TABLE audit_logs (
			id TEXT PRIMARY KEY,
			organization_id TEXT,
			user_id TEXT,
			action TEXT,
			entity TEXT,
			entity_id TEXT,
			old_values TEXT,
			new_values TEXT,
			ip_address TEXT,
			user_agent TEXT,
			created_at INTEGER,
			deleted_at INTEGER DEFAULT 0
		);
		CREATE TABLE audit_outbox (
			id TEXT PRIMARY KEY,
			organization_id TEXT,
			user_id TEXT,
			action TEXT,
			entity TEXT,
			entity_id TEXT,
			old_values TEXT,
			new_values TEXT,
			ip_address TEXT,
			user_agent TEXT,
			status TEXT,
			retry_count INTEGER DEFAULT 0,
			last_error TEXT,
			created_at INTEGER,
			updated_at INTEGER
		);
		INSERT INTO casbin_rule (ptype, v0, v1, v2) VALUES ('g', 'superadmin-1', 'role:superadmin', 'org-1');
		INSERT INTO casbin_rule (ptype, v0, v1, v2) VALUES ('g', 'target-user', 'role:viewer', 'org-1');
		INSERT INTO casbin_rule (ptype, v0, v1, v2, v3) VALUES ('p', 'role:viewer', 'org-1', '/api/v1/projects', 'GET');
		INSERT INTO casbin_rule (ptype, v0, v1, v2, v3) VALUES ('p', 'role:editor', 'org-1', '/api/v1/projects', 'POST');
	`)
	require.NoError(t, err)

	modelPath := filepath.Join("..", "..", "..", "config", "casbin_model.conf")
	adapter := casbinadapter.NewSQLXCasbinAdapter(db)
	synced, err := casbin.NewSyncedEnforcer(modelPath, adapter)
	require.NoError(t, err)
	require.NoError(t, synced.LoadPolicy())

	spy := &spySyncedEnforcer{SyncedEnforcer: synced}
	txEnf := usecase.NewTransactionalEnforcer(spy, modelPath)
	return db, modelPath, spy, txEnf
}

func TestAssignRoleToUser_AtomicTransaction_SuccessReloadAndPublish(t *testing.T) {
	db, _, spy, txEnf := setupCasbinSQLiteDB(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	tm := tx.NewSQLXTransactionManager(db, log)
	userRepo := new(userMocks.MockUserRepository)
	roleRepo := new(roleMocks.MockRoleRepository)
	accessRepo := new(accessMocks.MockAccessRepository)
	aRepo := auditRepo.NewAuditRepository(db, log)
	aUC := auditUseCase.NewAuditUseCase(aRepo, log, nil, nil)

	userRepo.On("FindByID", mock.Anything, "target-user").Return(&userEntity.User{ID: "target-user"}, nil)
	roleRepo.On("FindByName", mock.Anything, "role:editor").Return(&roleEntity.Role{Name: "role:editor"}, nil)

	uc := usecase.NewPermissionUseCase(txEnf, log, roleRepo, userRepo, accessRepo, aUC, tm)
	ctx := authcontext.WithUserID(context.Background(), "superadmin-1")

	err := uc.AssignRoleToUser(ctx, "target-user", "role:editor", "org-1")
	require.NoError(t, err)

	// 1. Global enforcer reloaded after commit and enforces new role (old role gone).
	roles, err := txEnf.GetRolesForUser("target-user", "org-1")
	require.NoError(t, err)
	assert.Equal(t, []string{"role:editor"}, roles)

	canPost, err := txEnf.Enforce("target-user", "org-1", "/api/v1/projects", "POST")
	require.NoError(t, err)
	assert.True(t, canPost)

	canGet, err := txEnf.Enforce("target-user", "org-1", "/api/v1/projects", "GET")
	require.NoError(t, err)
	assert.False(t, canGet)

	// 2. Audit outbox row written atomically inside the transaction.
	var outboxCount int
	require.NoError(t, db.Get(&outboxCount, `SELECT COUNT(*) FROM audit_outbox WHERE action = 'ASSIGN_ROLE' AND entity_id = 'target-user'`))
	assert.Equal(t, 1, outboxCount)

	// 3. Watcher revision notification published after commit.
	assert.Equal(t, int32(1), spy.notifyCalls.Load())
}

func TestAssignRoleToUser_Step2FailureRollsBackOldRole(t *testing.T) {
	db, _, spy, txEnf := setupCasbinSQLiteDB(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	tm := tx.NewSQLXTransactionManager(db, log)
	userRepo := new(userMocks.MockUserRepository)
	roleRepo := new(roleMocks.MockRoleRepository)
	accessRepo := new(accessMocks.MockAccessRepository)
	aRepo := auditRepo.NewAuditRepository(db, log)
	aUC := auditUseCase.NewAuditUseCase(aRepo, log, nil, nil)

	userRepo.On("FindByID", mock.Anything, "target-user").Return(&userEntity.User{ID: "target-user"}, nil)
	roleRepo.On("FindByName", mock.Anything, "role:editor").Return(&roleEntity.Role{Name: "role:editor"}, nil)

	failingEnf := &failOnAddGroupingEnforcer{IEnforcer: txEnf, failRole: "role:editor"}
	uc := usecase.NewPermissionUseCase(failingEnf, log, roleRepo, userRepo, accessRepo, aUC, tm)
	ctx := authcontext.WithUserID(context.Background(), "superadmin-1")

	err := uc.AssignRoleToUser(ctx, "target-user", "role:editor", "org-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "simulated step-2 add grouping failure")

	// DB must still contain old role 'role:viewer' after rollback!
	var dbRoles []string
	require.NoError(t, db.Select(&dbRoles, `SELECT v1 FROM casbin_rule WHERE ptype = 'g' AND v0 = 'target-user' AND v2 = 'org-1'`))
	assert.Equal(t, []string{"role:viewer"}, dbRoles)

	// Global enforcer still has old role; reload confirms DB consistency.
	require.NoError(t, txEnf.LoadPolicy())
	roles, err := txEnf.GetRolesForUser("target-user", "org-1")
	require.NoError(t, err)
	assert.Equal(t, []string{"role:viewer"}, roles)

	// No audit outbox written and no watcher publish on rollback.
	var outboxCount int
	require.NoError(t, db.Get(&outboxCount, `SELECT COUNT(*) FROM audit_outbox`))
	assert.Equal(t, 0, outboxCount)
	assert.Equal(t, int32(0), spy.notifyCalls.Load())
}

func TestAssignRoleToUser_AuditFailureRollsBackRoleChange(t *testing.T) {
	db, _, spy, txEnf := setupCasbinSQLiteDB(t)

	log := logrus.New()
	log.SetOutput(io.Discard)

	tm := tx.NewSQLXTransactionManager(db, log)
	userRepo := new(userMocks.MockUserRepository)
	roleRepo := new(roleMocks.MockRoleRepository)
	accessRepo := new(accessMocks.MockAccessRepository)
	auditMock := new(auditMocks.MockAuditUseCase)

	userRepo.On("FindByID", mock.Anything, "target-user").Return(&userEntity.User{ID: "target-user"}, nil)
	roleRepo.On("FindByName", mock.Anything, "role:editor").Return(&roleEntity.Role{Name: "role:editor"}, nil)
	auditMock.On("LogActivity", mock.Anything, mock.MatchedBy(func(req auditModel.CreateAuditLogRequest) bool {
		return req.Action == "ASSIGN_ROLE" && req.EntityID == "target-user"
	})).Return(errors.New("audit outbox insert failed"))

	uc := usecase.NewPermissionUseCase(txEnf, log, roleRepo, userRepo, accessRepo, auditMock, tm)
	ctx := authcontext.WithUserID(context.Background(), "superadmin-1")

	err := uc.AssignRoleToUser(ctx, "target-user", "role:editor", "org-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audit outbox insert failed")

	// Both DELETE and INSERT on casbin_rule must have rolled back.
	var dbRoles []string
	require.NoError(t, db.Select(&dbRoles, `SELECT v1 FROM casbin_rule WHERE ptype = 'g' AND v0 = 'target-user' AND v2 = 'org-1'`))
	assert.Equal(t, []string{"role:viewer"}, dbRoles)
	assert.Equal(t, int32(0), spy.notifyCalls.Load())
}

func TestTransactionalEnforcer_ConcurrentAccessUnderRace(t *testing.T) {
	_, _, _, txEnf := setupCasbinSQLiteDB(t)

	const workers = 16
	const iterations = 25

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				switch (id + j) % 4 {
				case 0:
					_, err := txEnf.Enforce("target-user", "org-1", "/api/v1/projects", "GET")
					assert.NoError(t, err)
				case 1:
					_, err := txEnf.GetRolesForUser("target-user", "org-1")
					assert.NoError(t, err)
				case 2:
					_, err := txEnf.GetPolicy()
					assert.NoError(t, err)
				case 3:
					err := txEnf.LoadPolicy()
					assert.NoError(t, err)
				}
			}
		}(i)
	}
	wg.Wait()
}
