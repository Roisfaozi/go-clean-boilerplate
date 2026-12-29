package config

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/pkg/telemetry"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

const redisRESP2Protocol = 2

type silentLogger struct{}

func (l silentLogger) Printf(ctx context.Context, format string, v ...interface{}) {}

func NewRedisConfig(cfg *AppConfig, log *logrus.Logger) (*redis.Client, error) {
	// Silence redis internal logger in test mode to avoid handshake warnings
	if cfg.Server.AppEnv == defaultAppEnvTest || cfg.Server.AppEnv == defaultAppEnvTesting || testing.Testing() {
		redis.SetLogger(silentLogger{})
	}

	redisClient := redis.NewClient(&redis.Options{
		Addr:         cfg.Redis.Addr,
		Password:     cfg.Redis.Password,
		DB:           cfg.Redis.DB,
		PoolSize:     cfg.Redis.PoolSize,
		DialTimeout:  cfg.Redis.DialTimeout,
		ReadTimeout:  cfg.Redis.ReadTimeout,
		WriteTimeout: cfg.Redis.WriteTimeout,
		// Force RESP2 for compatibility across various environments and versions
		Protocol:        redisRESP2Protocol,
		DisableIdentity: true,
	})
	redisClient.AddHook(telemetry.NewRedisMetricsHook())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := redisClient.Ping(ctx).Err(); err != nil {
		_ = redisClient.Close()
		if log != nil {
			log.Errorf("Failed to connect to Redis: %v", err)
		}
		return nil, fmt.Errorf("failed to connect to redis: %w", err)
	}

	if log != nil {
		log.Infof("Redis connection established: %s", cfg.Redis.Addr)
	}

	return redisClient, nil
}
