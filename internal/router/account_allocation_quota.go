package router

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/redis/go-redis/v9"
)

// Monthly usage of the plan pool's directed allocations (migration 000140).
//
// An allocation caps what one organization, team or project may use of one
// account per UTC calendar month. This tracker counts that spend so the
// resolver can tell whether a caller still has a share left. It is a much
// smaller cousin of AccountQuotaTracker: one hash per account and month, one
// field pair per subject, with the same Redis-first / in-process-on-failure
// shape and the same acceptance that a Redis outage undercounts.

// AllocationKey names one subject's usage inside one account.
type AllocationKey struct {
	AccountID int64
	Scope     string
	TargetID  int64
}

func (k AllocationKey) field() string { return fmt.Sprintf("%s:%d", k.Scope, k.TargetID) }

var allocTTLMonth = 62 * 24 * time.Hour

// memAllocationCap bounds the in-process fallback; only allocated subjects
// are ever recorded, so the map is small in practice.
const memAllocationCap = 20000

func allocationKeyMonth(accountID int64, period string) string {
	return fmt.Sprintf("cl:acct_alloc:mo:%d:%s", accountID, period)
}

// allocationRecordScript adds one request to a subject's monthly counters.
// KEYS: the account's month hash. ARGV: scope, target id, requests, tokens,
// key TTL. Fields are <scope>:<target>:r and :t.
var allocationRecordScript = redis.NewScript(`
local base = ARGV[1] .. ':' .. ARGV[2]
redis.call('HINCRBY', KEYS[1], base .. ':r', tonumber(ARGV[3]))
redis.call('HINCRBY', KEYS[1], base .. ':t', tonumber(ARGV[4]))
redis.call('EXPIRE', KEYS[1], tonumber(ARGV[5]))
return 1
`)

// AccountAllocationTracker records and reads model.AllocationUsage. A nil
// *redis.Client keeps it in in-process mode for good.
type AccountAllocationTracker struct {
	rdb *redis.Client
	mem memAllocationQuota
	// degradedUntil (unix nanos) is set when Redis fails; until then calls go
	// to memory straight away instead of paying a failing round trip each.
	degradedUntil atomic.Int64
}

func NewAccountAllocationTracker(rdb *redis.Client) *AccountAllocationTracker {
	return &AccountAllocationTracker{rdb: rdb}
}

// Record adds one settled request to a subject's monthly counters. The error
// is for diagnostics: the request is always recorded in the fallback store.
func (t *AccountAllocationTracker) Record(ctx context.Context, key AllocationKey, requests, tokens int64) error {
	if t == nil || key.AccountID <= 0 || (requests == 0 && tokens == 0) {
		return nil
	}
	now := time.Now().UTC()
	if t.useMemory() {
		t.mem.record(key, requests, tokens, now)
		return nil
	}
	err := allocationRecordScript.Run(ctx, t.rdb,
		[]string{allocationKeyMonth(key.AccountID, quotaMonthPeriod(now))},
		key.Scope, key.TargetID, requests, tokens, int(allocTTLMonth.Seconds()),
	).Err()
	if err != nil {
		if ctx.Err() == nil {
			t.degrade()
			slog.Warn("account allocation: redis write failed, counting in process", "account_id", key.AccountID, "scope", key.Scope, "error", err)
		}
		t.mem.record(key, requests, tokens, now)
		return err
	}
	return nil
}

// UsageMany returns the current month's usage of each key, in order, in one
// round trip. A failed Redis yields the in-process counts and the error.
func (t *AccountAllocationTracker) UsageMany(ctx context.Context, keys []AllocationKey) ([]model.AllocationUsage, error) {
	if t == nil || len(keys) == 0 {
		return nil, nil
	}
	now := time.Now().UTC()
	if t.useMemory() {
		return t.mem.usage(keys, now), nil
	}
	period := quotaMonthPeriod(now)
	// One HGETALL per account, all in a single round trip; the hash holds
	// only the subjects allocated to that account.
	type accountRead struct {
		accountID int64
		idx       []int
	}
	byAccount := make(map[int64][]int, len(keys))
	for i, k := range keys {
		byAccount[k.AccountID] = append(byAccount[k.AccountID], i)
	}
	reads := make([]accountRead, 0, len(byAccount))
	for accountID, idx := range byAccount {
		reads = append(reads, accountRead{accountID: accountID, idx: idx})
	}
	cmds := make([]*redis.MapStringStringCmd, 0, len(reads))
	_, err := t.rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, rd := range reads {
			cmds = append(cmds, pipe.HGetAll(ctx, allocationKeyMonth(rd.accountID, period)))
		}
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			t.degrade()
			slog.Warn("account allocation: redis read failed, using in-process counts", "error", err)
		}
		return t.mem.usage(keys, now), err
	}
	out := make([]model.AllocationUsage, len(keys))
	for n, rd := range reads {
		if n >= len(cmds) {
			break
		}
		values := cmds[n].Val()
		for _, i := range rd.idx {
			f := keys[i].field()
			out[i] = model.AllocationUsage{Requests: atoi64(values[f+":r"]), Tokens: atoi64(values[f+":t"])}
		}
	}
	return out, nil
}

func (t *AccountAllocationTracker) useMemory() bool {
	return t.rdb == nil || time.Now().UnixNano() < t.degradedUntil.Load()
}

func (t *AccountAllocationTracker) degrade() {
	t.degradedUntil.Store(time.Now().Add(quotaRedisRetryGap).UnixNano())
}

// ── in-process fallback ──

type memAllocationQuota struct {
	mu       sync.Mutex
	counters map[string][2]int64 // account|scope|target|month -> {requests, tokens}
}

func memAllocationKey(k AllocationKey, period string) string {
	return fmt.Sprintf("%d|%s|%d|%s", k.AccountID, k.Scope, k.TargetID, period)
}

func (m *memAllocationQuota) record(k AllocationKey, requests, tokens int64, now time.Time) {
	id := memAllocationKey(k, quotaMonthPeriod(now))
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counters == nil {
		m.counters = make(map[string][2]int64)
	}
	if _, ok := m.counters[id]; !ok && len(m.counters) >= memAllocationCap {
		m.sweepLocked(now)
	}
	c := m.counters[id]
	c[0] += requests
	c[1] += tokens
	m.counters[id] = c
}

func (m *memAllocationQuota) usage(keys []AllocationKey, now time.Time) []model.AllocationUsage {
	period := quotaMonthPeriod(now)
	out := make([]model.AllocationUsage, len(keys))
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, k := range keys {
		if c, ok := m.counters[memAllocationKey(k, period)]; ok {
			out[i] = model.AllocationUsage{Requests: c[0], Tokens: c[1]}
		}
	}
	return out
}

// sweepLocked drops the counters of past months, then arbitrary ones if the
// cap still does not hold.
func (m *memAllocationQuota) sweepLocked(now time.Time) {
	period := quotaMonthPeriod(now)
	for id := range m.counters {
		if !strings.HasSuffix(id, "|"+period) {
			delete(m.counters, id)
		}
	}
	for id := range m.counters {
		if len(m.counters) < memAllocationCap {
			break
		}
		delete(m.counters, id)
	}
}
