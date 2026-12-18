package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// SyncDiscoveredModels brings a discovered channel's mappings in step with the
// models its endpoint lists. A model not mapped yet is mapped at the default
// weight; one mapped before is left as its administrator set it (price,
// context, weight, strategy) and switched back on if it had been switched off;
// one the endpoint no longer lists is switched off, not deleted, so the usage
// recorded against it stays readable. "No longer lists" is judged under both
// names of a mapping: one written by the administrator under a public name of
// its own (an alias, chat-main → qwen2.5-72b) is left alone as long as the
// endpoint still lists its upstream model, and a passthrough (a wildcard
// upstream) is never a catalog model. Returns how many were mapped and how
// many switched off.
func (h *ProviderHandler) SyncDiscoveredModels(ctx context.Context, p *model.Provider, names []string) (mapped, switchedOff int, err error) {
	listed := make(map[string]bool, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || listed[name] {
			continue
		}
		listed[name] = true
		existing, err := h.modelCRUD.FindByProviderAndName(ctx, p.ID, name)
		switch {
		case err == nil:
			if existing.Status == 1 {
				continue
			}
			existing.Status = 1
			if err := h.modelCRUD.Update(ctx, existing, 0); err != nil {
				return mapped, switchedOff, fmt.Errorf("switch mapping %s back on: %w", name, err)
			}
		case errors.Is(err, gorm.ErrRecordNotFound):
			row := &model.ProviderModel{
				ProviderID: p.ID, ModelName: name, ProviderModel: name,
				Weight: 100, Priority: 1, RoutingStrategy: "weighted_random", Status: 1,
				ExtraConfig: datatypes.JSON(`{}`),
			}
			if err := h.modelCRUD.Create(ctx, row, 0); err != nil {
				return mapped, switchedOff, fmt.Errorf("map %s: %w", name, err)
			}
		default:
			return mapped, switchedOff, err
		}
		mapped++
	}

	current, err := h.modelRepo.ListByProviderID(ctx, p.ID)
	if err != nil {
		return mapped, switchedOff, fmt.Errorf("list the channel's mappings: %w", err)
	}
	for i := range current {
		if current[i].Status != 1 || listed[current[i].ModelName] || listed[current[i].ProviderModel] {
			continue
		}
		if router.IsWildcardModelName(current[i].ProviderModel) {
			// A passthrough forwards whatever is asked for: not a model of the catalog.
			continue
		}
		current[i].Status = 0
		if err := h.modelCRUD.Update(ctx, &current[i], 0); err != nil {
			return mapped, switchedOff, fmt.Errorf("switch mapping %s off: %w", current[i].ModelName, err)
		}
		switchedOff++
	}

	h.cache.Invalidate()
	for name := range listed {
		if !router.IsWildcardModelName(name) {
			h.flushModelCaches(ctx, name)
		}
	}
	return mapped, switchedOff, nil
}
