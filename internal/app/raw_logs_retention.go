package app

import (
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/settings"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// newRawLogsRetention is the scheduled raw usage-log retention this instance
// runs (docs/deployment/usage-logs-retention.md): nil when the switch is off
// or the dialect does not partition usage_logs by month, since there is
// nothing it could do then. It is every edition's own loop: the DataLens
// aggregator that used to end each of its cycles with it is the commercial
// overlay's, which starts the aggregation in registerCommercialRoutes. The
// two keep what they shared — the switch (datalens.enabled, boot-pinned),
// the interval, and one cycle per interval across the fleet.
//
// The retention day counts hot-reload via runtime settings.
func newRawLogsRetention(db *gorm.DB, dia dialect.Dialect, rdb *redis.Client, cfg *config.Config, settingsProvider *settings.Provider) *service.RawLogsRetentionService {
	if !cfg.DataLens.Enabled {
		return nil
	}
	if dia.PartitionSupport() != dialect.PartitionNative {
		return nil
	}
	interval := service.DataLensAggInterval(cfg.DataLens)
	svc := service.NewRawLogsRetentionService(db, true, interval, cfg.DataLens.Retention)
	// A nil provider would be a non-nil interface holding a nil pointer: the
	// boot values serve until one is there.
	if settingsProvider != nil {
		svc.SetSettingsProvider(settingsProvider)
	}
	svc.SetScheduledRunLock(service.IntervalRunLock(rdb, "datalens:retention", interval))
	return svc
}
