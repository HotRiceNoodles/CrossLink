package dialect

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/pgscratch"
	"gorm.io/gorm"
)

func testPostgresDialect() *PostgresDialect {
	return NewPostgresDialect(DBConfig{
		Driver:   "postgres",
		Host:     "localhost",
		Port:     5432,
		User:     "testuser",
		Password: "testpass",
		DBName:   "testdb",
		SSLMode:  "disable",
	})
}

func TestPostgresDialect_Identity(t *testing.T) {
	p := testPostgresDialect()
	if got := p.Name(); got != "postgres" {
		t.Errorf("Name() = %q, want %q", got, "postgres")
	}
}

func TestPostgresDialect_Capabilities(t *testing.T) {
	p := testPostgresDialect()
	c := p.Capabilities()

	if !c.PartialIndex {
		t.Error("Capabilities().PartialIndex = false, want true")
	}
	if !c.AdvisoryLock {
		t.Error("Capabilities().AdvisoryLock = false, want true")
	}
	if c.ConcurrentWrites < 100 {
		t.Errorf("Capabilities().ConcurrentWrites = %d, want >= 100", c.ConcurrentWrites)
	}
}

func TestPostgresDialect_PoolConfig(t *testing.T) {
	p := testPostgresDialect()
	pool := p.PoolConfig()

	// The soak-validated shape (deployments/docker-compose.prod.yaml sets the
	// same values explicitly); idle == open so a burst that ebbs does not
	// close and reopen connections.
	if pool.MaxOpenConns != 60 {
		t.Errorf("PoolConfig().MaxOpenConns = %d, want 60", pool.MaxOpenConns)
	}
	if pool.MaxIdleConns != 60 {
		t.Errorf("PoolConfig().MaxIdleConns = %d, want 60", pool.MaxIdleConns)
	}
	if pool.ConnMaxLifetime != time.Hour {
		t.Errorf("PoolConfig().ConnMaxLifetime = %v, want %v", pool.ConnMaxLifetime, time.Hour)
	}
	if pool.ConnMaxIdleTime != 30*time.Minute {
		t.Errorf("PoolConfig().ConnMaxIdleTime = %v, want %v", pool.ConnMaxIdleTime, 30*time.Minute)
	}
	// database/sql closes an idle connection past MaxIdleConns: an idle cap
	// below the open cap would undo the no-churn shape above.
	if pool.MaxIdleConns > pool.MaxOpenConns {
		t.Errorf("PoolConfig().MaxIdleConns = %d above MaxOpenConns = %d", pool.MaxIdleConns, pool.MaxOpenConns)
	}
}

// The two caps ride the RUNTIME connection only. Migrations and the
// advisory lock dial with dsnURL(): waiting for another replica's migration
// and building an index on a big table are legitimate there, so a cap on
// that connection would fail boots and upgrades.
func TestPostgresDialect_RuntimeCapsInDSN(t *testing.T) {
	p := testPostgresDialect()
	p.statementTimeout, p.idleTxTimeout = 90*time.Second, 0
	if !strings.HasSuffix(p.dsn(), " statement_timeout=90000") {
		t.Errorf("dsn() = %q, want it to end with the cap in milliseconds", p.dsn())
	}
	p.statementTimeout = 2 * time.Second
	if !strings.HasSuffix(p.dsn(), " statement_timeout=2000") {
		t.Errorf("dsn() = %q, want the cap in whole milliseconds", p.dsn())
	}

	p.statementTimeout, p.idleTxTimeout = 0, 45*time.Second
	if !strings.HasSuffix(p.dsn(), " idle_in_transaction_session_timeout=45000") {
		t.Errorf("dsn() = %q, want it to end with the idle-transaction cap in milliseconds", p.dsn())
	}

	// A zero cap leaves the server default; neither ever reaches the
	// migration and advisory-lock URL.
	p.idleTxTimeout = 0
	if got := p.dsn(); strings.Contains(got, "statement_timeout") {
		t.Errorf("dsn() = %q, zero caps must leave the server defaults", got)
	}
	if got := p.dsnURL(); strings.Contains(got, "statement_timeout") {
		t.Errorf("dsnURL() = %q, must not carry the runtime caps", got)
	}
}

func TestNewPostgresDialect_CapsFromEnv(t *testing.T) {
	t.Setenv(pgStatementTimeoutEnv, "")
	t.Setenv(pgIdleTxTimeoutEnv, "")
	p := NewPostgresDialect(DBConfig{})
	if p.statementTimeout != pgStatementTimeoutDefault {
		t.Errorf("unset %s: statementTimeout = %v, want the default %v", pgStatementTimeoutEnv, p.statementTimeout, pgStatementTimeoutDefault)
	}
	if p.idleTxTimeout != pgIdleTxTimeoutDefault {
		t.Errorf("unset %s: idleTxTimeout = %v, want the default %v", pgIdleTxTimeoutEnv, p.idleTxTimeout, pgIdleTxTimeoutDefault)
	}

	t.Setenv(pgStatementTimeoutEnv, "45")
	t.Setenv(pgIdleTxTimeoutEnv, "0")
	p = NewPostgresDialect(DBConfig{})
	if p.statementTimeout != 45*time.Second {
		t.Errorf("%s=45: statementTimeout = %v, want 45s", pgStatementTimeoutEnv, p.statementTimeout)
	}
	if p.idleTxTimeout != 0 {
		t.Errorf("%s=0: idleTxTimeout = %v, want no cap", pgIdleTxTimeoutEnv, p.idleTxTimeout)
	}

	// "30s" must not pass as 30 seconds: only whole seconds are read, and
	// anything else falls back to the default (runtimeTimeout logs the
	// refusal).
	t.Setenv(pgStatementTimeoutEnv, "30s")
	if p := NewPostgresDialect(DBConfig{}); p.statementTimeout != pgStatementTimeoutDefault {
		t.Errorf("%s=30s: statementTimeout = %v, want the default %v", pgStatementTimeoutEnv, p.statementTimeout, pgStatementTimeoutDefault)
	}
}

func TestParseTimeout(t *testing.T) {
	def := 5 * time.Minute
	for _, tc := range []struct {
		raw  string
		want time.Duration
		ok   bool
	}{
		{"", def, true},
		{" 120 ", 2 * time.Minute, true},
		{"0", 0, true},
		{"86400", 24 * time.Hour, true},
		{"-1", 0, false},
		{"86401", 0, false},
		{"5m", 0, false},
		{"1.5", 0, false},
	} {
		got, ok := parseTimeout(tc.raw, def)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseTimeout(%q) = (%v, %v), want (%v, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPostgresDialect_PartitionSupport(t *testing.T) {
	p := testPostgresDialect()
	if got := p.PartitionSupport(); got != PartitionNative {
		t.Errorf("PartitionSupport() = %v, want %v", got, PartitionNative)
	}
}

func TestPostgresDialect_MigrationDir(t *testing.T) {
	p := testPostgresDialect()
	if got := p.MigrationDir(); got != "migrations/postgres" {
		t.Errorf("MigrationDir() = %q, want %q", got, "migrations/postgres")
	}
}

func TestPostgresDialect_DSNFormats(t *testing.T) {
	p := testPostgresDialect()
	p.statementTimeout, p.idleTxTimeout = 0, 0 // asserted on their own in TestPostgresDialect_RuntimeCapsInDSN

	// application_name tags gateway connections in pg_stat_activity /
	// connection logs (F-3 forensics); the migrate URL carries its own tag.
	wantDSN := "host=localhost port=5432 user=testuser password=testpass dbname=testdb sslmode=disable application_name=crosslink_gateway connect_timeout=5"
	if got := p.dsn(); got != wantDSN {
		t.Errorf("dsn() = %q, want %q", got, wantDSN)
	}

	wantURL := "postgres://testuser:testpass@localhost:5432/testdb?sslmode=disable&application_name=crosslink_gateway_migrate&connect_timeout=5"
	if got := p.dsnURL(); got != wantURL {
		t.Errorf("dsnURL() = %q, want %q", got, wantURL)
	}
}

// On a real server: the runtime pool opens with the built-in shape, both
// caps reach every connection it opens (they ride the startup packet, so
// there is nothing to forget per connection), and the server enforces them.
func TestPostgresInitDB_RuntimePoolOnRealServer(t *testing.T) {
	s := pgscratch.New(t)
	p := NewPostgresDialect(DBConfig{
		Driver: "postgres", Host: s.Config.Host, Port: s.Config.Port,
		User: s.Config.User, Password: s.Config.Password, DBName: s.Name, SSLMode: s.Config.SSLMode,
	})
	p.statementTimeout, p.idleTxTimeout = time.Second, time.Second
	db, err := p.InitDB()
	if err != nil {
		t.Fatalf("connect to scratch database %s: %v", s.Name, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	if got := sqlDB.Stats().MaxOpenConnections; got != 60 {
		t.Errorf("pool opens up to %d connections, want the built-in 60", got)
	}

	// Two connections held at once are two different server sessions.
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		conn, err := sqlDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for setting, want := range map[string]string{"statement_timeout": "1s", "idle_in_transaction_session_timeout": "1s"} {
			var shown string
			if err := conn.QueryRowContext(ctx, "SHOW "+setting).Scan(&shown); err != nil {
				t.Fatalf("connection %d: %v", i, err)
			}
			if shown != want {
				t.Errorf("connection %d: %s = %q, want %s", i, setting, shown, want)
			}
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}

	err = db.Exec("SELECT pg_sleep(3)").Error
	if err == nil || !strings.Contains(err.Error(), "statement timeout") {
		t.Errorf("pg_sleep(3) under a 1s cap: got %v, want a statement-timeout cancel", err)
	}

	// A transaction left idle past its cap is terminated by the server. The
	// verdict is read from the server, not from the client's error: the
	// server announces the termination and then closes the socket, and
	// whether the client reads that announcement or trips over the closed
	// connection first depends on the platform (Windows reports the reset).
	var idleSession int
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&idleSession).Error; err != nil {
			return err
		}
		time.Sleep(2 * time.Second)
		return tx.Exec("SELECT 1").Error
	})
	if err == nil {
		t.Fatal("a transaction idle for 2s under a 1s cap completed, want it terminated")
	}
	var alive int64
	if err := db.Raw("SELECT COUNT(*) FROM pg_stat_activity WHERE pid = ?", idleSession).Scan(&alive).Error; err != nil {
		t.Fatal(err)
	}
	if alive != 0 {
		t.Errorf("the session of a transaction idle for 2s under a 1s cap is still open (client error: %v)", err)
	}
}
