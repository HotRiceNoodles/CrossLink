package app

import (
	"context"

	"github.com/crosslink/internal/dialect"
	"gorm.io/gorm"
)

// usageLogsPartitionHorizon is how many months of usage_logs partitions the
// renewal keeps ahead, the current month counted as the first.
const usageLogsPartitionHorizon = 6

// renewUsageLogsPartitions extends usage_logs' monthly partitions when the
// table is partitioned; a plain table is left alone (converting it is the
// operator's `crosslink migrate-partition`). The conversion builds partitions
// only a few months past the data it converted, and nothing extended them:
// past that every row landed in the default partition, where queries cannot
// prune by time and no month can ever be dropped whole.
func renewUsageLogsPartitions(ctx context.Context, db *gorm.DB, dia dialect.Dialect) error {
	if dia.PartitionSupport() != dialect.PartitionNative {
		return nil
	}
	var relkind string
	if err := db.WithContext(ctx).Raw("SELECT relkind FROM pg_class WHERE relname = 'usage_logs'").Scan(&relkind).Error; err != nil {
		return err
	}
	if relkind != "p" {
		return nil
	}
	return dia.EnsureMonthlyPartitions(ctx, db, "usage_logs", usageLogsPartitionHorizon)
}
