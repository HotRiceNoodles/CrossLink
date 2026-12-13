package middleware

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
)

// ConcurrencyLimit bounds in-flight requests for the whole group it guards.
func ConcurrencyLimit(maxConcurrent int) gin.HandlerFunc {
	return TenantConcurrencyLimit(maxConcurrent, 0, 0)
}

// TenantConcurrencyLimit bounds in-flight requests at three levels: the
// whole group (maxConcurrent), one API key (perKey) and one organization
// (perOrg). A limit of 0 disables its level. A key with its own
// ConcurrencyLimit is held to that instead of perKey; without one it follows
// the deployment's perKey. Without the tenant levels a single key could hold
// every global slot and starve all the others (audit #18). The counts are
// kept per process.
//
// A request refused by a tenant level has already given its global slot
// back. It answers 429 with Retry-After, where a full global pool answers
// 503: the client should not retry at once into a saturated server. A
// request that carries no API key (the configuration master key) is the
// platform itself and is counted by the global level only.
func TenantConcurrencyLimit(maxConcurrent, perKey, perOrg int) gin.HandlerFunc {
	global := make(chan struct{}, maxConcurrent)
	keys := &keyedCounter{held: map[string]int{}}
	orgs := &keyedCounter{held: map[string]int{}}
	return func(c *gin.Context) {
		select {
		case global <- struct{}{}:
			defer func() { <-global }()
		default:
			writeGatewayError(c, http.StatusServiceUnavailable, "rate_limit_error", "server at capacity, try again")
			return
		}
		stored, _ := c.Get("api_key")
		key, _ := stored.(*model.APIKey)
		if key == nil {
			c.Next()
			return
		}
		org := ""
		if key.OrgID != nil {
			org = strconv.FormatInt(*key.OrgID, 10)
		}
		keyLimit := perKey
		if key.ConcurrencyLimit > 0 {
			keyLimit = key.ConcurrencyLimit
		}
		for _, level := range []struct {
			name    string
			limit   int
			counter *keyedCounter
			id      string
		}{
			{"key", keyLimit, keys, strconv.FormatInt(key.ID, 10)},
			{"organization", perOrg, orgs, org},
		} {
			if level.limit <= 0 || level.id == "" {
				continue
			}
			release, ok := level.counter.acquire(level.id, level.limit)
			if !ok {
				c.Header("Retry-After", "1")
				writeGatewayError(c, http.StatusTooManyRequests, "rate_limit_error", fmt.Sprintf("too many concurrent requests for this %s, try again later", level.name))
				return
			}
			defer release()
		}
		c.Next()
	}
}
