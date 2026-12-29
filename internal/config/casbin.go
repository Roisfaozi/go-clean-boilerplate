package config

import (
	"fmt"

	"github.com/Roisfaozi/go-clean-boilerplate/pkg/casbinadapter"
	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/persist"
	rediswatcher "github.com/casbin/redis-watcher/v2"
	"github.com/jmoiron/sqlx"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

// SyncedCasbinEnforcer wraps casbin.SyncedEnforcer with explicit policy-update
// publication for post-commit transactional policy changes.
type SyncedCasbinEnforcer struct {
	*casbin.SyncedEnforcer
	watcher persist.Watcher
}

// NotifyPolicyUpdated publishes a policy revision notification to the configured watcher.
func (e *SyncedCasbinEnforcer) NotifyPolicyUpdated() error {
	if e == nil || e.watcher == nil {
		return nil
	}
	return e.watcher.Update()
}

// NewCasbinEnforcer creates a thread-safe Casbin SyncedEnforcer using SQLXCasbinAdapter.
func NewCasbinEnforcer(cfg *AppConfig, db *sqlx.DB, log *logrus.Logger) (*SyncedCasbinEnforcer, error) {
	if !cfg.Casbin.Enabled {
		log.Info("Casbin is disabled.")
		return nil, nil
	}

	adapter := casbinadapter.NewSQLXCasbinAdapter(db)

	enforcer, err := casbin.NewSyncedEnforcer(cfg.Casbin.Model, adapter)
	if err != nil {
		return nil, fmt.Errorf("failed to create casbin synced enforcer: %w", err)
	}

	var watcher persist.Watcher
	if cfg.Casbin.Watcher.Enabled {
		w, err := rediswatcher.NewWatcher(cfg.Redis.Addr, rediswatcher.WatcherOptions{
			Channel:    cfg.Casbin.Watcher.Channel,
			IgnoreSelf: true,
			Options: redis.Options{
				Password: cfg.Redis.Password,
				DB:       cfg.Redis.DB,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create casbin redis watcher: %w", err)
		}
		if err := enforcer.SetWatcher(w); err != nil {
			return nil, fmt.Errorf("failed to set casbin watcher: %w", err)
		}
		if err := w.SetUpdateCallback(rediswatcher.DefaultUpdateCallback(enforcer)); err != nil {
			return nil, fmt.Errorf("failed to set casbin watcher callback: %w", err)
		}
		watcher = w
		log.Info("Casbin Redis watcher initialized.")
	}

	if err := enforcer.LoadPolicy(); err != nil {
		return nil, fmt.Errorf("failed to load casbin policy: %w", err)
	}
	log.Info("Casbin synced enforcer initialized and policies loaded.")

	return &SyncedCasbinEnforcer{
		SyncedEnforcer: enforcer,
		watcher:        watcher,
	}, nil
}
