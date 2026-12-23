package dialect

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUtcMonthStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"2027-01-19T08:30:00Z", "2027-01-01T00:00:00Z"},
		{"2026-12-31T23:59:59Z", "2026-12-01T00:00:00Z"},
		// Half past midnight on January 1 in Shanghai is still December in UTC.
		{"2027-01-01T00:30:00+08:00", "2026-12-01T00:00:00Z"},
	} {
		in, err := time.Parse(time.RFC3339, tc.in)
		require.NoError(t, err)
		assert.Equal(t, tc.want, utcMonthStart(in).Format(time.RFC3339), "%s", tc.in)
	}
}

// monthPartitionName is what EnsureMonthlyPartitions calls the partition of a
// month.
func monthPartitionName(table string, month time.Time) string {
	return fmt.Sprintf("%s_%d_%02d", table, month.Year(), month.Month())
}

// On a real server: every partition the renewal creates covers exactly the
// month it is named for, however late in the month it runs, so a row on
// a month's first day has a partition of its own and does not fall into the
// default one. The row is written as a clock time without a zone, which the
// server reads in the session's — the same zone as the bounds — so the test
// holds whatever that zone is.
func TestEnsureMonthlyPartitions_CoverWholeMonths(t *testing.T) {
	dia, db := scratchPG(t)
	ctx := context.Background()
	require.NoError(t, db.Exec(`CREATE TABLE part_src (id bigint, created_at timestamptz NOT NULL DEFAULT now()) PARTITION BY RANGE (created_at)`).Error)

	require.NoError(t, dia.EnsureMonthlyPartitions(ctx, db, "part_src", 3))

	first := utcMonthStart(time.Now())
	for i := 0; i < 3; i++ {
		from := first.AddDate(0, i, 0)
		var bound string
		require.NoError(t, db.Raw("SELECT pg_get_expr(relpartbound, oid) FROM pg_class WHERE relname = ?", monthPartitionName("part_src", from)).Scan(&bound).Error)
		assert.True(t, strings.Contains(bound, "FROM ('"+from.Format("2006-01-02")), "%s: %s", monthPartitionName("part_src", from), bound)
	}

	// Noon on the first day of the month two ahead.
	two := first.AddDate(0, 2, 0)
	require.NoError(t, db.Exec("INSERT INTO part_src (created_at) VALUES ('"+two.Format("2006-01-02")+" 12:00:00')").Error)
	var landing string
	require.NoError(t, db.Raw("SELECT tableoid::regclass::text FROM part_src").Scan(&landing).Error)
	assert.Equal(t, monthPartitionName("part_src", two), landing)

	// Renewing again adds nothing and changes nothing.
	require.NoError(t, dia.EnsureMonthlyPartitions(ctx, db, "part_src", 3))
	var children int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhparent WHERE c.relname = 'part_src'").Scan(&children).Error)
	assert.EqualValues(t, 4, children, "three months and the default partition")
}
