package pgscratch

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

func TestFromEnv(t *testing.T) {
	t.Setenv("PG_TEST_HOST", "pg.example")
	t.Setenv("PG_TEST_PORT", "6543")
	t.Setenv("PG_TEST_USER", "u")
	t.Setenv("PG_TEST_PASSWORD", "p w")
	t.Setenv("PG_TEST_DBNAME", "named")
	t.Setenv("PG_TEST_SSLMODE", "require")
	t.Setenv("PG_TEST_TIMEZONE", "")

	got := FromEnv()
	if got.Host != "pg.example" || got.Port != 6543 || got.User != "u" || got.Password != "p w" {
		t.Fatalf("connection = %+v", got)
	}
	if got.DBName != "named" || got.SSLMode != "require" || got.Timezone != "UTC" {
		t.Fatalf("database = %+v", got)
	}
	if want := "postgres://u:p%20w@pg.example:6543/named?sslmode=require"; got.url(got.DBName) != want {
		t.Fatalf("url = %q, want %q", got.url(got.DBName), want)
	}
}

// The database a test gets is empty, is its own (never PG_TEST_DBNAME's), and
// is reachable through its URL.
func TestNew(t *testing.T) {
	t.Setenv("PG_TEST_DBNAME", "never_this_one")
	s := New(t)

	if !strings.HasPrefix(s.Name, "cl_test_") || s.Name == s.Config.DBName {
		t.Fatalf("scratch database named %q", s.Name)
	}
	db, err := sql.Open("postgres", s.URL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var name string
	var tables int
	if err := db.QueryRowContext(ctx, "SELECT current_database()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != s.Name {
		t.Fatalf("connected to %q, want %q", name, s.Name)
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public'").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 0 {
		t.Fatalf("%d tables in a scratch database", tables)
	}
}
