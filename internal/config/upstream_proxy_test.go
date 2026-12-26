package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A typo in the upstream proxy is a startup error, not upstream requests
// failing one by one.
func TestValidate_UpstreamProxy(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"", "  ", "http://proxy.internal:3128", "http://u:p@proxy.internal:3128", "https://proxy.internal:3128", "socks5://proxy.internal:1080", "socks5h://proxy.internal:1080"} {
		cfg := validConfig()
		cfg.Gateway.UpstreamProxy = raw
		require.NoError(t, cfg.Validate(), raw)
	}
	for raw, want := range map[string]string{
		"proxy.internal:3128":     "must be an http, https or socks5 URL",
		"ftp://proxy.internal:21": "must be an http, https or socks5 URL",
		"http://":                 "must be an http, https or socks5 URL",
		"http://[::1":             "is not a URL",
	} {
		cfg := validConfig()
		cfg.Gateway.UpstreamProxy = raw
		err := cfg.Validate()
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), want, raw)
		assert.Contains(t, err.Error(), "gateway.upstream_proxy", raw)
	}
}
