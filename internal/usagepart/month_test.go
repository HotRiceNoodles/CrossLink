package usagepart

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A UTC calendar month, named and bounded the way the partitions are.
func TestMonth(t *testing.T) {
	t.Parallel()
	m := MonthOf(time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC))
	assert.Equal(t, "usage_logs_2026_12", m.Partition())
	assert.Equal(t, "2026-12-01 00:00:00 +0000 UTC", m.String())
	assert.Equal(t, "2027-01-01 00:00:00 +0000 UTC", m.End().String())
	assert.Equal(t, "usage_logs_2027_02", m.Add(2).Partition())
	assert.Equal(t, "usage_logs_2025_11", m.Add(-13).Partition())

	// Cut in UTC whatever zone the instant came in: half past midnight on the
	// first in Shanghai is still the month before in UTC.
	shanghai := time.FixedZone("CST", 8*3600)
	assert.Equal(t, "usage_logs_2026_12", MonthOf(time.Date(2027, time.January, 1, 0, 30, 0, 0, shanghai)).Partition())

	back, ok := monthPartitionOf("usage_logs_2027_03")
	require.True(t, ok)
	assert.Equal(t, "2027-03-01 00:00:00 +0000 UTC", back.String())
	for _, name := range []string{
		"", "usage_logs_default", "usage_logs_2027_3", "usage_logs_27_03",
		"usage_logs_2027_13", "usage_logs_2027_00", "mcp_tool_call_logs_2027_03", "usage_logs_2027_03_copy",
	} {
		_, ok := monthPartitionOf(name)
		assert.False(t, ok, "%q", name)
	}
}

// The oldest month a conversion makes ready, and the newest.
func TestMonthsFor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC)

	// No rows: what the renewal keeps.
	first, last := monthsFor(extent{}, now)
	assert.Equal(t, "usage_logs_2026_11", first.Partition())
	assert.Equal(t, "usage_logs_2027_06", last.Partition())

	// Old rows reach back to their own month; future rows get three months
	// past theirs.
	first, last = monthsFor(extent{
		from:  time.Date(2025, time.February, 7, 0, 0, 0, 0, time.UTC),
		until: time.Date(2027, time.May, 9, 0, 0, 0, 0, time.UTC),
	}, now)
	assert.Equal(t, "usage_logs_2025_02", first.Partition())
	assert.Equal(t, "usage_logs_2027_08", last.Partition())

	// A row stamped decades away by a broken clock does not become thousands
	// of empty partitions: twenty years back and ahead is the limit.
	first, last = monthsFor(extent{
		from:  time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC),
		until: time.Date(9999, time.December, 31, 0, 0, 0, 0, time.UTC),
	}, now)
	assert.Equal(t, "usage_logs_2006_12", first.Partition())
	assert.Equal(t, "usage_logs_2046_12", last.Partition())
	assert.Len(t, monthsBetween(first, last), 2*monthsLimit+1)
}

// A name the legacy table keeps its indexes and constraints under: short
// names take a suffix, a name too long for the database keeps its beginning.
func TestLegacyName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "usage_logs_pkey_legacy", legacyName("usage_logs_pkey"))
	assert.Equal(t, "idx_usage_logs_event_id_legacy", legacyName("idx_usage_logs_event_id"))

	long := legacyName("idx_usage_logs_" + strings.Repeat("x", 60))
	assert.LessOrEqual(t, len(long), 63)
	assert.True(t, strings.HasPrefix(long, "idx_usage_logs_x"), long)
	assert.Equal(t, "_legacy_", long[len(long)-16:len(long)-8])
	// Two long names that differ only at their end stay apart.
	other := legacyName("idx_usage_logs_" + strings.Repeat("x", 59) + "y")
	assert.NotEqual(t, long, other)
}
