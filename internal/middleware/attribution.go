package middleware

import (
	"encoding/json"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
)

const attributionKey = "usage_attribution"

// Gin keys the routing trace is recorded under: the handler after a resolve,
// the Cache middleware on a HIT, GuardrailsRequest on a reroute it answers
// itself. AttributeUsage copies them onto every usage row.
const (
	RoutingRuleIDKey   = "routing_rule_id"
	RoutingRuleNameKey = "routing_rule_name"
	RoutingZoneKey     = "routing_zone"
	// ClassifierIDKey / ClassifierDetailKey hold the routing classifier's
	// account of the request (000144): the traits middleware's sink writes
	// them when the engine classifies, on the request goroutine.
	ClassifierIDKey     = "classifier_id"
	ClassifierDetailKey = "classifier_detail"
)

// AttributionResolve reads a request's attribution once, right after Auth, and
// keeps it on the context for every usage row the request produces. The cost
// center is the key's team's, read through the cache the budget and rate-limit
// middlewares share. When that lookup fails the cost center is left out and
// the request proceeds: an unattributed row undercounts one dimension, a
// refused request loses the call.
//
// The same pass puts the caller's scope — the key's organization, team and
// project — on the request context, where the plan pool reads it to prefer the
// accounts allocated to that caller (router.CallerScopeFrom).
func AttributionResolve(teamCache *TeamCache) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := GetAPIKeyFromContext(c)
		var team *model.Team
		if key != nil && teamCache != nil && key.TeamID != nil && *key.TeamID > 0 {
			team, _ = teamCache.GetSafe(c.Request.Context(), *key.TeamID)
		}
		attribution := service.AttributionOf(key, team, c.GetInt64("user_id"))
		c.Set(attributionKey, attribution)
		c.Request = c.Request.WithContext(router.ContextWithCallerScope(c.Request.Context(), service.CallerScopeOf(key, attribution)))
		c.Next()
	}
}

// UsageAttribution returns the request's attribution. Read it before detaching
// from the request (before a `go func()` that logs the row): gin.Context is
// pooled and reused the moment the request returns.
func UsageAttribution(c *gin.Context) service.Attribution {
	if v, ok := c.Get(attributionKey); ok {
		if a, ok := v.(service.Attribution); ok {
			return a
		}
	}
	// Routes without AttributionResolve (the admin routes) still attribute the
	// signed-in caller and whatever key the context carries.
	return service.AttributionOf(GetAPIKeyFromContext(c), nil, c.GetInt64("user_id"))
}

// AttributeUsage copies the request's attribution onto a usage entry and
// returns the entry, so it can wrap a literal at the call site. The routing
// trace (rule + pinned compute zone) rides along at this single choke point
// too: the routing pipeline wrote it into the gin context after resolve, and
// every entry-literal call site goes through here, so no row can drop it.
func AttributeUsage(c *gin.Context, entry *service.UsageEntry) *service.UsageEntry {
	UsageAttribution(c).ApplyTo(entry)
	entry.RoutingRuleID = c.GetInt64(RoutingRuleIDKey)
	entry.RoutingRuleName = c.GetString(RoutingRuleNameKey)
	entry.RoutingZone = c.GetString(RoutingZoneKey)
	// The classifier's account rides the same choke point. A trace without
	// an id is none (the sink never writes one, but a row must not carry a
	// detail that names no classifier).
	if trace, ok := c.Get(ClassifierDetailKey); ok {
		if t, ok := trace.(router.LabelTrace); ok && t.ClassifierID != 0 {
			if raw, err := json.Marshal(t); err == nil {
				entry.ClassifierID = t.ClassifierID
				entry.ClassifierDetail = datatypes.JSON(raw)
			}
		}
	}
	return entry
}
