package middleware

import (
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

const attributionKey = "usage_attribution"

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
// returns the entry, so it can wrap a literal at the call site.
func AttributeUsage(c *gin.Context, entry *service.UsageEntry) *service.UsageEntry {
	UsageAttribution(c).ApplyTo(entry)
	return entry
}
