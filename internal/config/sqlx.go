package config

import (
	"context"
	"fmt"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/sirupsen/logrus"
	"github.com/uptrace/opentelemetry-go-extra/otelsql"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
)

const (
	defaultDSNCharset   = "utf8mb4"
	defaultDSNParseTime = "True"
	defaultDSNLocation  = "UTC"
)

func buildMySQLDSN(cfg MySqlConfig) string {
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=%s&parseTime=%s&loc=%s",
		cfg.User, cfg.Password, cfg.Host, cfg.Port, cfg.DBName,
		defaultDSNCharset, defaultDSNParseTime, defaultDSNLocation)
}

func openSQLXDB(cfg *AppConfig) (*sqlx.DB, error) {
	dsn := buildMySQLDSN(cfg.Mysql)
	if cfg.Telemetry.Enabled {
		sqlDB, err := otelsql.Open("mysql", dsn, otelsql.WithAttributes(semconv.DBSystemMySQL))
		if err != nil {
			return nil, err
		}
		return sqlx.NewDb(sqlDB, "mysql"), nil
	}
	return sqlx.Open("mysql", dsn)
}

func normalizeMySQLPoolConfig(cfg MySqlConfig) (idleConns, maxOpenConns int, maxLifetime time.Duration) {
	maxOpenConns = cfg.MaxConnection
	if maxOpenConns <= 0 {
		maxOpenConns = defaultMySQLMaxConnection
	}

	idleConns = cfg.IdleConnection
	if idleConns <= 0 {
		idleConns = defaultMySQLIdleConnection
	}
	if idleConns > maxOpenConns {
		idleConns = maxOpenConns
	}

	lifetimeSeconds := cfg.MaxLifeTimeConnection
	if lifetimeSeconds <= 0 {
		lifetimeSeconds = defaultMySQLMaxLifeTimeConnection
	}
	maxLifetime = time.Duration(lifetimeSeconds) * time.Second

	return idleConns, maxOpenConns, maxLifetime
}

func applySQLXPoolConfig(db *sqlx.DB, cfg MySqlConfig) {
	idleConns, maxOpenConns, maxLifetime := normalizeMySQLPoolConfig(cfg)
	db.SetMaxIdleConns(idleConns)
	db.SetMaxOpenConns(maxOpenConns)
	db.SetConnMaxLifetime(maxLifetime)
}

// NewSQLXDatabase creates and connects a new *sqlx.DB connection pool.
func NewSQLXDatabase(cfg *AppConfig, log *logrus.Logger) (*sqlx.DB, error) {
	db, err := openSQLXDB(cfg)
	if err != nil {
		if log != nil {
			log.Errorf("Failed to open database connection: %v", err)
		}
		return nil, fmt.Errorf("failed to open database connection: %w", err)
	}

	applySQLXPoolConfig(db, cfg.Mysql)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		if log != nil {
			log.Errorf("Failed to ping database: %v", err)
		}
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	return db, nil
}
