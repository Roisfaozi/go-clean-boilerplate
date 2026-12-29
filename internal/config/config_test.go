package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("MYSQL_USER", "testuser")
	t.Setenv("MYSQL_PASSWORD", "testpass")
	t.Setenv("MYSQL_DBNAME", "testdb")
	t.Setenv("MYSQL_PORT", "3306")
	t.Setenv("JWT_ACCESS_SECRET", "01234567890123456789012345678901")
	t.Setenv("JWT_REFRESH_SECRET", "01234567890123456789012345678901")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("STORAGE_DRIVER", "local")
	t.Setenv("JWT_ACCESS_DURATION", "15m")
	t.Setenv("JWT_REFRESH_DURATION", "24h")
}

func TestNewConfig_DefaultValues(t *testing.T) {
	setupTestEnv(t)

	cfg, err := NewConfig()
	require.NoError(t, err)

	assert.Equal(t, 8080, cfg.Server.Port)
	assert.Equal(t, "info", cfg.Log.Level)
	assert.Equal(t, "localhost", cfg.Mysql.Host)
	assert.Equal(t, 3306, cfg.Mysql.Port)
	assert.Equal(t, 10, cfg.Mysql.IdleConnection)
	assert.Equal(t, 25, cfg.Mysql.MaxConnection)
	assert.Equal(t, 300, cfg.Mysql.MaxLifeTimeConnection)
	assert.Equal(t, "localhost:6379", cfg.Redis.Addr)
	assert.Equal(t, true, cfg.Casbin.Enabled)
	assert.Equal(t, true, cfg.RateLimit.Enabled)
	assert.Equal(t, "memory", cfg.RateLimit.Store)
	assert.Equal(t, "local", cfg.Storage.Driver)
	assert.Empty(t, cfg.Server.FrontendBaseURL)
}

func TestNewConfig_MySQLPoolEnvOverrides(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("MYSQL_IDLE_CONNECTION", "15")
	t.Setenv("MYSQL_MAX_CONNECTION", "40")
	t.Setenv("MYSQL_MAX_LIFE_TIME_CONNECTION", "600")

	cfg, err := NewConfig()
	require.NoError(t, err)
	assert.Equal(t, 15, cfg.Mysql.IdleConnection)
	assert.Equal(t, 40, cfg.Mysql.MaxConnection)
	assert.Equal(t, 600, cfg.Mysql.MaxLifeTimeConnection)
}

func TestNewConfig_FrontendBaseURLOverride(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("SERVER_FRONTEND_BASE_URL", "https://app.example.com")

	cfg, err := NewConfig()
	require.NoError(t, err)
	assert.Equal(t, "https://app.example.com", cfg.Server.FrontendBaseURL)
}

func TestNewConfig_JWTDurations(t *testing.T) {
	setupTestEnv(t)

	cfg, err := NewConfig()
	require.NoError(t, err)
	assert.Equal(t, 15*time.Minute, cfg.JWT.AccessTokenDuration)
	assert.Equal(t, 24*time.Hour, cfg.JWT.RefreshTokenDuration)
}

func TestNewConfig_SecurityDefaults(t *testing.T) {
	setupTestEnv(t)

	cfg, err := NewConfig()
	require.NoError(t, err)

	assert.Equal(t, 5, cfg.Security.MaxLoginAttempts)
	assert.Equal(t, 30*time.Minute, cfg.Security.LockoutDuration)
}

func TestNewConfig_CircuitBreakerDefaults(t *testing.T) {
	setupTestEnv(t)

	cfg, err := NewConfig()
	require.NoError(t, err)

	assert.True(t, cfg.CircuitBreaker.Enabled)
	assert.Equal(t, uint32(5), cfg.CircuitBreaker.MaxRequests)
	assert.Equal(t, 60*time.Second, cfg.CircuitBreaker.Interval)
	assert.Equal(t, 30*time.Second, cfg.CircuitBreaker.Timeout)
}

func TestNewConfig_MetricsAuthValidation(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("METRICS_AUTH_ENABLED", "true")
	t.Setenv("METRICS_USERNAME", "")
	t.Setenv("METRICS_PASSWORD", "")

	_, err := NewConfig()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "metrics auth is enabled but username or password is missing")
}

func TestNewConfig_StrictEnvironmentRequiresMetricsAuth(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("SERVER_APP_ENV", "production")
	t.Setenv("METRICS_ENABLED", "true")
	t.Setenv("METRICS_AUTH_ENABLED", "false")

	_, err := NewConfig()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "metrics auth must be enabled outside local/test/dev environment")
}

func TestNewConfig_MetricsCredentialsEnvBinding(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("METRICS_AUTH_ENABLED", "true")
	t.Setenv("METRICS_USERNAME", "prometheus")
	t.Setenv("METRICS_PASSWORD", "secret")

	cfg, err := NewConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Metrics.AuthEnabled)
	assert.Equal(t, "prometheus", cfg.Metrics.Username)
	assert.Equal(t, "secret", cfg.Metrics.Password)
}

func TestNewConfig_TelemetryDefaults(t *testing.T) {
	setupTestEnv(t)

	cfg, err := NewConfig()
	require.NoError(t, err)
	assert.False(t, cfg.Telemetry.Enabled)
	assert.Equal(t, "go-clean-api", cfg.Telemetry.ServiceName)
	assert.Equal(t, "localhost:4317", cfg.Telemetry.CollectorURL)
}

func TestNewConfig_TelemetryEnvBinding(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("OTEL_ENABLED", "true")
	t.Setenv("OTEL_SERVICE_NAME", "casbin-api")
	t.Setenv("OTEL_COLLECTOR_URL", "jaeger:4317")

	cfg, err := NewConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Telemetry.Enabled)
	assert.Equal(t, "casbin-api", cfg.Telemetry.ServiceName)
	assert.Equal(t, "jaeger:4317", cfg.Telemetry.CollectorURL)
}

func TestNewConfig_TrustedProxiesParsing(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("SERVER_TRUSTED_PROXIES", "10.0.0.1, 10.0.0.2, 192.168.1.1")

	cfg, err := NewConfig()
	require.NoError(t, err)

	assert.Equal(t, []string{"10.0.0.1", "10.0.0.2", "192.168.1.1"}, cfg.Server.TrustedProxies)
}

func TestNewConfig_CORSOriginsParsing(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("CORS_ALLOWED_ORIGINS", "http://localhost:3000, https://example.com")

	cfg, err := NewConfig()
	require.NoError(t, err)

	assert.Equal(t, []string{"http://localhost:3000", "https://example.com"}, cfg.CORS.AllowedOrigins)
}

func TestNewConfig_StorageDrivers(t *testing.T) {
	setupTestEnv(t)

	cfg, err := NewConfig()
	require.NoError(t, err)

	assert.Equal(t, "local", cfg.Storage.Driver)
	assert.Equal(t, "./uploads", cfg.Storage.Local.RootPath)
}

// TestNewConfig_EnvOnlyKeysAreBound guards the whole class of bugs where a
// config field has no default and is therefore silently dropped by viper even
// though the environment variable is set.
func TestNewConfig_EnvOnlyKeysAreBound(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("SERVER_FRONTEND_BASE_URL", "https://app.example.com")
	t.Setenv("COOKIE_SECURE", "true")
	t.Setenv("REDIS_DIAL_TIMEOUT", "7s")
	t.Setenv("REDIS_READ_TIMEOUT", "8s")
	t.Setenv("REDIS_WRITE_TIMEOUT", "9s")

	cfg, err := NewConfig()
	require.NoError(t, err)

	assert.Equal(t, "https://app.example.com", cfg.Server.FrontendBaseURL)
	require.NotNil(t, cfg.Cookie.Secure, "COOKIE_SECURE was dropped by viper")
	assert.True(t, *cfg.Cookie.Secure)
	assert.Equal(t, 7*time.Second, cfg.Redis.DialTimeout)
	assert.Equal(t, 8*time.Second, cfg.Redis.ReadTimeout)
	assert.Equal(t, 9*time.Second, cfg.Redis.WriteTimeout)
}

func TestNewConfig_WorkerSchedulerToggle(t *testing.T) {
	t.Run("defaults to true", func(t *testing.T) {
		setupTestEnv(t)

		cfg, err := NewConfig()
		require.NoError(t, err)
		assert.True(t, cfg.Worker.SchedulerEnabled)
	})

	t.Run("can be disabled via WORKER_SCHEDULER_ENABLED", func(t *testing.T) {
		setupTestEnv(t)
		t.Setenv("WORKER_SCHEDULER_ENABLED", "false")

		cfg, err := NewConfig()
		require.NoError(t, err)
		assert.False(t, cfg.Worker.SchedulerEnabled)
	})
}
