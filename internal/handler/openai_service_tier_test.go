package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// tieredModelRepo mounts an OpenAI-compatible upstream behind a mapping that
// prices two service tiers and not a third, at 1 per 1K input and 2 per 1K
// output tokens.
type tieredModelRepo struct{}

func (tieredModelRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	if name != "test-model" {
		return nil, nil
	}
	return []model.ProviderModel{{
		ID: 1, ModelName: name, ProviderModel: "fake-model", Weight: 100, Priority: 1, Status: 1,
		InputPrice: 1, OutputPrice: 2,
		ExtraConfig: datatypes.JSON(`{"service_tier_multipliers":{"priority":2,"flex":0.5}}`),
		Provider:    model.Provider{Name: "fake", Status: 1},
	}}, nil
}

// A chat completion is priced by the tier the upstream says it served the
// answer at, with the mapping's multiplier for that tier — the rule the
// /v1/responses path already applies. The row used to carry no tier and the
// list price, whatever the upstream billed for priority or flex.
func TestChat_ServiceTierIsPricedAndRecorded(t *testing.T) {
	t.Parallel()
	complete := func(tier string) string {
		return `{"id":"c1","object":"chat.completion","model":"fake-model","service_tier":"` + tier + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}`
	}
	stream := func(tier string) []string {
		return []string{
			`{"id":"c1","object":"chat.completion.chunk","model":"fake-model","service_tier":"` + tier + `","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`,
			`{"id":"c1","object":"chat.completion.chunk","model":"fake-model","service_tier":"` + tier + `","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}`,
		}
	}
	for _, tc := range []struct {
		name, tier string
		stream     bool
		wantMult   float64
	}{
		{"priority, non-stream", "priority", false, 2},
		{"flex, non-stream", "flex", false, 0.5},
		{"default, non-stream", "default", false, 1},
		{"a tier the mapping does not price", "scale", false, 1},
		{"priority, stream", "priority", true, 2},
		{"flex, stream", "flex", true, 0.5},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up := newChatUpstream(t, &chatUpstream{nonStream: complete(tc.tier), stream: stream(tc.tier)})
			usageSvc, db := newUsageSvc(t)
			reg := provider.NewRegistry()
			reg.Register("fake", provider.NewOpenAICompatible("fake", up.URL, 5*time.Second))
			resolver := router.NewResolver(reg, tieredModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
				router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
			}, nil, nil, nil, nil)
			h := NewOpenAIHandler(resolver, usageSvc, nil, nil, nil, nil, nil, nil)

			body := `{"model":"test-model","messages":[{"role":"user","content":"hi"}]`
			if tc.stream {
				body += `,"stream":true`
			}
			w := postGateway(t, h, body+"}")
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			row := waitForUsageRows(t, db, 1)[0]
			assert.Equal(t, tc.tier, row.ServiceTier, "the row names the tier")
			// 100 input tokens at 1/1K + 50 output tokens at 2/1K = 0.2, times the tier's price.
			assert.InDelta(t, 0.2*tc.wantMult, row.Cost, 1e-9, "cost at the tier's price")
		})
	}
}

// The tier an answer was served at is the one the upstream reports; an
// upstream that reports none is taken to have served what was asked.
func TestServedTier(t *testing.T) {
	t.Parallel()
	asked := func(v string) *domain.OpenAIRequest {
		return &domain.OpenAIRequest{Extensions: &domain.ProtocolExtensions{
			SourceProtocol: "openai", RawParams: map[string]json.RawMessage{"service_tier": json.RawMessage(`"` + v + `"`)},
		}}
	}
	assert.Equal(t, "priority", servedTier("priority", asked("flex")), "what the upstream reports wins")
	assert.Equal(t, "flex", servedTier("", asked("flex")), "nothing reported: what the client asked for")
	assert.Equal(t, "", servedTier("", asked("")), "an empty ask is no tier")
	assert.Equal(t, "", servedTier("", &domain.OpenAIRequest{}), "nothing reported, nothing asked")
	assert.Equal(t, "", servedTier("", &domain.OpenAIRequest{Extensions: &domain.ProtocolExtensions{
		RawParams: map[string]json.RawMessage{"service_tier": json.RawMessage(`{"not":"a string"}`)},
	}}), "an ask that is not a string is no tier")
}
