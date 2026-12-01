package version

import (
	"runtime/debug"
	"testing"
)

func TestFromBuildInfo(t *testing.T) {
	rev := "8e3216e8ad03a1449ee492e8190831182cc0cfff"
	cases := []struct {
		name   string
		info   *debug.BuildInfo
		commit string
		want   string
	}{
		{"no build info", nil, "none", "none"},
		{"built outside a checkout", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "-trimpath", Value: "true"}}}, "none", "none"},
		{"clean checkout", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: rev}, {Key: "vcs.modified", Value: "false"}}}, "none", "8e3216e8ad03"},
		{"checkout with uncommitted changes", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: rev}, {Key: "vcs.modified", Value: "true"}}}, "none", "8e3216e8ad03-dirty"},
		{"a value passed with -ldflags is kept", &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: rev}}}, "abc1234", "abc1234"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fromBuildInfo(c.info, c.commit); got != c.want {
				t.Fatalf("fromBuildInfo = %q, want %q", got, c.want)
			}
		})
	}
}
