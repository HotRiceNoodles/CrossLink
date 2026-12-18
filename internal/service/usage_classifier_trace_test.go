package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"gorm.io/datatypes"
)

// The classifier trace (migration 000144) rides the same paths as the routing
// trace: the direct Log, the WAL replay batch, and the entry's serialization
// through the disk spool.
func classifierTraceEntry(eventID string) *UsageEntry {
	raw, _ := json.Marshal(router.LabelTrace{LabelResult: router.LabelResult{
		ClassifierID: 3, ClassifierName: "task-clf", Mode: model.ClassifierModeShadow,
		Labels: map[string]string{"task_type": "coding"}, Confidence: map[string]float64{"task_type": 0.91},
	}})
	return &UsageEntry{
		EventID:          eventID,
		RouteType:        "openai",
		ModelRequested:   "glm-5",
		StatusCode:       200,
		ClassifierID:     3,
		ClassifierDetail: datatypes.JSON(raw),
	}
}

func assertClassifierTrace(t *testing.T, row model.UsageLog) {
	t.Helper()
	if row.ClassifierID != 3 {
		t.Errorf("classifier_id = %d, want 3", row.ClassifierID)
	}
	var detail router.LabelTrace
	if err := json.Unmarshal(row.ClassifierDetail, &detail); err != nil {
		t.Fatalf("classifier_detail is not a label trace: %v (%s)", err, row.ClassifierDetail)
	}
	if detail.ClassifierName != "task-clf" || detail.Labels["task_type"] != "coding" || detail.Mode != model.ClassifierModeShadow {
		t.Errorf("classifier_detail = %+v", detail)
	}
}

func TestUsageClassifierTrace_DirectLog(t *testing.T) {
	svc, db := newRoutingTraceUsageService(t)
	svc.Log(context.Background(), classifierTraceEntry("ct-1"))
	assertClassifierTrace(t, readRoutingTraceRow(t, db, "ct-1"))
}

func TestUsageClassifierTrace_BatchReplay(t *testing.T) {
	svc, db := newRoutingTraceUsageService(t)
	if err := svc.LogBatchChecked(context.Background(), []*UsageEntry{classifierTraceEntry("ct-2")}); err != nil {
		t.Fatalf("batch write: %v", err)
	}
	assertClassifierTrace(t, readRoutingTraceRow(t, db, "ct-2"))
}

// The spool serializes the entry as JSON: the detail must survive a round
// trip, and an unclassified entry must stay zero (no detail written).
func TestUsageClassifierTrace_EntryRoundTrip(t *testing.T) {
	raw, err := json.Marshal(classifierTraceEntry("ct-3"))
	if err != nil {
		t.Fatal(err)
	}
	var back UsageEntry
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	svc, db := newRoutingTraceUsageService(t)
	svc.Log(context.Background(), &back)
	assertClassifierTrace(t, readRoutingTraceRow(t, db, "ct-3"))

	plain := routingTraceEntry()
	plain.EventID = "ct-4"
	raw, _ = json.Marshal(plain)
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	svc.Log(context.Background(), &back)
	row := readRoutingTraceRow(t, db, "ct-4")
	if row.ClassifierID != 0 || len(row.ClassifierDetail) != 0 {
		t.Errorf("unclassified row = %d/%s, want zeros", row.ClassifierID, row.ClassifierDetail)
	}
}
