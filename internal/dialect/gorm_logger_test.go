package dialect

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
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
