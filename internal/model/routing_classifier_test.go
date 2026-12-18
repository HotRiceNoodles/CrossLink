package model

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func validClassifier() *RoutingClassifier {
	c := &RoutingClassifier{
		Name: "task-clf", Status: 1, Mode: ClassifierModeShadow, Endpoint: "http://classifier.ai.svc:8080/classify",
		TimeoutMS: 500, MinConfidence: 0.6, SampleRate: 0.1, MaxSamples: ClassifierDefaultSamples,
	}
	c.SetLabels(map[string][]string{"task_type": {"coding", "translation"}, "sensitivity": {}})
	return c
}

func jsonStrings(n int) string {
	s := strings.Repeat(`"h",`, n)
	return "[" + s[:len(s)-1] + "]"
}

func TestValidateRoutingClassifier(t *testing.T) {
	t.Parallel()
	require.NoError(t, ValidateRoutingClassifier(validClassifier()))
	require.Error(t, ValidateRoutingClassifier(nil))

	cases := []struct {
		name string
		mut  func(*RoutingClassifier)
		want string
	}{
		{"blank name", func(c *RoutingClassifier) { c.Name = "  " }, "name is required"},
		{"long name", func(c *RoutingClassifier) { c.Name = strings.Repeat("n", 65) }, "name must be at most"},
		{"long description", func(c *RoutingClassifier) { c.Description = strings.Repeat("d", 256) }, "description must be at most"},
		{"status 2", func(c *RoutingClassifier) { c.Status = 2 }, "status must be 0"},
		{"negative org", func(c *RoutingClassifier) { c.OrgID = -1 }, "org_id must not be negative"},
		{"unknown mode", func(c *RoutingClassifier) { c.Mode = "live" }, "mode must be"},
		{"no endpoint", func(c *RoutingClassifier) { c.Endpoint = "" }, "endpoint is required"},
		{"ftp endpoint", func(c *RoutingClassifier) { c.Endpoint = "ftp://x/y" }, "endpoint must be an http(s) URL"},
		{"endpoint with credentials", func(c *RoutingClassifier) { c.Endpoint = "http://user:pw@host/classify" }, "endpoint must be an http(s) URL"},
		{"endpoint with query", func(c *RoutingClassifier) { c.Endpoint = "http://host/classify?token=a" }, "endpoint must be an http(s) URL"},
		{"endpoint with a space", func(c *RoutingClassifier) { c.Endpoint = "http://host/a b" }, "endpoint must be an http(s) URL"},
		{"long endpoint", func(c *RoutingClassifier) { c.Endpoint = "http://host/" + strings.Repeat("p", 512) }, "endpoint must be at most"},
		{"long model", func(c *RoutingClassifier) { c.Model = strings.Repeat("m", 129) }, "model must be at most"},
		{"timeout low", func(c *RoutingClassifier) { c.TimeoutMS = 10 }, "timeout_ms must be between"},
		{"timeout high", func(c *RoutingClassifier) { c.TimeoutMS = 5000 }, "timeout_ms must be between"},
		{"confidence high", func(c *RoutingClassifier) { c.MinConfidence = 1.2 }, "min_confidence must be between"},
		{"sample negative", func(c *RoutingClassifier) { c.SampleRate = -0.1 }, "sample_rate must be between"},
		{"shadow without sampling", func(c *RoutingClassifier) { c.SampleRate = 0 }, "sample_rate must be greater than 0 in shadow mode"},
		{"max_samples zero", func(c *RoutingClassifier) { c.MaxSamples = 0 }, "max_samples must be between"},
		{"max_samples high", func(c *RoutingClassifier) { c.MaxSamples = ClassifierMaxSamples + 1 }, "max_samples must be between"},
		{"too many patterns", func(c *RoutingClassifier) { c.SetPatternList(make([]string, 51)) }, "model_patterns must hold at most"},
		{"blank pattern", func(c *RoutingClassifier) { c.SetPatternList([]string{" "}) }, "model_patterns[0]: every pattern"},
		{"no labels", func(c *RoutingClassifier) { c.SetLabels(nil) }, "labels must name at least one"},
		{"too many label keys", func(c *RoutingClassifier) {
			m := map[string][]string{}
			for i := 0; i < ClassifierMaxLabelKeys+1; i++ {
				m["k"+strings.Repeat("x", i)] = nil
			}
			c.SetLabels(m)
		}, "labels must hold at most"},
		{"uppercase label key", func(c *RoutingClassifier) { c.SetLabels(map[string][]string{"Task Type": {"a"}}) }, "labels.Task Type: a label key"},
		{"too many label values", func(c *RoutingClassifier) { c.SetLabels(map[string][]string{"task_type": make([]string, 51)}) }, "labels.task_type: at most"},
		{"blank label value", func(c *RoutingClassifier) { c.SetLabels(map[string][]string{"task_type": {"ok", " "}}) }, "labels.task_type: values must"},
		{"long label value", func(c *RoutingClassifier) { c.SetLabels(map[string][]string{"task_type": {strings.Repeat("v", 65)}}) }, "labels.task_type: a value must"},
		{"config array", func(c *RoutingClassifier) { c.Config = datatypes.JSON("[]") }, "config must be a JSON object"},
		{"excerpt high", func(c *RoutingClassifier) { c.Config = datatypes.JSON(`{"excerpt_chars":2001}`) }, "config.excerpt_chars must be"},
		{"excerpt negative", func(c *RoutingClassifier) { c.Config = datatypes.JSON(`{"excerpt_chars":-1}`) }, "config.excerpt_chars must be"},
		{"too many headers", func(c *RoutingClassifier) {
			c.Config = datatypes.JSON(`{"send_headers":` + jsonStrings(ClassifierMaxSendHeaders+1) + `}`)
		}, "config.send_headers must hold at most"},
		{"authorization header", func(c *RoutingClassifier) { c.Config = datatypes.JSON(`{"send_headers":["Authorization"]}`) }, `config.send_headers: "Authorization"`},
		{"api key header", func(c *RoutingClassifier) { c.Config = datatypes.JSON(`{"send_headers":["x-api-key"]}`) }, `config.send_headers: "x-api-key"`},
		{"malformed header", func(c *RoutingClassifier) { c.Config = datatypes.JSON(`{"send_headers":["bad header"]}`) }, `config.send_headers: "bad header"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validClassifier()
			tc.mut(c)
			err := ValidateRoutingClassifier(c)
			require.Error(t, err)
			assert.True(t, strings.HasPrefix(err.Error(), tc.want), "error %q does not start with %q", err.Error(), tc.want)
		})
	}

	// The edges that pass: enforcing keeps no samples, trusts every label,
	// and reads the largest excerpt.
	c := validClassifier()
	c.Mode, c.SampleRate, c.MinConfidence = ClassifierModeEnforce, 0, 0
	c.ModelPatterns, c.Config = nil, datatypes.JSON(`{"excerpt_chars":2000,"send_headers":["X-Task-Type","x-client"]}`)
	c.Endpoint = "https://classifier.example.com/v1/classify"
	require.NoError(t, ValidateRoutingClassifier(c))
}

func TestRoutingClassifier_Decoders(t *testing.T) {
	t.Parallel()
	c := validClassifier()
	assert.Equal(t, []string{"sensitivity", "task_type"}, c.LabelKeys(), "sorted, for a stable vocabulary on the wire")
	assert.Equal(t, ClassifierConfig{ExcerptChars: ClassifierDefaultExcerptChars}, c.ConfigOf())

	c.Config = datatypes.JSON(`{"excerpt_chars":1200,"send_headers":["X-Task-Type"]}`)
	assert.Equal(t, ClassifierConfig{ExcerptChars: 1200, SendHeaders: []string{"X-Task-Type"}}, c.ConfigOf())
	c.Config = datatypes.JSON(`{"excerpt_chars":0}`)
	assert.Equal(t, ClassifierDefaultExcerptChars, c.ConfigOf().ExcerptChars, "0 reads as the default")

	// Junk reads as empty / default, never as a failure on the request path.
	empty := &RoutingClassifier{}
	empty.SetPatternList(nil)
	assert.Equal(t, datatypes.JSON("[]"), empty.ModelPatterns, "no patterns is an empty list, not JSON null")

	junk := &RoutingClassifier{Labels: datatypes.JSON("nope"), Config: datatypes.JSON("{"), ModelPatterns: datatypes.JSON("{")}
	assert.Empty(t, junk.LabelKeys())
	assert.Equal(t, ClassifierDefaultExcerptChars, junk.ConfigOf().ExcerptChars)
	assert.Empty(t, junk.PatternList())
	assert.Equal(t, "global", RoutingClassifier{}.Scope())
	assert.Equal(t, "org", RoutingClassifier{OrgID: 4}.Scope())
}
