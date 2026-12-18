package handler

import (
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// noteRoutingDecision copies the primary route's routing trace — the rule that
// shaped the request and the compute zone it was pinned to (000141) — into the
// gin context (under the keys middleware.AttributeUsage reads onto every usage
// row) and the response headers. Called right after the FIRST successful
// resolve of a gateway request, on the request goroutine (gin.Context is pooled
// and must not be read from a later goroutine).
//
// A guardrail reroute carries no rule id but still names the zone (and the rule
// "guardrail:<name>"), so the copy fires on either trace being present and
// overwrites wholesale rather than merging: the resolver's verdict is the last
// word on all three keys, never a partial edit of what the guardrail pinned.
// An unpinned, rule-free request touches nothing — the keys stay unset and the
// usage row keeps its zeros.
func noteRoutingDecision(c *gin.Context, routes []*router.RouteResult) {
	if len(routes) == 0 || routes[0] == nil {
		return
	}
	r := routes[0]
	if r.RoutingZone == "" && r.RoutingRuleID == 0 {
		return
	}
	c.Set(middleware.RoutingRuleIDKey, r.RoutingRuleID)
	c.Set(middleware.RoutingRuleNameKey, r.RoutingRuleName)
	c.Set(middleware.RoutingZoneKey, r.RoutingZone)
	if r.RoutingZone != "" {
		c.Header("X-CrossLink-Routing-Zone", r.RoutingZone)
	}
	if r.RoutingRuleName != "" {
		c.Header("X-CrossLink-Routing-Rule", r.RoutingRuleName)
	}
}
