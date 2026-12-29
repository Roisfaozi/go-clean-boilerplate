package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	_ "github.com/glebarez/go-sqlite"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCLIOptions(t *testing.T) {
	t.Run("defaults without flags", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, err := parseCLIOptions(nil, &stderr)
		require.NoError(t, err)
		assert.Equal(t, "", opts.migrate)
		assert.Equal(t, defaultMigrationsDir, opts.migrationsDir)
		assert.Equal(t, 0, opts.migrateSteps)
	})

	t.Run("valid migrate up and custom dir", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, err := parseCLIOptions([]string{"-migrate=UP", "-migrations-dir=/tmp/migs", "-migrate-steps=2"}, &stderr)
		require.NoError(t, err)
		assert.Equal(t, "up", opts.migrate)
		assert.Equal(t, "/tmp/migs", opts.migrationsDir)
		assert.Equal(t, 2, opts.migrateSteps)
	})

	t.Run("valid migrate down", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, err := parseCLIOptions([]string{"-migrate=down"}, &stderr)
		require.NoError(t, err)
		assert.Equal(t, "down", opts.migrate)
	})

	t.Run("invalid migrate value fails", func(t *testing.T) {
		var stderr bytes.Buffer
		_, err := parseCLIOptions([]string{"-migrate=invalid"}, &stderr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid -migrate value")
	})
}

func TestLoadMigrationDBConfigAndDSN(t *testing.T) {
	t.Run("loads env and formats multiStatements DSN", func(t *testing.T) {
		t.Setenv("MYSQL_HOST", "mysql_prod")
		t.Setenv("MYSQL_PORT", "3307")
		t.Setenv("MYSQL_USER", "migrator")
		t.Setenv("MYSQL_PASSWORD", "p@ss/w:rd?")
		t.Setenv("MYSQL_DBNAME", "app_prod")

		cfg, err := loadMigrationDBConfig()
		require.NoError(t, err)
		assert.Equal(t, "mysql_prod", cfg.Host)
		assert.Equal(t, 3307, cfg.Port)
		assert.Equal(t, "migrator", cfg.User)
		assert.Equal(t, "app_prod", cfg.DBName)

		dsn := buildMigrationMySQLDSN(cfg)
		parsed, err := mysql.ParseDSN(dsn)
		require.NoError(t, err)
		assert.Equal(t, "migrator", parsed.User)
		assert.Equal(t, "p@ss/w:rd?", parsed.Passwd)
		assert.Equal(t, "mysql_prod:3307", parsed.Addr)
		assert.Equal(t, "app_prod", parsed.DBName)
		assert.True(t, parsed.MultiStatements)
		assert.True(t, parsed.ParseTime)
		assert.Equal(t, time.UTC, parsed.Loc)
		assert.Contains(t, dsn, "charset=utf8mb4")
	})

	t.Run("missing MYSQL_USER returns error", func(t *testing.T) {
		t.Setenv("MYSQL_USER", "")
		t.Setenv("MYSQL_DBNAME", "app_prod")

		_, err := loadMigrationDBConfig()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "MYSQL_USER")
	})

	t.Run("missing MYSQL_DBNAME returns error", func(t *testing.T) {
		t.Setenv("MYSQL_USER", "migrator")
		t.Setenv("MYSQL_DBNAME", "")
		t.Setenv("MYSQL_DATABASE", "")

		_, err := loadMigrationDBConfig()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "MYSQL_DBNAME")
	})
}

func TestDiscoverMigrations_RepoMigrationsDir(t *testing.T) {
	migrations, err := discoverMigrations(filepath.Join("..", "..", "db", "migrations"))
	require.NoError(t, err)
	require.NotEmpty(t, migrations)

	for i, m := range migrations {
		assert.Positive(t, m.Version)
		assert.NotEmpty(t, m.UpPath, "version %d missing up migration", m.Version)
		assert.NotEmpty(t, m.DownPath, "version %d missing down migration", m.Version)
		if i > 0 {
			assert.Greater(t, m.Version, migrations[i-1].Version)
		}
	}
}

func writeSQLFile(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
}

func tableExistsSQLite(t *testing.T, db *sql.DB, table string) bool {
	t.Helper()
	var name string
	err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
	return err == nil && name == table
}

func TestRunMigrations_SQLiteLifecycle(t *testing.T) {
	dir := t.TempDir()
	writeSQLFile(t, dir, "000001_create_alpha.up.sql", `CREATE TABLE alpha (id INTEGER PRIMARY KEY);`)
	writeSQLFile(t, dir, "000001_create_alpha.down.sql", `DROP TABLE alpha;`)
	writeSQLFile(t, dir, "000002_create_beta.up.sql", `CREATE TABLE beta (id INTEGER PRIMARY KEY); INSERT INTO beta (id) VALUES (1);`)
	writeSQLFile(t, dir, "000002_create_beta.down.sql", `DROP TABLE beta;`)
	writeSQLFile(t, dir, "000003_create_gamma.up.sql", `CREATE TABLE gamma (id INTEGER PRIMARY KEY);`)
	writeSQLFile(t, dir, "000003_create_gamma.down.sql", `DROP TABLE gamma;`)

	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	// 1. Apply all up migrations.
	require.NoError(t, runMigrations(ctx, db, "sqlite", "test_db", dir, "up", 0))
	assert.True(t, tableExistsSQLite(t, db, "alpha"))
	assert.True(t, tableExistsSQLite(t, db, "beta"))
	assert.True(t, tableExistsSQLite(t, db, "gamma"))

	ver, dirty, err := currentMigrationState(ctx, db)
	require.NoError(t, err)
	assert.Equal(t, int64(3), ver)
	assert.False(t, dirty)

	// 2. Re-running up is a safe idempotent no-op.
	require.NoError(t, runMigrations(ctx, db, "sqlite", "test_db", dir, "up", 0))
	ver, dirty, err = currentMigrationState(ctx, db)
	require.NoError(t, err)
	assert.Equal(t, int64(3), ver)
	assert.False(t, dirty)

	// 3. Default down (steps=0) rolls back 1 migration (3 -> 2).
	require.NoError(t, runMigrations(ctx, db, "sqlite", "test_db", dir, "down", 0))
	assert.True(t, tableExistsSQLite(t, db, "alpha"))
	assert.True(t, tableExistsSQLite(t, db, "beta"))
	assert.False(t, tableExistsSQLite(t, db, "gamma"))

	ver, dirty, err = currentMigrationState(ctx, db)
	require.NoError(t, err)
	assert.Equal(t, int64(2), ver)
	assert.False(t, dirty)

	// 4. Stepped up (steps=1) re-applies migration 3.
	require.NoError(t, runMigrations(ctx, db, "sqlite", "test_db", dir, "up", 1))
	assert.True(t, tableExistsSQLite(t, db, "gamma"))

	// 5. Full down (steps=-1) rolls back all migrations cleanly to version 0.
	require.NoError(t, runMigrations(ctx, db, "sqlite", "test_db", dir, "down", -1))
	assert.False(t, tableExistsSQLite(t, db, "alpha"))
	assert.False(t, tableExistsSQLite(t, db, "beta"))
	assert.False(t, tableExistsSQLite(t, db, "gamma"))

	ver, dirty, err = currentMigrationState(ctx, db)
	require.NoError(t, err)
	assert.Equal(t, int64(0), ver)
	assert.False(t, dirty)
}

func TestRunMigrations_DirtyStateBlocksSubsequentRuns(t *testing.T) {
	dir := t.TempDir()
	writeSQLFile(t, dir, "000001_ok.up.sql", `CREATE TABLE ok_tbl (id INTEGER PRIMARY KEY);`)
	writeSQLFile(t, dir, "000001_ok.down.sql", `DROP TABLE ok_tbl;`)
	writeSQLFile(t, dir, "000002_broken.up.sql", `THIS IS NOT VALID SQL;`)
	writeSQLFile(t, dir, "000002_broken.down.sql", `SELECT 1;`)

	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	ctx := context.Background()

	err = runMigrations(ctx, db, "sqlite", "test_db", dir, "up", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "execute up migration 2")

	ver, dirty, err := currentMigrationState(ctx, db)
	require.NoError(t, err)
	assert.Equal(t, int64(2), ver)
	assert.True(t, dirty)

	err = runMigrations(ctx, db, "sqlite", "test_db", dir, "up", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dirty migration state at version 2")
}

func TestRunMigrations_MySQLAdvisoryLock(t *testing.T) {
	dir := t.TempDir()
	writeSQLFile(t, dir, "000001_init.up.sql", `CREATE TABLE init_t (id INT);`)
	writeSQLFile(t, dir, "000001_init.down.sql", `DROP TABLE init_t;`)

	t.Run("aborts when MySQL advisory lock is held by another process", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		mock.ExpectQuery(`SELECT GET_LOCK\(\?, \?\)`).
			WithArgs("go_clean_migrate_prod_db", migrationLockTimeoutSeconds).
			WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(0))

		err = runMigrations(context.Background(), db, "mysql", "prod_db", dir, "up", 0)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "held by another process")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("acquires and releases MySQL advisory lock on up-to-date database", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		mock.ExpectQuery(`SELECT GET_LOCK\(\?, \?\)`).
			WithArgs("go_clean_migrate_prod_db", migrationLockTimeoutSeconds).
			WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
		mock.ExpectExec(`CREATE TABLE IF NOT EXISTS schema_migrations`).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SELECT version, dirty FROM schema_migrations`).
			WillReturnRows(sqlmock.NewRows([]string{"version", "dirty"}).AddRow(1, 0))
		mock.ExpectQuery(`SELECT RELEASE_LOCK\(\?\)`).
			WithArgs("go_clean_migrate_prod_db").
			WillReturnRows(sqlmock.NewRows([]string{"released"}).AddRow(1))

		err = runMigrations(context.Background(), db, "mysql", "prod_db", dir, "up", 0)
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
