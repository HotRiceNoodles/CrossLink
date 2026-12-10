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
	"github.com/crosslink/internal/provider"
	"github.com/redis/go-redis/v9"
)

// Local rolling-window quota tracking for plan-pool accounts (design §7.2).
//
// Vendors meter Coding/Token Plans by rolling windows (5h, 7d, calendar week,
// month). The gateway only learns of an exhausted window from a 429, by which
// time the request is lost; this tracker counts what each account already
// spent so the resolver can steer new sessions to the accounts with the most
// headroom before that happens.
//
// Redis is the primary store (one replica's requests count for all). When
// Redis fails, the tracker switches to an in-process ring of the same shape
// for a short gap and tries Redis again afterwards — during the outage each
// replica counts only its own traffic, which undercounts; that is accepted,
// since the local windows are advisory and the upstream 429 remains the
// backstop.

const (
	quotaBucket5hSeconds = 300
	quotaBuckets5h       = 60 // 5h / 5m
	quotaBucket1hSeconds = 3600
	quotaBuckets7d       = 168 // 7d / 1h

	// memQuotaCap bounds the in-process fallback. Only pool accounts are ever
	// recorded, so the map is small in practice; the cap is hygiene.
	memQuotaCap = 10000
)

var (
	quotaTTL5h    = 6 * time.Hour
	quotaTTL7d    = 8 * 24 * time.Hour
	quotaTTLWeek  = 14 * 24 * time.Hour
	quotaTTLMonth = 62 * 24 * time.Hour

	// quotaRedisRetryGap is how long a failing Redis is skipped before the
	// next call tries it again.
	quotaRedisRetryGap = 2 * time.Second
)

func quotaKey5h(id int64) string { return fmt.Sprintf("cl:acct_quota:5h:%d", id) }
func quotaKey7d(id int64) string { return fmt.Sprintf("cl:acct_quota:7d:%d", id) }
func quotaWeekPeriod(t time.Time) string {
	y, w := t.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w)
}
func quotaMonthPeriod(t time.Time) string { return t.Format("2006-01") }

func quotaKeyWeek(id int64, period string) string {
	return fmt.Sprintf("cl:acct_quota:wk:%d:%s", id, period)
}
func quotaKeyMonth(id int64, period string) string {
	return fmt.Sprintf("cl:acct_quota:mo:%d:%s", id, period)
}

// quotaRecordScript adds one request to an account's windows and prunes the
// buckets that fell out of the rolling windows. KEYS: 5h hash, 7d hash, week
// counter, month counter. ARGV: now (unix seconds), requests, tokens, then
// per rolling hash its bucket width in seconds, the bucket count to keep and
// the key TTL, then the TTLs of the two counters. Bucket fields are r:<b>
// (requests) and t:<b> (tokens); counters use the plain fields r and t.
var quotaRecordScript = redis.NewScript(`
local now = tonumber(ARGV[1])
local req = tonumber(ARGV[2])
local tok = tonumber(ARGV[3])
local function roll(key, width, keep, ttl)
  local b = math.floor(now / width)
  local minb = b - keep + 1
  redis.call('HINCRBY', key, 'r:' .. b, req)
  redis.call('HINCRBY', key, 't:' .. b, tok)
  local stale = {}
  local fields = redis.call('HKEYS', key)
  for i = 1, #fields do
    local lb = tonumber(string.sub(fields[i], 3))
    if lb ~= nil and lb < minb then stale[#stale + 1] = fields[i] end
  end
  if #stale > 0 then redis.call('HDEL', key, unpack(stale)) end
  redis.call('EXPIRE', key, ttl)
end
roll(KEYS[1], tonumber(ARGV[4]), tonumber(ARGV[5]), tonumber(ARGV[6]))
roll(KEYS[2], tonumber(ARGV[7]), tonumber(ARGV[8]), tonumber(ARGV[9]))
if req ~= 0 then redis.call('HINCRBY', KEYS[3], 'r', req) end
redis.call('HINCRBY', KEYS[3], 't', tok)
redis.call('EXPIRE', KEYS[3], tonumber(ARGV[10]))
if req ~= 0 then redis.call('HINCRBY', KEYS[4], 'r', req) end
redis.call('HINCRBY', KEYS[4], 't', tok)
redis.call('EXPIRE', KEYS[4], tonumber(ARGV[11]))
return 1
`)

// quotaReadScript sums the live buckets of several accounts at once. KEYS
// carries four keys per account in the record script's order; each reply line
// is "r5,t5,r7,t7,wkR,wkT,moR,moT".
var quotaReadScript = redis.NewScript(`
local now = tonumber(ARGV[1])
local function roll(key, width, keep)
  local minb = math.floor(now / width) - keep + 1
  local r, t = 0, 0
  local all = redis.call('HGETALL', key)
  for i = 1, #all, 2 do
    local lb = tonumber(string.sub(all[i], 3))
    local v = tonumber(all[i + 1])
    if lb ~= nil and v ~= nil and lb >= minb then
      if string.sub(all[i], 1, 1) == 'r' then r = r + v else t = t + v end
    end
  end
  return r, t
end
local function counter(key, field)
  local v = redis.call('HGET', key, field)
  if v then return tonumber(v) or 0 end
  return 0
end
local out = {}
for i = 1, #KEYS, 4 do
  local r5, t5 = roll(KEYS[i], tonumber(ARGV[2]), tonumber(ARGV[3]))
  local r7, t7 = roll(KEYS[i + 1], tonumber(ARGV[4]), tonumber(ARGV[5]))
  out[#out + 1] = table.concat({
    tostring(r5), tostring(t5), tostring(r7), tostring(t7),
    tostring(counter(KEYS[i + 2], 'r')), tostring(counter(KEYS[i + 2], 't')),
    tostring(counter(KEYS[i + 3], 'r')), tostring(counter(KEYS[i + 3], 't')),
  }, ',')
end
return out
`)

// AccountUsage is one account's locally tracked consumption: the rolling 5h
// and 7d windows, the ISO calendar week and the UTC calendar month, each in
// requests and tokens. Both weekly forms are recorded so the account's
// weekly_mode decides which one is evaluated.
type AccountUsage struct {
	Requests5h, Tokens5h       int64
	Requests7d, Tokens7d       int64
	RequestsWeek, TokensWeek   int64
	RequestsMonth, TokensMonth int64
}

// AccountQuotaTracker records and reads AccountUsage. A nil *redis.Client
// keeps it in in-process mode for good.
type AccountQuotaTracker struct {
	rdb *redis.Client
	mem memQuota
	// degradedUntil (unix nanos) is set when Redis fails; until then calls go
	// to memory straight away instead of paying a failing round trip each.
	degradedUntil atomic.Int64
}

func NewAccountQuotaTracker(rdb *redis.Client) *AccountQuotaTracker {
	return &AccountQuotaTracker{rdb: rdb}
}

// Record adds one settled request to the account's windows. Called from the
// usage settlement path, where a stream's token count is final. The error is
// for diagnostics: the request is always recorded in the fallback store.
func (t *AccountQuotaTracker) Record(ctx context.Context, accountID int64, requests, tokens int64) error {
	if t == nil || accountID <= 0 || (requests == 0 && tokens == 0) {
		return nil
	}
	now := time.Now().UTC()
	if t.useMemory() {
		t.mem.record(accountID, requests, tokens, now)
		return nil
	}
	keys := []string{
		quotaKey5h(accountID), quotaKey7d(accountID),
		quotaKeyWeek(accountID, quotaWeekPeriod(now)), quotaKeyMonth(accountID, quotaMonthPeriod(now)),
	}
	err := quotaRecordScript.Run(ctx, t.rdb, keys,
		now.Unix(), requests, tokens,
		quotaBucket5hSeconds, quotaBuckets5h, int(quotaTTL5h.Seconds()),
		quotaBucket1hSeconds, quotaBuckets7d, int(quotaTTL7d.Seconds()),
		int(quotaTTLWeek.Seconds()), int(quotaTTLMonth.Seconds()),
	).Err()
	if err != nil {
		if ctx.Err() == nil {
			t.degrade()
			slog.Warn("account quota: redis write failed, counting in process", "account_id", accountID, "error", err)
		}
		t.mem.record(accountID, requests, tokens, now)
		return err
	}
	return nil
}

// Usage returns one account's consumption.
func (t *AccountQuotaTracker) Usage(ctx context.Context, accountID int64) (AccountUsage, error) {
	if t == nil {
		return AccountUsage{}, nil
	}
	out, err := t.UsageMany(ctx, []int64{accountID})
	if err != nil || len(out) == 0 {
		return AccountUsage{}, err
	}
	return out[0], nil
}

// UsageMany returns the consumption of each account, in order, in one round
// trip. A failed Redis yields the in-process counts and the error.
func (t *AccountQuotaTracker) UsageMany(ctx context.Context, accountIDs []int64) ([]AccountUsage, error) {
	if t == nil || len(accountIDs) == 0 {
		return nil, nil
	}
	now := time.Now().UTC()
	if t.useMemory() {
		return t.mem.usage(accountIDs, now), nil
	}
	keys := make([]string, 0, 4*len(accountIDs))
	week, month := quotaWeekPeriod(now), quotaMonthPeriod(now)
	for _, id := range accountIDs {
		keys = append(keys, quotaKey5h(id), quotaKey7d(id), quotaKeyWeek(id, week), quotaKeyMonth(id, month))
	}
	res, err := quotaReadScript.Run(ctx, t.rdb, keys, now.Unix(),
		quotaBucket5hSeconds, quotaBuckets5h, quotaBucket1hSeconds, quotaBuckets7d).StringSlice()
	if err != nil {
		if ctx.Err() == nil {
			t.degrade()
			slog.Warn("account quota: redis read failed, using in-process counts", "error", err)
		}
		return t.mem.usage(accountIDs, now), err
	}
	out := make([]AccountUsage, len(accountIDs))
	for i, line := range res {
		if i >= len(out) {
			break
		}
		f := strings.Split(line, ",")
		if len(f) != 8 {
			continue
		}
		u := &out[i]
		u.Requests5h, u.Tokens5h = atoi64(f[0]), atoi64(f[1])
		u.Requests7d, u.Tokens7d = atoi64(f[2]), atoi64(f[3])
		u.RequestsWeek, u.TokensWeek = atoi64(f[4]), atoi64(f[5])
		u.RequestsMonth, u.TokensMonth = atoi64(f[6]), atoi64(f[7])
	}
	return out, nil
}

func atoi64(s string) int64 {
	var n int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0
		}
		n = n*10 + int64(s[i]-'0')
		if n < 0 {
			return 0 // overflow guard for a corrupt reply
		}
	}
	return n
}

// Degraded reports whether Redis-backed quota tracking is currently fallen back
// to per-replica in-process counters due to a recent Redis error. Returns false
// when no Redis client is configured (single-process mode).
func (t *AccountQuotaTracker) Degraded() bool {
	return t != nil && t.rdb != nil && time.Now().UnixNano() < t.degradedUntil.Load()
}

// useMemory reports whether this call should skip Redis: no client, or a
// recent failure whose retry gap has not elapsed.
func (t *AccountQuotaTracker) useMemory() bool {
	return t.rdb == nil || time.Now().UnixNano() < t.degradedUntil.Load()
}

func (t *AccountQuotaTracker) degrade() {
	t.degradedUntil.Store(time.Now().Add(quotaRedisRetryGap).UnixNano())
}

// ── in-process fallback ──

type memQuota struct {
	mu      sync.Mutex
	windows map[int64]*memWindows
}

type memWindows struct {
	b5, b1h       map[int64][2]int64 // bucket -> {requests, tokens}
	week, month   string             // period the counters below belong to
	weekC, monthC [2]int64
}

func (m *memQuota) record(accountID int64, requests, tokens int64, now time.Time) {
	add := func(buckets map[int64][2]int64, bucket int64, keep int64) {
		c := buckets[bucket]
		c[0] += requests
		c[1] += tokens
		buckets[bucket] = c
		for b := range buckets {
			if b < bucket-keep+1 {
				delete(buckets, b)
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.windows == nil {
		m.windows = make(map[int64]*memWindows)
	}
	w := m.windows[accountID]
	if w == nil {
		if len(m.windows) >= memQuotaCap {
			m.sweepLocked(now)
		}
		w = &memWindows{
			b5: make(map[int64][2]int64), b1h: make(map[int64][2]int64),
			week: quotaWeekPeriod(now), month: quotaMonthPeriod(now),
		}
		m.windows[accountID] = w
	}
	add(w.b5, now.Unix()/quotaBucket5hSeconds, quotaBuckets5h)
	add(w.b1h, now.Unix()/quotaBucket1hSeconds, quotaBuckets7d)
	if wp := quotaWeekPeriod(now); wp != w.week {
		w.week, w.weekC = wp, [2]int64{}
	}
	w.weekC[0] += requests
	w.weekC[1] += tokens
	if mp := quotaMonthPeriod(now); mp != w.month {
		w.month, w.monthC = mp, [2]int64{}
	}
	w.monthC[0] += requests
	w.monthC[1] += tokens
}

func (m *memQuota) usage(accountIDs []int64, now time.Time) []AccountUsage {
	sum := func(buckets map[int64][2]int64, bucket int64, keep int64) (int64, int64) {
		var r, t int64
		for b, c := range buckets {
			if b >= bucket-keep+1 {
				r += c[0]
				t += c[1]
			}
		}
		return r, t
	}
	b5, b1h := now.Unix()/quotaBucket5hSeconds, now.Unix()/quotaBucket1hSeconds

	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]AccountUsage, len(accountIDs))
	for i, id := range accountIDs {
		w := m.windows[id]
		if w == nil {
			continue
		}
		u := &out[i]
		u.Requests5h, u.Tokens5h = sum(w.b5, b5, quotaBuckets5h)
		u.Requests7d, u.Tokens7d = sum(w.b1h, b1h, quotaBuckets7d)
		if w.week == quotaWeekPeriod(now) {
			u.RequestsWeek, u.TokensWeek = w.weekC[0], w.weekC[1]
		}
		if w.month == quotaMonthPeriod(now) {
			u.RequestsMonth, u.TokensMonth = w.monthC[0], w.monthC[1]
		}
	}
	return out
}

// sweepLocked evicts accounts whose windows have all expired, then arbitrary
// ones if the cap still does not hold.
func (m *memQuota) sweepLocked(now time.Time) {
	live := func(w *memWindows) bool {
		min5, min1 := now.Unix()/quotaBucket5hSeconds-quotaBuckets5h+1, now.Unix()/quotaBucket1hSeconds-quotaBuckets7d+1
		for b := range w.b5 {
			if b >= min5 {
				return true
			}
		}
		for b := range w.b1h {
			if b >= min1 {
				return true
			}
		}
		return w.week == quotaWeekPeriod(now) || w.month == quotaMonthPeriod(now)
	}
	for id, w := range m.windows {
		if !live(w) {
			delete(m.windows, id)
		}
	}
	for id := range m.windows {
		if len(m.windows) < memQuotaCap {
			break
		}
		delete(m.windows, id)
	}
}

// ── evaluation ──

// AccountAvailability is an account's standing for one selection (design
// §7.2), best first.
type AccountAvailability int8

const (
	AccountHealthy AccountAvailability = iota
	AccountSoftLimited
	AccountHalfOpen
	AccountCooledDown
	AccountHardLimited
)

func (a AccountAvailability) String() string {
	switch a {
	case AccountHealthy:
		return "healthy"
	case AccountSoftLimited:
		return "soft_limited"
	case AccountHalfOpen:
		return "half_open"
	case AccountCooledDown:
		return "cooling_down"
	case AccountHardLimited:
		return "hard_limited"
	}
	return "unknown"
}

// AccountAvailabilityFor classifies an account for one selection against its
// locally tracked usage, its quota config, its circuit state and its
// persisted cooldown. An open circuit or a live cooldown outranks
// everything: the upstream already refused this account. With no configured
// limit the account is as good as its circuit.
func AccountAvailabilityFor(usage AccountUsage, cfg model.AccountQuotaConfig, circuit provider.CircuitState, cooldownLive bool) AccountAvailability {
	if circuit == provider.CircuitOpen || cooldownLive {
		return AccountCooledDown
	}
	_, hard, soft := accountLimits(usage, cfg)
	switch {
	case hard:
		return AccountHardLimited
	case soft:
		return AccountSoftLimited
	case circuit == provider.CircuitHalfOpen:
		return AccountHalfOpen
	}
	return AccountHealthy
}

// accountLimits returns the smallest remaining fraction over the limits cfg
// tracks (1 when it tracks none), and whether any limit is reached or sits at
// the soft threshold. The weekly figures are the ones the account's
// weekly_mode selected.
func accountLimits(usage AccountUsage, cfg model.AccountQuotaConfig) (minRemaining float64, hard, soft bool) {
	softAt := cfg.SoftThreshold
	if softAt == 0 {
		softAt = model.DefaultSoftThreshold
	}
	weeklyR, weeklyT := usage.Requests7d, usage.Tokens7d
	if cfg.WeeklyMode == model.WeeklyModeCalendarWeek {
		weeklyR, weeklyT = usage.RequestsWeek, usage.TokensWeek
	}
	minRemaining = 1
	check := func(used, limit int64) {
		if limit <= 0 {
			return
		}
		ratio := float64(used) / float64(limit)
		if rem := 1 - ratio; rem < minRemaining {
			minRemaining = rem
		}
		switch {
		case used >= limit:
			hard = true
		case ratio >= softAt:
			soft = true
		}
	}
	check(usage.Requests5h, cfg.Limit5hRequests)
	check(usage.Tokens5h, cfg.Limit5hTokens)
	check(weeklyR, cfg.LimitWeeklyRequests)
	check(weeklyT, cfg.LimitWeeklyTokens)
	check(usage.RequestsMonth, cfg.LimitMonthlyRequests)
	check(usage.TokensMonth, cfg.LimitMonthlyTokens)
	if minRemaining < 0 {
		minRemaining = 0
	}
	return minRemaining, hard, soft
}
