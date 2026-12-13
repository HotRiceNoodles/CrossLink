package middleware

import (
	"fmt"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
)

// PlaygroundUserStreamLimit is how many streaming Playground requests one
// signed-in user may have in flight at once. A stream holds its request — a
// goroutine and an upstream connection — for the whole response.
const PlaygroundUserStreamLimit = 4

// UserConcurrencyLimit refuses a request from a user who already has limit
// requests in flight on the routes it guards; nothing is queued. Share one
// handler between routes to count them together. The count is per process.
func UserConcurrencyLimit(limit int) gin.HandlerFunc {
	inFlight := &keyedCounter{held: map[string]int{}}
	return func(c *gin.Context) {
		release, ok := inFlight.acquire(fmt.Sprint(c.GetInt64("user_id")), limit)
		if !ok {
			c.Header("Retry-After", "1")
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error": "too many concurrent requests", "error_code": "concurrency_limit",
			})
			c.Abort()
			return
		}
		defer release()
		c.Next()
	}
}

// keyedCounter counts in-flight requests per key and forgets a key once
// nothing holds it, so a limiter over caller-chosen keys (user, API key,
// organization) does not grow with the number of keys ever seen. The limit
// is the caller's: acquire takes it per call.
type keyedCounter struct {
	mu   sync.Mutex
	held map[string]int
}

// acquire takes a slot for key against limit. The returned release function
// is idempotent.
func (k *keyedCounter) acquire(key string, limit int) (release func(), ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.held[key] >= limit {
		return nil, false
	}
	k.held[key]++
	var once sync.Once
	return func() { once.Do(func() { k.release(key) }) }, true
}

func (k *keyedCounter) release(key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.held[key] <= 1 {
		delete(k.held, key)
		return
	}
	k.held[key]--
}
