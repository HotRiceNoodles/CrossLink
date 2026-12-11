package dialecttest

import (
	"context"
	"testing"
)

// The expressions are what the queries of ~190 SQLite-backed unit tests are
// built from; a change here is a change in what they execute.
func TestSQLiteSQLHelpers(t *testing.T) {
	d := SQLite()

	for _, tt := range []struct {
		name string
		got  string
		want string
	}{
		{"DateTrunc day", d.DateTrunc("day", "created_at"), "DATE(created_at)"},
		{"DateTrunc hour", d.DateTrunc("hour", "created_at"), "strftime('%Y-%m-%d %H:00:00', created_at)"},
		{"DateFormat", d.DateFormat("created_at", "%Y-%m"), "strftime('%Y-%m', created_at)"},
		{"ILike", d.ILike("name", "?"), "name LIKE ?"},
		{"JSONMergePatch", d.JSONMergePatch("extra_config", "'{\"key\":\"val\"}'"), "json_patch(COALESCE(extra_config, '{}'), '{\"key\":\"val\"}')"},
		{"ConditionalCount", d.ConditionalCount("status", "'success'"), "SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END)"},
		{"ConditionalSum", d.ConditionalSum("status = 'success'"), "SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END)"},
		{"ConditionalSumCol", d.ConditionalSumCol("cost", "status = 'success'"), "COALESCE(SUM(CASE WHEN status = 'success' THEN COALESCE(cost, 0) ELSE 0 END), 0)"},
		{"ConditionalCountWhere", d.ConditionalCountWhere("status = 'success'"), "COALESCE(SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END), 0)"},
		{"CastFloat", d.CastFloat("SUM(duration)"), "CAST(SUM(duration) AS DOUBLE)"},
	} {
		if tt.got != tt.want {
			t.Errorf("%s = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

// Connecting to, migrating or locking a database is product behaviour, and the
// product has no SQLite: these must not look like they work.
func TestSQLiteLifecycleMethodsPanic(t *testing.T) {
	d := SQLite()

	for name, call := range map[string]func(){
		"MigrationDir":            func() { _ = d.MigrationDir() },
		"RunMigrations":           func() { _ = d.RunMigrations(context.TODO()) },
		"AcquireMigrationLock":    func() { _, _ = d.AcquireMigrationLock() },
		"EnsureMonthlyPartitions": func() { _ = d.EnsureMonthlyPartitions(context.TODO(), nil, "", 0) },
		"InitDB":                  func() { _, _ = d.InitDB() },
		"Shutdown":                func() { _ = d.Shutdown(nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			call()
		}()
	}
}
