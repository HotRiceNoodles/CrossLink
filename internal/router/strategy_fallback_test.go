package router

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateModelExtensionConfig_FallbackModels(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{}`,
		`{"fallback_models":[]}`,
		`{"fallback_models":["gpt-4o-mini"]}`,
		// A sibling "fallback" key (the in-route retry block) must not interfere.
		`{"fallback_models":["a","b"],"fallback":{"max_retries":2}}`,
	} {
		assert.NoError(t, ValidateModelExtensionConfig([]byte(raw)), raw)
	}
	for raw, want := range map[string]string{
		`{"fallback_models":"gpt-4o-mini"}`:  "must be a list",
		`{"fallback_models":{"0":"gpt-4o"}}`: "must be a list",
		`{"fallback_models":["a","a"]}`:      "duplicate entry",
		`{"fallback_models":["a",""]}`:       "non-blank model name",
		`{"fallback_models":[42]}`:           "non-blank model name",
	} {
		err := ValidateModelExtensionConfig([]byte(raw))
		assert.ErrorContains(t, err, want, raw)
	}
	// An explicit null is the same as leaving the chain unconfigured.
	assert.NoError(t, ValidateModelExtensionConfig([]byte(`{"fallback_models":null}`)))
}

func TestValidateFallbackSelfReference(t *testing.T) {
	t.Parallel()
	assert.ErrorContains(t,
		ValidateFallbackSelfReference([]byte(`{"fallback_models":["gpt-4o-mini","gpt-4o"]}`), "gpt-4o"),
		"own model_name")
	assert.NoError(t,
		ValidateFallbackSelfReference([]byte(`{"fallback_models":["gpt-4o-mini"]}`), "gpt-4o"))
	// Shape is the other validator's lane; a nameless mapping has nothing to compare.
	assert.NoError(t, ValidateFallbackSelfReference([]byte(`{"fallback_models":"oops"}`), "gpt-4o"))
	assert.NoError(t, ValidateFallbackSelfReference(nil, "gpt-4o"))
	assert.NoError(t, ValidateFallbackSelfReference([]byte(`{"fallback_models":["x"]}`), ""))
}
