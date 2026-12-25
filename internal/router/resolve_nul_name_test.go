package router

import (
	"context"
	"errors"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// askedRepo is a mapping repository that remembers whether it was consulted.
type askedRepo struct {
	mockProviderModelRepo
	asked int
}

func (m *askedRepo) FindByModelName(ctx context.Context, name string, orgID int64) ([]model.ProviderModel, error) {
	m.asked++
	return m.mockProviderModelRepo.FindByModelName(ctx, name, orgID)
}

// A NUL byte in a model name is an unknown model, not a directory outage.
// PostgreSQL refuses to even look the name up (SQLSTATE 22021), and that one
// failed read was taken as the mapping directory being down: a 503 with a
// Retry-After for a name no client meant to send, and the name marked
// degraded. Unknown-model wording is the 404 it always should have been.
func TestResolver_Resolve_NulByteInModelNameIsAnUnknownModel(t *testing.T) {
	t.Parallel()
	repo := &askedRepo{}
	reg := provider.NewRegistry()
	reg.Register("p", &mockProvider{name: "p"})
	r := NewResolver(reg, repo, provider.NewHealthTracker(),
		map[StrategyName]RoutingStrategy{StrategyWeightedRandom: &WeightedRandomStrategy{}}, nil, nil, nil, nil)

	_, err := r.Resolve(context.Background(), "dx"+string(rune(0)), 0)
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrNoActiveProvider), "must not look temporarily unavailable")
	assert.NotErrorIs(t, err, ErrResolveDegraded, "must not look like the directory being down")
	assert.Contains(t, err.Error(), "no provider found for model: dx")
	assert.Equal(t, 0, repo.asked, "the database is not asked for a name it cannot look up")

	// Nothing was marked degraded: a real model resolves straight afterwards.
	repo.data = map[string][]model.ProviderModel{
		"dx": {{ID: 1, ProviderModel: "m", Weight: 1, Status: 1, Provider: model.Provider{Name: "p", Status: 1}}},
	}
	_, err = r.Resolve(context.Background(), "dx", 0)
	require.NoError(t, err)
}
