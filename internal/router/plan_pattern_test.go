package router

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// prompt_cache_key is a registered dialect param (plan-pool KV-cache
// affinity): a mapping may opt in to forwarding it.
func TestValidateModelExtensionConfig_AllowsPromptCacheKey(t *testing.T) {
	assert.NoError(t, ValidateModelExtensionConfig([]byte(`{"allowed_extensions":["prompt_cache_key"]}`)))
	assert.NoError(t, ValidateModelExtensionConfig([]byte(`{"allowed_extensions":["prompt_cache_key","enable_thinking"]}`)))
	assert.Error(t, ValidateModelExtensionConfig([]byte(`{"allowed_extensions":["prompt-cache-key"]}`)),
		"the allow-table match is exact")
}

func TestMatchModelPattern(t *testing.T) {
	tests := []struct {
		pattern, name string
		want          bool
	}{
		{"glm-5", "glm-5", true},
		{"glm-5", "glm-5.1", false},
		{"*", "anything", true},
		{"*", "", true},
		{"glm-*", "glm-5", true},
		{"glm-*", "glm-", true},
		{"glm-*", "gpt-5", false},
		{"glm-*", "GLM-5", false}, // model names are case-sensitive
		{"", "x", false},
		{"x", "", false},
		{"gl*m", "glm", false}, // an interior star is not a pattern this gateway honors
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, MatchModelPattern(tt.pattern, tt.name), "MatchModelPattern(%q, %q)", tt.pattern, tt.name)
	}
}

func TestIsWildcardModelName(t *testing.T) {
	assert.False(t, IsWildcardModelName("glm-5"))
	assert.True(t, IsWildcardModelName("*"))
	assert.True(t, IsWildcardModelName("glm-*"))
	assert.False(t, IsWildcardModelName("gl*m"), "only a trailing star is a pattern")
}
