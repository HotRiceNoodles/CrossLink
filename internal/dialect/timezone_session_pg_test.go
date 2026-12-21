package dialect

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verify POSIX fixed-offset timezone names emitted by cmd/server when
// time.Local is unnamed (e.g. Windows "Local") set the matching PostgreSQL
// session offset and cut date_trunc('day', ...) on the exact same day boundary
// as the Usage page's dayBucketExpr.
func TestPostgresSessionTimezone_POSIXFixedOffsets(t *testing.T) {
	dsn := os.Getenv("PG_TEST_DSN")
	if dsn == "" {
		t.Skip("需要显式提供 PG_TEST_DSN")
	}
	// 2026-12-01 17:00 UTC is 2026-12-02 01:00 in UTC+8 (Etc/GMT-8) and 2026-12-01 12:00 in UTC-5 (Etc/GMT+5).
	probeUTC := "2026-12-01 17:00:00+00"
	cases := []struct {
		pgTZ       string
		wantOffset int
		wantDay    string
	}{
		{"Etc/GMT-8", 8 * 3600, "2026-12-02"},
		{"Etc/GMT+5", -5 * 3600, "2026-12-01"},
		{"Etc/GMT+9", -9 * 3600, "2026-12-01"}, // 08:00 on Dec 1 (even past +08:00)
		{"UTC", 0, "2026-12-01"},
	}
	for _, tc := range cases {
		t.Run(tc.pgTZ, func(t *testing.T) {
			cfg := pgTestDBConfig()
			cfg.Timezone = tc.pgTZ
			d := NewPostgresDialect(cfg)
			db, err := d.InitDB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = d.Shutdown(db) })

			var gotOffset int
			require.NoError(t, db.Raw("SELECT EXTRACT(TIMEZONE FROM now())::int").Scan(&gotOffset).Error)
			assert.Equal(t, tc.wantOffset, gotOffset)

			var truncated time.Time
			require.NoError(t, db.Raw("SELECT date_trunc('day', CAST(? AS TIMESTAMPTZ))", probeUTC).Scan(&truncated).Error)
			inZone := truncated.In(time.FixedZone(tc.pgTZ, tc.wantOffset))
			assert.Equal(t, tc.wantDay, inZone.Format("2006-01-02"))
		})
	}
}
