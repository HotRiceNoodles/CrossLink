package guardrail

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Window mode streams each chunk before the check that reads it, so it can
// block but cannot mask: a mask verdict arrives with the text already at
// the client, and the window wrapper treats it as a pass. A mask rule
// therefore takes the response out of window mode — the request middleware
// marks the request (CtxKeyStrictStream) and StreamModeFor answers "strict".

func TestStreamModeFor_AMarkedRequestIsCheckedAsAWhole(t *testing.T) {
	t.Parallel()
	plain := context.Background()
	marked := context.WithValue(plain, CtxKeyStrictStream, true)
	gated := context.WithValue(plain, CtxKeyIncremental, true) // the installed SSE gate
	both := context.WithValue(gated, CtxKeyStrictStream, true)
	for mode, want := range map[string]map[context.Context]string{
		"window":      {nil: "window", plain: "window", marked: "strict"},
		"strict":      {nil: "strict", plain: "strict", marked: "strict"},
		"incremental": {nil: "strict", gated: "incremental", marked: "strict", both: "strict"},
	} {
		s := NewGuardrailService(nil, nil)
		s.streamMode.Store(mode)
		for ctx, expected := range want {
			assert.Equal(t, expected, s.StreamModeFor(ctx), "configured %q", mode)
		}
		// The configuration itself is untouched: other requests keep their mode.
		assert.Equal(t, mode, s.StreamMode())
	}
}

func TestResponseMaskRule_FollowsTheResponseChecksSelection(t *testing.T) {
	t.Parallel()
	org := int64(1)
	otherOrg := int64(2)
	otherModel := "other"
	mask := func(mutate func(*GuardrailRule)) GuardrailRule {
		r := GuardrailRule{ID: 1, Name: "m", Type: "keyword_filter", Direction: "response", Severity: "high", Action: "mask"}
		if mutate != nil {
			mutate(&r)
		}
		return r
	}
	for name, tc := range map[string]struct {
		rules []GuardrailRule
		req   CheckRequest
		want  bool
	}{
		"a mask rule for responses":            {[]GuardrailRule{mask(nil)}, CheckRequest{}, true},
		"a mask rule for both directions":      {[]GuardrailRule{mask(func(r *GuardrailRule) { r.Direction = "both" })}, CheckRequest{}, true},
		"a mask rule for requests only":        {[]GuardrailRule{mask(func(r *GuardrailRule) { r.Direction = "request" })}, CheckRequest{}, false},
		"a blocking rule for responses":        {[]GuardrailRule{mask(func(r *GuardrailRule) { r.Action = "block" })}, CheckRequest{}, false},
		"a logging rule for responses":         {[]GuardrailRule{mask(func(r *GuardrailRule) { r.Action = "log" })}, CheckRequest{}, false},
		"a mask rule for another model":        {[]GuardrailRule{mask(func(r *GuardrailRule) { r.ModelFilter = &otherModel })}, CheckRequest{Model: "this"}, false},
		"a mask rule for this model":           {[]GuardrailRule{mask(func(r *GuardrailRule) { r.ModelFilter = &otherModel })}, CheckRequest{Model: "other"}, true},
		"a mask rule for another organization": {[]GuardrailRule{mask(func(r *GuardrailRule) { r.OrgID = &otherOrg })}, CheckRequest{OrgID: org}, false},
		"a mask rule for this organization":    {[]GuardrailRule{mask(func(r *GuardrailRule) { r.OrgID = &org })}, CheckRequest{OrgID: org}, true},
		"a mask rule for other keys":           {[]GuardrailRule{mask(func(r *GuardrailRule) { r.ScopeMode = "api_keys"; r.APIKeyIDs = []int64{5} })}, CheckRequest{APIKeyID: 7}, false},
		"a mask rule for this key":             {[]GuardrailRule{mask(func(r *GuardrailRule) { r.ScopeMode = "api_keys"; r.APIKeyIDs = []int64{7} })}, CheckRequest{APIKeyID: 7}, true},
		"a blocking rule next to a mask rule":  {[]GuardrailRule{mask(func(r *GuardrailRule) { r.Action = "block" }), mask(nil)}, CheckRequest{}, true},
		"no rule at all":                       {nil, CheckRequest{}, false},
	} {
		tc := tc
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := maskRuleService(t, "")
			s.rules = tc.rules
			assert.Equal(t, tc.want, s.ResponseMaskRule(context.Background(), &tc.req))
		})
	}
}

// maskRuleService is a service over an in-memory database that knows one
// model, "m", with the given provider_models.extra_config (none when empty)
// and no rules; a test sets s.rules itself.
func maskRuleService(t *testing.T, modelConfig string) *GuardrailService {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	// The configuration column is a blob in the fixture so the driver hands
	// it back as bytes, the way the JSON column does in production.
	require.NoError(t, db.Exec("CREATE TABLE provider_models (model_name TEXT, extra_config BLOB)").Error)
	if modelConfig != "" {
		require.NoError(t, db.Exec("INSERT INTO provider_models VALUES ('m', ?)", []byte(modelConfig)).Error)
	}
	s := NewGuardrailService(db, nil)
	s.loadedAt = time.Now()
	return s
}

// The model's own configuration narrows the response check, and it narrows
// this answer with it: a model with its guardrails off runs no mask rule,
// and one that names its response checks runs only those.
func TestResponseMaskRule_HonoursTheModelsConfiguration(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		config string
		want   bool
	}{
		"guardrails off for the model":      {`{"guardrails":{"enabled":false}}`, false},
		"on, no response checks named":      {`{"guardrails":{"enabled":true}}`, true},
		"response checks exclude the rule":  {`{"guardrails":{"enabled":true,"response_checks":["pii_detection"]}}`, false},
		"response checks include the rule":  {`{"guardrails":{"enabled":true,"response_checks":["pii_detection","keyword_filter"]}}`, true},
		"no guardrail configuration at all": {`{}`, true},
	} {
		tc := tc
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := maskRuleService(t, tc.config)
			s.rules = []GuardrailRule{{ID: 1, Name: "m", Type: "keyword_filter", Direction: "response", Action: "mask"}}
			assert.Equal(t, tc.want, s.ResponseMaskRule(context.Background(), &CheckRequest{Model: "m"}))
		})
	}
}

// End to end at the wrapper: the window-mode service with a mask rule, a
// request the middleware marked, and a chunk carrying a secret.
func TestStreamGuardrail_WindowModeMaskRule_MarkedRequestIsMasked(t *testing.T) {
	t.Parallel()
	s := NewGuardrailService(nil, nil)
	s.streamMode.Store("window")
	s.loadedAt = time.Now()
	s.rules = []GuardrailRule{{ID: 9999, Name: "acceptance", Type: "codex_acceptance", Direction: "response", Severity: "high", Action: "mask"}}
	s.engines[9999] = codexAcceptanceEngine{mask: true}

	require.True(t, s.ResponseMaskRule(context.Background(), &CheckRequest{Direction: DirectionResponse}),
		"the middleware marks the request on this answer")
	ctx := context.WithValue(context.Background(), CtxKeyStrictStream, true)
	ch := make(chan domain.SSEChunk, 2)
	ch <- codexAcceptanceChunk(0, "SECRET")
	ch <- domain.SSEChunk{Done: true}
	close(ch)

	w := NewStreamGuardrailWrapper(ch, s, "", 1, 1, 1, ctx)
	require.True(t, w.Strict(), "a marked request is not streamed in window mode")
	r := w.Next(ctx)
	require.NotNil(t, r.Chunk, "%#v", r)
	require.NotNil(t, r.Chunk.Chunk, "%#v", r)
	got := r.Chunk.Chunk.Choices[0].Delta.Content
	assert.NotContains(t, got, "SECRET", "the mask rule reached the client")
	assert.Contains(t, got, "[MASKED]")
}
