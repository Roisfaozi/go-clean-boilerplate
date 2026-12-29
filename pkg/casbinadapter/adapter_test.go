package casbinadapter_test

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/casbinadapter"
	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/model"
	_ "github.com/glebarez/go-sqlite"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testModelText = `
[request_definition]
r = sub, dom, obj, act

[policy_definition]
p = sub, dom, obj, act

[role_definition]
g = _, _, _

[policy_effect]
e = some(where (p.eft == allow))

[matchers]
m = g(r.sub, p.sub, r.dom) && r.dom == p.dom && r.obj == p.obj && r.act == p.act
`

func setupAdapterMock(t *testing.T) (*sqlx.DB, sqlmock.Sqlmock, *casbinadapter.SQLXCasbinAdapter) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	adapter := casbinadapter.NewSQLXCasbinAdapter(sqlxDB)
	return sqlxDB, mock, adapter
}

func TestSQLXCasbinAdapter_LoadPolicy(t *testing.T) {
	db, mock, adapter := setupAdapterMock(t)
	defer func() {
		_ = db.Close()
	}()

	rows := sqlmock.NewRows([]string{"id", "ptype", "v0", "v1", "v2", "v3", "v4", "v5"}).
		AddRow(1, "p", "admin", "org1", "/api/v1/projects", "GET", nil, nil).
		AddRow(2, "g", "alice", "admin", "org1", nil, nil, nil)

	mock.ExpectQuery("SELECT (.+) FROM casbin_rule").
		WillReturnRows(rows)

	m, err := model.NewModelFromString(testModelText)
	require.NoError(t, err)

	err = adapter.LoadPolicy(m)
	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXCasbinAdapter_LoadPolicyIgnoresTrailingEmptyColumns(t *testing.T) {
	db, mock, adapter := setupAdapterMock(t)
	defer func() {
		_ = db.Close()
	}()

	rows := sqlmock.NewRows([]string{"id", "ptype", "v0", "v1", "v2", "v3", "v4", "v5"}).
		AddRow(1, "g", "alice", "admin", "org1", "", "", nil)
	mock.ExpectQuery("SELECT (.+) FROM casbin_rule").WillReturnRows(rows)

	m, err := model.NewModelFromString(testModelText)
	require.NoError(t, err)

	require.NoError(t, adapter.LoadPolicy(m))
	e, err := casbin.NewEnforcer(m)
	require.NoError(t, err)

	allowed, err := e.Enforce("alice", "org1", "/api/v1/projects", "GET")
	require.NoError(t, err)
	assert.False(t, allowed)
	policy, err := e.GetGroupingPolicy()
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"alice", "admin", "org1"}}, policy)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXCasbinAdapter_AddPolicy(t *testing.T) {
	db, mock, adapter := setupAdapterMock(t)
	defer func() { _ = db.Close() }()

	mock.ExpectExec("INSERT INTO casbin_rule").
		WithArgs("p", "admin", "org1", "/api/v1/projects", "GET").
		WillReturnResult(sqlmock.NewResult(1, 1))

	err := adapter.AddPolicy("p", "p", []string{"admin", "org1", "/api/v1/projects", "GET"})
	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXCasbinAdapter_RemovePolicy(t *testing.T) {
	db, mock, adapter := setupAdapterMock(t)
	defer func() { _ = db.Close() }()

	mock.ExpectExec("DELETE FROM casbin_rule WHERE").
		WithArgs("p", "admin", "org1").
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := adapter.RemovePolicy("p", "p", []string{"admin", "org1"})
	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXCasbinAdapter_Enforcement(t *testing.T) {
	db, mock, adapter := setupAdapterMock(t)
	defer func() { _ = db.Close() }()

	rows := sqlmock.NewRows([]string{"id", "ptype", "v0", "v1", "v2", "v3", "v4", "v5"}).
		AddRow(1, "p", "admin", "org1", "/api/v1/projects", "GET", nil, nil).
		AddRow(2, "g", "alice", "admin", "org1", nil, nil, nil)

	mock.ExpectQuery("SELECT (.+) FROM casbin_rule").
		WillReturnRows(rows)

	m, err := model.NewModelFromString(testModelText)
	require.NoError(t, err)

	e, err := casbin.NewEnforcer(m, adapter)
	require.NoError(t, err)

	ok, err := e.Enforce("alice", "org1", "/api/v1/projects", "GET")
	require.NoError(t, err)
	assert.True(t, ok)

	ok, err = e.Enforce("bob", "org1", "/api/v1/projects", "GET")
	require.NoError(t, err)
	assert.False(t, ok)

	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXCasbinAdapter_LoadPolicy_RejectsCorruptRows(t *testing.T) {
	t.Run("unknown ptype returns error instead of swallowing", func(t *testing.T) {
		db, mock, adapter := setupAdapterMock(t)
		defer func() { _ = db.Close() }()

		rows := sqlmock.NewRows([]string{"id", "ptype", "v0", "v1", "v2", "v3", "v4", "v5"}).
			AddRow(1, "p", "admin", "org1", "/api/v1/projects", "GET", nil, nil).
			AddRow(2, "z", "corrupt", "org1", "/broken", "GET", nil, nil)
		mock.ExpectQuery("SELECT (.+) FROM casbin_rule").WillReturnRows(rows)

		m, err := model.NewModelFromString(testModelText)
		require.NoError(t, err)

		err = adapter.LoadPolicy(m)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "id=2")
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("empty ptype returns error", func(t *testing.T) {
		db, mock, adapter := setupAdapterMock(t)
		defer func() { _ = db.Close() }()

		rows := sqlmock.NewRows([]string{"id", "ptype", "v0", "v1", "v2", "v3", "v4", "v5"}).
			AddRow(7, "", "admin", "org1", "/api/v1/projects", "GET", nil, nil)
		mock.ExpectQuery("SELECT (.+) FROM casbin_rule").WillReturnRows(rows)

		m, err := model.NewModelFromString(testModelText)
		require.NoError(t, err)

		err = adapter.LoadPolicy(m)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty ptype")
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("unterminated quote corrupt CSV line returns error", func(t *testing.T) {
		db, mock, adapter := setupAdapterMock(t)
		defer func() { _ = db.Close() }()

		rows := sqlmock.NewRows([]string{"id", "ptype", "v0", "v1", "v2", "v3", "v4", "v5"}).
			AddRow(9, "p", "\"unclosed", "org1", "/api/v1/projects", "GET", nil, nil)
		mock.ExpectQuery("SELECT (.+) FROM casbin_rule").WillReturnRows(rows)

		m, err := model.NewModelFromString(testModelText)
		require.NoError(t, err)

		err = adapter.LoadPolicy(m)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "id=9")
		assert.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestSQLXCasbinAdapter_SavePolicy_TransactionalOnSQLXDB(t *testing.T) {
	t.Run("commits inside transaction on *sqlx.DB", func(t *testing.T) {
		db, mock, adapter := setupAdapterMock(t)
		defer func() { _ = db.Close() }()

		m, err := model.NewModelFromString(testModelText)
		require.NoError(t, err)
		require.NoError(t, m.AddPolicy("p", "p", []string{"admin", "org1", "/api/v1/projects", "GET"}))
		require.NoError(t, m.AddPolicy("g", "g", []string{"alice", "admin", "org1"}))

		mock.ExpectBegin()
		mock.ExpectExec("DELETE FROM casbin_rule").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO casbin_rule").
			WithArgs("p", "admin", "org1", "/api/v1/projects", "GET").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("INSERT INTO casbin_rule").
			WithArgs("g", "alice", "admin", "org1").
			WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectCommit()

		require.NoError(t, adapter.SavePolicy(m))
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("rolls back DELETE when an INSERT fails so existing policies survive", func(t *testing.T) {
		db, mock, adapter := setupAdapterMock(t)
		defer func() { _ = db.Close() }()

		m, err := model.NewModelFromString(testModelText)
		require.NoError(t, err)
		require.NoError(t, m.AddPolicy("p", "p", []string{"admin", "org1", "/api/v1/projects", "GET"}))

		mock.ExpectBegin()
		mock.ExpectExec("DELETE FROM casbin_rule").WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectExec("INSERT INTO casbin_rule").
			WithArgs("p", "admin", "org1", "/api/v1/projects", "GET").
			WillReturnError(errors.New("insert failed"))
		mock.ExpectRollback()

		err = adapter.SavePolicy(m)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "insert failed")
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("real sqlite rollback preserves prior rows when SavePolicy fails mid-write", func(t *testing.T) {
		db, err := sqlx.Open("sqlite", ":memory:")
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		db.SetMaxOpenConns(1)

		_, err = db.Exec(`
			CREATE TABLE casbin_rule (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				ptype TEXT NOT NULL,
				v0 TEXT NOT NULL,
				v1 TEXT,
				v2 TEXT,
				v3 TEXT,
				v4 TEXT,
				v5 TEXT,
				CHECK (v0 <> 'forbidden_trigger')
			);
			INSERT INTO casbin_rule (ptype, v0, v1, v2, v3) VALUES ('p', 'admin', 'org1', '/api/v1/projects', 'GET');
		`)
		require.NoError(t, err)

		adapter := casbinadapter.NewSQLXCasbinAdapter(db)
		m, err := model.NewModelFromString(testModelText)
		require.NoError(t, err)
		require.NoError(t, m.AddPolicy("p", "p", []string{"editor", "org1", "/api/v1/projects", "GET"}))
		require.NoError(t, m.AddPolicy("p", "p", []string{"forbidden_trigger", "org1", "/api/v1/projects", "POST"}))

		err = adapter.SavePolicy(m)
		require.Error(t, err)

		// Prior row must remain intact because SavePolicy rolled back.
		var rules []casbinadapter.CasbinRule
		require.NoError(t, db.Select(&rules, `SELECT id, ptype, v0, v1, v2, v3, v4, v5 FROM casbin_rule`))
		require.Len(t, rules, 1)
		assert.Equal(t, "admin", *rules[0].V0)
	})
}
