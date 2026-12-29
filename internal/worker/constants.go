package worker

import "time"

const (
	queueNameCritical             = "critical"
	queueNameDefault              = "default"
	queueNameLow                  = "low"
	schedulerLocationName         = "Asia/Jakarta"
	cleanupScheduleEvery6h        = "@every 6h"
	cleanupScheduleDaily3am       = "0 3 * * *"
	pruneAuditScheduleWeekly4am   = "0 4 * * 0"
	outboxSyncScheduleEvery5s     = "@every 5s"
	cleanupExpiredTokensUniqueTTL = 5 * time.Hour
	cleanupSoftDeletedUniqueTTL   = 23 * time.Hour
	pruneAuditLogsUniqueTTL       = 6 * 24 * time.Hour
	outboxSyncUniqueTTL           = 4 * time.Second
)
