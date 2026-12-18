package service

import (
	"context"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// The routing trace (migration 000141) must survive every write path: the
// direct Log, the WAL replay batch, and the in-memory entry→row mapping —
// "this call went to owned compute because rule X matched" is the question
// the ledger answers.
func newRoutingTraceUsageService(t *testing.T) (*UsageService, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.UsageLog{}); err != nil {
		t.Fatal(err)
	}
	return NewUsageService(repository.NewUsageLogRepo(db)), db
}

func routingTraceEntry() *UsageEntry {
	return &UsageEntry{
		EventID:         "rt-1",
		RouteType:       "openai",
		ModelRequested:  "glm-5",
		StatusCode:      200,
		RoutingRuleID:   42,
		RoutingRuleName: "internal-first",
		RoutingZone:     "internal_owned",
	}
}

func readRoutingTraceRow(t *testing.T, db *gorm.DB, eventID string) model.UsageLog {
	t.Helper()
	var row model.UsageLog
	if err := db.Where("event_id = ?", eventID).First(&row).Error; err != nil {
		t.Fatalf("read back %s: %v", eventID, err)
	}
	return row
}

func assertRoutingTrace(t *testing.T, row model.UsageLog) {
	t.Helper()
	if row.RoutingRuleID != 42 {
		t.Errorf("routing_rule_id = %d, want 42", row.RoutingRuleID)
	}
	if row.RoutingRuleName != "internal-first" {
		t.Errorf("routing_rule_name = %q, want internal-first", row.RoutingRuleName)
	}
	if row.RoutingZone != "internal_owned" {
		t.Errorf("routing_zone = %q, want internal_owned", row.RoutingZone)
	}
}

func TestUsageRoutingTrace_DirectLog(t *testing.T) {
	svc, db := newRoutingTraceUsageService(t)
	svc.Log(context.Background(), routingTraceEntry())
	assertRoutingTrace(t, readRoutingTraceRow(t, db, "rt-1"))
}

func TestUsageRoutingTrace_BatchReplay(t *testing.T) {
	svc, db := newRoutingTraceUsageService(t)
	second := routingTraceEntry()
	second.EventID = "rt-2"
	second.RoutingRuleID = 0 // guardrail reroute: zone + name only
	second.RoutingRuleName = "guardrail:keep-local"
	if err := svc.LogBatchChecked(context.Background(), []*UsageEntry{routingTraceEntry(), second}); err != nil {
		t.Fatalf("batch write: %v", err)
	}
	assertRoutingTrace(t, readRoutingTraceRow(t, db, "rt-1"))
	var row model.UsageLog
	if err := db.Where("event_id = ?", "rt-2").First(&row).Error; err != nil {
		t.Fatalf("read back second: %v", err)
	}
	if row.RoutingRuleID != 0 || row.RoutingRuleName != "guardrail:keep-local" || row.RoutingZone != "internal_owned" {
		t.Errorf("guardrail reroute row = %d/%q/%q", row.RoutingRuleID, row.RoutingRuleName, row.RoutingZone)
	}
}

func TestUsageRoutingTrace_UnpinnedRowStaysZero(t *testing.T) {
	svc, db := newRoutingTraceUsageService(t)
	e := routingTraceEntry()
	e.EventID = "rt-3"
	e.RoutingRuleID, e.RoutingRuleName, e.RoutingZone = 0, "", ""
	svc.Log(context.Background(), e)
	row := readRoutingTraceRow(t, db, "rt-3")
	if row.RoutingRuleID != 0 || row.RoutingRuleName != "" || row.RoutingZone != "" {
		t.Errorf("unpinned row = %d/%q/%q, want zeros", row.RoutingRuleID, row.RoutingRuleName, row.RoutingZone)
	}
}
