package service

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// TokenUsageSum returns the tokens usage_logs holds for a project since a
// point in time: the ledger a lost quota counter is rebuilt from.
type TokenUsageSum func(ctx context.Context, projectID int64, since time.Time) (int64, error)

// TokenQuotaLimiter is the project token-quota half of *BudgetService. The
// budget middleware narrows to it with a type assertion (the way it reaches
// JournalSettleIntents), so the test doubles that implement only
// BudgetServiceInterface keep compiling.
type TokenQuotaLimiter interface {
	// ReserveTokens holds `estimate` tokens of the project's quota for the
	// request reqID and reports the usage the limit was compared against.
	// periodKey is the counter the reservation landed in: hand it back to
	// SettleTokens unchanged, so a request that crosses a period boundary
	// settles where it reserved.
	ReserveTokens(ctx context.Context, projectID int64, period string, limit, estimate int64, reqID string) (usage int64, exceeded bool, periodKey string, err error)
	// SettleTokens releases the reservation and records the request's actual
	// tokens; reserved is the estimate the reservation was made with. It is
	// exactly-once per request.
	SettleTokens(ctx context.Context, projectID int64, period, periodKey string, reserved, actual int64, reqID string)
	// CurrentTokenUsage reads the counter without touching it.
	CurrentTokenUsage(ctx context.Context, projectID int64, period string) int64
	// RaiseTokens moves a period counter up to a ledger total, never down.
	RaiseTokens(ctx context.Context, projectID int64, period string, ledger int64) error
}

// Keys of the project token quota (migration 000129 adds the columns):
//
//	tokenquota:<project>:<period>       settled tokens, a plain counter
//	tokenquota:<project>:<period>:resv  in-flight reservations: member
//	                                     "<request id>|<estimate>", score =
//	                                     the moment the reservation expires
//
// Admission compares settled + live reservations + the new estimate against
// the limit, so a reservation never enters the counter: a request that dies
// without settling drops out of the sorted set when it expires and nothing
// has to be subtracted later.
func tokenQuotaKey(projectID int64, pk string) string {
	return fmt.Sprintf("tokenquota:%d:%s", projectID, pk)
}

func tokenQuotaResvKey(projectID int64, pk string) string {
	return tokenQuotaKey(projectID, pk) + ":resv"
}

func tokenQuotaSettledKey(projectID int64, pk, reqID string) string {
	return fmt.Sprintf("tokenquota:settled:%d:%s:%s", projectID, pk, reqID)
}

func tokenQuotaMember(reqID string, estimate int64) string {
	return reqID + "|" + strconv.FormatInt(estimate, 10)
}

// tokenQuotaReserveScript: KEYS = [counter, reservations]; ARGV = [estimate,
// limit, ttlSec, member, nowMs, expireMs, seed]. Returns {usage, admitted,
// missing}. `missing` = 1 means the counter does not exist and the seed was
// empty: the caller rebuilds it from the ledger and runs the script again.
var tokenQuotaReserveScript = redis.NewScript(`
local now = tonumber(ARGV[5])
if redis.call('EXISTS', KEYS[1]) == 0 then
	if ARGV[7] == '' then
		return { -1, 0, 1 }
	end
	redis.call('SET', KEYS[1], ARGV[7], 'EX', tonumber(ARGV[3]))
end
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now)
local reserved = 0
local pending = redis.call('ZRANGE', KEYS[2], 0, -1, 'WITHSCORES')
for i = 1, #pending, 2 do
	reserved = reserved + tonumber(string.match(pending[i], '|(%d+)$'))
end
local spent = tonumber(redis.call('GET', KEYS[1]) or '0')
local estimate = tonumber(ARGV[1])
if spent + reserved + estimate > tonumber(ARGV[2]) then
	return { spent + reserved, 0, 0 }
end
redis.call('ZADD', KEYS[2], tonumber(ARGV[6]), ARGV[4])
redis.call('EXPIRE', KEYS[2], tonumber(ARGV[3]))
return { spent + reserved + estimate, 1, 0 }
`)

// tokenQuotaSettleScript: KEYS = [counter, reservations, settledMark]; ARGV =
// [actual, member, ttlSec, markTtlSec]. The settled mark makes a repeated
// settle (replay, retry) a no-op. A counter that has disappeared since the
// reservation is left alone: the next admission rebuilds it from the ledger.
var tokenQuotaSettleScript = redis.NewScript(`
if redis.call('SET', KEYS[3], 1, 'NX', 'EX', tonumber(ARGV[4])) == false then
	return 0
end
redis.call('ZREM', KEYS[2], ARGV[2])
if tonumber(ARGV[1]) > 0 and redis.call('EXISTS', KEYS[1]) == 1 then
	redis.call('INCRBY', KEYS[1], tonumber(ARGV[1]))
	redis.call('EXPIRE', KEYS[1], tonumber(ARGV[3]))
end
return 1
`)

// tokenQuotaRaiseScript: KEYS = [counter]; ARGV = [ledgerSum, ttlSec]. The
// calibration's raise-only convergence: the counter moves up to the ledger
// total, never down (in-flight requests and lost settles are above it).
var tokenQuotaRaiseScript = redis.NewScript(`
if tonumber(redis.call('GET', KEYS[1]) or '0') < tonumber(ARGV[1]) then
	redis.call('SET', KEYS[1], ARGV[1], 'EX', tonumber(ARGV[2]))
end
return 1
`)

// SetTokenUsageSource installs the ledger read a lost counter is rebuilt from.
func (s *BudgetService) SetTokenUsageSource(sum TokenUsageSum) {
	s.tokenUsageSum = sum
}

func (s *BudgetService) ReserveTokens(ctx context.Context, projectID int64, period string, limit, estimate int64, reqID string) (int64, bool, string, error) {
	if limit <= 0 {
		return 0, false, "", nil
	}
	if estimate <= 0 {
		estimate = 1
	}
	pk := PeriodKey(period)
	keys := []string{tokenQuotaKey(projectID, pk), tokenQuotaResvKey(projectID, pk)}
	ttl := int(PeriodTTL(period).Seconds())
	now := time.Now()
	args := []any{estimate, limit, ttl, tokenQuotaMember(reqID, estimate), now.UnixMilli(), now.Add(s.markerTTL).UnixMilli(), ""}

	run := func() ([]int64, error) {
		res, err := tokenQuotaReserveScript.Run(ctx, s.rdb, keys, args...).Int64Slice()
		if err != nil {
			return nil, err
		}
		if len(res) < 3 {
			return nil, fmt.Errorf("token quota reserve: unexpected reply %v", res)
		}
		return res, nil
	}
	res, err := run()
	if err != nil {
		return 0, false, pk, err
	}
	if res[2] == 1 {
		seed, serr := s.ledgerTokens(ctx, projectID, period)
		if serr != nil {
			return 0, false, pk, serr
		}
		args[6] = seed
		if res, err = run(); err != nil {
			return 0, false, pk, err
		}
	}
	return res[0], res[1] != 1, pk, nil
}

func (s *BudgetService) ledgerTokens(ctx context.Context, projectID int64, period string) (int64, error) {
	if s.tokenUsageSum == nil {
		return 0, nil
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.tokenUsageSum(qctx, projectID, PeriodStart(period))
}

func (s *BudgetService) SettleTokens(ctx context.Context, projectID int64, period, periodKey string, reserved, actual int64, reqID string) {
	if periodKey == "" || reqID == "" {
		return
	}
	ttl := int(PeriodTTL(period).Seconds())
	markTTL := int(s.markerTTL.Seconds()) + 3600
	err := tokenQuotaSettleScript.Run(ctx, s.rdb,
		[]string{tokenQuotaKey(projectID, periodKey), tokenQuotaResvKey(projectID, periodKey), tokenQuotaSettledKey(projectID, periodKey, reqID)},
		actual, tokenQuotaMember(reqID, reserved), ttl, markTTL,
	).Err()
	if err != nil {
		slog.Warn("token quota settle failed", "project_id", projectID, "period_key", periodKey, "error", err)
	}
}

// RaiseTokens converges a period counter up to a ledger total; the hourly
// calibration calls it per project with a quota.
func (s *BudgetService) RaiseTokens(ctx context.Context, projectID int64, period string, ledger int64) error {
	pk := PeriodKey(period)
	return tokenQuotaRaiseScript.Run(ctx, s.rdb, []string{tokenQuotaKey(projectID, pk)}, ledger, int(PeriodTTL(period).Seconds())).Err()
}

func (s *BudgetService) CurrentTokenUsage(ctx context.Context, projectID int64, period string) int64 {
	val, err := s.rdb.Get(ctx, tokenQuotaKey(projectID, PeriodKey(period))).Int64()
	if err != nil {
		return 0
	}
	return val
}
