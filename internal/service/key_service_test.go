package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/redis/go-redis/v9"
)

type countingKeyHashRepo struct {
	calls atomic.Int32
	err   error
	key   *model.APIKey
}

func (r *countingKeyHashRepo) GetKeyByHash(ctx context.Context, hash string) (*model.APIKey, error) {
	r.calls.Add(1)
	if r.err != nil {
		return nil, r.err
	}
	return r.key, nil
}
func (r *countingKeyHashRepo) FindAnyByHash(ctx context.Context, hash string) (*model.APIKeyHash, error) {
	return nil, repository.ErrHashNotFound
}
func (r *countingKeyHashRepo) ListByAPIKeyID(ctx context.Context, apiKeyID int64) ([]model.APIKeyHash, error) {
	return nil, nil
}

func TestValidate_NegativeCache_UnknownKeySkipsDB(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	cp, err := crypto.NewProvider("standard")
	if err != nil {
		t.Fatalf("crypto provider: %v", err)
	}
	repo := &countingKeyHashRepo{err: repository.ErrHashNotFound}
	svc := &KeyService{hashRepo: repo, crypto: cp, rdb: rdb}

	const raw = "sk-unknown-key-probe-001"
	if _, err := svc.Validate(context.Background(), raw); !errors.Is(err, repository.ErrKeyNotFound) {
		t.Fatalf("first validate: expected ErrKeyNotFound, got %v", err)
	}
	// A miss costs two point reads in either mode: the active hash, then
	// the other mode's — the only place a key issued before a mode switch
	// can be found.
	if repo.calls.Load() != 2 {
		t.Fatalf("expected 2 DB calls on first miss (active hash + other mode's hash), got %d", repo.calls.Load())
	}

	// Second call must hit the negative cache without touching the DB.
	if _, err := svc.Validate(context.Background(), raw); !errors.Is(err, repository.ErrKeyNotFound) {
		t.Fatalf("second validate: expected ErrKeyNotFound, got %v", err)
	}
	if repo.calls.Load() != 2 {
		t.Fatalf("expected negative cache hit (still 2 DB calls), got %d", repo.calls.Load())
	}

	// TTL expires -> next lookup hits DB again.
	mr.FastForward(authNegativeTTL + time.Second)
	if _, err := svc.Validate(context.Background(), raw); !errors.Is(err, repository.ErrKeyNotFound) {
		t.Fatalf("post-expiry validate: expected ErrKeyNotFound, got %v", err)
	}
	if repo.calls.Load() != 4 {
		t.Fatalf("expected DB lookups after TTL expiry (4 calls), got %d", repo.calls.Load())
	}
}

func TestValidate_NegativeCache_SM3MissSkipsDB(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	cp, err := crypto.NewProvider("gm")
	if err != nil {
		t.Fatalf("crypto gm: %v", err)
	}
	repo := &countingKeyHashRepo{err: repository.ErrHashNotFound}
	svc := &KeyService{hashRepo: repo, crypto: cp, rdb: rdb}

	const raw = "sk-unknown-gm-probe-001"
	if _, err := svc.Validate(context.Background(), raw); !errors.Is(err, repository.ErrKeyNotFound) {
		t.Fatalf("first GM validate: expected ErrKeyNotFound, got %v", err)
	}
	// SM3 miss + legacy SHA-256 fallback = 2 DB calls on first probe.
	if repo.calls.Load() != 2 {
		t.Fatalf("expected 2 DB calls on first GM miss, got %d", repo.calls.Load())
	}

	if _, err := svc.Validate(context.Background(), raw); !errors.Is(err, repository.ErrKeyNotFound) {
		t.Fatalf("second GM validate: expected ErrKeyNotFound, got %v", err)
	}
	if repo.calls.Load() != 2 {
		t.Fatalf("expected negative cache hit in GM mode (still 2 DB calls), got %d", repo.calls.Load())
	}
}

func TestValidate_NegativeCache_BackendErrorNotCached(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	cp, err := crypto.NewProvider("standard")
	if err != nil {
		t.Fatalf("crypto provider: %v", err)
	}
	repo := &countingKeyHashRepo{err: errors.New("connection refused")}
	svc := &KeyService{hashRepo: repo, crypto: cp, rdb: rdb}

	const raw = "sk-transient-outage-key"
	if _, err := svc.Validate(context.Background(), raw); !errors.Is(err, ErrAuthUnavailable) {
		t.Fatalf("expected ErrAuthUnavailable, got %v", err)
	}
	cacheKey := authCachePrefix + cp.HashHex([]byte(raw))
	if n := rdb.Exists(context.Background(), cacheKey).Val(); n != 0 {
		t.Fatalf("backend error must not populate negative cache (exists=%d)", n)
	}

	// Once DB recovers, the same key succeeds immediately on the next call.
	today := time.Now().UTC().Truncate(24 * time.Hour)
	repo.err = nil
	repo.key = &model.APIKey{ID: 99, Status: 1, LastUsedAt: &today}
	got, err := svc.Validate(context.Background(), raw)
	if err != nil || got == nil || got.ID != 99 {
		t.Fatalf("expected recovery after backend error, got key=%+v err=%v", got, err)
	}
}

func TestValidate_NegativeCache_ClearedOnCreate(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	svc, _ := setupKeyTestService(t)
	svc.rdb = rdb

	const raw = "sk-imported-after-probe-000111"
	if _, err := svc.Validate(context.Background(), raw); !errors.Is(err, repository.ErrKeyNotFound) {
		t.Fatalf("pre-create validate: expected ErrKeyNotFound, got %v", err)
	}
	cacheKey := authCachePrefix + svc.crypto.HashHex([]byte(raw))
	if val, err := rdb.Get(context.Background(), cacheKey).Result(); err != nil || val != authNegativeMarker {
		t.Fatalf("expected negative marker in Redis, got val=%q err=%v", val, err)
	}

	created, err := svc.Create(context.Background(), &CreateKeyInput{
		Name:   "imported-now",
		RawKey: raw,
		Vendor: "openai",
	})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	// Must authenticate immediately without waiting for authNegativeTTL.
	got, err := svc.Validate(context.Background(), raw)
	if err != nil {
		t.Fatalf("post-create validate: expected success, got %v", err)
	}
	if got.ID != created.ID {
		t.Fatalf("expected key ID %d, got %d", created.ID, got.ID)
	}
}

func TestValidate_CachedDisabledKeyRejected(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	cp, err := crypto.NewProvider("standard")
	if err != nil {
		t.Fatalf("crypto provider: %v", err)
	}
	keyPlain := "secret-key-disabled"
	cacheKey := "auth:key:" + cp.HashHex([]byte(keyPlain))

	// Seed the auth cache with a key that was disabled after caching.
	disabled := &model.APIKey{ID: 7, KeyPrefix: "sk-x", Status: 2}
	b, err := json.Marshal(disabled)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := rdb.Set(context.Background(), cacheKey, b, time.Minute).Err(); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	svc := NewKeyService(nil, nil, nil, cp, rdb)
	if _, err := svc.Validate(context.Background(), keyPlain); !errors.Is(err, repository.ErrKeyNotFound) {
		t.Fatalf("expected ErrKeyNotFound for cached disabled key, got %v", err)
	}
	// The stale entry must be dropped so subsequent requests hit the DB path.
	if n := rdb.Exists(context.Background(), cacheKey).Val(); n != 0 {
		t.Errorf("stale cache entry not removed (exists=%d)", n)
	}
}

func TestGenerateRawKey_Prefix(t *testing.T) {
	key, err := generateRawKey()
	if err != nil {
		t.Fatalf("generateRawKey: %v", err)
	}
	if len(key) < 10 {
		t.Errorf("key too short: %s", key)
	}
	if key[:3] != "cl-" {
		t.Errorf("key should start with cl-, got: %s", key[:3])
	}
}

func TestGenerateRawKey_Unique(t *testing.T) {
	keys := make(map[string]bool)
	for i := 0; i < 100; i++ {
		key, err := generateRawKey()
		if err != nil {
			t.Fatalf("generateRawKey: %v", err)
		}
		if keys[key] {
			t.Errorf("duplicate key generated: %s", key)
		}
		keys[key] = true
	}
}
