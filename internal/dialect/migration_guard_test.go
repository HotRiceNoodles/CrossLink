package dialect

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
)

// stubDriver implements the minimum migrate.Driver surface needed by
// Migrate.Version(); Run/Drop are never invoked because skipForeignSchemaVersion
// only reads state.
type stubDriver struct {
	version uint
	dirty   bool
	err     error
	forced  []int // records SetVersion calls (Force)
}

func (d *stubDriver) Close() error                             { return nil }
func (d *stubDriver) Open(url string) (database.Driver, error) { return d, nil }
func (d *stubDriver) Lock() error                              { return nil }
func (d *stubDriver) Unlock() error                            { return nil }
func (d *stubDriver) Run(io.Reader) error                      { return nil }
func (d *stubDriver) Drop() error                              { return nil }
func (d *stubDriver) SetVersion(version int, dirty bool) error {
	d.forced = append(d.forced, version)
	return nil
}
func (d *stubDriver) Version() (int, bool, error) {
	if d.err != nil {
		return 0, false, d.err
	}
	return int(d.version), d.dirty, nil
}

func writeChain(t *testing.T, versions ...uint) string {
	t.Helper()
	dir := t.TempDir()
	for _, v := range versions {
		base := filepath.Join(dir, migrateVersionName(v))
		if err := os.WriteFile(base+".up.sql", []byte("SELECT 1;"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(base+".down.sql", []byte("SELECT 1;"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func migrateVersionName(v uint) string {
	return fmt.Sprintf("%06d_test", v) // real files are <6-digit version>_<name>.sql
}

func TestSkipForeignSchemaVersion(t *testing.T) {
	t.Parallel()
	// Chain provides 1 and 105, mirroring a community build whose tail is 105.
	dir := writeChain(t, 1, 105)
	// Full-shape chain: community 1,105 + 111-118 with the overlay gap 106-110.
	gapDir := writeChain(t, 1, 105, 111, 118)

	tests := []struct {
		name     string
		dir      string
		version  uint
		dirty    bool
		err      error
		skip     bool
		forcedTo int // expected Force target; 0 = no Force expected
	}{
		{name: "version in chain", dir: dir, version: 105, skip: false},
		{name: "version ahead of chain (higher edition migrated)", dir: dir, version: 110, skip: true},
		{name: "foreign version in disjoint gap below chain max rebases to floor", dir: gapDir, version: 110, skip: false, forcedTo: 105},
		{name: "foreign version below chain rebases to floor", dir: dir, version: 3, skip: false, forcedTo: 1},
		{name: "dirty state defers to Up", dir: dir, version: 110, dirty: true, skip: false},
		{name: "fresh database defers to Up", dir: dir, version: 0, err: migrate.ErrNilVersion, skip: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			drv := &stubDriver{version: tc.version, dirty: tc.dirty, err: tc.err}
			m, err := migrate.NewWithDatabaseInstance("file://"+filepath.ToSlash(tc.dir), "stub", drv)
			if err != nil {
				t.Fatalf("create migrator: %v", err)
			}
			skip, err := skipForeignSchemaVersion(m, tc.dir)
			if err != nil {
				t.Fatalf("skipForeignSchemaVersion: %v", err)
			}
			if skip != tc.skip {
				t.Fatalf("skip = %v, want %v", skip, tc.skip)
			}
			if tc.forcedTo == 0 {
				if len(drv.forced) != 0 {
					t.Fatalf("unexpected Force calls: %v", drv.forced)
				}
			} else {
				if len(drv.forced) != 1 || drv.forced[0] != tc.forcedTo {
					t.Fatalf("Force calls = %v, want [%d]", drv.forced, tc.forcedTo)
				}
			}
		})
	}
}

func TestAssertSchemaVersionCurrent(t *testing.T) {
	t.Parallel()
	dir := writeChain(t, 1, 105, 111, 118)

	tests := []struct {
		name    string
		version uint
		dirty   bool
		wantErr bool
	}{
		{name: "version at chain max", version: 118, wantErr: false},
		{name: "version lags chain max", version: 105, wantErr: true},
		{name: "dirty state", version: 118, dirty: true, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, err := migrate.NewWithDatabaseInstance("file://"+filepath.ToSlash(dir), "stub", &stubDriver{version: tc.version, dirty: tc.dirty})
			if err != nil {
				t.Fatalf("create migrator: %v", err)
			}
			err = assertSchemaVersionCurrent(m, dir)
			if tc.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestSourceVersions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := map[string]string{
		"000001_init.up.sql":   "",
		"000105_tail.up.sql":   "",
		"000105_tail.down.sql": "", // down files must not add versions
		"README.md":            "", // non-migration files ignored
		"notanumber_x.up.sql":  "", // unparseable prefix ignored
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := sourceVersions(dir)
	if err != nil {
		t.Fatalf("sourceVersions: %v", err)
	}
	want := map[uint]bool{1: true, 105: true}
	if len(got) != len(want) {
		t.Fatalf("versions = %v, want %v", got, want)
	}
	for v := range want {
		if !got[v] {
			t.Fatalf("versions missing %d: %v", v, got)
		}
	}

	if _, err := sourceVersions(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("sourceVersions should fail on a missing directory")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected error: %v", err)
	}
}
