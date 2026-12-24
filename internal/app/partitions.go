package app

import (
	"context"
	"time"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/usagepart"
	"gorm.io/gorm"
)

// renewUsageLogsPartitions keeps usage_logs' month partitions ahead of the
// gateway (internal/usagepart). On PostgreSQL the table is partitioned from
// the start; a plain one is left alone — converting it is the operator's
// `crosslink -partition-usage-logs`.
func renewUsageLogsPartitions(ctx context.Context, db *gorm.DB, dia dialect.Dialect) error {
	if dia.PartitionSupport() != dialect.PartitionNative {
		return nil
	}
	return usagepart.Renew(ctx, db, time.Now())
}
