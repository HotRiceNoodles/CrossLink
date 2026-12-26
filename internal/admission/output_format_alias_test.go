package admission

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// output_format is the beta name of output_config. A client still on it asked
// for a JSON schema and was answered in prose: the field was unmodeled, so its
// format never became a chat upstream's response_format.
func TestAdmit_OutputFormatIsTheBetaNameOfOutputConfig(t *testing.T) {
	t.Parallel()
	const format = `{"type":"json_schema","schema":{"type":"object"}}`

	env, err := Admit("anthropic", []byte(`{"model":"m","output_format":{"format":`+format+`}}`), "")
	require.NoError(t, err)
	require.NotNil(t, env)
	assert.JSONEq(t, `{"format":`+format+`}`, string(env.Params["anthropic.output_config"]),
		"the format rides the output_config carry")
	assert.Empty(t, env.RawParams, "nothing is left over as an unknown field")
	assert.Empty(t, env.NestedParams)

	// What is unmodeled under one name is unmodeled under the other.
	env, err = Admit("anthropic", []byte(`{"model":"m","output_format":{"format":`+format+`,"task_budget":{"total":64000}}}`), "")
	require.NoError(t, err)
	require.NotNil(t, env)
	assert.JSONEq(t, `{"format":`+format+`}`, string(env.Params["anthropic.output_config"]))
	assert.Equal(t, `{"total":64000}`, string(env.RawParams["output_format.task_budget"]), "carried raw under the name the client used")
	assert.True(t, env.NestedParams["output_format.task_budget"])

	// Both names on one request: output_config is the client's word, and the
	// beta one rides as the unmodeled field it then is — exactly as before.
	env, err = Admit("anthropic", []byte(`{"model":"m","output_config":{"effort":"high"},"output_format":{"format":`+format+`}}`), "")
	require.NoError(t, err)
	require.NotNil(t, env)
	assert.JSONEq(t, `{"effort":"high"}`, string(env.Params["anthropic.output_config"]))
	assert.Equal(t, `{"format":`+format+`}`, string(env.RawParams["output_format"]))
	assert.False(t, env.NestedParams["output_format"])

	// It is a Messages field: the chat surface has its own response_format.
	_, err = Admit("openai", []byte(`{"model":"m","output_format":{"format":`+format+`}}`), "")
	require.NoError(t, err)
}
