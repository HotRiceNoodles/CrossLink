package usagepart

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A calendar month, named the way its partition is. Where it starts is the
// calendar's say (TestCalendar, against PostgreSQL).
func TestMonth(t *testing.T) {
	t.Parallel()
	m := Month{Year: 2026, Month: time.December}
	assert.Equal(t, "usage_logs_2026_12", m.Partition())
	assert.Equal(t, "usage_logs_2027_02", m.Add(2).Partition())
	assert.Equal(t, "usage_logs_2025_11", m.Add(-13).Partition())
	assert.Equal(t, m, m.Add(12).Add(-12), "a year either way")
	assert.True(t, m.Before(m.Add(1)))
	assert.True(t, m.After(m.Add(-1)))
	assert.False(t, m.Before(m))

	back, ok := monthPartitionOf("usage_logs_2027_03")
	require.True(t, ok)
	assert.Equal(t, Month{Year: 2027, Month: time.March}, back)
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
	now := Month{Year: 2026, Month: time.December}

	// No rows: what the renewal keeps.
	first, last := monthsFor(Month{}, Month{}, now)
	assert.Equal(t, "usage_logs_2026_11", first.Partition())
	assert.Equal(t, "usage_logs_2027_06", last.Partition())

	// Old rows reach back to their own month; future rows get three months
	// past theirs.
	first, last = monthsFor(Month{Year: 2025, Month: time.February}, Month{Year: 2027, Month: time.May}, now)
	assert.Equal(t, "usage_logs_2025_02", first.Partition())
	assert.Equal(t, "usage_logs_2027_08", last.Partition())

	// A row stamped decades away by a broken clock does not become thousands
	// of empty partitions: twenty years back and ahead is the limit.
	first, last = monthsFor(Month{Year: 1900, Month: time.January}, Month{Year: 9999, Month: time.December}, now)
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
