package dialect

import (
	"strings"
	"testing"
)

func TestNewDialect_Postgres(t *testing.T) {
	d, err := New(DBConfig{Driver: "postgres", Host: "h", Port: 5432, User: "u", Password: "p", DBName: "d", SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.(*PostgresDialect); !ok {
		t.Fatalf("expected *PostgresDialect, got %T", d)
	}
}

func TestNewDialect_Kingbase(t *testing.T) {
	d, err := New(DBConfig{Driver: "kingbase", Host: "h", Port: 54321, User: "u", Password: "p", DBName: "d", SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.(*KingbaseDialect); !ok {
		t.Fatalf("expected *KingbaseDialect, got %T", d)
	}
}

func TestNewDialect_KingbaseES(t *testing.T) {
	d, err := New(DBConfig{Driver: "kingbasees", Host: "h", Port: 54321, User: "u", Password: "p", DBName: "d", SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.(*KingbaseDialect); !ok {
		t.Fatalf("expected *KingbaseDialect for 'kingbasees', got %T", d)
	}
}

// The drivers earlier releases accepted are refused by name: a deployment
// still naming one must learn why it no longer starts, and where to read why.
func TestNewDialect_RetiredDriversAreRefused(t *testing.T) {
	for _, driver := range []string{"mysql", "oceanbase", "sqlite"} {
		d, err := New(DBConfig{Driver: driver})
		if err == nil {
			t.Fatalf("driver %q: expected an error, got %T", driver, d)
		}
		if !strings.Contains(err.Error(), "no longer supported") || !strings.Contains(err.Error(), driver) {
			t.Fatalf("driver %q: error must name the driver and say it is no longer supported, got %q", driver, err)
		}
	}
}

func TestNewDialect_Unknown(t *testing.T) {
	_, err := New(DBConfig{Driver: "oracle"})
	if err == nil {
		t.Fatal("expected error for unknown driver")
	}
}
