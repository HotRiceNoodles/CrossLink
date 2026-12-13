package middleware

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Audit #19: a streaming Playground request holds its goroutine and its
// upstream connection for the whole response, and nothing bounded how many
// of them one user could keep open.

// limitedRouter serves POST / behind limiter for the user named in the
// X-Test-User header, then hands the request to last.
func limitedRouter(limiter gin.HandlerFunc, last gin.HandlerFunc) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		uid, _ := strconv.ParseInt(c.GetHeader("X-Test-User"), 10, 64)
		c.Set("user_id", uid)
	}, limiter, last)
	r.POST("/", func(*gin.Context) {})
	return r
}

func serveAs(r *gin.Engine, user int64) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("X-Test-User", strconv.FormatInt(user, 10))
	r.ServeHTTP(w, req)
	return w
}

func TestUserConcurrencyLimit_CapsInFlightPerUser(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	release := make(chan struct{})
	var mu sync.Mutex
	held := map[int64]int{}
	awaitHeld := func(user int64, n int) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			mu.Lock()
			got := held[user]
			mu.Unlock()
			if got == n {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("user %d never reached %d in-flight requests", user, n)
	}
	r := limitedRouter(UserConcurrencyLimit(2), func(c *gin.Context) {
		user := c.GetInt64("user_id")
		mu.Lock()
		held[user]++
		mu.Unlock()
		defer func() {
			mu.Lock()
			held[user]--
			mu.Unlock()
		}()
		<-release
		c.Status(http.StatusOK)
	})

	type result struct {
		user  int64
		code  int
		retry string
	}
	results := make(chan result, 8)
	start := func(user int64) {
		go func() {
			w := serveAs(r, user)
			results <- result{user: user, code: w.Code, retry: w.Header().Get("Retry-After")}
		}()
	}
	next := func(user int64) result {
		t.Helper()
		select {
		case got := <-results:
			assert.Equal(t, user, got.user)
			return got
		case <-time.After(2 * time.Second):
			t.Fatalf("no response for user %d", user)
			return result{}
		}
	}
	nextAny := func() result {
		t.Helper()
		select {
		case got := <-results:
			return got
		case <-time.After(2 * time.Second):
			t.Fatal("an admitted request never finished")
			return result{}
		}
	}

	start(1)
	start(1)
	awaitHeld(1, 2)

	start(1) // the third stream of the same user is refused, not queued
	refused := next(1)
	assert.Equal(t, http.StatusTooManyRequests, refused.code)
	assert.Equal(t, "1", refused.retry)

	start(2) // another user is not affected
	awaitHeld(2, 1)

	close(release)
	// The three admitted requests finish together; collect them in any order.
	finished := map[int64][]int{}
	for i := 0; i < 3; i++ {
		got := nextAny()
		finished[got.user] = append(finished[got.user], got.code)
	}
	assert.Equal(t, map[int64][]int{1: {http.StatusOK, http.StatusOK}, 2: {http.StatusOK}}, finished)

	// The slots were given back.
	assert.Equal(t, http.StatusOK, serveAs(r, 1).Code)
}

func TestUserConcurrencyLimit_Refusal(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	// Hold the only slot until the test says so.
	entered, release := make(chan struct{}), make(chan struct{})
	r := limitedRouter(UserConcurrencyLimit(1), func(c *gin.Context) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		c.Status(http.StatusOK)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveAs(r, 7)
	}()
	<-entered

	w := serveAs(r, 7)
	assert.Equal(t, http.StatusTooManyRequests, w.Code, "the request was refused before reaching the handler")
	assert.Equal(t, "1", w.Header().Get("Retry-After"))
	assert.JSONEq(t, `{"error":"too many concurrent requests","error_code":"concurrency_limit"}`, w.Body.String())

	close(release)
	<-done
	assert.Equal(t, http.StatusOK, serveAs(r, 7).Code)
}

func TestKeyedCounter_ForgetsIdleKeys(t *testing.T) {
	t.Parallel()
	k := &keyedCounter{held: map[string]int{}}
	a1, ok := k.acquire("a", 2)
	require.True(t, ok)
	a2, ok := k.acquire("a", 2)
	require.True(t, ok)
	_, ok = k.acquire("a", 2)
	assert.False(t, ok, "the key is at its limit")
	b, ok := k.acquire("b", 2)
	require.True(t, ok)
	assert.Equal(t, map[string]int{"a": 2, "b": 1}, k.held)

	a1() // releasing twice is harmless
	a1()
	assert.Equal(t, map[string]int{"a": 1, "b": 1}, k.held)
	a2() // nothing holds "a" any more: the key is dropped
	assert.Equal(t, map[string]int{"b": 1}, k.held)
	b()
	assert.Empty(t, k.held)
}
