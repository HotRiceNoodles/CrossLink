package service

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// newGatewayGuardExceed is the messages dispatch path (/v1/messages runs on
// GatewayService) behind a mapping with a cap of one request per minute.
func newGatewayGuardExceed(t *testing.T, hook GuardExceedHook) *GatewayService {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("test", &mockProvider{name: "test"})
	repo := &mockRepo{data: map[string][]model.ProviderModel{
		"claude-3": {{
			ID: 1, ProviderModel: "test-model", Weight: 1, Status: 1,
			InputPrice: 0.01, OutputPrice: 0.02, ExtraConfig: datatypes.JSON(`{"rpm":1}`),
			Provider: model.Provider{Name: "test", Status: 1, ID: 1},
		}},
	}}
	resolver := router.NewResolver(reg, repo, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	svc := NewGatewayService(resolver, reg, nil, nil, nil)
	svc.SetGuardRDB(rdb)
	svc.SetGuardExceed(hook)
	return svc
}

// The messages endpoint keeps per-(provider, model) dispatch caps like every
// other gateway endpoint, and its exceedances reach the installed hook. It
// used to count alone: a model running over its cap on /v1/messages raised no
// alert anywhere.
func TestGatewayService_GuardExceedHookReceivesTheDispatchIdentity(t *testing.T) {
	type call struct {
		orgID    int64
		provider string
		model    string
		dim      string
	}
	for _, stream := range []bool{false, true} {
		stream := stream
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var seen []call
			svc := newGatewayGuardExceed(t, func(orgID int64, providerName, model, dim string) {
				seen = append(seen, call{orgID, providerName, model, dim})
			})
			ask := func() error {
				req := &domain.AnthropicRequest{Model: "claude-3", MaxTokens: 16, Messages: makeMessages("hi")}
				if !stream {
					_, err := svc.Chat(context.Background(), req, "", 7)
					return err
				}
				_, err := svc.StreamChat(context.Background(), req, func(_ context.Context, _ StreamEvent) bool { return true }, "", 7)
				return err
			}

			// The first dispatch of a minute bucket is within the cap. A minute
			// rollover between two asks only delays the exceed to the next pair.
			for i := 0; i < 6 && len(seen) == 0; i++ {
				require.NoError(t, ask())
			}
			require.Len(t, seen, 1, "one over-cap dispatch, one call")
			assert.Equal(t, call{orgID: 7, provider: "test", model: "test-model", dim: "rpm"}, seen[0])
		})
	}
}

// Without a hook the counters still run and an over-cap dispatch is served as
// usual: that is the Community wiring.
func TestGatewayService_GuardExceedHookOptional(t *testing.T) {
	svc := newGatewayGuardExceed(t, nil)
	for i := 0; i < 3; i++ {
		req := &domain.AnthropicRequest{Model: "claude-3", MaxTokens: 16, Messages: makeMessages("hi")}
		_, err := svc.Chat(context.Background(), req, "", 7)
		require.NoError(t, err)
	}
}
