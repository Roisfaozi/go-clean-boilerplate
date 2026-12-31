package setup

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/config"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/modules/permission/usecase"
	"github.com/Roisfaozi/go-clean-boilerplate/internal/worker"
	_ "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
	redisContainer "github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/wait"
)

var (
	mysqlC    *mysql.MySQLContainer
	redisC    *redisContainer.RedisContainer
	natsC     testcontainers.Container
	globalDB  *sqlx.DB
	globalRDB *redis.Client
	globalNC  *nats.Conn
	globalJS  jetstream.JetStream
	mysqlAddr string
	redisAddr string
	natsURL   string
	initOnce  sync.Once
)

const (
	TestS3AccessKey = "casbin-test-access"
	TestS3SecretKey = "casbin-test-secret"
)

type TestEnvironment struct {
	DB        *sqlx.DB
	SQLXDB    *sqlx.DB
	Redis     *redis.Client
	NATS      *nats.Conn
	JetStream jetstream.JetStream
	Enforcer  usecase.IEnforcer
	Logger    *logrus.Logger
	Ctx       context.Context
	MySQLAddr string
	RedisAddr string
	NATSURL   string
	S3URL     string
	S3Bucket  string
	Closers   []func()
}

// PurgeWorkerStreams clears active jobs, DLQ records, and unique dedupe keys so each test starts cleanly.
func (env *TestEnvironment) PurgeWorkerStreams(t *testing.T) {
	t.Helper()
	if env == nil || env.JetStream == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	kv, err := worker.EnsureTopology(ctx, env.JetStream)
	require.NoError(t, err)

	if jobsStream, err := env.JetStream.Stream(ctx, worker.JobsStreamName); err == nil {
		require.NoError(t, jobsStream.Purge(ctx))
	}
	if dlqStream, err := env.JetStream.Stream(ctx, worker.DLQStreamName); err == nil {
		require.NoError(t, dlqStream.Purge(ctx))
	}
	if keys, err := kv.Keys(ctx); err == nil {
		for _, k := range keys {
			_ = kv.Purge(ctx, k)
		}
	}
}

func (env *TestEnvironment) StartWorker(processor interface {
	Start() error
	Shutdown()
}) {
	go func() {
		if err := processor.Start(); err != nil {
			env.Logger.Errorf("Failed to start worker in test: %v", err)
		}
	}()
	env.AddCloser(processor.Shutdown)
}

func (env *TestEnvironment) AddCloser(closer func()) {
	env.Closers = append(env.Closers, closer)
}

func (env *TestEnvironment) Cleanup() {
	for i := len(env.Closers) - 1; i >= 0; i-- {
		env.Closers[i]()
	}
}

func SetupRustFS(t *testing.T, ctx context.Context) (string, string) {
	bucket := "test-bucket"
	// Ensure we wait for both the port and a successful response from health check or similar
	req := testcontainers.ContainerRequest{
		Image:        "rustfs/rustfs:latest",
		ExposedPorts: []string{"9000/tcp"},
		Env: map[string]string{
			"RUSTFS_ACCESS_KEY":     TestS3AccessKey,
			"RUSTFS_SECRET_KEY":     TestS3SecretKey,
			"RUSTFS_CONSOLE_ENABLE": "true",
			"RUSTFS_VOLUMES":        "/data",
		},
		WaitingFor: wait.ForListeningPort("9000/tcp").WithStartupTimeout(60 * time.Second),
	}

	rustfsC, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		t.Skipf("Skipping: Failed to start RustFS: %v", err)
		return "", ""
	}

	t.Cleanup(func() {
		_ = rustfsC.Terminate(ctx)
	})

	host, err := rustfsC.Host(ctx)
	require.NoError(t, err)

	p, err := rustfsC.MappedPort(ctx, "9000/tcp")
	require.NoError(t, err)

	s3URL := fmt.Sprintf("http://%s:%s", host, p.Port())

	return s3URL, bucket
}

func SetupIntegrationEnvironment(t *testing.T) *TestEnvironment {
	ctx := context.Background()
	logger := logrus.New()
	logger.SetOutput(io.Discard) // Create a cleaner test output
	logger.SetLevel(logrus.FatalLevel)

	initOnce.Do(func() {
		var err error
		// logger.Info("🐳 Starting Shared Integration Containers...") // Suppressed

		if !IsDockerAvailable() {
			_ = fmt.Errorf("docker not available")
			return
		}

		mysqlC, err = mysql.Run(ctx,
			"mysql:lts",
			mysql.WithDatabase("test_db"),
			mysql.WithUsername("test"),
			mysql.WithPassword("test"),
			testcontainers.WithWaitStrategy(
				wait.ForLog("port: 3306  MySQL Community Server").
					WithStartupTimeout(60*time.Second),
			),
		)
		if err != nil {
			t.Skipf("Skipping integration tests: Docker environment not available or failed to start: %v", err)
			return
		}

		redisC, err = redisContainer.Run(ctx,
			"redis:7.2-alpine",
			testcontainers.WithWaitStrategy(
				wait.ForLog("Ready to accept connections").
					WithStartupTimeout(30*time.Second),
			),
		)
		if err != nil {
			panic(fmt.Sprintf("Failed to start Redis: %v", err))
		}

		natsC, err = testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image:        "nats:2.11-alpine",
				Cmd:          []string{"-js", "-m", "8222"},
				ExposedPorts: []string{"4222/tcp", "8222/tcp"},
				WaitingFor:   wait.ForHTTP("/healthz").WithPort("8222/tcp").WithStartupTimeout(30 * time.Second),
			},
			Started: true,
		})
		if err != nil {
			panic(fmt.Sprintf("Failed to start NATS: %v", err))
		}

		mysqlAddr, err = mysqlC.ConnectionString(ctx)
		if err != nil {
			panic(err)
		}

		mysqlAddr = mysqlAddr + "?parseTime=true&multiStatements=true&charset=utf8mb4"
		globalDB, err = connectWithRetry(mysqlAddr, 5)
		if err != nil {
			panic(err)
		}

		redisAddr, err = redisC.Endpoint(ctx, "")
		if err != nil {
			panic(err)
		}
		globalRDB = redis.NewClient(&redis.Options{
			Addr:            redisAddr,
			Protocol:        3,
			DisableIdentity: true, // Suppress maint_notifications handshake error
		})

		natsHost, err := natsC.Host(ctx)
		if err != nil {
			panic(err)
		}
		natsPort, err := natsC.MappedPort(ctx, "4222/tcp")
		if err != nil {
			panic(err)
		}
		natsURL = fmt.Sprintf("nats://%s:%s", natsHost, natsPort.Port())
		globalNC, err = nats.Connect(natsURL)
		if err != nil {
			panic(fmt.Sprintf("Failed to connect to NATS: %v", err))
		}
		globalJS, err = jetstream.New(globalNC)
		if err != nil {
			panic(fmt.Sprintf("Failed to init JetStream: %v", err))
		}
		if _, err := worker.EnsureTopology(ctx, globalJS); err != nil {
			panic(fmt.Sprintf("Failed to ensure NATS worker topology: %v", err))
		}

		RunMigrations(nil, globalDB)
	})

	if globalDB == nil {
		t.Skip("Skipping integration tests: Database not initialized (likely due to missing Docker)")
		return nil
	}

	require.NotNil(t, globalDB, "Database should be initialized")
	require.NotNil(t, globalRDB, "Redis should be initialized")
	require.NotNil(t, globalNC, "NATS should be initialized")
	require.NotNil(t, globalJS, "JetStream should be initialized")

	CleanupDatabase(t, globalDB)
	_ = globalRDB.FlushDB(ctx).Err()
	SeedTestData(t, globalDB)
	enforcer := SetupCasbin(t, globalDB, logger)

	return &TestEnvironment{
		DB:        globalDB,
		SQLXDB:    globalDB,
		Redis:     globalRDB,
		NATS:      globalNC,
		JetStream: globalJS,
		Enforcer:  enforcer,
		Logger:    logger,
		Ctx:       ctx,
		MySQLAddr: mysqlAddr,
		RedisAddr: redisAddr,
		NATSURL:   natsURL,
	}
}

func connectWithRetry(connStr string, maxRetries int) (*sqlx.DB, error) {
	var db *sqlx.DB
	var err error

	for i := 0; i < maxRetries; i++ {
		db, err = sqlx.Open("mysql", connStr)
		if err == nil {
			err = db.Ping()
			if err == nil {
				return db, nil
			}
			_ = db.Close()
		}
		time.Sleep(time.Second * 1)
	}
	return nil, fmt.Errorf("failed to connect after %d retries: %w", maxRetries, err)
}

func SetupCasbin(t *testing.T, db *sqlx.DB, logger *logrus.Logger) usecase.IEnforcer {
	// Ensure config path is correct relative to integration tests
	cfg := &config.AppConfig{
		Casbin: config.CasbinConfig{
			Enabled: true,
			Model:   "../../../internal/config/casbin_model.conf",
			Watcher: config.WatcherConfig{Enabled: false},
		},
	}
	enforcer, err := config.NewCasbinEnforcer(cfg, db, logger)
	require.NoError(t, err, "Failed to setup Casbin enforcer")
	return usecase.NewTransactionalEnforcer(enforcer, cfg.Casbin.Model)
}

func SetupRedisContainer(ctx context.Context) (*redisContainer.RedisContainer, string, error) {
	redisC, err := redisContainer.Run(ctx,
		"redis:7.2-alpine",
		testcontainers.WithWaitStrategy(
			wait.ForLog("Ready to accept connections").
				WithStartupTimeout(30*time.Second),
		),
	)
	if err != nil {
		return nil, "", err
	}

	p, err := redisC.MappedPort(ctx, "6379")
	if err != nil {
		return nil, "", err
	}

	return redisC, p.Port(), nil
}

func IsDockerAvailable() bool {
	cmd := exec.Command("docker", "ps")
	if err := cmd.Run(); err != nil {
		return false
	}
	return true
}
