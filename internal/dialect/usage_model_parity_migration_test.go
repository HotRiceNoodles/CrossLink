package dialect

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// usage_logs ↔ model parity over the real migrations/postgres chain, on a
// scratch PostgreSQL database: the chain as the product applies it must serve
// the current UsageLog model — every field set on insert, every field read
// back. AutoMigrate would add whatever the model declares and hide a missing
// migration, which is the fault class these tests exist for.
//
//   - fresh install: RunMigrations from empty, then a full-field write; a
//     second run changes nothing;
//   - deployed upgrade: a database at 000078 (before the guardrail, error,
//     cache and plan-pool columns) cannot serve the model; the tail fixes it;
//   - rollback/re-upgrade: rolling the tail back drops the columns but keeps
//     the rows; re-applying it serves the model again.

// usageTailFrom is the version before the first usage_logs column the model
// gained in this chain's tail (000079 guardrail_truncated).
const usageTailFrom = 78

// fullUsageLog sets every non-FK field of the model so the insert touches all
// parity-relevant columns — a missing column fails the write instead of
// passing silently. The FK columns (api_key_id/provider_id/team_id/org_id)
// stay NULL: this test verifies column write/readback parity, not referential
// integrity against parent rows.
func fullUsageLog() *model.UsageLog {
	msg := "boom"
	upStatus := 502
	upCode := "server_error"
	upType := "upstream_error"
	upParam := "model"
	stage := "upstream"
	firstMs := 123
	tpl := int64(9)
	imgCount := int64(2)
	imgSize := "1024x1024"
	imgQuality := "hd"
	sys, hist, q, tool, toolOut, ctxWin, util, flags := 10, 20, 30, 40, 50, 128000, 8123, 7
	disc := -0.01234567
	acct := int64(77)
	return &model.UsageLog{
		RequestID: "chain-1",
		EventID:   strPtr("evt-chain-1"),
		RouteType: "chat", ModelRequested: "req-model", ModelUsed: "used-model",
		InputTokens: 11, OutputTokens: 22, Cost: 1.5, BillableCost: 2.25,
		LatencyMs: 99, FirstTokenMs: &firstMs, StatusCode: 200, ErrorType: "",
		ProviderAccountID: &acct, PlanOverflow: true, AffinityHit: true,
		ErrorMessage: &msg, UpstreamStatus: &upStatus, UpstreamErrorCode: &upCode,
		UpstreamErrorType: &upType, UpstreamErrorParam: &upParam, ErrorStage: &stage,
		Attempts:    datatypes.JSON(`[{"provider":"fake","success":true}]`),
		Currency:    "CNY",
		UserMessage: strPtr("hi"), ModelResponse: strPtr("hello"),
		FallbackCount: 1, RetryCount: 2, GuardrailTriggered: true, GuardrailRule: "keyword",
		GuardrailTruncated: true, CacheHit: false, AgentType: "codex",
		SecurityEvents:  datatypes.JSON(`[{"rule":"keyword"}]`),
		ReasoningTokens: 5, CacheReadTokens: 6, CacheCreationTokens: 7, CacheCreation1hTokens: 3, EngineCacheCreatedTokens: 2, SessionID: "sess-1", TemplateID: &tpl,
		CacheDiscount: &disc,
		ImageCount:    &imgCount, ImageSize: &imgSize, ImageQuality: &imgQuality,
		SystemTokens: &sys, HistoryTokens: &hist, QuestionTokens: &q, ToolTokens: &tool,
		ToolOutputTokens: &toolOut, ContextWindow: &ctxWin, ContextUtilizationBp: &util,
		AnalysisFlags: &flags, ContextSnapshot: datatypes.JSON(`{"v":1}`),
		StreamEnd: model.StreamEndClientDisconnected, TokensEstimated: true,
		CreatedAt: time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC),
	}
}

func assertFullUsageLog(t *testing.T, got *model.UsageLog) {
	t.Helper()
	if got.RequestID != "chain-1" {
		t.Fatalf("base columns lost: %+v", got)
	}
	if got.EventID == nil || *got.EventID != "evt-chain-1" {
		t.Fatalf("event_id (F34 billing idempotency key) lost: %+v", got)
	}
	if got.ProviderAccountID == nil || *got.ProviderAccountID != 77 || !got.PlanOverflow || !got.AffinityHit {
		t.Fatalf("plan-pool attribution columns (000123) lost: %+v", got)
	}
	if got.InputTokens != 11 || got.OutputTokens != 22 || got.Cost != 1.5 || got.BillableCost != 2.25 {
		t.Fatalf("cost columns lost: %+v", got)
	}
	if got.FirstTokenMs == nil || *got.FirstTokenMs != 123 {
		t.Fatalf("first_token_ms lost: %+v", got)
	}
	if got.ErrorMessage == nil || *got.ErrorMessage != "boom" || got.UpstreamStatus == nil || *got.UpstreamStatus != 502 ||
		got.UpstreamErrorCode == nil || *got.UpstreamErrorCode != "server_error" ||
		got.UpstreamErrorType == nil || *got.UpstreamErrorType != "upstream_error" ||
		got.UpstreamErrorParam == nil || *got.UpstreamErrorParam != "model" ||
		got.ErrorStage == nil || *got.ErrorStage != "upstream" {
		t.Fatalf("error-observability columns lost: %+v", got)
	}
	if string(got.Attempts) == "" || got.Attempts == nil {
		t.Fatalf("attempts lost: %+v", got)
	}
	if got.UserMessage == nil || *got.UserMessage != "hi" || got.ModelResponse == nil || *got.ModelResponse != "hello" {
		t.Fatalf("content columns lost: %+v", got)
	}
	if got.FallbackCount != 1 || got.RetryCount != 2 || !got.GuardrailTriggered || got.GuardrailRule != "keyword" || !got.GuardrailTruncated {
		t.Fatalf("guardrail columns lost: %+v", got)
	}
	if got.AgentType != "codex" || got.SecurityEvents == nil {
		t.Fatalf("agent/security columns lost: %+v", got)
	}
	if got.ReasoningTokens != 5 || got.CacheReadTokens != 6 || got.CacheCreationTokens != 7 || got.CacheCreation1hTokens != 3 || got.SessionID != "sess-1" {
		t.Fatalf("token columns lost: %+v", got)
	}
	if got.EngineCacheCreatedTokens != 2 {
		t.Fatalf("engine cache write count (000132) lost: %+v", got.EngineCacheCreatedTokens)
	}
	// decimal(16,8) rounds to 8 places; the signed value must survive the round trip
	if got.CacheDiscount == nil || math.Abs(*got.CacheDiscount+0.01234567) > 1e-9 {
		t.Fatalf("cache_discount lost: %+v", got.CacheDiscount)
	}
	if got.TemplateID == nil || *got.TemplateID != 9 || got.ImageCount == nil || *got.ImageCount != 2 ||
		got.ImageSize == nil || *got.ImageSize != "1024x1024" || got.ImageQuality == nil || *got.ImageQuality != "hd" {
		t.Fatalf("template/image columns lost: %+v", got)
	}
	if got.SystemTokens == nil || *got.SystemTokens != 10 || got.HistoryTokens == nil || *got.HistoryTokens != 20 ||
		got.QuestionTokens == nil || *got.QuestionTokens != 30 || got.ToolTokens == nil || *got.ToolTokens != 40 ||
		got.ToolOutputTokens == nil || *got.ToolOutputTokens != 50 || got.ContextWindow == nil || *got.ContextWindow != 128000 ||
		got.ContextUtilizationBp == nil || *got.ContextUtilizationBp != 8123 || got.AnalysisFlags == nil || *got.AnalysisFlags != 7 ||
		got.ContextSnapshot == nil {
		t.Fatalf("context-analysis columns lost: %+v", got)
	}
	if got.StreamEnd != model.StreamEndClientDisconnected || !got.TokensEstimated {
		t.Fatalf("stream-end / estimate markers (000151) lost: %+v", got)
	}
}

func insertAndReadBack(t *testing.T, db *gorm.DB, label string) {
	t.Helper()
	row := fullUsageLog()
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("%s: full-field usage write failed: %v", label, err)
	}
	var back model.UsageLog
	if err := db.First(&back, "request_id = ?", "chain-1").Error; err != nil {
		t.Fatalf("%s: readback failed: %v", label, err)
	}
	assertFullUsageLog(t, &back)
}

func strPtr(s string) *string { return &s }

// The production path for fresh installs: RunMigrations over the actual
// chain, then the model writes and reads back every field. The chain length
// is read from the directory — a hard-coded version goes stale with every new
// migration.
func TestPostgresRunMigrationsServesTheUsageLogModel(t *testing.T) {
	dia, db := scratchPG(t)
	t.Chdir(filepath.Join("..", ".."))

	require.NoError(t, dia.RunMigrations(t.Context()))
	require.NoError(t, dia.RunMigrations(t.Context()), "re-run must be a no-op")

	var version int64
	require.NoError(t, db.Raw("SELECT version FROM schema_migrations").Scan(&version).Error)
	require.EqualValues(t, chainTail(t), version, "schema version must be the chain's tail")

	insertAndReadBack(t, db, "fresh install")
}

// A database at 000078 cannot serve the model; the tail of the chain fixes it.
func TestUsageLogModelDeployedUpgrade(t *testing.T) {
	c := pgChainAt(t, usageTailFrom)
	require.Error(t, c.db.Create(fullUsageLog()).Error, "full-field write unexpectedly succeeded on the chain before the tail")

	c.to(t, chainTail(t))
	insertAndReadBack(t, c.db, "deployed upgrade")
}

// Rolling the tail back drops the columns it added and keeps the rows;
// re-applying it serves the model again.
func TestUsageLogModelDownAndReUpgrade(t *testing.T) {
	tail := chainTail(t)
	c := pgChainAt(t, usageTailFrom)
	c.to(t, tail)
	insertAndReadBack(t, c.db, "before rollback")

	c.to(t, usageTailFrom)
	for _, column := range []string{"guardrail_truncated", "event_id", "cache_creation_tokens", "provider_account_id", "plan_overflow", "affinity_hit"} {
		require.False(t, c.db.Migrator().HasColumn("usage_logs", column), "rollback left %s behind", column)
	}
	var survived int64
	require.NoError(t, c.db.Raw("SELECT COUNT(*) FROM usage_logs WHERE request_id = 'chain-1'").Scan(&survived).Error)
	require.EqualValues(t, 1, survived, "rollback drops columns, not rows")

	c.to(t, tail)
	require.NoError(t, c.db.Exec("DELETE FROM usage_logs").Error)
	insertAndReadBack(t, c.db, "after down/up cycle")
}
