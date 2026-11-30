package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Audit #18: the per-key and per-organization concurrency caps ship
// disabled, and both must honor env-only overrides — viper's AutomaticEnv
// only resolves keys that have a registered default.
func TestLoad_TenantConcurrencyLimits(t *testing.T) {
	t.Setenv("CL_GATEWAY_AUTH_KEY", "k")
	t.Setenv("CL_ADMIN_JWT_SECRET", "this-must-be-at-least-thirty-two-characters-long")

	cfg, err := Load(t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, 2000, cfg.Gateway.ConcurrencyLimit)
	assert.Zero(t, cfg.Gateway.KeyConcurrencyLimit, "per-key cap must be off by default")
	assert.Zero(t, cfg.Gateway.OrgConcurrencyLimit, "per-organization cap must be off by default")

	t.Setenv("CL_GATEWAY_KEY_CONCURRENCY_LIMIT", "256")
	t.Setenv("CL_GATEWAY_ORG_CONCURRENCY_LIMIT", "1024")
	cfg, err = Load(t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, 256, cfg.Gateway.KeyConcurrencyLimit, "CL_GATEWAY_KEY_CONCURRENCY_LIMIT must apply without a config file")
	assert.Equal(t, 1024, cfg.Gateway.OrgConcurrencyLimit, "CL_GATEWAY_ORG_CONCURRENCY_LIMIT must apply without a config file")
}
