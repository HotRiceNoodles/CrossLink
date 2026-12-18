package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

func newRoutingTraceContext() (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	return c, rec
}

// The primary route's trace lands in the gin keys the usage submitter reads,
// and in the response headers an operator can grep for.
func TestNoteRoutingDecision_SetsKeysAndHeaders(t *testing.T) {
	c, w := newRoutingTraceContext()
	noteRoutingDecision(c, []*router.RouteResult{{
		RoutingRuleID:   42,
		RoutingRuleName: "internal-first",
		RoutingZone:     "internal_owned",
	}})
	if got := c.GetInt64("routing_rule_id"); got != 42 {
		t.Errorf("routing_rule_id key = %d, want 42", got)
	}
	if got := c.GetString("routing_rule_name"); got != "internal-first" {
		t.Errorf("routing_rule_name key = %q", got)
	}
	if got := c.GetString("routing_zone"); got != "internal_owned" {
		t.Errorf("routing_zone key = %q", got)
	}
	if w.Header().Get("X-CrossLink-Routing-Zone") != "internal_owned" {
		t.Errorf("zone header = %q", w.Header().Get("X-CrossLink-Routing-Zone"))
	}
	if w.Header().Get("X-CrossLink-Routing-Rule") != "internal-first" {
		t.Errorf("rule header = %q", w.Header().Get("X-CrossLink-Routing-Rule"))
	}
}

// A guardrail reroute has no rule id but still pins the zone: the keys must be
// written wholesale, not skipped because the id is 0.
func TestNoteRoutingDecision_GuardrailRerouteKeepsKeys(t *testing.T) {
	c, w := newRoutingTraceContext()
	noteRoutingDecision(c, []*router.RouteResult{{
		RoutingRuleName: "guardrail:keep-local",
		RoutingZone:     "internal_owned",
	}})
	if got := c.GetString("routing_rule_name"); got != "guardrail:keep-local" {
		t.Errorf("routing_rule_name key = %q", got)
	}
	if got := c.GetInt64("routing_rule_id"); got != 0 {
		t.Errorf("routing_rule_id key = %d, want 0", got)
	}
	if w.Header().Get("X-CrossLink-Routing-Zone") != "internal_owned" {
		t.Errorf("zone header = %q", w.Header().Get("X-CrossLink-Routing-Zone"))
	}
	if w.Header().Get("X-CrossLink-Routing-Rule") != "guardrail:keep-local" {
		t.Errorf("rule header = %q", w.Header().Get("X-CrossLink-Routing-Rule"))
	}
}

// An unpinned, rule-free request must touch nothing: the keys stay unset and
// no header appears (an empty header line would still show in some clients).
func TestNoteRoutingDecision_UnpinnedLeavesUntouched(t *testing.T) {
	c, w := newRoutingTraceContext()
	noteRoutingDecision(c, []*router.RouteResult{{}})
	if _, ok := c.Get("routing_zone"); ok {
		t.Error("routing_zone key set on an unpinned request")
	}
	if _, ok := c.Get("routing_rule_id"); ok {
		t.Error("routing_rule_id key set on an unpinned request")
	}
	if w.Header().Get("X-CrossLink-Routing-Zone") != "" || w.Header().Get("X-CrossLink-Routing-Rule") != "" {
		t.Error("routing headers set on an unpinned request")
	}
	// nil / empty chains are a no-op too.
	noteRoutingDecision(c, nil)
	noteRoutingDecision(c, []*router.RouteResult{nil})
	if w.Header().Get("X-CrossLink-Routing-Zone") != "" {
		t.Error("zone header set from an empty chain")
	}
}

// The zone refusal is a policy answer (403, "kept inside its zone") on both
// protocol paths, and the body message names neither the providers filtered
// out nor the rule that pinned the zone.
func TestZoneUnavailable_StatusAndMessage(t *testing.T) {
	err := fmt.Errorf("apply zone pin internal_owned: %w", router.ErrZoneUnavailable)
	if got := resolveErrorStatus(err); got != http.StatusForbidden {
		t.Errorf("resolveErrorStatus = %d, want 403", got)
	}
	if got := gatewayErrorStatus(err); got != http.StatusForbidden {
		t.Errorf("gatewayErrorStatus = %d, want 403", got)
	}
	msg := resolveErrorMessage(err)
	if msg != "this request is restricted to a compute zone and no channel there can serve it right now; it was not sent outside the zone" {
		t.Errorf("resolveErrorMessage = %q", msg)
	}
	for _, leaked := range []string{"internal_owned", "external_cloud", "routing_rule", "postgres"} {
		if strings.Contains(strings.ToLower(msg), leaked) {
			t.Errorf("message %q mentions %q", msg, leaked)
		}
	}
	// The historical mappings stay put.
	if got := resolveErrorStatus(router.ErrNoActiveProvider); got != http.StatusServiceUnavailable {
		t.Errorf("ErrNoActiveProvider = %d, want 503", got)
	}
	if got := resolveErrorStatus(fmt.Errorf("unknown model")); got != http.StatusNotFound {
		t.Errorf("unknown model = %d, want 404", got)
	}
}

// A WAL line written before the routing fields existed must still decode: the
// replay is the crash-recovery path and pre-field rows are legal billing rows.
func TestUsageSpool_LegacyPayloadWithoutRoutingTraceDecodes(t *testing.T) {
	dir := t.TempDir()
	spool := NewUsageSpool(dir, 1<<20)
	t.Cleanup(spool.Close)
	if spool == nil {
		t.Fatal("spool not armed")
	}
	// The previous binary's UsageEntry had no routing fields, so its JSON
	// lines carry none.
	line, err := json.Marshal(map[string]any{
		"EventID": "legacy-1", "RouteType": "openai", "ModelRequested": "glm-5", "StatusCode": 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usage-spill.jsonl"), append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	var got *service.UsageEntry
	flushed := spool.Replay(perRow(func(e *service.UsageEntry) error { got = e; return nil }), 10)
	if flushed != 1 || got == nil {
		t.Fatalf("flushed = %d, entry = %+v", flushed, got)
	}
	if got.EventID != "legacy-1" || got.StatusCode != 200 {
		t.Fatalf("legacy row corrupted: %+v", got)
	}
	if got.RoutingRuleID != 0 || got.RoutingRuleName != "" || got.RoutingZone != "" {
		t.Fatalf("legacy row routing trace = %d/%q/%q, want zeros", got.RoutingRuleID, got.RoutingRuleName, got.RoutingZone)
	}
}

// New lines carry the trace through a full write → replay round.
func TestUsageSpool_RoutingTraceSurvivesReplay(t *testing.T) {
	dir := t.TempDir()
	spool := NewUsageSpool(dir, 1<<20)
	t.Cleanup(spool.Close)
	if !spool.Write(&service.UsageEntry{
		EventID: "rt-1", RouteType: "openai", StatusCode: 200,
		RoutingRuleID: 42, RoutingRuleName: "internal-first", RoutingZone: "internal_owned",
	}) {
		t.Fatal("spool write failed")
	}
	var got *service.UsageEntry
	if flushed := spool.Replay(perRow(func(e *service.UsageEntry) error { got = e; return nil }), 10); flushed != 1 {
		t.Fatalf("flushed = %d", flushed)
	}
	if got == nil || got.RoutingRuleID != 42 || got.RoutingRuleName != "internal-first" || got.RoutingZone != "internal_owned" {
		t.Fatalf("replayed entry = %+v", got)
	}
}
