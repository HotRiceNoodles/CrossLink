package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureTransport records the request the override layer hands downstream.
type captureTransport struct {
	got  *http.Request
	resp *http.Response
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.got = req
	if c.resp != nil {
		return c.resp, nil
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: http.Header{}}, nil
}

func newCaptureRequest(ctx context.Context) *http.Request {
	req, err := http.NewRequestWithContext(ctx, "POST", "http://upstream.local/v1/chat/completions", strings.NewReader("{}"))
	if err != nil {
		panic(err)
	}
	req.Header.Set("Authorization", "Bearer account-key")
	req.Header.Set("X-From-Adapter", "adapter")
	return req
}

func TestHeaderOverride_NoPolicyForwardsSameRequest(t *testing.T) {
	base := &captureTransport{}
	tr := &headerOverrideTransport{base: base}
	req := newCaptureRequest(context.Background())

	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Same(t, req, base.got, "no policy must take the zero-allocation pass-through path")
	assert.Empty(t, base.got.Header.Get("User-Agent"))
}

func TestHeaderOverride_OverrideRewritesCloneOnly(t *testing.T) {
	base := &captureTransport{}
	tr := &headerOverrideTransport{base: base}
	policy := &UpstreamHeaderPolicy{
		UserAgentMode:  UserAgentOverride,
		UserAgentValue: "claude-cli/2.1.0 (external, claude-code)",
		ExtraHeaders:   map[string]string{"X-Client-Source": "coding-agent"},
	}
	req := newCaptureRequest(ContextWithUpstreamHeaders(context.Background(), policy))

	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, "claude-cli/2.1.0 (external, claude-code)", base.got.Header.Get("User-Agent"))
	assert.Equal(t, "coding-agent", base.got.Header.Get("X-Client-Source"))
	assert.Equal(t, "adapter", base.got.Header.Get("X-From-Adapter"), "unrelated adapter headers survive")
	assert.Equal(t, "Bearer account-key", base.got.Header.Get("Authorization"), "adapter credentials are untouched")
	assert.NotSame(t, req, base.got)
	assert.Empty(t, req.Header.Get("User-Agent"), "the adapter's request object is never mutated")
	assert.Empty(t, req.Header.Get("X-Client-Source"))
}

func TestHeaderOverride_PassthroughUsesInboundUserAgent(t *testing.T) {
	policy := &UpstreamHeaderPolicy{UserAgentMode: UserAgentPassthrough}

	t.Run("forwards the client user agent", func(t *testing.T) {
		base := &captureTransport{}
		tr := &headerOverrideTransport{base: base}
		ctx := ContextWithClientUserAgent(context.Background(), "Cursor/0.45")
		req := newCaptureRequest(ContextWithUpstreamHeaders(ctx, policy))

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, "Cursor/0.45", base.got.Header.Get("User-Agent"))
	})

	t.Run("degrades to default without an inbound user agent", func(t *testing.T) {
		base := &captureTransport{}
		tr := &headerOverrideTransport{base: base}
		req := newCaptureRequest(ContextWithUpstreamHeaders(context.Background(), policy))

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Empty(t, base.got.Header.Get("User-Agent"))
	})

	t.Run("strips control characters from the client user agent", func(t *testing.T) {
		base := &captureTransport{}
		tr := &headerOverrideTransport{base: base}
		ctx := ContextWithClientUserAgent(context.Background(), "claude-cli/2.1\r\nX-Injected: 1")
		req := newCaptureRequest(ContextWithUpstreamHeaders(ctx, policy))

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, "claude-cli/2.1X-Injected: 1", base.got.Header.Get("User-Agent"))
	})
}

func TestHeaderOverride_ForbiddenHeaderSkippedAtRuntime(t *testing.T) {
	base := &captureTransport{}
	tr := &headerOverrideTransport{base: base}
	// Constructed directly: write-time validation would reject this policy.
	policy := &UpstreamHeaderPolicy{
		UserAgentMode: UserAgentDefault,
		ExtraHeaders: map[string]string{
			"Authorization": "Bearer someone-else",
			"x-api-key":     "someone-else",
			"Host":          "evil.local",
			"X-Ok":          "yes",
		},
	}
	req := newCaptureRequest(ContextWithUpstreamHeaders(context.Background(), policy))

	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, "Bearer account-key", base.got.Header.Get("Authorization"))
	assert.Empty(t, base.got.Header.Get("X-Api-Key"))
	assert.Equal(t, "upstream.local", base.got.Host)
	assert.Equal(t, "yes", base.got.Header.Get("X-Ok"))
}

func TestNewWrappedTransport_DebugCaptureSeesOverriddenHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer server.Close()

	collector := &upstream.UpstreamCollector{}
	ctx := upstream.WithUpstreamCollector(context.Background(), collector)
	policy := &UpstreamHeaderPolicy{
		UserAgentMode:  UserAgentOverride,
		UserAgentValue: "claude-cli/2.1.0 (external, claude-code)",
		ExtraHeaders:   map[string]string{"X-Client-Source": "coding-agent"},
	}
	ctx = ContextWithUpstreamHeaders(ctx, policy)

	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/chat/completions", strings.NewReader(`{"prompt":"hi"}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer secret-key")

	resp, err := newWrappedTransport(http.DefaultTransport).RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	calls := collector.Calls()
	require.Len(t, calls, 1)
	assert.Equal(t, "claude-cli/2.1.0 (external, claude-code)", calls[0].ReqHeaders.Get("User-Agent"),
		"the override must sit OUTSIDE debugTransport so the capture shows what went on the wire")
	assert.Equal(t, "coding-agent", calls[0].ReqHeaders.Get("X-Client-Source"))
}

func TestParseUpstreamHeaderPolicy_MergesAccountOverProvider(t *testing.T) {
	providerCfg := []byte(`{
		"user_agent_mode": "override",
		"user_agent_value": "claude-cli/2.1.0 (external, claude-code)",
		"upstream_headers": {"x-client-source": "provider", "X-Shared": "from-provider"}
	}`)
	account := []byte(`{"X-Shared": "from-account", "x-account-only": "yes"}`)

	p, err := ParseUpstreamHeaderPolicy(providerCfg, account)
	require.NoError(t, err)
	assert.Equal(t, UserAgentOverride, p.UserAgentMode)
	assert.Equal(t, "claude-cli/2.1.0 (external, claude-code)", p.UserAgentValue)
	assert.Equal(t, map[string]string{
		"X-Client-Source": "provider",
		"X-Shared":        "from-account",
		"X-Account-Only":  "yes",
	}, p.ExtraHeaders)
}

func TestParseUpstreamHeaderPolicy_EmptyAndDefaultYieldNil(t *testing.T) {
	for name, in := range map[string][2][]byte{
		"both empty":          {nil, nil},
		"empty objects":       {[]byte(`{}`), []byte(`{}`)},
		"default user agent":  {[]byte(`{"user_agent_mode":"default","user_agent_value":"ignored"}`), nil},
		"blank user agent":    {[]byte(`{"user_agent_mode":""}`), nil},
		"empty header values": {[]byte(`{"upstream_headers":{}}`), []byte(`{}`)},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := ParseUpstreamHeaderPolicy(in[0], in[1])
			require.NoError(t, err)
			assert.Nil(t, p)
		})
	}
}

func TestParseUpstreamHeaderPolicy_MalformedIsAnError(t *testing.T) {
	_, err := ParseUpstreamHeaderPolicy([]byte(`{"upstream_headers": {"X": 1}}`), nil)
	require.Error(t, err)

	_, err = ParseUpstreamHeaderPolicy(nil, []byte(`not-json`))
	require.Error(t, err)
}

func TestValidateUpstreamHeaderConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     string
		wantErr string // empty = valid
	}{
		{name: "empty", cfg: ``},
		{name: "unrelated keys only", cfg: `{"plan_mode": true}`},
		{name: "valid override with headers", cfg: `{"user_agent_mode":"override","user_agent_value":"claude-cli/2.1.0","upstream_headers":{"X-Client-Source":"coding-agent"}}`},
		{name: "passthrough", cfg: `{"user_agent_mode":"passthrough"}`},
		{name: "unknown mode", cfg: `{"user_agent_mode":"spoof"}`, wantErr: "user_agent_mode: unknown value"},
		{name: "override without value", cfg: `{"user_agent_mode":"override"}`, wantErr: "user_agent_value is required"},
		{name: "blank override value", cfg: `{"user_agent_mode":"override","user_agent_value":"   "}`, wantErr: "user_agent_value is required"},
		{name: "override value with newline", cfg: `{"user_agent_mode":"override","user_agent_value":"a\r\nX-Injected: 1"}`, wantErr: "user_agent_value contains invalid characters"},
		{name: "authorization forbidden", cfg: `{"upstream_headers":{"authorization":"Bearer x"}}`, wantErr: "cannot be overridden"},
		{name: "x-api-key forbidden", cfg: `{"upstream_headers":{"X-Api-Key":"x"}}`, wantErr: "cannot be overridden"},
		{name: "cookie forbidden", cfg: `{"upstream_headers":{"Cookie":"a=b"}}`, wantErr: "cannot be overridden"},
		{name: "host forbidden", cfg: `{"upstream_headers":{"Host":"evil"}}`, wantErr: "cannot be overridden"},
		{name: "content-length forbidden", cfg: `{"upstream_headers":{"Content-Length":"1"}}`, wantErr: "cannot be overridden"},
		{name: "accept-encoding forbidden (no adapter decodes gzip)", cfg: `{"upstream_headers":{"Accept-Encoding":"gzip"}}`, wantErr: "cannot be overridden"},
		{name: "trace headers forbidden (otelhttp owns them)", cfg: `{"upstream_headers":{"traceparent":"00-abc-def-01"}}`, wantErr: "cannot be overridden"},
		{name: "relay credential by suffix", cfg: `{"upstream_headers":{"Anthropic-Auth-Token":"sk-x"}}`, wantErr: "cannot be overridden"},
		{name: "bare Api-Key", cfg: `{"upstream_headers":{"api-key":"x"}}`, wantErr: "cannot be overridden"},
		{name: "credential vocabulary in name", cfg: `{"upstream_headers":{"X-Replay-Token":"x"}}`, wantErr: "cannot be overridden"},
		{name: "header value must be a string", cfg: `{"upstream_headers":{"X-Ok":5}}`, wantErr: "must be a string"},
		{name: "header value must not be null", cfg: `{"upstream_headers":{"X-Ok":null}}`, wantErr: "must be a string"},
		{name: "upstream_headers must be an object", cfg: `{"upstream_headers":["X-Ok"]}`, wantErr: "must be a JSON object"},
		{name: "user_agent_mode must be a string", cfg: `{"user_agent_mode":5}`, wantErr: "must be a string"},
		{name: "invalid header name", cfg: `{"upstream_headers":{"X Bad":"v"}}`, wantErr: "is not a valid header name"},
		{name: "header value with newline", cfg: `{"upstream_headers":{"X-Ok":"a\nb"}}`, wantErr: "contains invalid characters"},
		{name: "header value with NUL", cfg: `{"upstream_headers":{"X-Ok":"a\u0000b"}}`, wantErr: "contains invalid characters"},
		{name: "too many headers", cfg: `{"upstream_headers":{"A":"1","B":"1","C":"1","D":"1","E":"1","F":"1","G":"1","H":"1","I":"1","J":"1","K":"1","L":"1","M":"1","N":"1","O":"1","P":"1","Q":"1"}}`, wantErr: "at most 16 headers"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateUpstreamHeaderConfig([]byte(tt.cfg))
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateUpstreamAccountHeaders(t *testing.T) {
	assert.NoError(t, ValidateUpstreamAccountHeaders(nil))
	assert.NoError(t, ValidateUpstreamAccountHeaders([]byte(`{"X-Client-Source":"coding-agent"}`)))

	err := ValidateUpstreamAccountHeaders([]byte(`{"Authorization":"Bearer x"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be overridden")

	err = ValidateUpstreamAccountHeaders([]byte(`["not","an","object"]`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a JSON object")

	err = ValidateUpstreamAccountHeaders([]byte(`{"X-Ok":5}`))
	require.Error(t, err)
}

func TestValidateUpstreamHeaderConfig_IgnoresMalformedExtraConfig(t *testing.T) {
	// A malformed extra_config as a whole belongs to the generic validator,
	// not to this one (same contract as ValidateModelExtensionConfig).
	assert.NoError(t, ValidateUpstreamHeaderConfig([]byte(`not-json`)))
}

func TestIsForbiddenUpstreamHeader(t *testing.T) {
	for _, name := range []string{"authorization", "X-API-KEY", "proxy-authorization", "TRANSFER-ENCODING", "set-cookie"} {
		assert.True(t, IsForbiddenUpstreamHeader(name), name)
	}
	for _, name := range []string{"X-Client-Source", "Accept", "Content-Type", "X-Title"} {
		assert.False(t, IsForbiddenUpstreamHeader(name), name)
	}
}

func TestContextWithUpstreamHeaders_NilPolicyKeepsContext(t *testing.T) {
	// A pointer-typed context so Same can assert identity (context.Background
	// is an empty struct value).
	ctx := context.WithValue(context.Background(), struct{}{}, "marker")
	assert.Same(t, ctx, ContextWithUpstreamHeaders(ctx, nil))
	assert.Same(t, ctx, ContextWithUpstreamHeaders(ctx, &UpstreamHeaderPolicy{}))
	assert.Nil(t, UpstreamHeadersFrom(ContextWithUpstreamHeaders(ctx, &UpstreamHeaderPolicy{})))
}
