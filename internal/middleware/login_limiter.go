package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// loginCheckAndIncrScript atomically checks the current count and increments if under the limit.
// This eliminates the TOCTOU window between GET and INCR in the previous implementation.
// Returns the new count after increment, or count+1 (a sentinel above the limit) when
// the limit is already reached — so callers comparing result > max reject those requests.
var loginCheckAndIncrScript = redis.NewScript(`
	local count = redis.call('GET', KEYS[1])
	if count and tonumber(count) >= tonumber(ARGV[1]) then
		return tonumber(count) + 1
	end
	local new_count = redis.call('INCR', KEYS[1])
	if new_count == 1 then
		redis.call('EXPIRE', KEYS[1], ARGV[2])
	end
	return new_count
`)

// loginFailScript counts one failed login for every key it is given.
var loginFailScript = redis.NewScript(`
	for i = 1, #KEYS do
		if redis.call('INCR', KEYS[i]) == 1 then
			redis.call('EXPIRE', KEYS[i], ARGV[1])
		end
	end
	return 1
`)

// loginReleaseScript gives back a slot the limiter reserved before the
// handler, for a request that was refused before its credentials were
// checked.
var loginReleaseScript = redis.NewScript(`
	local n = redis.call('DECR', KEYS[1])
	if n <= 0 then
		redis.call('DEL', KEYS[1])
	end
	return n
`)

// loginFailMult is how many failed logins an address may accumulate, across
// every account, as a multiple of the per-account limit. Password spraying
// (one account after another from one address) never fills a single
// account's limit; the address's own total stops it — while an office behind
// one address is not locked out because two people each mistyped their
// password ten times.
const loginFailMult = 3

// LoginAccountStepUpAfter is how many logins may fail for one account, from
// all addresses together, before a login for it has to solve a captcha even
// with the gate off for everyone else: someone is guessing that password,
// and no per-address limit sees them when each guess comes from another
// address.
const LoginAccountStepUpAfter = 5

// ctxLoginAccountFailures carries what the limiter read into the login
// handler: the account's failed logins from every address.
const ctxLoginAccountFailures = "login_account_failures"

// loginSubjectPeek caps how much of the body the limiter reads to learn the
// account; a login body is a few dozen bytes.
const loginSubjectPeek = 4 << 10

// LoginRateLimit creates middleware that limits login attempts, per address
// and — when the request is a login naming an account — per address AND
// account. Uses an atomic Lua script to check-and-increment before the
// handler runs, eliminating the TOCTOU race between GET and INCR. On success
// the reserved count is deleted.
//
// scope names the counter's key space (e.g. "login", "sso_login"). Every
// route using this limiter must pass its own: they used to share one key per
// IP, and because the limiter clears that key on any 200 response, a single
// call to the public captcha-issue route — which answers 200 whenever the
// captcha is enabled — reset the failed-login counter, so the per-IP login
// limit never held and the captcha-issue limit never accumulated (audit #4).
// Routes that must not reset on success use AdminRateLimit instead.
//
// A request that names no account (an SSO route, a body that is not a
// password login) is counted per address, as every request used to be.
//
// For a request that names an account, three counts apply:
//
//	login_limit:<scope>:<addr>:<subject>  attempts for that account from that
//	                                      address: at most maxAttempts, released by
//	                                      a successful login
//	login_fail_ip:<scope>:<addr>          failed logins from the address, every
//	                                      account: at most maxAttempts × 3, never
//	                                      released by a success (a valid login must
//	                                      not buy an attacker a fresh allowance)
//	login_fail_acct:<subject>             failed logins for the account, every
//	                                      address: released by a successful login,
//	                                      and what the login handler reads to ask
//	                                      for a captcha (see LoginAccountFailures)
func LoginRateLimit(rdb *redis.Client, maxAttempts int, window time.Duration, scope string) gin.HandlerFunc {
	if scope == "" {
		scope = "login"
	}
	return func(c *gin.Context) {
		if rdb == nil || maxAttempts <= 0 {
			c.Next()
			return
		}

		addr := rateLimitAddr(c.ClientIP())
		subject := loginSubject(c)
		reserved := "login_limit:" + scope + ":" + addr
		addrFails, acctFails := "", ""
		if subject != "" {
			reserved += ":" + subject
			addrFails = "login_fail_ip:" + scope + ":" + addr
			acctFails = "login_fail_acct:" + subject
		}
		ctx := context.Background()

		// Atomically check limit and increment. This reserves a slot before the handler.
		// Eval rather than Run: Run decides whether to retry on NOSCRIPT before a
		// pipelined command has executed, so inside a pipeline it would give up
		// on a Redis that has not loaded the script yet.
		pipe := rdb.Pipeline()
		slot := loginCheckAndIncrScript.Eval(ctx, pipe, []string{reserved}, maxAttempts, int(window.Seconds()))
		var addrCount, acctCount *redis.StringCmd
		if subject != "" {
			addrCount = pipe.Get(ctx, addrFails)
			acctCount = pipe.Get(ctx, acctFails)
		}
		_, _ = pipe.Exec(ctx)
		// Each command is asked on its own: a GET for an address or an
		// account with no failures yet answers redis.Nil, and that answer can
		// come back as Exec's error — treating it as a fault skipped every
		// check and never recorded a failure.
		if slot.Err() != nil {
			// Redis error: fail open
			c.Next()
			return
		}
		if n, _ := slot.Int64(); n > int64(maxAttempts) {
			tooManyLoginAttempts(c)
			return
		}
		if subject != "" {
			if addrCount.Err() == nil {
				if n, _ := addrCount.Int(); n >= maxAttempts*loginFailMult {
					// Refused before the credentials were checked: the slot
					// reserved above is not an attempt at the password.
					loginReleaseScript.Run(ctx, rdb, []string{reserved})
					tooManyLoginAttempts(c)
					return
				}
			}
			if acctCount.Err() == nil || errors.Is(acctCount.Err(), redis.Nil) {
				n, _ := acctCount.Int()
				c.Set(ctxLoginAccountFailures, n)
			}
		}

		// Wrap response writer to capture status code
		blw := &bodylessWriter{ResponseWriter: c.Writer, statusCode: http.StatusOK}
		c.Writer = blw

		c.Next()

		switch blw.statusCode {
		case http.StatusOK:
			// On success, delete the reserved count (releases the slot and
			// resets it) and forget the account's failures.
			keys := []string{reserved}
			if subject != "" {
				keys = append(keys, acctFails)
			}
			rdb.Del(ctx, keys...)
		case http.StatusUnauthorized:
			// Wrong credentials: one failure for the address and for the
			// account. The reserved slot already happened atomically above.
			if subject != "" {
				loginFailScript.Run(ctx, rdb, []string{addrFails, acctFails}, int(window.Seconds()))
			}
		case http.StatusBadRequest:
			// Refused before the credentials were checked — captcha_required,
			// a malformed body: not an attempt at the password.
			loginReleaseScript.Run(ctx, rdb, []string{reserved})
		}
	}
}

func tooManyLoginAttempts(c *gin.Context) {
	c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many login attempts, please try again later"})
	c.Abort()
}

// loginSubject is the account a login request names, digested for a key; ""
// when it names none. The body is peeked at and handed on unread.
func loginSubject(c *gin.Context) string {
	if c.Request.Body == nil || c.Request.Body == http.NoBody {
		return ""
	}
	if buffered := GetBodyBytes(c); len(buffered) > 0 {
		return loginSubjectOf(buffered)
	}
	head, err := io.ReadAll(io.LimitReader(c.Request.Body, loginSubjectPeek))
	c.Request.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head), c.Request.Body))
	if err != nil {
		return ""
	}
	return loginSubjectOf(head)
}

func loginSubjectOf(body []byte) string {
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	// Only a password login names an account. A body carrying a name alone
	// keeps the per-address limit: otherwise varying the name would buy an
	// address more attempts, and fail a stranger's account into a captcha.
	if json.Unmarshal(body, &input) != nil || input.Username == "" || input.Password == "" {
		return ""
	}
	return limiterDigest(input.Username)
}

// LoginAccountFailures is how many logins failed for the account this
// request names, from every address, in the limiter's window; -1 when the
// request names no account or the limiter could not read the count.
func LoginAccountFailures(c *gin.Context) int {
	if n, ok := c.Get(ctxLoginAccountFailures); ok {
		return n.(int)
	}
	return -1
}

// LoginFailuresForAccount is LoginAccountFailures for an account named on its
// own — the captcha issue route asks with ?username=.
func LoginFailuresForAccount(ctx context.Context, rdb *redis.Client, username string) int {
	if rdb == nil || username == "" {
		return 0
	}
	n, err := rdb.Get(ctx, "login_fail_acct:"+limiterDigest(username)).Int()
	if err != nil && !errors.Is(err, redis.Nil) {
		return 0
	}
	return n
}

// bodylessWriter wraps gin.ResponseWriter to capture the status code
// without intercepting the body.
type bodylessWriter struct {
	gin.ResponseWriter
	statusCode int
}

func (w *bodylessWriter) WriteHeader(code int) {
	w.statusCode = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *bodylessWriter) WriteHeaderNow() {
	w.statusCode = w.ResponseWriter.Status()
	w.ResponseWriter.WriteHeaderNow()
}
