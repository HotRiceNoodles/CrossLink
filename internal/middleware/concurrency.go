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
// (perOrg). A limit of 0 disables its level. Without the tenant levels a
// single key could hold every global slot and starve all the others (audit
// #18). The counts are kept per process.
//
// A request refused by a tenant level has already given its global slot
// back. It answers 429 with Retry-After, where a full global pool answers
// 503: the client should not retry at once into a saturated server. A
// request that carries no API key (the configuration master key) is the
// platform itself and is counted by the global level only.
func TenantConcurrencyLimit(maxConcurrent, perKey, perOrg int) gin.HandlerFunc {
	global := make(chan struct{}, maxConcurrent)
	keys := &keyedCounter{limit: perKey, held: map[string]int{}}
	orgs := &keyedCounter{limit: perOrg, held: map[string]int{}}
	return func(c *gin.Context) {
		select {
		case global <- struct{}{}:
			defer func() { <-global }()
		default:
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"type":  "error",
				"error": gin.H{"type": "rate_limit_error", "message": "server at capacity, try again"},
			})
			c.Abort()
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
		for _, level := range []struct {
			name    string
			limit   int
			counter *keyedCounter
			id      string
		}{
			{"key", perKey, keys, strconv.FormatInt(key.ID, 10)},
			{"organization", perOrg, orgs, org},
		} {
			if level.limit <= 0 || level.id == "" {
				continue
			}
			release, ok := level.counter.acquire(level.id)
			if !ok {
				c.Header("Retry-After", "1")
				c.JSON(http.StatusTooManyRequests, gin.H{
					"type": "error",
					"error": gin.H{
						"type":    "rate_limit_error",
						"message": fmt.Sprintf("too many concurrent requests for this %s, try again later", level.name),
					},
				})
				c.Abort()
				return
			}
			defer release()
		}
		c.Next()
	}
}
