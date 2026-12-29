package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/Roisfaozi/go-clean-boilerplate/docs"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/config"
	"github.com/go-sql-driver/mysql"
	"github.com/joho/godotenv"
	"go.uber.org/fx"
)

const (
	defaultMigrationsDir        = "./db/migrations"
	migrationLockTimeoutSeconds = 30
	migrationPingTimeout        = 10 * time.Second
	migrationRunTimeout         = 5 * time.Minute
)

type cliOptions struct {
	migrate       string
	migrationsDir string
	migrateSteps  int
}

func parseCLIOptions(args []string, stderr io.Writer) (cliOptions, error) {
	fs := flag.NewFlagSet("api", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts cliOptions
	fs.StringVar(&opts.migrate, "migrate", "", "run database migrations (up|down) and exit")
	fs.StringVar(&opts.migrationsDir, "migrations-dir", defaultMigrationsDir, "path to SQL migration files")
	fs.IntVar(&opts.migrateSteps, "migrate-steps", 0, "migration steps (up: 0=all, >0=N; down: 0=1, >0=N, <0=all)")

	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}

	opts.migrate = strings.ToLower(strings.TrimSpace(opts.migrate))
	switch opts.migrate {
	case "", "up", "down":
		return opts, nil
	default:
		return cliOptions{}, fmt.Errorf("invalid -migrate value %q: expected \"up\" or \"down\"", opts.migrate)
	}
}

type migrationDBConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	DBName   string
}

func loadMigrationDBConfig() (migrationDBConfig, error) {
	_ = godotenv.Load()

	host := strings.TrimSpace(os.Getenv("MYSQL_HOST"))
	if host == "" {
		host = "localhost"
	}

	port := 3306
	if rawPort := strings.TrimSpace(os.Getenv("MYSQL_PORT")); rawPort != "" {
		parsedPort, err := strconv.Atoi(rawPort)
		if err != nil || parsedPort <= 0 {
			return migrationDBConfig{}, fmt.Errorf("invalid MYSQL_PORT %q", rawPort)
		}
		port = parsedPort
	}

	user := strings.TrimSpace(os.Getenv("MYSQL_USER"))
	password := os.Getenv("MYSQL_PASSWORD")
	dbName := strings.TrimSpace(os.Getenv("MYSQL_DBNAME"))
	if dbName == "" {
		dbName = strings.TrimSpace(os.Getenv("MYSQL_DATABASE"))
	}

	if user == "" {
		return migrationDBConfig{}, errors.New("MYSQL_USER is required for migrations")
	}
	if dbName == "" {
		return migrationDBConfig{}, errors.New("MYSQL_DBNAME is required for migrations")
	}

	return migrationDBConfig{
		Host:     host,
		Port:     port,
		User:     user,
		Password: password,
		DBName:   dbName,
	}, nil
}

func buildMigrationMySQLDSN(cfg migrationDBConfig) string {
	mc := mysql.NewConfig()
	mc.User = cfg.User
	mc.Passwd = cfg.Password
	mc.Net = "tcp"
	mc.Addr = net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	mc.DBName = cfg.DBName
	mc.ParseTime = true
	mc.Loc = time.UTC
	mc.MultiStatements = true
	mc.Params = map[string]string{
		"charset": "utf8mb4",
	}
	return mc.FormatDSN()
}

type migrationFile struct {
	Version  int64
	UpPath   string
	DownPath string
}

func discoverMigrations(dir string) ([]migrationFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations directory %q: %w", dir, err)
	}

	byVersion := make(map[int64]*migrationFile)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		var direction string
		switch {
		case strings.HasSuffix(name, ".up.sql"):
			direction = "up"
		case strings.HasSuffix(name, ".down.sql"):
			direction = "down"
		default:
			continue
		}

		idx := strings.IndexByte(name, '_')
		if idx <= 0 {
			return nil, fmt.Errorf("invalid migration filename %q: expected <version>_<name>.(up|down).sql", name)
		}

		version, err := strconv.ParseInt(name[:idx], 10, 64)
		if err != nil || version <= 0 {
			return nil, fmt.Errorf("invalid migration version in %q", name)
		}

		mf, ok := byVersion[version]
		if !ok {
			mf = &migrationFile{Version: version}
			byVersion[version] = mf
		}

		fullPath := filepath.Join(dir, name)
		if direction == "up" {
			if mf.UpPath != "" {
				return nil, fmt.Errorf("duplicate up migration for version %d", version)
			}
			mf.UpPath = fullPath
		} else {
			if mf.DownPath != "" {
				return nil, fmt.Errorf("duplicate down migration for version %d", version)
			}
			mf.DownPath = fullPath
		}
	}

	if len(byVersion) == 0 {
		return nil, fmt.Errorf("no SQL migration files found in %q", dir)
	}

	versions := make([]int64, 0, len(byVersion))
	for v := range byVersion {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })

	result := make([]migrationFile, 0, len(versions))
	for _, v := range versions {
		result = append(result, *byVersion[v])
	}
	return result, nil
}

func migrationLockName(dbName string) string {
	name := "go_clean_migrate_" + dbName
	if len(name) > 64 {
		return name[:64]
	}
	return name
}

func acquireMySQLMigrationLock(ctx context.Context, db *sql.DB, dbName string) (func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection for migration lock: %w", err)
	}

	lockName := migrationLockName(dbName)
	var acquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(?, ?)`, lockName, migrationLockTimeoutSeconds).Scan(&acquired); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("acquire mysql migration lock %q: %w", lockName, err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		_ = conn.Close()
		return nil, fmt.Errorf("migration advisory lock %q is held by another process", lockName)
	}

	release := func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var released sql.NullInt64
		if err := conn.QueryRowContext(releaseCtx, `SELECT RELEASE_LOCK(?)`, lockName).Scan(&released); err != nil {
			log.Printf("Warning: failed to release migration lock %q: %v", lockName, err)
		}
		_ = conn.Close()
	}
	return release, nil
}

func ensureSchemaMigrationsTable(ctx context.Context, db *sql.DB) error {
	const ddl = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version BIGINT NOT NULL PRIMARY KEY,
		dirty TINYINT(1) NOT NULL
	)`
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", err)
	}
	return nil
}

func currentMigrationState(ctx context.Context, db *sql.DB) (int64, bool, error) {
	var version int64
	var dirtyInt int
	err := db.QueryRowContext(ctx, `SELECT version, dirty FROM schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&version, &dirtyInt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("query current migration version: %w", err)
	}
	return version, dirtyInt != 0, nil
}

func setMigrationState(ctx context.Context, db *sql.DB, version int64, dirty bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration state tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migrations`); err != nil {
		return fmt.Errorf("clear schema_migrations: %w", err)
	}
	dirtyVal := 0
	if dirty {
		dirtyVal = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, dirty) VALUES (?, ?)`, version, dirtyVal); err != nil {
		return fmt.Errorf("record migration version %d (dirty=%v): %w", version, dirty, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration state tx: %w", err)
	}
	return nil
}

func clearMigrationState(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations`); err != nil {
		return fmt.Errorf("clear schema_migrations: %w", err)
	}
	return nil
}

func runMigrations(ctx context.Context, db *sql.DB, driverName, dbName, dir, direction string, steps int) error {
	if direction != "up" && direction != "down" {
		return fmt.Errorf("unsupported migration direction %q", direction)
	}

	migrations, err := discoverMigrations(dir)
	if err != nil {
		return err
	}

	if driverName == "mysql" {
		releaseLock, err := acquireMySQLMigrationLock(ctx, db, dbName)
		if err != nil {
			return err
		}
		defer releaseLock()
	}

	if err := ensureSchemaMigrationsTable(ctx, db); err != nil {
		return err
	}

	currentVersion, dirty, err := currentMigrationState(ctx, db)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("database is in dirty migration state at version %d; fix manually before retrying", currentVersion)
	}

	if direction == "up" {
		pending := make([]migrationFile, 0, len(migrations))
		for _, m := range migrations {
			if m.Version > currentVersion {
				pending = append(pending, m)
			}
		}
		if steps > 0 && len(pending) > steps {
			pending = pending[:steps]
		}
		if len(pending) == 0 {
			log.Printf("Database migrations already up to date (version %d)", currentVersion)
			return nil
		}

		for _, m := range pending {
			if m.UpPath == "" {
				return fmt.Errorf("missing up migration SQL file for version %d", m.Version)
			}
			sqlBytes, err := os.ReadFile(m.UpPath)
			if err != nil {
				return fmt.Errorf("read up migration %q: %w", m.UpPath, err)
			}
			if err := setMigrationState(ctx, db, m.Version, true); err != nil {
				return err
			}
			if _, err := db.ExecContext(ctx, string(sqlBytes)); err != nil {
				return fmt.Errorf("execute up migration %d (%s): %w", m.Version, filepath.Base(m.UpPath), err)
			}
			if err := setMigrationState(ctx, db, m.Version, false); err != nil {
				return err
			}
			log.Printf("Applied migration %d (%s)", m.Version, filepath.Base(m.UpPath))
		}
		return nil
	}

	// direction == "down"
	limit := steps
	if limit == 0 {
		limit = 1
	}

	applied := make([]migrationFile, 0, len(migrations))
	for i := len(migrations) - 1; i >= 0; i-- {
		if migrations[i].Version <= currentVersion {
			applied = append(applied, migrations[i])
		}
	}
	if len(applied) == 0 {
		log.Printf("No applied migrations to roll back (version %d)", currentVersion)
		return nil
	}

	toRollback := applied
	if limit > 0 && len(toRollback) > limit {
		toRollback = toRollback[:limit]
	}

	for idx, m := range toRollback {
		if m.DownPath == "" {
			return fmt.Errorf("missing down migration SQL file for version %d", m.Version)
		}
		sqlBytes, err := os.ReadFile(m.DownPath)
		if err != nil {
			return fmt.Errorf("read down migration %q: %w", m.DownPath, err)
		}

		var prevVersion int64
		if idx+1 < len(applied) {
			prevVersion = applied[idx+1].Version
		}

		if err := setMigrationState(ctx, db, m.Version, true); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, string(sqlBytes)); err != nil {
			return fmt.Errorf("execute down migration %d (%s): %w", m.Version, filepath.Base(m.DownPath), err)
		}
		if prevVersion == 0 {
			if err := clearMigrationState(ctx, db); err != nil {
				return err
			}
		} else {
			if err := setMigrationState(ctx, db, prevVersion, false); err != nil {
				return err
			}
		}
		log.Printf("Rolled back migration %d (%s) -> version %d", m.Version, filepath.Base(m.DownPath), prevVersion)
	}

	return nil
}

func runMigrationCLI(opts cliOptions) error {
	dbCfg, err := loadMigrationDBConfig()
	if err != nil {
		return err
	}

	dsn := buildMigrationMySQLDSN(dbCfg)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("open migration database: %w", err)
	}
	defer func() { _ = db.Close() }()

	pingCtx, pingCancel := context.WithTimeout(context.Background(), migrationPingTimeout)
	defer pingCancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("ping migration database: %w", err)
	}

	runCtx, runCancel := context.WithTimeout(context.Background(), migrationRunTimeout)
	defer runCancel()
	return runMigrations(runCtx, db, "mysql", dbCfg.DBName, opts.migrationsDir, opts.migrate, opts.migrateSteps)
}

// @title           Go Clean Boilerplate API
// @version         1.0
// @description     This is a clean and modular boilerplate for Go REST APIs with RBAC, Audit Logs, and WebSockets.
// @termsOfService  http://swagger.io/terms/

// @contact.name   API Support
// @contact.url    http://www.swagger.io/support
// @contact.email  support@swagger.io

// @license.name  Apache 2.0
// @license.url   http://www.apache.org/licenses/LICENSE-2.0.html

// @host      localhost:8080
// @BasePath  /api/v1

// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description "Type 'Bearer ' followed by a space and the access token."
func main() {
	opts, err := parseCLIOptions(os.Args[1:], os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		log.Fatalf("Invalid CLI flags: %v", err)
	}

	if opts.migrate != "" {
		if err := runMigrationCLI(opts); err != nil {
			log.Fatalf("Migration failed: %v", err)
		}
		return
	}

	cfg, err := config.NewConfig()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	if cfg.JWT.AccessTokenSecret == "" || cfg.JWT.RefreshTokenSecret == "" {
		log.Fatal("JWT secrets are not set. Please check your .env file or environment variables.")
	}

	if cfg.JWT.AccessTokenSecret == cfg.JWT.RefreshTokenSecret {
		log.Fatal("JWT_ACCESS_SECRET and JWT_REFRESH_SECRET must be different.")
	}

	if strings.EqualFold(cfg.Cookie.SameSite, "none") {
		if cfg.Cookie.Secure == nil || !*cfg.Cookie.Secure {
			log.Fatal("COOKIE_SAME_SITE=none requires COOKIE_SECURE=true (browser rejects SameSite=None without Secure)")
		}
	}

	if cfg.Pprof.Enabled {
		go func() {
			pprofAddr := fmt.Sprintf("localhost:%d", cfg.Pprof.Port)
			log.Printf("Starting pprof server on %s", pprofAddr)
			if err := http.ListenAndServe(pprofAddr, nil); err != nil {
				log.Printf("Failed to start pprof server: %v", err)
			}
		}()
	}

	fxApp := fx.New(
		config.CoreFxModule,
		fx.Supply(cfg),
	)

	fxApp.Run()
}
