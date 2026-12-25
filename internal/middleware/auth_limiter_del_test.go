package middleware

import (
	"context"
	"fmt"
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

// A success does NOT forget the other credentials its address had rejected.
// It used to: a success proves only that the caller holds one valid key, which
// is exactly what someone trying keys holds too — see the test at the end of
// this file. The succeeded credential had no failures of its own here, so
// there is nothing to delete at all.
func TestAuth_SuccessLeavesTheAddressRejectedCredentials(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	dels := &delCounter{}
	rdb.AddHook(dels)
	RecordAuthFailure(rdb, "10.7.7.8", "wrong-1", time.Minute, "")
	RecordAuthFailure(rdb, "10.7.7.8", "wrong-2", time.Minute, "")

	if code := authenticatedRequest(authChain(rdb), "10.7.7.8"); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if n, _ := rdb.SCard(ctxBG(), "auth_fail:bad:10.7.7.8").Result(); n != 2 {
		t.Fatalf("the address's rejected credentials expire with their window, not with a success; %d left", n)
	}
	if dels.n != 0 {
		t.Fatalf("the success sent %d DEL(s), want none", dels.n)
	}
}

// A credential that failed from this address before it was fixed must not
// keep its count once it has succeeded: the next request with it is not
// refused for failures that are no longer happening. Its address keeps the
// record of the rejection itself.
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
	if n, _ := rdb.SCard(ctxBG(), "auth_fail:bad:10.7.7.10").Result(); n != 1 {
		t.Fatalf("the address's rejected credentials are not cleared by a success; %d left", n)
	}
	if dels.n != 1 {
		t.Fatalf("the success sent %d DEL(s), want exactly the one", dels.n)
	}
}

// When the limiter did not run for this request its counts are unknown: the
// credential's own count is cleared (it is cheap, and the credential just
// proved itself), the address's rejected credentials never are.
func TestAuth_SuccessWithTheLimiterNotRun(t *testing.T) {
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
	if n, _ := rdb.SCard(ctxBG(), "auth_fail:bad:10.7.7.9").Result(); n != 1 {
		t.Fatalf("the address's rejected credentials must stay; %d left", n)
	}
	if dels.n != 1 {
		t.Fatalf("the success sent %d DEL(s), want exactly the one (the credential's own count)", dels.n)
	}
}

// Someone who holds one valid key and tries others must still run into the
// address's limit. A success used to clear the address's rejected credentials,
// so one valid request between every two guesses kept it below the limit
// forever: an unlimited number of keys to try.
func TestAuth_AValidKeyDoesNotKeepASprayingAddressBelowItsLimit(t *testing.T) {
	resetFallback()
	rdb, _ := setupTestRedis(t)
	r := authChain(rdb) // the limit is 5 distinct credentials

	for i := 1; i < 5; i++ {
		RecordAuthFailure(rdb, "10.7.7.11", fmt.Sprintf("guess-%d", i), time.Minute, "")
		if code := authenticatedRequest(r, "10.7.7.11"); code != http.StatusOK {
			t.Fatalf("below the limit the valid key goes through; after %d guesses got %d", i, code)
		}
	}
	RecordAuthFailure(rdb, "10.7.7.11", "guess-5", time.Minute, "")
	if code := authenticatedRequest(r, "10.7.7.11"); code != http.StatusTooManyRequests {
		t.Fatalf("the limit is distinct rejected credentials, valid traffic in between or not; got %d", code)
	}
}

// The same without Redis: the in-process fallback counts the same way.
func TestAuth_AValidKeyDoesNotKeepASprayingAddressBelowItsLimit_NoRedis(t *testing.T) {
	resetFallback()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(AuthFailureLimit(nil, 3, time.Minute, ""))
	r.Use(Auth("config-secret", nil, nil, service.NoopPolicy{}, nil, nil))
	r.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })

	for i := 1; i < 3; i++ {
		RecordAuthFailure(nil, "10.7.7.12", fmt.Sprintf("guess-%d", i), time.Minute, "")
		if code := authenticatedRequest(r, "10.7.7.12"); code != http.StatusOK {
			t.Fatalf("below the limit the valid key goes through; after %d guesses got %d", i, code)
		}
	}
	RecordAuthFailure(nil, "10.7.7.12", "guess-3", time.Minute, "")
	if code := authenticatedRequest(r, "10.7.7.12"); code != http.StatusTooManyRequests {
		t.Fatalf("the fallback must refuse the address at its limit too; got %d", code)
	}
}
