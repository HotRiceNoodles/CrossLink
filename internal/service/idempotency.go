package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type IdempotencyCache struct {
	rdb *redis.Client
	ttl time.Duration
	// renewEvery is how often a held processing marker is renewed: well
	// inside its life, so one failed renewal is not the end of the protection.
	renewEvery time.Duration
	// holdMax is how long one claim keeps renewing its marker at most
	// (idempotencyHoldMax); a field so a test can shorten it.
	holdMax time.Duration
}

const MaxIdempotencyKeyLen = 256

type CachedResponse struct {
	StatusCode int               `json:"status_code"`
	Body       json.RawMessage   `json:"body"`
	Headers    map[string]string `json:"headers,omitempty"`
	// Phase-1 effort replay binding (2026-11-25 checklist §6.2): what was
	// asked (endpoint + request fingerprint) and what executed (provider/
	// model). The replay path verifies the CURRENT policy of the ORIGINAL
	// target — not just "some candidate is still compatible" — so a result
	// produced by a since-deauthorized route is refused instead of re-served.
	// Zero values = legacy entry written before the binding existed; callers
	// apply the conservative full re-check for those.
	Endpoint     string `json:"endpoint,omitempty"`
	Fingerprint  string `json:"fingerprint,omitempty"`
	ExecProvider string `json:"exec_provider,omitempty"`
	ExecModel    string `json:"exec_model,omitempty"`
}

// IdemVerdict is the outcome of a verified idempotency read.
type IdemVerdict string

const (
	IdemMiss     IdemVerdict = "miss"
	IdemOK       IdemVerdict = "ok"
	IdemConflict IdemVerdict = "conflict"
)

// IdemBinding carries the replay-binding fields into SetWithBinding.
type IdemBinding struct {
	Endpoint     string
	Fingerprint  string
	ExecProvider string
	ExecModel    string
}

func NewIdempotencyCache(rdb *redis.Client) *IdempotencyCache {
	return newIdempotencyCache(rdb, idempotencyProcessingTTL/3)
}

// newIdempotencyCache is the constructor with the renewal interval spelled
// out: the test seam, for a test that watches a marker being renewed — or
// not. The interval is a field, not a package variable: nothing a test
// restores afterwards is read by a renewal still running.
func newIdempotencyCache(rdb *redis.Client, renewEvery time.Duration) *IdempotencyCache {
	return &IdempotencyCache{rdb: rdb, ttl: time.Hour, renewEvery: renewEvery, holdMax: idempotencyHoldMax}
}

func (c *IdempotencyCache) Get(ctx context.Context, apiKeyID int64, key string) (*CachedResponse, bool) {
	if len(key) == 0 || len(key) > MaxIdempotencyKeyLen {
		return nil, false
	}
	redisKey := fmt.Sprintf("idem:%d:%s", apiKeyID, key)
	val, err := c.rdb.Get(ctx, redisKey).Bytes()
	if err == redis.Nil {
		return nil, false
	}
	if err != nil {
		slog.Warn("idempotency cache get failed", "error", err)
		return nil, false
	}
	var resp CachedResponse
	if err := json.Unmarshal(val, &resp); err != nil {
		return nil, false
	}
	return &resp, true
}

// GetVerified is the SHARED read entry (checklist §6.2): beside the lookup it
// enforces endpoint + request-fingerprint matching, because one API key's
// idempotency key space (`idem:<apiKeyID>:<key>`) is shared across
// /v1/messages, /v1/chat/completions and the video endpoints. A verdict of
// IdemConflict carries a client-facing reason; zero-upstream-call guarantees
// are the caller's (it must reply, never re-execute, on conflict).
func (c *IdempotencyCache) GetVerified(ctx context.Context, apiKeyID int64, key, endpoint, fingerprint string) (*CachedResponse, IdemVerdict, string) {
	resp, ok := c.Get(ctx, apiKeyID, key)
	if !ok {
		return nil, IdemMiss, ""
	}
	if resp.Endpoint != "" && resp.Endpoint != endpoint {
		return nil, IdemConflict, "idempotency key was created on a different endpoint; use a unique key per endpoint"
	}
	if resp.Fingerprint != "" && resp.Fingerprint != fingerprint {
		return nil, IdemConflict, "idempotency key was used with a different request body; use a unique key per request"
	}
	return resp, IdemOK, ""
}

// SetWithBinding stores the response together with its replay binding.
func (c *IdempotencyCache) SetWithBinding(ctx context.Context, apiKeyID int64, key string, resp *CachedResponse, b IdemBinding) error {
	resp.Endpoint = b.Endpoint
	resp.Fingerprint = b.Fingerprint
	resp.ExecProvider = b.ExecProvider
	resp.ExecModel = b.ExecModel
	return c.Set(ctx, apiKeyID, key, resp)
}

func (c *IdempotencyCache) Set(ctx context.Context, apiKeyID int64, key string, resp *CachedResponse) error {
	if len(key) == 0 || len(key) > MaxIdempotencyKeyLen {
		slog.Warn("idempotency key rejected", "key_len", len(key))
		return nil
	}
	redisKey := fmt.Sprintf("idem:%d:%s", apiKeyID, key)
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, redisKey, data, c.ttl).Err()
}

// idempotencyProcessingTTL is how long a processing marker lives on its own:
// a request that crashes without releasing must not poison its key for longer.
// While the request is running the marker is renewed (TryAcquire), so the two
// minutes are not also a limit on how long a request may take.
const idempotencyProcessingTTL = 2 * time.Minute

// idemMarkerTimeout bounds one renewal or release, so that a store that does
// not answer never holds the request that is finishing.
const idemMarkerTimeout = 5 * time.Second

// idempotencyHoldMax bounds how long one claim renews its marker. A request
// ends well inside it — the stream cap, the server's timeouts, the client
// going away — so a claim still held after it was leaked by a path that
// forgot to release it. Its marker is then left to expire instead of being
// renewed for the life of the process, during which every later request with
// the same key was answered 409. A stream cap configured longer is honoured
// (see hold).
const idempotencyHoldMax = time.Hour

// A marker is renewed, and released, only by the request that wrote it: each
// is written with a token, and the scripts act on the marker only while it
// still carries that token. A request whose marker was left to expire — the
// store was unreachable, the process was stalled — and that finishes after a
// later request claimed the same key must not touch that later marker.
var (
	idemRenewScript = redis.NewScript(`if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('PEXPIRE', KEYS[1], ARGV[2]) end return 0`)
	idemFreeScript  = redis.NewScript(`if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0`)
)

func idemToken() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// TryAcquire atomically claims the idempotency key for in-flight execution
// (SETNX on a processing marker). It closes the concurrent-duplicate window
// between Get (miss) and Set: without it, two requests sharing a key both saw
// "no cached response" and both executed (double upstream calls, double
// billing).
//
// ok is false while another request with the same key is in flight. Otherwise
// release lets go of the claim — the key is reusable at once (the request
// finished and the result cache takes over, or failed). Until it is called
// the marker is renewed, so a request that runs longer than the marker's own
// life — a slow stream, a reasoning model — keeps the protection all the way:
// the marker used to expire after two minutes whatever the request was doing,
// and a duplicate sent after that ran a second time. The claim fails open on a
// store error, as Get does: the request proceeds, unprotected.
func (c *IdempotencyCache) TryAcquire(ctx context.Context, apiKeyID int64, key string) (release func(), ok bool) {
	if len(key) == 0 || len(key) > MaxIdempotencyKeyLen {
		return func() {}, true // invalid keys were never protected; don't block the request
	}
	redisKey := fmt.Sprintf("idem:proc:%d:%s", apiKeyID, key)
	token := idemToken()
	acquired, err := c.rdb.SetNX(ctx, redisKey, token, idempotencyProcessingTTL).Result() //nolint:staticcheck // SA1019 targets go-redis >= 9.7 Set(…, redis.NX); pinned v9.18.0 Set takes no options
	if err != nil {
		slog.Warn("idempotency acquire failed", "error", err)
		return func() {}, true
	}
	if !acquired {
		return nil, false
	}
	return c.hold(redisKey, token), true
}

// hold renews the marker until the returned function is called, and then
// releases it. Calling it more than once is harmless. Renewal also stops by
// itself once the claim has been held for its bound (idempotencyHoldMax, or
// the stream cap plus the marker's life when that is longer): the marker is
// then left to expire, so a release that never comes does not hold the key
// for good.
func (c *IdempotencyCache) hold(redisKey, token string) (release func()) {
	bound := c.holdMax
	if max := StreamMaxDuration(); max > 0 && max+idempotencyProcessingTTL > bound {
		bound = max + idempotencyProcessingTTL
	}
	ctx, cancel := context.WithCancel(context.Background())
	ticker := time.NewTicker(c.renewEvery)
	timer := time.NewTimer(bound)
	go func() {
		defer ticker.Stop()
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				slog.Warn("idempotency claim held past its bound; its marker is left to expire",
					"bound", bound.String())
				cancel()
				return
			case <-ticker.C:
				c.runOnMarker(ctx, idemRenewScript, redisKey, token, idempotencyProcessingTTL.Milliseconds())
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			c.runOnMarker(context.Background(), idemFreeScript, redisKey, token)
		})
	}
}

// runOnMarker runs one of the marker scripts and logs a failure: neither a
// failed renewal nor a failed release has anything to fall back to.
func (c *IdempotencyCache) runOnMarker(ctx context.Context, script *redis.Script, redisKey, token string, args ...interface{}) {
	runCtx, cancel := context.WithTimeout(ctx, idemMarkerTimeout)
	defer cancel()
	if err := script.Run(runCtx, c.rdb, []string{redisKey}, append([]interface{}{token}, args...)...).Err(); err != nil && ctx.Err() == nil {
		slog.Warn("idempotency marker update failed", "error", err)
	}
}
