package router

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A mapping's thinking_dialect is refused at write time unless it names a
// known switch form; a row that got past that declares none on read.

func TestValidateModelExtensionConfig_ThinkingDialect(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		`{}`,
		`{"thinking_dialect":""}`,
		`{"thinking_dialect":null}`,
		`{"thinking_dialect":"chat_template_kwargs.thinking"}`,
		`{"thinking_dialect":"chat_template_kwargs.enable_thinking"}`,
		`{"thinking_dialect":"enable_thinking"}`,
	} {
		assert.NoError(t, ValidateModelExtensionConfig([]byte(raw)), raw)
	}
	for _, raw := range []string{
		`{"thinking_dialect":"thinking"}`,
		`{"thinking_dialect":"chat_template_kwargs.reasoning"}`,
		`{"thinking_dialect":true}`,
		`{"thinking_dialect":["enable_thinking"]}`,
	} {
		assert.ErrorContains(t, ValidateModelExtensionConfig([]byte(raw)), "thinking_dialect", raw)
	}
}

func TestParseExtraConfig_UnknownThinkingDialectDeclaresNone(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "chat_template_kwargs.thinking",
		parseExtraConfig([]byte(`{"thinking_dialect":"chat_template_kwargs.thinking"}`)).ThinkingDialect)
	// Written before the validation existed, or edited by hand.
	assert.Empty(t, parseExtraConfig([]byte(`{"thinking_dialect":"thinking"}`)).ThinkingDialect)
	assert.Empty(t, parseExtraConfig([]byte(`{"thinking_dialect":true}`)).ThinkingDialect)
	assert.Empty(t, parseExtraConfig(nil).ThinkingDialect)
}

func TestCandidateToRouteResult_CarriesThinkingDialect(t *testing.T) {
	t.Parallel()

	r := candidateToRouteResult(RouteCandidate{ThinkingDialect: "enable_thinking"})
	assert.Equal(t, "enable_thinking", r.ThinkingDialect)
}

func TestValidateModelExtensionConfig_ForwardTopK(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{`{}`, `{"forward_top_k":true}`, `{"forward_top_k":false}`, `{"forward_top_k":null}`} {
		assert.NoError(t, ValidateModelExtensionConfig([]byte(raw)), raw)
	}
	for _, raw := range []string{`{"forward_top_k":"yes"}`, `{"forward_top_k":1}`} {
		assert.ErrorContains(t, ValidateModelExtensionConfig([]byte(raw)), "forward_top_k", raw)
	}
}

func TestCandidateToRouteResult_CarriesForwardTopK(t *testing.T) {
	t.Parallel()

	r := candidateToRouteResult(RouteCandidate{ForwardTopK: true})
	assert.True(t, r.ForwardTopK)
	assert.True(t, parseExtraConfig([]byte(`{"forward_top_k":true}`)).ForwardTopK)
	assert.False(t, parseExtraConfig([]byte(`{"forward_top_k":"true"}`)).ForwardTopK, "a wrong-typed row is off, not on")
}
