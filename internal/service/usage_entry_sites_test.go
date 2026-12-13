package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeSource(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	return filepath.Dir(path)
}

func TestUsageEntrySitesMissingAttribution(t *testing.T) {
	t.Parallel()

	t.Run("reports a builder that never hands off", func(t *testing.T) {
		t.Parallel()
		dir := writeSource(t, "a.go", `package p
func build() *UsageEntry { return &UsageEntry{} }
func buildQualified() any { return submit(&service.UsageEntry{}) }
`)
		missing := UsageEntrySitesMissingAttribution([]string{dir}, nil)
		require.Len(t, missing, 2, "the qualified and the bare literal are both sites")
	})

	t.Run("accepts each handoff", func(t *testing.T) {
		t.Parallel()
		dir := writeSource(t, "b.go", `package p
func a(c any, e *UsageEntry) { submitAttributedUsage(nil, c, &UsageEntry{}, nil) }
func b(c any) { AttributeUsage(c, &UsageEntry{}) }
func d(c any) { x := UsageAttribution(c); _ = x }
func e(a Attribution) any { return a.ApplyTo(&UsageEntry{}) }
`)
		require.Empty(t, UsageEntrySitesMissingAttribution([]string{dir}, nil))
	})

	t.Run("honours the exemption by file and function", func(t *testing.T) {
		t.Parallel()
		dir := writeSource(t, "worker.go", `package p
func Probe() *UsageEntry { return &UsageEntry{} }
func Other() *UsageEntry { return &UsageEntry{} }
`)
		missing := UsageEntrySitesMissingAttribution([]string{dir}, map[string]bool{"worker.go:Probe": true})
		require.Len(t, missing, 1)
		require.Contains(t, missing[0], "worker.go:3 Other")
	})

	t.Run("ignores tests and reports what it cannot parse", func(t *testing.T) {
		t.Parallel()
		dir := writeSource(t, "c.go", "package p\nfunc ok() {}\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "d_test.go"), []byte("package p\nfunc t() { _ = &UsageEntry{} }\n"), 0o644))
		require.Empty(t, UsageEntrySitesMissingAttribution([]string{dir}, nil))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "e.go"), []byte("not go source"), 0o644))
		missing := UsageEntrySitesMissingAttribution([]string{dir}, nil)
		require.Len(t, missing, 1)
		require.Contains(t, missing[0], "unparseable")
	})
}
