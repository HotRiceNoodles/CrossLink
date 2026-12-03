package router

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
)

// Wildcard passthrough (design §6.1). A mapping whose model_name is "*" or a
// trailing-star prefix ("glm-*") serves every matching model name the client
// asks for, forwarding the name upstream as is. Only a plan pool provider
// that switched passthrough on (extra_config wildcard_enabled) qualifies, and
// its wildcard_allowlist may narrow the names further.

// wildcardRepo is the optional extension of ProviderModelRepo the resolver
// looks for; a repo without it (the test fakes, older embeddings) simply has
// no wildcard rules. Implemented by repository.ProviderModelRepo.
type wildcardRepo interface {
	FindWildcardMappings(ctx context.Context, orgID int64) ([]model.ProviderModel, error)
}

// wildcardRule is one wildcard mapping row with its provider's plan config
// parsed — the form the 30s cache holds.
type wildcardRule struct {
	m  model.ProviderModel
	pc *provider.PlanConfig
}

type wildcardEntry struct {
	rules  []wildcardRule
	expire time.Time
}

// wildcardRules loads the org's live wildcard rules, cached for one resolver
// TTL and shared by concurrent callers. Published under the M1 barrier like
// every other cache.
func (r *Resolver) wildcardRules(ctx context.Context, orgID int64, e uint64) ([]wildcardRule, error) {
	repo, ok := r.repo.(wildcardRepo)
	if !ok {
		return nil, nil
	}
	if v, ok := r.wildcardCache.Load(orgID); ok {
		if entry := v.(*wildcardEntry); time.Now().Before(entry.expire) {
			return entry.rules, nil
		}
		r.wildcardCache.Delete(orgID)
	}
	return r.wildcardFlights.do(ctx, fmt.Sprintf("%d#%d", orgID, e), func(lctx context.Context) ([]wildcardRule, error) {
		lctx, cancel := context.WithTimeout(lctx, r.lookupTimeout())
		defer cancel()
		rows, err := repo.FindWildcardMappings(lctx, orgID)
		if err != nil {
			return nil, err
		}
		rules := make([]wildcardRule, 0, len(rows))
		for _, m := range rows {
			if !IsWildcardModelName(m.ModelName) {
				continue
			}
			pc := provider.ParsePlanConfig(m.Provider.ExtraConfig)
			if !pc.WildcardEnabled {
				continue
			}
			rules = append(rules, wildcardRule{m: m, pc: pc})
		}
		entry := &wildcardEntry{rules: rules, expire: time.Now().Add(r.ttl)}
		r.invalidationMu.Lock()
		if r.epoch.Load() == e {
			r.wildcardCache.Store(orgID, entry)
		}
		r.invalidationMu.Unlock()
		return rules, nil
	})
}

// wildcardTargets picks the rules that may serve modelName: the pattern
// matches and the provider's allowlist admits the name. The most specific
// pattern comes first (the longest prefix; the global "*" last) and each
// provider appears once, so "glm-*" wins over "*" on a provider that has
// both. Among equals the rows keep the repository's weight / priority order.
func wildcardTargets(rules []wildcardRule, modelName string) []wildcardRule {
	var hits []wildcardRule
	for _, wr := range rules {
		if !wr.pc.WildcardEnabled || !MatchModelPattern(wr.m.ModelName, modelName) || !wildcardAllows(wr.pc, modelName) {
			continue
		}
		hits = append(hits, wr)
	}
	sort.SliceStable(hits, func(i, j int) bool {
		return len(hits[i].m.ModelName) > len(hits[j].m.ModelName)
	})
	seen := make(map[int64]bool, len(hits))
	out := hits[:0]
	for _, wr := range hits {
		if seen[wr.m.ProviderID] {
			continue
		}
		seen[wr.m.ProviderID] = true
		out = append(out, wr)
	}
	return out
}

// wildcardAllows reports whether the provider's wildcard_allowlist admits the
// model. An empty allowlist admits every name.
func wildcardAllows(pc *provider.PlanConfig, modelName string) bool {
	for _, p := range pc.WildcardAllowlist {
		if MatchModelPattern(p, modelName) {
			return true
		}
	}
	return len(pc.WildcardAllowlist) == 0
}

// mergeWildcard joins the exact mappings with the wildcard targets: exact
// rows first, then every target whose provider is not already present.
// fromWildcard receives the mapping ids that came from a wildcard rule.
func mergeWildcard(exact []model.ProviderModel, targets []wildcardRule, fromWildcard map[int64]bool) []model.ProviderModel {
	models := exact
	seen := make(map[int64]bool, len(exact))
	for _, m := range exact {
		seen[m.ProviderID] = true
	}
	for _, wr := range targets {
		if seen[wr.m.ProviderID] {
			continue
		}
		seen[wr.m.ProviderID] = true
		fromWildcard[wr.m.ID] = true
		models = append(models, wr.m)
	}
	return models
}
