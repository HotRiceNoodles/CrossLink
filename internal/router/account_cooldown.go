package router

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/redis/go-redis/v9"
)

// Shared cooldown state of plan-pool accounts (design §8.3).
//
// An account the upstream parked for an exhausted usage window or a dead
// credential must be left alone by every replica, not only by the one that
// got the error. The in-process HealthTracker holds this replica's view; this
// store holds the shared one (Redis, read on every pool expansion) and
// mirrors it onto the account row so the admin panel shows the countdown and
// a restart can replay it (RearmAccountCooldowns). No cross-replica
// broadcast is needed: the resolver consults the shared key per request.

// AccountCooldownPersister mirrors a cooldown onto its account row.
// Implemented by repository.ProviderAccountRepo.
type AccountCooldownPersister interface {
	SetCooldown(ctx context.Context, id int64, until *time.Time, reason, detail string) error
}

// cooldownRedisRetryGap is how long a failing Redis is skipped before the
// next call tries it again.
var cooldownRedisRetryGap = 2 * time.Second

// cooldownWriteTimeout bounds a detached write (Redis or DB).
var cooldownWriteTimeout = 2 * time.Second

// maxAccountCooldown caps what an upstream's reset hint may park an account
// for; a month is the longest window a plan is sold by.
const maxAccountCooldown = 32 * 24 * time.Hour

func cooldownRedisKey(accountID int64) string {
	return "cl:acct_cooldown:" + strconv.FormatInt(accountID, 10)
}

// AccountCooldown is why an account is out of service and until when.
// Class names the quota class that parked it; Detail is the upstream's
// message, kept for the admin panel.
type AccountCooldown struct {
	Until     time.Time           `json:"until"`
	Class     provider.QuotaClass `json:"class,omitempty"`
	Detail    string              `json:"detail,omitempty"`
	UpdatedAt time.Time           `json:"updated_at"`
}

// AccountCooldownStore keeps the cooldowns of pool accounts in Redis and on
// their rows. A nil *redis.Client keeps it to the row (and the in-process
// circuits): other replicas then learn of a cooldown through the row's
// cooldown_until, cached for one resolver TTL.
type AccountCooldownStore struct {
	rdb *redis.Client
	db  AccountCooldownPersister
	// degradedUntil (unix nanos) is set when Redis fails; until then calls
	// skip it instead of paying a failing round trip each.
	degradedUntil atomic.Int64
}

func NewAccountCooldownStore(rdb *redis.Client, db AccountCooldownPersister) *AccountCooldownStore {
	return &AccountCooldownStore{rdb: rdb, db: db}
}

// Set records a cooldown in the shared store and on the account row.
func (s *AccountCooldownStore) Set(ctx context.Context, accountID int64, cd AccountCooldown) error {
	if s == nil || accountID <= 0 {
		return nil
	}
	if cd.UpdatedAt.IsZero() {
		cd.UpdatedAt = time.Now()
	}
	if s.rdb != nil && !s.useRowOnly() {
		raw, err := json.Marshal(cd)
		if err == nil {
			ttl := time.Until(cd.Until) + time.Minute
			if ttl < time.Minute {
				ttl = time.Minute
			}
			err = s.rdb.Set(ctx, cooldownRedisKey(accountID), raw, ttl).Err()
		}
		if err != nil {
			if ctx.Err() == nil {
				s.degrade()
				slog.Warn("account cooldown: redis write failed, relying on the account row", "account_id", accountID, "error", err)
			}
		}
	}
	return s.persist(ctx, accountID, cd)
}

// SetAsync is Set detached from the request's lifetime. The caller is the
// failure path of a request that is moving on to another account; the write
// must neither delay it nor vanish when the client hangs up.
func (s *AccountCooldownStore) SetAsync(ctx context.Context, accountID int64, cd AccountCooldown) {
	if s == nil || accountID <= 0 {
		return
	}
	detached := context.WithoutCancel(ctx)
	go func() {
		wctx, cancel := context.WithTimeout(detached, cooldownWriteTimeout)
		defer cancel()
		if err := s.Set(wctx, accountID, cd); err != nil && wctx.Err() == nil {
			slog.Warn("account cooldown: write failed", "account_id", accountID, "class", cd.Class, "error", err)
		}
	}()
}

// CoolingDown returns the live cooldown deadline of each account, in one
// round trip. A failed Redis yields no verdicts (and the error): the
// resolver then falls back to the in-process circuits and the persisted
// cooldown_until.
func (s *AccountCooldownStore) CoolingDown(ctx context.Context, accountIDs []int64) (map[int64]time.Time, error) {
	if s == nil || len(accountIDs) == 0 || s.rdb == nil || s.useRowOnly() {
		return nil, nil
	}
	keys := make([]string, len(accountIDs))
	for i, id := range accountIDs {
		keys[i] = cooldownRedisKey(id)
	}
	vals, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		if ctx.Err() == nil {
			s.degrade()
			slog.Warn("account cooldown: redis read failed, relying on in-process circuits", "error", err)
		}
		return nil, err
	}
	now := time.Now()
	out := make(map[int64]time.Time, len(accountIDs))
	for i, v := range vals {
		raw, ok := v.(string)
		if !ok {
			continue
		}
		var cd AccountCooldown
		if json.Unmarshal([]byte(raw), &cd) == nil && cd.Until.After(now) {
			out[accountIDs[i]] = cd.Until
		}
	}
	return out, nil
}

// Get returns an account's live cooldown.
func (s *AccountCooldownStore) Get(ctx context.Context, accountID int64) (AccountCooldown, bool) {
	if s == nil || accountID <= 0 || s.rdb == nil || s.useRowOnly() {
		return AccountCooldown{}, false
	}
	raw, err := s.rdb.Get(ctx, cooldownRedisKey(accountID)).Result()
	if err != nil {
		if err != redis.Nil && ctx.Err() == nil {
			s.degrade()
		}
		return AccountCooldown{}, false
	}
	var cd AccountCooldown
	if json.Unmarshal([]byte(raw), &cd) != nil || !cd.Until.After(time.Now()) {
		return AccountCooldown{}, false
	}
	return cd, true
}

// Clear drops a cooldown everywhere: the shared key and the row. The
// in-process circuit is cleared by the caller (ResolveCircuit / ForceClear on
// the account's health key).
func (s *AccountCooldownStore) Clear(ctx context.Context, accountID int64) error {
	if s == nil || accountID <= 0 {
		return nil
	}
	if s.rdb != nil && !s.useRowOnly() {
		if err := s.rdb.Del(ctx, cooldownRedisKey(accountID)).Err(); err != nil && ctx.Err() == nil {
			slog.Warn("account cooldown: redis delete failed", "account_id", accountID, "error", err)
		}
	}
	return s.persist(ctx, accountID, AccountCooldown{UpdatedAt: time.Now()})
}

// ClearAsync is Clear detached from the request's lifetime.
func (s *AccountCooldownStore) ClearAsync(ctx context.Context, accountID int64) {
	if s == nil || accountID <= 0 {
		return
	}
	detached := context.WithoutCancel(ctx)
	go func() {
		wctx, cancel := context.WithTimeout(detached, cooldownWriteTimeout)
		defer cancel()
		if err := s.Clear(wctx, accountID); err != nil && wctx.Err() == nil {
			slog.Warn("account cooldown: clear failed", "account_id", accountID, "error", err)
		}
	}()
}

func (s *AccountCooldownStore) persist(ctx context.Context, accountID int64, cd AccountCooldown) error {
	if s.db == nil {
		return nil
	}
	var until *time.Time
	if cd.Until.After(time.Now()) {
		u := cd.Until
		until = &u
	}
	return s.db.SetCooldown(ctx, accountID, until, string(cd.Class), cd.Detail)
}

func (s *AccountCooldownStore) useRowOnly() bool {
	return time.Now().UnixNano() < s.degradedUntil.Load()
}

func (s *AccountCooldownStore) degrade() {
	s.degradedUntil.Store(time.Now().Add(cooldownRedisRetryGap).UnixNano())
}

// ── boot-time replay ──

// AccountCooldownLister reads the persisted cooldowns. Implemented by
// repository.ProviderAccountRepo.
type AccountCooldownLister interface {
	ListCoolingDownWithProvider(ctx context.Context, now time.Time) ([]model.AccountCooldownRecord, error)
}

// RearmAccountCooldowns replays the cooldowns that outlived a restart into
// the in-process tracker. Without it every replica would come back believing
// every account is free, and the first wave of requests would hit accounts
// the upstream is still refusing. Only account-wide classes are replayed: a
// burst cooldown is over before a restart finishes, and it is scoped to a
// model the row does not record.
func RearmAccountCooldowns(ctx context.Context, h *provider.HealthTracker, lister AccountCooldownLister) error {
	if h == nil || lister == nil {
		return nil
	}
	rows, err := lister.ListCoolingDownWithProvider(ctx, time.Now())
	if err != nil {
		return err
	}
	rearmed := 0
	for _, row := range rows {
		class := provider.QuotaClass(row.Class)
		if !class.AccountWide() || row.ProviderName == "" {
			continue
		}
		d := time.Until(row.Until)
		if d <= 0 {
			continue
		}
		if d > maxAccountCooldown {
			d = maxAccountCooldown
		}
		key := provider.AccountHealthKey(row.ProviderName, row.AccountID)
		if class == provider.QuotaClassAuthInvalid {
			h.RecordPersistentFailure(key, "", "account", d)
		} else {
			h.RecordQuotaWindowCooldown(key, "", "account", d)
		}
		rearmed++
	}
	if rearmed > 0 {
		slog.Info("plan pool: account cooldowns replayed after restart", "count", rearmed)
	}
	return nil
}
