package service

import (
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Design §8.3: the out-of-band prober must never "recover" a plan-pool
// account. Its circuits stay open until real traffic after the deadline
// proves the account usable again.
func TestProbeable_SkipsPlanAccountCircuits(t *testing.T) {
	health := provider.NewHealthTracker()
	health.RecordQuotaWindowCooldown("pool#acc:7", "", "account", time.Minute)
	health.RecordBurstCooldown("pool#acc:8", "glm-5", "model", time.Minute)
	health.RecordPersistentFailure("pool#acc:9", "", "account", time.Minute)
	for i := 0; i < 3; i++ {
		health.RecordTransientFailure("plain", "", 0)
	}
	require.Equal(t, provider.CircuitOpen, health.CircuitState("plain", ""))

	var probed []string
	for _, s := range health.Snapshot() {
		if probeable(s) {
			probed = append(probed, s.Provider)
		}
	}
	assert.Equal(t, []string{"plain"}, probed, "only the ordinary provider circuit is probed")

	assert.False(t, probeable(provider.ProviderHealthSnapshot{Provider: "x", State: "half_open"}), "nothing to probe on a closed or half-open circuit")
	assert.False(t, probeable(provider.ProviderHealthSnapshot{Provider: "x", State: "closed"}))
	assert.False(t, probeable(provider.ProviderHealthSnapshot{Provider: "x", State: "open", Kind: "quota_window"}))
	assert.True(t, probeable(provider.ProviderHealthSnapshot{Provider: "x", State: "open", Kind: "persistent"}))
	assert.True(t, probeable(provider.ProviderHealthSnapshot{Provider: "x", Model: "m", State: "open", Kind: "transient"}))
}
