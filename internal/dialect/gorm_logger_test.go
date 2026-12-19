package dialect

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type loggerProbe struct {
	ID   int
	Name string
}

func (loggerProbe) TableName() string { return "t" }

// A lookup that comes back empty is not an error line: on a walked two-replica
// instance every database error in the log (359 lines) was a First() that is
// allowed to miss. Everything else the default logger reports is still
// reported. The config under test is the runtime one; only the sink differs.
func TestGormRuntimeLogger_QuietOnRecordNotFound(t *testing.T) {
	var sink bytes.Buffer
	cfg := gormRuntimeConfig()
	cfg.Logger = newGormLogger(&sink)
	db, err := gorm.Open(sqlite.Open(":memory:"), cfg)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT)`).Error; err != nil {
		t.Fatalf("create table: %v", err)
	}

	// The walked shape: First() on a row that does not exist.
	var row loggerProbe
	if err := db.Where("id = ?", 1).First(&row).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("First on a missing row: got %v, want %v", err, gorm.ErrRecordNotFound)
	}
	if strings.Contains(sink.String(), "record not found") {
		t.Fatalf("a miss is logged as an error:\n%s", sink.String())
	}

	// Elapsed near zero: nothing is written at all at warn level.
	sink.Reset()
	statement := func() (string, int64) { return "SELECT * FROM t WHERE id = 1", 0 }
	cfg.Logger.Trace(context.Background(), time.Now(), statement, gorm.ErrRecordNotFound)
	if sink.Len() != 0 {
		t.Fatalf("a fast miss writes %d bytes:\n%s", sink.Len(), sink.String())
	}

	// A slow miss is still reported, as a slow query rather than a failure.
	cfg.Logger.Trace(context.Background(), time.Now().Add(-300*time.Millisecond), statement, gorm.ErrRecordNotFound)
	if out := sink.String(); !strings.Contains(out, "SLOW SQL") || !strings.Contains(out, "FROM t") {
		t.Fatalf("a slow miss is not reported with its statement:\n%s", out)
	}

	// Any other failure is an error line that still carries the statement.
	sink.Reset()
	if err := db.Table("no_such_table").First(&row).Error; err == nil {
		t.Fatal("First on a missing table: got no error")
	}
	if out := sink.String(); !strings.Contains(out, "no such table") || !strings.Contains(out, "no_such_table") {
		t.Fatalf("a failed statement is not reported with its error and SQL:\n%s", out)
	}
}

// A write a unique index refuses is not an error line either: it is how a 409
// is made, and the handler that makes it says nothing more. The refusal still
// reaches the caller, and a slow one is still reported as a slow query.
func TestGormRuntimeLogger_QuietOnDuplicateKey(t *testing.T) {
	var sink bytes.Buffer
	cfg := gormRuntimeConfig()
	cfg.Logger = newGormLogger(&sink)
	db, err := gorm.Open(sqlite.Open(":memory:"), cfg)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.Exec(`CREATE TABLE t2 (id INTEGER PRIMARY KEY, name TEXT UNIQUE)`).Error; err != nil {
		t.Fatalf("create table: %v", err)
	}

	// The walked shape: the second row of one name.
	if err := db.Exec(`INSERT INTO t2 (name) VALUES (?)`, "cloud-a").Error; err != nil {
		t.Fatalf("first insert: %v", err)
	}
	sink.Reset()
	err = db.Exec(`INSERT INTO t2 (name) VALUES (?)`, "cloud-a").Error
	if err == nil || !isDuplicateKey(err) {
		t.Fatalf("second insert: got %v, want a refused duplicate", err)
	}
	if strings.Contains(sink.String(), "UNIQUE") {
		t.Fatalf("a refused duplicate is logged as an error:\n%s", sink.String())
	}

	// A slow refusal is a slow query, reported with its statement.
	sink.Reset()
	statement := func() (string, int64) { return "INSERT INTO t2 (name) VALUES ('cloud-a')", 0 }
	cfg.Logger.Trace(context.Background(), time.Now().Add(-300*time.Millisecond), statement, err)
	if out := sink.String(); !strings.Contains(out, "SLOW SQL") || !strings.Contains(out, "INSERT INTO t2") {
		t.Fatalf("a slow duplicate is not reported with its statement:\n%s", out)
	}

	// What PostgreSQL answers is recognised by its text alone: the drivers of
	// the two servers in production end the message with the SQLSTATE code.
	for _, msg := range []string{
		`ERROR: duplicate key value violates unique constraint "providers_name_key" (SQLSTATE 23505)`,
		`ERROR: 重复键违反唯一约束"users_username_active_idx" (SQLSTATE 23505)`,
	} {
		if !isDuplicateKey(errors.New(msg)) {
			t.Fatalf("not recognised as a duplicate: %s", msg)
		}
	}
	if isDuplicateKey(errors.New("ERROR: relation \"no_such\" does not exist (SQLSTATE 42P01)")) || isDuplicateKey(nil) {
		t.Fatal("a missing table or no error at all is taken for a duplicate")
	}

	// A level change keeps the quiet behaviour: LogMode hands back a logger of
	// the same kind, not the bare one under it.
	if _, ok := cfg.Logger.LogMode(gormlogger.Info).(quietOnDuplicate); !ok {
		t.Fatalf("LogMode lost the quiet logger: %T", cfg.Logger.LogMode(gormlogger.Info))
	}
}
