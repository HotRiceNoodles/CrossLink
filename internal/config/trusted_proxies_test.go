package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// server.trusted_proxies loading matrix: YAML, env override, precedence,
// blank env, comma splitting, and default-empty.
//
// Regression: CL_SERVER_TRUSTED_PROXIES used to be silently ignored. The key
// has no viper default, so without a config.yaml — which is every offline
// package — AutomaticEnv never resolved it, the gateway trusted no proxy, and
// the entry container showed up as the client of every request (login limiter
// and audit logs alike).

const trustedProxiesYAML = `
server:
  port: 9999
  read_timeout: 30s
  trusted_proxies:
    - "10.10.0.0/16"
    - "fd00::/8"
`

func writeTrustedProxiesConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(trustedProxiesYAML), 0o644))
	return dir
}

func TestLoad_TrustedProxies_FromYAML(t *testing.T) {
	cfg, err := Load(writeTrustedProxiesConfig(t))
	require.NoError(t, err)
	assert.Equal(t, []string{"10.10.0.0/16", "fd00::/8"}, cfg.Server.TrustedProxies)
}

func TestLoad_TrustedProxies_DefaultEmpty(t *testing.T) {
	t.Setenv("CL_SERVER_TRUSTED_PROXIES", "")
	cfg, err := Load(t.TempDir()) // no config file at all
	require.NoError(t, err)
	assert.Empty(t, cfg.Server.TrustedProxies)
}

func TestLoad_TrustedProxies_EnvOnlyDeployment(t *testing.T) {
	t.Setenv("CL_SERVER_TRUSTED_PROXIES", "172.16.0.0/12")
	cfg, err := Load(t.TempDir()) // no config file: the delivery packages
	require.NoError(t, err)
	assert.Equal(t, []string{"172.16.0.0/12"}, cfg.Server.TrustedProxies,
		"the compose files set this variable so the entry proxy's X-Forwarded-For yields real client IPs")
}

func TestLoad_TrustedProxies_EnvOverridesYAML(t *testing.T) {
	t.Setenv("CL_SERVER_TRUSTED_PROXIES", "192.168.0.0/16, 10.0.0.0/8")
	cfg, err := Load(writeTrustedProxiesConfig(t))
	require.NoError(t, err)
	assert.Equal(t, []string{"192.168.0.0/16", "10.0.0.0/8"}, cfg.Server.TrustedProxies,
		"env must win over the YAML value")
}

func TestLoad_TrustedProxies_NoEnvKeepsYAML(t *testing.T) {
	t.Setenv("CL_SERVER_TRUSTED_PROXIES", "")
	cfg, err := Load(writeTrustedProxiesConfig(t))
	require.NoError(t, err)
	assert.Equal(t, []string{"10.10.0.0/16", "fd00::/8"}, cfg.Server.TrustedProxies)
}

func TestLoad_TrustedProxies_BlankEnvTreatedAsUnset(t *testing.T) {
	for _, raw := range []string{"", "   "} {
		t.Setenv("CL_SERVER_TRUSTED_PROXIES", raw)
		cfg, err := Load(writeTrustedProxiesConfig(t))
		require.NoError(t, err)
		assert.Equal(t, []string{"10.10.0.0/16", "fd00::/8"}, cfg.Server.TrustedProxies,
			"blank env (%q) must leave the YAML value in place", raw)
	}
}

func TestLoad_TrustedProxies_CommaSplittingTrimsAndDropsEmpty(t *testing.T) {
	t.Setenv("CL_SERVER_TRUSTED_PROXIES", " 172.16.0.0/12 ,, 10.0.0.0/8 ,")
	cfg, err := Load(t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, []string{"172.16.0.0/12", "10.0.0.0/8"}, cfg.Server.TrustedProxies,
		"a comma list must not survive as one entry the way viper's own cast would leave it")
}

func TestCommaList(t *testing.T) {
	for raw, want := range map[string][]string{
		"":            {},
		" , ,":        {},
		"a":           {"a"},
		" a , b ,, c": {"a", "b", "c"},
	} {
		assert.Equal(t, want, commaList(raw), "commaList(%q)", raw)
	}
}
