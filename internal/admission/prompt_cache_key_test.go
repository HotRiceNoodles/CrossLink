package admission

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// prompt_cache_key is the plan-pool affinity signal (docs/design/
// coding-token-plan-pool.md §7.1): admitted onto the envelope for the
// gateway's own use, forwarded upstream only by opted-in routes.

func TestAdmit_PromptCacheKeyCarriedOnEnvelope(t *testing.T) {
	env, err := Admit("openai", []byte(`{"model":"m","messages":[],"prompt_cache_key":"sess-123"}`), "")
	require.NoError(t, err)
	require.NotNil(t, env)

	v, ok := ExtensionParam(env, "dialect.prompt_cache_key")
	require.True(t, ok)
	assert.Equal(t, "sess-123", v)

	wire, ok := DialectWireName("dialect.prompt_cache_key")
	require.True(t, ok, "the wire name comes from the rules table, so marshalChatBodyWithExtensions needs no adapter change")
	assert.Equal(t, "prompt_cache_key", wire)
}

func TestAdmit_PromptCacheKeyShape(t *testing.T) {
	t.Run("null is rejected, not forwarded as null", func(t *testing.T) {
		_, err := Admit("openai", []byte(`{"prompt_cache_key":null}`), "")
		require.Error(t, err)
		var ae *AdmissionError
		require.ErrorAs(t, err, &ae)
		assert.Equal(t, "prompt_cache_key", ae.Param)
	})

	t.Run("non-string is rejected", func(t *testing.T) {
		_, err := Admit("openai", []byte(`{"prompt_cache_key":42}`), "")
		require.Error(t, err)
		_, err = Admit("openai", []byte(`{"prompt_cache_key":{"id":"x"}}`), "")
		require.Error(t, err)
	})

	t.Run("empty string is admitted but reads as absent", func(t *testing.T) {
		env, err := Admit("openai", []byte(`{"prompt_cache_key":""}`), "")
		require.NoError(t, err)
		_, ok := ExtensionParam(env, "dialect.prompt_cache_key")
		assert.False(t, ok)
	})

	t.Run("anthropic-inbound requests have no such dialect param", func(t *testing.T) {
		env, err := Admit("anthropic", []byte(`{"prompt_cache_key":"x"}`), "")
		require.NoError(t, err)
		_, ok := ExtensionParam(env, "dialect.prompt_cache_key")
		assert.False(t, ok)
	})
}

func TestExtensionParam(t *testing.T) {
	_, ok := ExtensionParam(nil, "dialect.prompt_cache_key")
	assert.False(t, ok)

	env := &domain.ProtocolExtensions{Params: map[string]json.RawMessage{
		"dialect.prompt_cache_key": json.RawMessage(`null`),
		"dialect.other":            json.RawMessage(`"x"`),
	}}
	_, ok = ExtensionParam(env, "dialect.prompt_cache_key")
	assert.False(t, ok)
	_, ok = ExtensionParam(env, "dialect.missing")
	assert.False(t, ok)
	v, ok := ExtensionParam(env, "dialect.other")
	require.True(t, ok)
	assert.Equal(t, "x", v)
}
