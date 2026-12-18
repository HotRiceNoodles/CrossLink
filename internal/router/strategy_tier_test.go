package router

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

type tierGateStub struct{ tier string }

func (g tierGateStub) RequirePro() error {
	if g.tier == "community" {
		return errors.New("pro required")
	}
	return nil
}

func (g tierGateStub) RequireEnterprise() error {
	if g.tier != "enterprise" {
		return errors.New("enterprise required")
	}
	return nil
}

// priority is a Pro strategy, best_path an Enterprise one; both are accepted
// as names by a build without a gate (the write-time validation).
func TestIsValidStrategy_Wave3Tiers(t *testing.T) {
	assert.True(t, IsValidStrategy(StrategyPriority, nil))
	assert.True(t, IsValidStrategy(StrategyBestPath, nil))
	assert.False(t, IsValidStrategy("priority_failover", nil), "only the registered name")

	assert.False(t, IsValidStrategy(StrategyPriority, tierGateStub{"community"}))
	assert.False(t, IsValidStrategy(StrategyBestPath, tierGateStub{"community"}))

	assert.True(t, IsValidStrategy(StrategyPriority, tierGateStub{"pro"}))
	assert.False(t, IsValidStrategy(StrategyBestPath, tierGateStub{"pro"}))

	assert.True(t, IsValidStrategy(StrategyPriority, tierGateStub{"enterprise"}))
	assert.True(t, IsValidStrategy(StrategyBestPath, tierGateStub{"enterprise"}))
}
