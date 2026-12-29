package usecase

import (
	"context"

	"github.com/Roisfaozi/go-clean-boilerplate/pkg/tx"
)

type IEnforcer interface {
	WithContext(ctx context.Context) IEnforcer
	AddGroupingPolicy(params ...interface{}) (bool, error)
	AddPolicy(params ...interface{}) (bool, error)
	HasGroupingPolicy(params ...interface{}) (bool, error)
	HasPolicy(params ...interface{}) (bool, error)
	RemovePolicy(params ...interface{}) (bool, error)
	GetPolicy() ([][]string, error)
	GetFilteredPolicy(fieldIndex int, fieldValues ...string) ([][]string, error)
	UpdatePolicy(oldRule []string, newRule []string) (bool, error)
	GetRolesForUser(name string, domain ...string) ([]string, error)
	RemoveFilteredGroupingPolicy(fieldIndex int, fieldValues ...string) (bool, error)
	RemoveFilteredPolicy(fieldIndex int, fieldValues ...string) (bool, error)
	DeleteRole(role string) (bool, error)
	Enforce(params ...interface{}) (bool, error)
	GetUsersForRole(name string, domain ...string) ([]string, error)
	SavePolicy() error
	LoadPolicy() error
}

// PolicyUpdateNotifier publishes policy revision updates to distributed watchers after commit.
type PolicyUpdateNotifier interface {
	NotifyPolicyUpdated() error
}

// TransactionManagerProvider exposes a transaction manager backed by the enforcer's DB when available.
type TransactionManagerProvider interface {
	TransactionManager() tx.WithTransactionManager
}
