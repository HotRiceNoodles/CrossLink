package main

import (
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/stretchr/testify/assert"
)

func TestResolveEffectiveTimezone(t *testing.T) {
	// DB row wins.
	assert.Equal(t, "Asia/Shanghai", resolveEffectiveTimezone("Asia/Shanghai", "UTC"))
	// DB row absent → config value.
	assert.Equal(t, "UTC", resolveEffectiveTimezone("", "UTC"))
	// Both absent → local zone name, or POSIX fixed offset on the "Local" placeholder.
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	got := resolveEffectiveTimezoneAt("", "", time.Local, now)
	if name := localZoneName(); name != "" {
		assert.Equal(t, name, got)
	} else {
		_, offset := now.In(time.Local).Zone()
		assert.Equal(t, pgFixedOffsetZone(time.Local, now), got)
		if offset != 0 {
			assert.NotEmpty(t, got)
		}
	}
	// "Local" placeholder and invalid names never leak to the DSN.
	assert.Equal(t, "UTC", resolveEffectiveTimezone("Local", "UTC"))
	assert.Equal(t, "UTC", resolveEffectiveTimezone("Not/AZone", "UTC"))
	assert.Equal(t, "Asia/Shanghai", resolveEffectiveTimezone("Asia/Shanghai", ""))
}

func TestResolveEffectiveTimezoneAt_UnnamedLocalUsesPOSIXOffset(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		offsetSec int
		want      string
	}{
		{"UTC+8 (China)", 8 * 3600, "Etc/GMT-8"},
		{"UTC-5 (EST)", -5 * 3600, "Etc/GMT+5"},
		{"UTC+9 (JST)", 9 * 3600, "Etc/GMT-9"},
		{"UTC+5:30 (IST, sub-hour has no Etc/GMT)", 5*3600 + 30*60, ""},
		{"UTC", 0, "UTC"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loc := time.FixedZone("Local", tc.offsetSec)
			got := resolveEffectiveTimezoneAt("", "", loc, now)
			assert.Equal(t, tc.want, got)
			if got != "" {
				_, err := time.LoadLocation(got)
				assert.NoError(t, err, "GORM OptionAfterConnect requires a valid IANA zone for time.LoadLocation")
			}
			// Explicit DB row or config still wins over the unnamed local zone.
			assert.Equal(t, "Asia/Shanghai", resolveEffectiveTimezoneAt("Asia/Shanghai", "", loc, now))
			assert.Equal(t, "Europe/Berlin", resolveEffectiveTimezoneAt("", "Europe/Berlin", loc, now))
		})
	}
}

// A tool that works on the database outside the server — the conversion of
// usage_logs, whose months are cut in the statistics zone — finds that zone
// the way the server does. With no database to ask for the wizard's row the
// configured zone stands; with neither it is the process zone's, never a
// placeholder the database would reject.
func TestEffectiveStatsTimezone(t *testing.T) {
	assert.Equal(t, "America/New_York", effectiveStatsTimezone(&config.Config{
		Database: config.DatabaseConfig{Timezone: "America/New_York"},
	}), "no driver: the wizard's row cannot be read, the configured zone is used")
	assert.Equal(t, resolveEffectiveTimezone("", ""), effectiveStatsTimezone(&config.Config{}))
	assert.NotEqual(t, "Local", effectiveStatsTimezone(&config.Config{}))
}

func localZoneName() string {
	name := time.Local.String()
	if name == "" || name == "Local" {
		return ""
	}
	return name
}
