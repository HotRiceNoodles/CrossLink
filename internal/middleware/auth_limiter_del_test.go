package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// delCounter counts the DEL commands a client sends.
type delCounter struct{ n int }

func (h *delCounter) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *delCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *delCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "del" {
			h.n++
		}
		return next(ctx, cmd)
	}
}

// authChain is the gateway's auth order — the failure limiter, then auth —
// behind the configuration key, so no database is involved.
func authChain(rdb *redis.Client) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(AuthFailureLimit(rdb, 5, time.Minute, ""))
	r.Use(Auth("config-secret", nil, rdb, service.NoopPolicy{}, nil, nil))
	r.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func authenticatedRequest(r *gin.Engine, ip string) int {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer config-secret")
	req.RemoteAddr = ip + ":5555"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// Nearly every request comes from an address without failures: its success
// must not cost a Redis DEL — the limiter already read that there is no
// counter to clear.
func TestAuth_SuccessSendsNoDelWithoutFailures(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	dels := &delCounter{}
	rdb.AddHook(dels)

	if code := authenticatedRequest(authChain(rdb), "10.7.7.7"); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if dels.n != 0 {
		t.Fatalf("a success from an address without failures sent %d DEL(s), want none", dels.n)
	}
}

// With failures on record the success still clears them.
func TestAuth_SuccessClearsRecordedFailures(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	dels := &delCounter{}
	rdb.AddHook(dels)
	RecordAuthFailure(rdb, "10.7.7.8", "wrong-1", time.Minute, "")
	RecordAuthFailure(rdb, "10.7.7.8", "wrong-2", time.Minute, "")

	if code := authenticatedRequest(authChain(rdb), "10.7.7.8"); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if exists, _ := rdb.Exists(ctxBG(), "auth_fail:bad:10.7.7.8").Result(); exists != 0 {
		t.Fatal("the address's rejected credentials must be cleared by a success")
	}
	if dels.n != 1 {
		t.Fatalf("the success sent %d DEL(s), want exactly the one", dels.n)
	}
}

// A credential that failed from this address before it was fixed must not
// keep its count once it has succeeded: the next request with it is not
// refused for failures that are no longer happening.
func TestAuth_SuccessClearsTheCredentialOwnCount(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	dels := &delCounter{}
	rdb.AddHook(dels)
	for i := 0; i < 4; i++ {
		RecordAuthFailure(rdb, "10.7.7.10", "config-secret", time.Minute, "")
	}

	if code := authenticatedRequest(authChain(rdb), "10.7.7.10"); code != http.StatusOK {
		t.Fatalf("expected 200 (below the pair limit), got %d", code)
	}
	if exists, _ := rdb.Exists(ctxBG(), authFailCredKey("", "10.7.7.10", credentialDigest("config-secret"))).Result(); exists != 0 {
		t.Fatal("the credential's own count must be cleared by its success")
	}
	if exists, _ := rdb.Exists(ctxBG(), "auth_fail:bad:10.7.7.10").Result(); exists != 0 {
		t.Fatal("the address's rejected credentials must be cleared by a success")
	}
	if dels.n != 1 {
		t.Fatalf("both keys go in one DEL, got %d", dels.n)
	}
}

// When the limiter did not run for this request the counter's state is
// unknown: the success clears it the way it always did.
func TestAuth_SuccessClearsWhenLimiterDidNotRun(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	dels := &delCounter{}
	rdb.AddHook(dels)
	RecordAuthFailure(rdb, "10.7.7.9", "", time.Minute, "")

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Auth("config-secret", nil, rdb, service.NoopPolicy{}, nil, nil))
	r.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })

	if code := authenticatedRequest(r, "10.7.7.9"); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if exists, _ := rdb.Exists(ctxBG(), "auth_fail:bad:10.7.7.9").Result(); exists != 0 {
		t.Fatal("the failure counter must be cleared when the limiter did not run")
	}
	if dels.n != 1 {
		t.Fatalf("the success sent %d DEL(s), want exactly the one", dels.n)
	}
}
