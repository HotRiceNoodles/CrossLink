package main

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/usagepart"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The mode runs only when it is asked for by name, and a flag it does not
// know is a usage error — never a server start.
func TestPartitionUsageLogsCommand_RunsOnlyWhenAsked(t *testing.T) {
	for _, args := range [][]string{nil, {}, {"-rotate-encryption-key"}, {"-partition-usage-log"}, {"serve", "-partition-usage-logs"}} {
		handled, _ := partitionUsageLogsCommand(args)
		assert.False(t, handled, "%v", args)
	}
	handled, code := partitionUsageLogsCommand([]string{"-partition-usage-logs", "-no-such-flag"})
	assert.True(t, handled)
	assert.Equal(t, 2, code)
}

// What the command tells the operator, in each way a conversion can end.
func TestWritePartitionReport(t *testing.T) {
	now := time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC)
	months := make([]usagepart.Month, 0, 10)
	for m := (usagepart.Month{Year: 2026, Month: time.September}); !m.After(usagepart.Month{Year: 2027, Month: time.June}); m = m.Add(1) {
		months = append(months, m)
	}
	plain := usagepart.ConvertReport{
		Layout: usagepart.Layout{Exists: true},
		Rows:   1_234_567,
		From:   now.AddDate(0, -3, 0),
		Until:  now,
		Months: months,
		Zone:   "Asia/Shanghai",
	}
	converted := usagepart.ConvertReport{
		Layout: usagepart.Layout{Exists: true}, Swapped: true,
		Rows: 10, Copied: 10, Months: months, Zone: "Asia/Shanghai",
	}
	kept, dropped := converted, converted
	kept.LegacyKept, dropped.LegacyKept = true, false
	// A table a conversion already swapped, the old one still being copied from.
	resumed := usagepart.ConvertReport{
		Layout: usagepart.Layout{Exists: true, Partitioned: true, Legacy: true},
		Rows:   19_720, Copied: 9_870, LegacyKept: true, Months: months, Zone: "America/New_York",
	}
	for _, tc := range []struct {
		name    string
		rep     usagepart.ConvertReport
		opt     usagepart.ConvertOptions
		stopped error
		want    []string
	}{
		{"no table", usagepart.ConvertReport{}, usagepart.ConvertOptions{}, nil,
			[]string{"usage_logs: no such table"}},
		{"nothing to do", usagepart.ConvertReport{Layout: usagepart.Layout{Exists: true, Partitioned: true}, AlreadyDone: true}, usagepart.ConvertOptions{}, nil,
			[]string{"nothing is left to copy: nothing to do"}},
		{"dry run on a plain table", plain, usagepart.ConvertOptions{DryRun: true, BatchSize: 50000}, nil,
			[]string{"usage_logs: found a plain table\n  1,234,567 rows, created_at from 2026-09-23 12:00:00 to 2026-12-23 12:00:00\n",
				"month partitions: usage_logs_2026_09 … usage_logs_2027_06 (10)",
				"months would be cut in the time zone Asia/Shanghai",
				"would replace the table with a partitioned one", "50000 at a time", "usage_logs_legacy would be kept"}},
		{"dry run, dropping the legacy table", plain, usagepart.ConvertOptions{DryRun: true, DropLegacy: true}, nil,
			[]string{"usage_logs_legacy would be dropped once every row is verified"}},
		{"stopped before the swap", usagepart.ConvertReport{Layout: usagepart.Layout{Exists: true}}, usagepart.ConvertOptions{}, errors.New("usage_logs is busy"),
			[]string{"usage_logs is a plain table and is left as it is"}},
		{"stopped halfway through the copy", usagepart.ConvertReport{Layout: usagepart.Layout{Exists: true}, Swapped: true, Rows: 10, Copied: 4, LegacyKept: true}, usagepart.ConvertOptions{}, errors.New("context canceled"),
			[]string{"stopped after copying 4 rows: context canceled", "takes every new row", "Run the command again to resume"}},
		{"done, legacy kept", kept, usagepart.ConvertOptions{}, nil,
			[]string{"months cut in the time zone Asia/Shanghai",
				"copied 10 rows; every row of usage_logs_legacy is in usage_logs", "usage_logs_legacy is kept"}},
		{"done, legacy dropped", dropped, usagepart.ConvertOptions{DropLegacy: true}, nil,
			[]string{"usage_logs_legacy is dropped"}},
		{"a conversion that resumes reports the old table's rows", resumed, usagepart.ConvertOptions{BatchSize: 2}, nil,
			[]string{"with usage_logs_legacy still there\n  19,720 rows in usage_logs_legacy\n  month partitions:",
				"copied 9,870 rows; every row of usage_logs_legacy is in usage_logs"}},
		{"a dry run on a table a conversion left halfway", resumed, usagepart.ConvertOptions{DryRun: true}, nil,
			[]string{"with usage_logs_legacy still there\n  19,720 rows in usage_logs_legacy\n  month partitions:",
				"would copy the rows of usage_logs_legacy that are not in usage_logs yet"}},
	} {
		var out bytes.Buffer
		writePartitionReport(&out, tc.rep, tc.opt, tc.stopped)
		for _, want := range tc.want {
			assert.Contains(t, out.String(), want, "%s: %q", tc.name, want)
		}
	}
}

// countingLogger is a gorm logger that counts the statements it is asked
// about, and leaves the verdict on them to the logger under it.
type countingLogger struct {
	logger.Interface
	traced *atomic.Int32
}

func (l countingLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	l.traced.Add(1)
	l.Interface.Trace(ctx, begin, fc, err)
}

func (l countingLogger) LogMode(level logger.LogLevel) logger.Interface {
	return countingLogger{Interface: l.Interface.LogMode(level), traced: l.traced}
}

// The conversion command keeps the database layer's query logging out of its
// output: on the handle it opened, and on everything derived from it — which
// is what the conversion's own calls go through. Each batch is one long
// INSERT, so with the runtime logger every batch printed itself. The handle
// is a real one, opened the way the command opens its own. Not parallel:
// dialecttest.PG moves the working directory.
func TestQuietSQLLogging(t *testing.T) {
	db := dialecttest.PG(t, dialecttest.NoMigrate()).DB
	var traced atomic.Int32
	db.Logger = countingLogger{Interface: db.Logger, traced: &traced}

	var one int
	require.NoError(t, db.WithContext(context.Background()).Raw("SELECT 1").Scan(&one).Error)
	require.Positive(t, traced.Load(), "the runtime logger is asked about every statement")

	quietSQLLogging(db)
	require.NoError(t, db.WithContext(context.Background()).Raw("SELECT 1").Scan(&one).Error)
	require.NoError(t, db.WithContext(context.Background()).Transaction(func(tx *gorm.DB) error {
		return tx.Raw("SELECT 1").Scan(&one).Error
	}))
	assert.Equal(t, int32(1), traced.Load(), "nothing derived from the handle reaches the logger any more")
}
