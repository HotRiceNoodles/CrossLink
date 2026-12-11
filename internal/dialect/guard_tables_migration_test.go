package dialect

// guard_tables migration (000086) regressions (crosslink-guard M1 Step 3), on
// a scratch PostgreSQL database with the chain replayed by golang-migrate:
//
//   - fresh install: the chain through 000086 applies cleanly, and rows
//     written through the guard models read back;
//   - (org_id, trace_id) uniqueness enforces the tenant-scoped trace key;
//   - rollback/re-upgrade: down drops the three tables, up restores them.

import (
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// guardTablesVersion is the migration that introduces the guard tables.
const guardTablesVersion = 86

func TestGuardTablesMigration(t *testing.T) {
	c := pgChainAt(t, guardTablesVersion)

	// Model parity: write through the gorm models, read back.
	tok := &model.GuardIngestToken{OrgID: 7, Name: "edge-mirror", TokenHash: "a" + strings.Repeat("0", 63), KeyPrefix: "cg-test", Status: 1}
	// 该历史迁移的表尚无后续接入凭证绑定列。
	require.NoError(t, c.db.Omit("APIKeyID").Create(tok).Error, "insert token")
	var gotTok model.GuardIngestToken
	require.NoError(t, c.db.Where("token_hash = ?", tok.TokenHash).First(&gotTok).Error, "read back token")
	if gotTok.OrgID != 7 || gotTok.KeyPrefix != "cg-test" {
		t.Fatalf("token parity: %+v", gotTok)
	}

	ev := &model.GuardEvent{TraceID: "tr-1", OrgID: 7, RuleID: 3, EngineType: "keyword_filter",
		Direction: "request", Action: "would_block", Severity: "high", ContentSHA256: "b" + strings.Repeat("0", 63),
		Metadata: datatypes.JSON([]byte(`{"channel":"mirror"}`))}
	require.NoError(t, c.db.Create(ev).Error, "insert event")
	var gotEv model.GuardEvent
	require.NoError(t, c.db.First(&gotEv, ev.ID).Error, "read back event")
	if gotEv.Action != "would_block" || string(gotEv.Metadata) == "" {
		t.Fatalf("event parity: %+v metadata=%s", gotEv, gotEv.Metadata)
	}

	require.NoError(t, c.db.Create(&model.GuardTrace{TraceID: "tr-1", OrgID: 7}).Error, "insert trace")

	// Tenant-scoped trace key: same trace_id under another org is a
	// different trace; the same (org, trace) must collide.
	require.NoError(t, c.db.Create(&model.GuardTrace{TraceID: "tr-1", OrgID: 8}).Error, "cross-org same trace_id should be allowed")
	require.Error(t, c.db.Create(&model.GuardTrace{TraceID: "tr-1", OrgID: 7}).Error, "duplicate (org_id, trace_id) must be rejected")

	// Rollback: down drops all three tables...
	c.steps(t, -1)
	for _, table := range []string{"guard_traces", "guard_events", "guard_ingest_tokens"} {
		require.False(t, c.db.Migrator().HasTable(table), "%s still present after down", table)
	}
	// ...and re-upgrade restores them with parity intact.
	c.steps(t, 1)
	require.NoError(t, c.db.Create(&model.GuardEvent{TraceID: "tr-2", OrgID: 7, Direction: "response", Action: "log",
		Metadata: datatypes.JSON([]byte("{}"))}).Error, "insert event after re-up")
}
