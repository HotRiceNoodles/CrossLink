package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// The routing trace reaches every usage row through AttributeUsage — the one
// choke point all entry literals pass — so a row can never drop it.
func TestAttributeUsage_CopiesRoutingTrace(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("routing_rule_id", int64(42))
	c.Set("routing_rule_name", "internal-first")
	c.Set("routing_zone", "internal_owned")

	entry := AttributeUsage(c, &service.UsageEntry{})
	if entry.RoutingRuleID != 42 || entry.RoutingRuleName != "internal-first" || entry.RoutingZone != "internal_owned" {
		t.Fatalf("entry routing trace = %d/%q/%q", entry.RoutingRuleID, entry.RoutingRuleName, entry.RoutingZone)
	}
}

func TestAttributeUsage_UnroutedRequestLeavesZeros(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	entry := AttributeUsage(c, &service.UsageEntry{})
	if entry.RoutingRuleID != 0 || entry.RoutingRuleName != "" || entry.RoutingZone != "" {
		t.Fatalf("entry routing trace = %d/%q/%q, want zeros", entry.RoutingRuleID, entry.RoutingRuleName, entry.RoutingZone)
	}
}
