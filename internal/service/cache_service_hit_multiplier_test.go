package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/datatypes"
)

// The response-cache HIT price multiplier is resolved like the model's other
// mapping-level cache settings: the first active mapping of the model name,
// memoized for two minutes. Whatever goes wrong — no mapping, a failed
// lookup, a config that does not parse — the HIT stays at list price (1).
func TestGetCacheHitMultiplier_FromMappingConfig(t *testing.T) {
	s := &CacheService{}
	multipliers := map[string]datatypes.JSON{
		"half":    datatypes.JSON(`{"cache_hit_multiplier":0.5,"cache_ttl_minutes":7}`),
		"unset":   datatypes.JSON(`{"cache_disabled":true}`),
		"invalid": datatypes.JSON(`{"cache_hit_multiplier":0}`),
		"garbage": datatypes.JSON(`{not json`),
		"noextra": nil,
		"nomodel": nil,
		"dberror": nil,
	}
	s.SetModelConfigLookupTimeout(time.Second)
	s.modelConfigReader = func(ctx context.Context, modelName string) (*model.ProviderModel, error) {
		if modelName == "dberror" {
			return nil, errors.New("db down")
		}
		if modelName == "nomodel" {
			return nil, errors.New("record not found")
		}
		return &model.ProviderModel{ExtraConfig: multipliers[modelName]}, nil
	}

	want := map[string]float64{"half": 0.5, "unset": 1, "invalid": 1, "garbage": 1, "noextra": 1, "nomodel": 1, "dberror": 1}
	for name, w := range want {
		if got := s.GetCacheHitMultiplier(context.Background(), name); got != w {
			t.Errorf("%s: multiplier = %v, want %v", name, got, w)
		}
	}

	// The TTL/disabled lookup and the multiplier share one memoized resolution:
	// a warm entry answers both without the reader.
	calls := 0
	s.modelConfigReader = func(ctx context.Context, modelName string) (*model.ProviderModel, error) {
		calls++
		return &model.ProviderModel{ExtraConfig: datatypes.JSON(`{"cache_hit_multiplier":0.1}`)}, nil
	}
	ttl, disabled := s.GetModelCacheConfig(context.Background(), "fresh")
	if ttl != 0 || disabled {
		t.Fatalf("fresh lookup policy = (%v,%v), want (0,false)", ttl, disabled)
	}
	if calls != 1 {
		t.Fatalf("reader calls after the policy lookup = %d, want 1", calls)
	}
	if got := s.GetCacheHitMultiplier(context.Background(), "fresh"); got != 0.1 {
		t.Fatalf("multiplier after the warm lookup = %v, want 0.1", got)
	}
	if calls != 1 {
		t.Fatalf("reader called %d times for a warm model, want 1", calls)
	}

	// A failed lookup is not memoized: the next request retries the reader.
	s.modelConfigReader = func(ctx context.Context, modelName string) (*model.ProviderModel, error) {
		calls++
		return nil, errors.New("db down")
	}
	if got := s.GetCacheHitMultiplier(context.Background(), "flapping"); got != 1 {
		t.Fatalf("failed lookup multiplier = %v, want 1", got)
	}
	s.GetCacheHitMultiplier(context.Background(), "flapping")
	if calls != 3 {
		t.Fatalf("a failed lookup must not be memoized: reader calls = %d, want 3 (1 + 2)", calls)
	}
}
