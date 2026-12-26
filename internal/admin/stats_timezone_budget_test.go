package admin

import (
	"testing"
	"time"

	"github.com/crosslink/internal/service"
)

// Pinning the statistics timezone pins the budget periods with it: a day of
// a budget limit is the day the statistics count. Sets the zone of two
// packages: no t.Parallel.
func TestSetStatsTimezone_AlsoPinsBudgetPeriods(t *testing.T) {
	defer SetStatsTimezone("")
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}

	SetStatsTimezone("Asia/Shanghai")
	today := time.Now()
	if got, want := service.PeriodKey("daily"), today.In(shanghai).Format("2006-01-02"); got != want {
		t.Errorf("with the statistics on Asia/Shanghai the budget day is %q, want %q", got, want)
	}
	if got, want := service.PeriodKey("monthly"), today.In(shanghai).Format("2006-01"); got != want {
		t.Errorf("budget month = %q, want %q", got, want)
	}

	// No zone configured: the statistics follow the process zone, and so do
	// the budgets.
	SetStatsTimezone("")
	if got, want := service.PeriodKey("daily"), today.In(time.Local).Format("2006-01-02"); got != want {
		t.Errorf("with no zone configured the budget day is %q, want the process zone's %q", got, want)
	}
}
