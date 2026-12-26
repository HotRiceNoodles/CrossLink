package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

// A day, week or month of a budget is cut in the statistics timezone, as the
// dashboards cut it. In UTC — the zone it was always cut in — a daily limit
// on UTC+8 reset at eight in the morning local, and a week turned over on a
// Sunday night instead of Monday morning.
func TestPeriodKeyIn_IsCutInTheGivenZone(t *testing.T) {
	t.Parallel()
	utc, shanghai, newYork := time.UTC, mustLoc(t, "Asia/Shanghai"), mustLoc(t, "America/New_York")
	// Friday 2026-12-25 20:30 UTC: the 25th in UTC and in New York, already
	// the 26th on UTC+8.
	fridayEvening := time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC)
	for _, tc := range []struct{ period, utc, shanghai, newYork string }{
		{"daily", "2026-12-25", "2026-12-26", "2026-12-25"},
		{"weekly", "2026-W52", "2026-W52", "2026-W52"},
		{"monthly", "2026-12", "2026-12", "2026-12"},
		{"some other period", "2026-12", "2026-12", "2026-12"},
	} {
		assert.Equal(t, tc.utc, periodKeyIn(tc.period, fridayEvening, utc), "%s in UTC", tc.period)
		assert.Equal(t, tc.shanghai, periodKeyIn(tc.period, fridayEvening, shanghai), "%s on UTC+8", tc.period)
		assert.Equal(t, tc.newYork, periodKeyIn(tc.period, fridayEvening, newYork), "%s on UTC-5", tc.period)
	}
	// Sunday 2026-12-27 20:30 UTC is still ISO week 52 in UTC; on UTC+8 it is
	// already Monday the 28th, in week 53.
	sundayEvening := time.Date(2026, 12, 27, 20, 30, 0, 0, time.UTC)
	assert.Equal(t, "2026-W52", periodKeyIn("weekly", sundayEvening, utc))
	assert.Equal(t, "2026-W53", periodKeyIn("weekly", sundayEvening, shanghai))
	// New Year's Eve 20:30 UTC is still December in UTC, and January on UTC+8.
	newYearsEve := time.Date(2026, 12, 31, 20, 30, 0, 0, time.UTC)
	assert.Equal(t, "2026-12", periodKeyIn("monthly", newYearsEve, utc))
	assert.Equal(t, "2027-01", periodKeyIn("monthly", newYearsEve, shanghai))
	assert.Equal(t, "2026-12-31", periodKeyIn("daily", newYearsEve, utc))
	assert.Equal(t, "2027-01-01", periodKeyIn("daily", newYearsEve, shanghai))
}

// The boundaries the calibration sums are the period the key names, in the
// same zone: a sum taken over another range was put on the counter.
func TestPeriodBoundariesIn_AreThePeriodTheKeyNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"UTC", "Asia/Shanghai", "America/New_York", "Europe/Berlin"} {
		loc := mustLoc(t, name)
		for _, at := range []time.Time{
			time.Date(2026, 12, 25, 20, 30, 0, 0, time.UTC),  // an ordinary evening
			time.Date(2026, 3, 29, 0, 30, 0, 0, time.UTC),    // around DST changes in Europe
			time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC),   //
			time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC), // the last second of the year
		} {
			for _, period := range []string{"daily", "weekly", "monthly"} {
				start, end := periodBoundariesIn(period, at, loc)
				assert.False(t, at.Before(start), "%s %s %s: the instant is after the start", name, at.Format(time.RFC3339), period)
				assert.True(t, at.Before(end), "%s %s %s: the instant is before the end", name, at.Format(time.RFC3339), period)
				assert.Equal(t, 0, start.Hour(), "%s %s: a period starts at midnight", name, period)
				key := periodKeyIn(period, at, loc)
				assert.Equal(t, key, periodKeyIn(period, start, loc), "%s %s %s: the start belongs to the period", name, period, at.Format(time.RFC3339))
				assert.NotEqual(t, key, periodKeyIn(period, end, loc), "%s %s %s: the end belongs to the next one", name, period, at.Format(time.RFC3339))
				assert.Equal(t, key, periodKeyIn(period, end.Add(-time.Nanosecond), loc), "%s %s: the last instant belongs to the period", name, period)
			}
		}
	}
}

// The zone the process pinned is the one both follow. Sets package state:
// no t.Parallel.
func TestPeriodKey_FollowsThePinnedZone(t *testing.T) {
	now := time.Now()
	assert.Equal(t, now.UTC().Format("2006-01-02"), PeriodKey("daily"), "a process that never pinned a zone cuts in UTC, as it always did")
	SetStatsLocation(mustLoc(t, "Asia/Shanghai"))
	defer SetStatsLocation(nil)
	assert.Equal(t, now.In(mustLoc(t, "Asia/Shanghai")).Format("2006-01-02"), PeriodKey("daily"))
	start, _ := periodBoundaries("daily")
	assert.Equal(t, "Asia/Shanghai", start.Location().String(), "the calibration sums the same zone")
}
