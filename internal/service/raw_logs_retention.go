package service

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/usagepart"
	"gorm.io/gorm"
)

// DataLensSettingsProvider supplies effective DataLens settings as the
// runtime settings hold them (satisfied by *settings.Provider). The raw
// usage-log retention reads its day count and export directory from it on
// every cycle; the DataLens aggregation — the commercial overlay's — reads
// the rest the same way.
type DataLensSettingsProvider interface {
	DataLens() config.DataLensConfig
}

// DataLensAggInterval is the configured aggregation interval; an hour when
// it is not set or does not parse. The raw usage-log retention is checked on
// the same interval: the two were one cycle until the aggregation moved to
// the commercial overlay.
func DataLensAggInterval(cfg config.DataLensConfig) time.Duration {
	interval, _ := time.ParseDuration(cfg.Agg.Interval)
	if interval <= 0 {
		return time.Hour
	}
	return interval
}

// rawLogsRetentionWarmup is how long after a start the raw usage logs are
// left alone even when their retention is set, and longer with a longer
// interval.
const rawLogsRetentionWarmup = 15 * time.Minute

// RawLogsRetentionService applies datalens.retention.raw_logs_days on a
// schedule: every month partition of usage_logs that lies entirely before
// the retention is exported, checked and dropped (internal/usagepart). It
// serves every edition. Until 2026-12-29 it was the last step of the
// DataLens aggregator's cycle; that aggregator is the commercial overlay's
// (Pro), so this part stands on its own and keeps what it shared with the
// aggregation: the switch (datalens.enabled), the interval, the warmup after
// a start, and one cycle per interval across the fleet.
type RawLogsRetentionService struct {
	// partitioned: usage_logs is a month-partitioned table on this
	// connection — the only kind a month can be dropped from.
	partitioned bool
	interval    time.Duration
	// rawLogsDays and exportDir are the boot values of the retention: 0 keeps
	// the rows for good; the directory is where the rows of a dropped month
	// are written first.
	rawLogsDays int
	exportDir   string
	// startedAt and retentionWarmup keep the retention out of the first
	// warmup after a start (see enforceRawLogsRetention).
	startedAt       time.Time
	retentionWarmup time.Duration
	// retentionWarned guards the one-shot warnings about a retention that is
	// set but cannot act.
	retentionWarned atomic.Bool
	// settings, when wired (SetSettingsProvider), supplies the day count and
	// the export directory per cycle (hot-reload via PUT /system/config);
	// nil ⇒ the boot values.
	settings DataLensSettingsProvider
	// scheduledRunLock, when set (SetScheduledRunLock), lets one replica in
	// the fleet run each scheduled cycle; nil ⇒ every replica runs its own,
	// as a single-instance deployment does.
	scheduledRunLock func(ctx context.Context) (release func(), ok bool)
	// enforce drops the months past the retention; the tests stand in for it.
	enforce func(ctx context.Context, days int, exportDir string) error
}

// NewRawLogsRetentionService builds the scheduled retention. cfg carries the
// boot values of datalens.retention; interval is how often it is checked.
func NewRawLogsRetentionService(db *gorm.DB, partitioned bool, interval time.Duration, cfg config.DataLensRetention) *RawLogsRetentionService {
	if interval <= 0 {
		interval = time.Hour
	}
	return &RawLogsRetentionService{
		partitioned:     partitioned,
		interval:        interval,
		rawLogsDays:     cfg.RawLogsDays,
		exportDir:       cfg.ExportDir,
		startedAt:       time.Now(),
		retentionWarmup: max(interval, rawLogsRetentionWarmup),
		enforce: func(ctx context.Context, days int, exportDir string) error {
			_, err := usagepart.EnforceRetention(ctx, db, time.Now(), days, exportDir)
			return err
		},
	}
}

// SetSettingsProvider wires the runtime settings source (optional).
func (s *RawLogsRetentionService) SetSettingsProvider(p DataLensSettingsProvider) {
	s.settings = p
}

// SetScheduledRunLock makes the scheduled cycles single-run across the
// fleet (service.IntervalRunLock).
func (s *RawLogsRetentionService) SetScheduledRunLock(lock func(ctx context.Context) (release func(), ok bool)) {
	s.scheduledRunLock = lock
}

// effRawLogsDays returns the effective retention in day counts: 0 keeps the
// raw usage_logs rows for good.
func (s *RawLogsRetentionService) effRawLogsDays() int {
	if s.settings != nil {
		return s.settings.DataLens().Retention.RawLogsDays
	}
	return s.rawLogsDays
}

// effExportDir is where the rows of a dropped month are written first.
func (s *RawLogsRetentionService) effExportDir() string {
	if s.settings != nil {
		return s.settings.DataLens().Retention.ExportDir
	}
	return s.exportDir
}

// Run starts the scheduled retention loop. Blocks until ctx is cancelled.
func (s *RawLogsRetentionService) Run(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.scheduledRunLock != nil {
				// One cycle per interval across the fleet: the lock is held
				// for the interval (its TTL, see IntervalRunLock), so a
				// replica ticking later in the same interval skips instead
				// of running its own.
				release, ok := s.scheduledRunLock(ctx)
				if !ok {
					continue
				}
				if err := s.runRetentionCycle(ctx); err != nil {
					release() // nothing was dropped: let another replica retry at its tick
				}
				continue
			}
			s.runRetentionCycle(ctx)
		}
	}
}

// runRetentionCycle is one scheduled pass. A retention that is not set does
// nothing, and one that cannot act is said once and is not an error.
func (s *RawLogsRetentionService) runRetentionCycle(ctx context.Context) error {
	days := s.effRawLogsDays()
	if days <= 0 {
		return nil
	}
	if err := s.enforceRawLogsRetention(ctx, days); err != nil {
		slog.Warn("raw usage-log retention failed", "raw_logs_days", days, "error", err)
		return err
	}
	return nil
}

// enforceRawLogsRetention applies raw_logs_days: every month partition of
// usage_logs that lies entirely past the retention is exported, checked and
// dropped. A retention that cannot act — below the minimum, no export
// directory, or a usage_logs that is not partitioned by month — is said once
// per process and is not an error: nothing was lost, and there is nothing
// the next cycle could do differently. So is the first warmup after a start,
// in which nothing is dropped at all.
func (s *RawLogsRetentionService) enforceRawLogsRetention(ctx context.Context, days int) error {
	// Not right after a start. An upgrade compares usage_logs' row count with
	// the one taken just before the new process started; a month whose
	// retention fell due in those minutes would show up there as rows lost.
	// A later cycle drops it.
	if time.Since(s.startedAt) < s.retentionWarmup {
		return nil
	}
	if days < usagepart.MinRetentionDays {
		if s.retentionWarned.CompareAndSwap(false, true) {
			slog.Warn("datalens retention: raw_logs_days is set but below the minimum; raw usage logs are kept",
				"raw_logs_days", days, "minimum", usagepart.MinRetentionDays)
		}
		return nil
	}
	if !s.partitioned {
		return nil
	}
	err := s.enforce(ctx, days, s.effExportDir())
	if errors.Is(err, usagepart.ErrNotPartitioned) || errors.Is(err, usagepart.ErrExportDir) {
		if s.retentionWarned.CompareAndSwap(false, true) {
			slog.Warn("datalens retention: raw_logs_days is set but no raw usage log is dropped", "raw_logs_days", days, "error", err)
		}
		return nil
	}
	return err
}
