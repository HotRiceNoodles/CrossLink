package service

import (
	"sync/atomic"
	"time"
)

// statsLoc is the zone budget periods are cut in: the statistics timezone,
// which the admin package pins at startup (admin.SetStatsTimezone). A day,
// week or month of a budget is the same day, week or month the statistics
// dashboards count — it used to be the UTC one, so a daily limit reset at
// eight in the morning for a team on UTC+8, and the hourly calibration,
// summing the UTC period, raised a counter that was keyed another way.
//
// nil: UTC, as it always was for a process that never pinned a zone (tests,
// command-line tools).
var statsLoc atomic.Pointer[time.Location]

// SetStatsLocation pins the zone budget periods are cut in.
func SetStatsLocation(loc *time.Location) { statsLoc.Store(loc) }

func statsLocation() *time.Location {
	if loc := statsLoc.Load(); loc != nil {
		return loc
	}
	return time.UTC
}
