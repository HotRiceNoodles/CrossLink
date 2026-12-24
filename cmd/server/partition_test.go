package main

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/crosslink/internal/usagepart"
	"github.com/stretchr/testify/assert"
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
	for m := usagepart.MonthOf(now.AddDate(0, -3, 0)); !m.After(usagepart.MonthOf(now.AddDate(0, 6, 0)).Time); m = m.Add(1) {
		months = append(months, m)
	}
	plain := usagepart.ConvertReport{
		Layout: usagepart.Layout{Exists: true},
		Rows:   1_234_567,
		From:   now.AddDate(0, -3, 0),
		Until:  now,
		Months: months,
	}
	converted := usagepart.ConvertReport{
		Layout: usagepart.Layout{Exists: true}, Swapped: true,
		Rows: 10, Copied: 10, Months: months,
	}
	kept, dropped := converted, converted
	kept.LegacyKept, dropped.LegacyKept = true, false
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
			[]string{"found a plain table", "1,234,567 rows", "created_at from 2026-09-23 12:00:00 to 2026-12-23 12:00:00",
				"month partitions: usage_logs_2026_09 … usage_logs_2027_06 (10)",
				"would replace the table with a partitioned one", "50000 at a time", "usage_logs_legacy would be kept"}},
		{"dry run, dropping the legacy table", plain, usagepart.ConvertOptions{DryRun: true, DropLegacy: true}, nil,
			[]string{"usage_logs_legacy would be dropped once every row is verified"}},
		{"stopped before the swap", usagepart.ConvertReport{Layout: usagepart.Layout{Exists: true}}, usagepart.ConvertOptions{}, errors.New("usage_logs is busy"),
			[]string{"usage_logs is a plain table and is left as it is"}},
		{"stopped halfway through the copy", usagepart.ConvertReport{Layout: usagepart.Layout{Exists: true}, Swapped: true, Rows: 10, Copied: 4, LegacyKept: true}, usagepart.ConvertOptions{}, errors.New("context canceled"),
			[]string{"stopped after copying 4 rows: context canceled", "takes every new row", "Run the command again to resume"}},
		{"done, legacy kept", kept, usagepart.ConvertOptions{}, nil,
			[]string{"copied 10 rows; every row of usage_logs_legacy is in usage_logs", "usage_logs_legacy is kept"}},
		{"done, legacy dropped", dropped, usagepart.ConvertOptions{DropLegacy: true}, nil,
			[]string{"usage_logs_legacy is dropped"}},
	} {
		var out bytes.Buffer
		writePartitionReport(&out, tc.rep, tc.opt, tc.stopped)
		for _, want := range tc.want {
			assert.Contains(t, out.String(), want, "%s: %q", tc.name, want)
		}
	}
}
