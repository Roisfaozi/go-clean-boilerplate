package tasks

import (
	"encoding/json"
	"fmt"

	auditModel "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/audit/model"
)

const (
	TypeAuditLogCreate  = "audit_log:create"
	TypeAuditOutboxSync = "audit_log:outbox_sync"
	TypeAuditLogExport  = "audit_log:export"
)

func NewAuditOutboxSyncTask() *Task {
	return NewTask(TypeAuditOutboxSync, nil)
}

func NewAuditLogCreateTask(payload auditModel.CreateAuditLogRequest) (*Task, error) {
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal audit log payload: %w", err)
	}

	return NewTask(TypeAuditLogCreate, jsonPayload), nil
}

func NewAuditLogExportTask(payload auditModel.AuditLogExportPayload) (*Task, error) {
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal audit log export payload: %w", err)
	}

	return NewTask(TypeAuditLogExport, jsonPayload), nil
}
