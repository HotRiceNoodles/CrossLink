package guardrail_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/guardrail"
	"github.com/glebarez/sqlite"
	redisv9 "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The rule-reload machinery is the engine's and stays in Community: two
// instances of the service on one database, one of them told that the rules
// changed, the other picking the change up — by the broadcast when Redis is
// there, by the TTL when it is not. The tests that drove this through the rule
// admin API moved with that API to the commercial overlay (2026-12-28); these
// drive it the way whatever writes rules drives the engine: write the row,
// then NotifyRulesChanged.

type reloadEnv struct {
	db   *gorm.DB
	svcA *guardrail.GuardrailService
	svcB *guardrail.GuardrailService
}

// newReloadEnv builds two service instances on one file-backed sqlite
// database. ttlB > 0 puts B on a rules TTL (the no-Redis fallback).
func newReloadEnv(t *testing.T, withRedis bool, ttlB time.Duration) *reloadEnv {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "reload.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, derr := db.DB(); derr == nil {
			_ = sqlDB.Close() // release the file so TempDir cleanup works on Windows
		}
	})
	// sqlite-compatible DDL mirroring the production migration (GORM AutoMigrate
	// chokes on the model's gorm:"type:jsonb" tag).
	require.NoError(t, db.Exec(`CREATE TABLE guardrail_rules (
		scope_mode TEXT DEFAULT 'all', api_key_ids TEXT,
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		org_id INTEGER,
		name TEXT NOT NULL,
		type TEXT NOT NULL,
		direction TEXT NOT NULL,
		enabled INTEGER DEFAULT 1,
		config TEXT NOT NULL,
		severity TEXT DEFAULT 'medium',
		action TEXT DEFAULT 'block',
		model_filter TEXT,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		version INTEGER NOT NULL DEFAULT 1
	)`).Error)

	env := &reloadEnv{db: db, svcA: guardrail.NewGuardrailService(db, nil), svcB: guardrail.NewGuardrailService(db, nil)}
	if withRedis {
		mr := miniredis.RunT(t)
		rdb := redisv9.NewClient(&redisv9.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		env.svcA.SetRedisClient(rdb)
		env.svcB.SetRedisClient(rdb)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	env.svcA.StartReloadSubscription(ctx)
	env.svcB.StartReloadSubscription(ctx)
	if ttlB > 0 {
		env.svcB.SetRulesTTL(ttlB)
	}
	return env
}

// seedRule writes one enabled keyword rule and tells A about it.
func (e *reloadEnv) seedRule(t *testing.T, keyword string) int64 {
	t.Helper()
	rule := &guardrail.GuardrailRule{
		Name: "reload rule", Type: "keyword_filter", Direction: "both", Enabled: true,
		Action: "block", Severity: "medium",
		Config: datatypes.JSON(`{"blocklist":["` + keyword + `"]}`),
	}
	require.NoError(t, e.db.Create(rule).Error)
	e.svcA.NotifyRulesChanged(context.Background())
	return rule.ID
}

// retarget swaps the rule's keyword under A's feet and tells A about it.
func (e *reloadEnv) retarget(t *testing.T, id int64, keyword string) {
	t.Helper()
	require.NoError(t, e.db.Model(&guardrail.GuardrailRule{}).Where("id = ?", id).
		Update("config", datatypes.JSON(`{"blocklist":["`+keyword+`"]}`)).Error)
	e.svcA.NotifyRulesChanged(context.Background())
}

func (e *reloadEnv) bBlocks(t *testing.T, text string) bool {
	t.Helper()
	resp, err := e.svcB.Check(context.Background(), &guardrail.CheckRequest{Content: text, Direction: guardrail.DirectionRequest})
	require.NoError(t, err)
	return resp.Blocked
}

func waitUntil(t *testing.T, what string, deadline time.Duration, cond func() bool) {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > deadline {
			t.Fatalf("%s: not within %v", what, deadline)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestReload_BroadcastReachesTheOtherInstance(t *testing.T) {
	env := newReloadEnv(t, true, 0)
	id := env.seedRule(t, "MARKERONE")
	waitUntil(t, "B loads the seeded rule", 5*time.Second, func() bool { return env.bBlocks(t, "please leak MARKERONE now") })

	env.retarget(t, id, "MARKERTWO")
	waitUntil(t, "B applies A's notified change", 5*time.Second, func() bool { return env.bBlocks(t, "please leak MARKERTWO now") })
	// The rule was replaced, not merged: the old keyword is gone.
	require.False(t, env.bBlocks(t, "please leak MARKERONE now"), "B must drop the old keyword after the reload")
}

func TestReload_FallsBackToTheTTLWithoutRedis(t *testing.T) {
	// A TTL long enough that "still stale right after the change" holds on a
	// loaded machine; the deadline it is waited out under is wider still.
	const ttl = time.Second
	env := newReloadEnv(t, false, ttl)
	id := env.seedRule(t, "MARKERONE")
	waitUntil(t, "B loads the seeded rule", 5*time.Second, func() bool { return env.bBlocks(t, "leak MARKERONE") })

	env.retarget(t, id, "MARKERTWO")
	// Without the broadcast B is stale until its TTL is up — the documented
	// degradation, asserted as behavior rather than hidden.
	require.False(t, env.bBlocks(t, "leak MARKERTWO"), "B must still be stale right after A's change")
	waitUntil(t, "B reloads on its TTL", 8*time.Second, func() bool { return env.bBlocks(t, "leak MARKERTWO") })
}
