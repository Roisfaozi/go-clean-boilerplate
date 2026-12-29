package config

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildMySQLDSN(t *testing.T) {
	tests := []struct {
		name string
		cfg  MySqlConfig
		want string
	}{
		{
			name: "standard config",
			cfg: MySqlConfig{
				User:     "appuser",
				Password: "secret",
				Host:     "127.0.0.1",
				Port:     3306,
				DBName:   "casbin_db",
			},
			want: "appuser:secret@tcp(127.0.0.1:3306)/casbin_db?charset=utf8mb4&parseTime=True&loc=UTC",
		},
		{
			name: "empty password and custom port",
			cfg: MySqlConfig{
				User:     "root",
				Password: "",
				Host:     "mysql",
				Port:     3307,
				DBName:   "test_db",
			},
			want: "root:@tcp(mysql:3307)/test_db?charset=utf8mb4&parseTime=True&loc=UTC",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, buildMySQLDSN(tt.cfg))
		})
	}
}

func TestOpenSQLXDB(t *testing.T) {
	baseCfg := func(telemetryEnabled bool) *AppConfig {
		return &AppConfig{
			Mysql: MySqlConfig{
				User:     "root",
				Password: "password",
				Host:     "localhost",
				Port:     3306,
				DBName:   "app",
			},
			Telemetry: TelemetryConfig{
				Enabled: telemetryEnabled,
			},
		}
	}

	t.Run("telemetry disabled uses sqlx.Open", func(t *testing.T) {
		db, err := openSQLXDB(baseCfg(false))
		require.NoError(t, err)
		require.NotNil(t, db)
		defer func() { _ = db.Close() }()

		assert.Equal(t, "mysql", db.DriverName())
	})

	t.Run("telemetry enabled wraps otelsql with mysql driver name", func(t *testing.T) {
		db, err := openSQLXDB(baseCfg(true))
		require.NoError(t, err)
		require.NotNil(t, db)
		defer func() { _ = db.Close() }()

		assert.Equal(t, "mysql", db.DriverName())
	})
}

func TestNewSQLXDatabase_ReturnsErrorWhenUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	cfg := &AppConfig{
		Mysql: MySqlConfig{
			Host:                  "127.0.0.1",
			Port:                  port,
			User:                  "root",
			Password:              "secret",
			DBName:                "test_db",
			IdleConnection:        1,
			MaxConnection:         2,
			MaxLifeTimeConnection: 60,
		},
	}

	db, err := NewSQLXDatabase(cfg, logger)
	require.Error(t, err)
	assert.Nil(t, db)
	assert.Contains(t, err.Error(), "failed to ping database")
}

func TestNormalizeMySQLPoolConfig(t *testing.T) {
	tests := []struct {
		name         string
		cfg          MySqlConfig
		wantIdle     int
		wantMaxOpen  int
		wantLifetime time.Duration
	}{
		{
			name:         "zero values fall back to safe positive defaults",
			cfg:          MySqlConfig{},
			wantIdle:     defaultMySQLIdleConnection,
			wantMaxOpen:  defaultMySQLMaxConnection,
			wantLifetime: time.Duration(defaultMySQLMaxLifeTimeConnection) * time.Second,
		},
		{
			name: "negative values fall back to safe positive defaults",
			cfg: MySqlConfig{
				IdleConnection:        -5,
				MaxConnection:         -10,
				MaxLifeTimeConnection: -30,
			},
			wantIdle:     defaultMySQLIdleConnection,
			wantMaxOpen:  defaultMySQLMaxConnection,
			wantLifetime: time.Duration(defaultMySQLMaxLifeTimeConnection) * time.Second,
		},
		{
			name: "idle exceeding max open is clamped to max open",
			cfg: MySqlConfig{
				IdleConnection:        30,
				MaxConnection:         12,
				MaxLifeTimeConnection: 120,
			},
			wantIdle:     12,
			wantMaxOpen:  12,
			wantLifetime: 120 * time.Second,
		},
		{
			name: "valid custom positive values preserved",
			cfg: MySqlConfig{
				IdleConnection:        8,
				MaxConnection:         40,
				MaxLifeTimeConnection: 600,
			},
			wantIdle:     8,
			wantMaxOpen:  40,
			wantLifetime: 600 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotIdle, gotMaxOpen, gotLifetime := normalizeMySQLPoolConfig(tt.cfg)
			assert.Equal(t, tt.wantIdle, gotIdle)
			assert.Equal(t, tt.wantMaxOpen, gotMaxOpen)
			assert.Equal(t, tt.wantLifetime, gotLifetime)
		})
	}
}

func TestApplySQLXPoolConfig_SetsPositiveMaxOpenConnections(t *testing.T) {
	db, err := openSQLXDB(&AppConfig{
		Mysql: MySqlConfig{
			User:     "root",
			Password: "password",
			Host:     "localhost",
			Port:     3306,
			DBName:   "app",
		},
	})
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	applySQLXPoolConfig(db, MySqlConfig{
		IdleConnection:        0,
		MaxConnection:         0,
		MaxLifeTimeConnection: 0,
	})
	assert.Equal(t, defaultMySQLMaxConnection, db.Stats().MaxOpenConnections)
}
