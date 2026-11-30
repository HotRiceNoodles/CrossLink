package repository

import (
	"sync/atomic"
	"time"
)

// statsLoc is the timezone calendar-date filters are read in. It is the
// statistics timezone, so an audit log date range and a usage dashboard day
// cover the same 24 hours; the admin package pins it. nil means the process
// local zone, which is the default there too.
var statsLoc atomic.Pointer[time.Location]

// SetStatsLocation pins the zone calendar-date filters are read in. nil
// resets to the process local zone.
func SetStatsLocation(loc *time.Location) {
	statsLoc.Store(loc)
}

func statsLocation() *time.Location {
	if loc := statsLoc.Load(); loc != nil {
		return loc
	}
	return time.Local
}
