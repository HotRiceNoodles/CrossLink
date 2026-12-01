// Package version exposes build metadata injected at compile time.
//
// All three variables are set via -ldflags, e.g.:
//
//	go build -ldflags "-X github.com/crosslink/internal/version.Version=v1.0.0" ./cmd/server
//
// CI (goreleaser) and the Makefile build target always inject them; the
// defaults below only appear in bare `go build`/`go run` invocations — except
// that a `go build` run inside a git checkout takes Commit from the revision
// it records by itself (`go run` and `go test` record none).
package version

import "runtime/debug"

var (
	// Version is the release version, derived from git tags (e.g. "v0.2.0").
	Version = "dev"

	// Commit is the short git hash the binary was built from.
	Commit = "none"

	// Date is the build date in RFC 3339 format (UTC).
	Date = "unknown"
)

// fromBuildInfo fills a Commit that -ldflags left at "none" from what "go build" records on its own
// when it runs inside a git checkout: vcs.revision, marked "-dirty" when the tree had uncommitted
// changes. Outside a checkout — a Docker build from an exported tree — there is nothing to read and
// the default stays; that is what the Dockerfile's VERSION / COMMIT build args are for.
func fromBuildInfo(info *debug.BuildInfo, commit string) string {
	if commit != "none" || info == nil {
		return commit
	}
	setting := func(key string) string {
		for _, s := range info.Settings {
			if s.Key == key {
				return s.Value
			}
		}
		return ""
	}
	rev := setting("vcs.revision")
	if rev == "" {
		return commit
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if setting("vcs.modified") == "true" {
		rev += "-dirty"
	}
	return rev
}

func init() {
	if info, ok := debug.ReadBuildInfo(); ok {
		Commit = fromBuildInfo(info, Commit)
	}
}

// String returns a human-readable build identifier, e.g.
// "v0.2.0+abc1234 (2026-10-06)".
func String() string {
	return Version + "+" + Commit + " (" + Date + ")"
}
