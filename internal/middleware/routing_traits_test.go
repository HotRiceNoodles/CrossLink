package middleware

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingEngine answers Active with a fixed verdict and records the org id
// it was last asked about.
type recordingEngine struct {
	active  map[int64]bool
	asked   atomic.Int64
	lastOrg atomic.Int64
}

func (e *recordingEngine) Active(orgID int64) bool {
	e.asked.Add(1)
	e.lastOrg.Store(orgID)
	return e.active[orgID]
}

func traitsRequest(t *testing.T, method, path, contentType string, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		c.Request.Header.Set("Content-Type", contentType)
	}
	c.Request.Header.Set("X-Dept", "finance")
	c.Set("org_id", int64(7))
	c.Set("user_id", int64(9))
	c.Request = c.Request.WithContext(router.ContextWithCallerScope(c.Request.Context(), model.CallerScope{OrgID: 7, TeamID: 3, ProjectID: 5}))
	return c, rec
}

func TestRoutingTraits_NilOrInactiveEngineLeavesContextUntouched(t *testing.T) {
	t.Parallel()

	// No engine: no state holder, the body untouched.
	c, _ := traitsRequest(t, http.MethodPost, "/v1/chat/completions", "application/json", []byte(`{"model":"glm-5","messages":[{"content":"hi"}]}`))
	RoutingTraits(nil)(c)
	_, ok := router.RequestTraitsFrom(c.Request.Context())
	require.False(t, ok, "a nil engine must not put traits on the context")

	// An engine with no rule for the org: still untouched, no body read.
	idle := &recordingEngine{active: map[int64]bool{7: false}}
	c2, _ := traitsRequest(t, http.MethodPost, "/v1/chat/completions", "application/json", []byte(`{"model":"glm-5"}`))
	RoutingTraits(idle)(c2)
	_, ok = router.RequestTraitsFrom(c2.Request.Context())
	require.False(t, ok)
	assert.EqualValues(t, 1, idle.asked.Load(), "the org the middleware asked about")
	rest, err := io.ReadAll(c2.Request.Body)
	require.NoError(t, err)
	assert.Equal(t, `{"model":"glm-5"}`, string(rest), "the inactive path leaves the body for the chain")

	// Non-/v1 paths never evaluate — the playground's admin surface included.
	admin := &recordingEngine{active: map[int64]bool{7: true}}
	c3, _ := traitsRequest(t, http.MethodPost, "/admin/api/playground/chat", "application/json", []byte(`{"model":"glm-5"}`))
	RoutingTraits(admin)(c3)
	_, ok = router.RequestTraitsFrom(c3.Request.Context())
	require.False(t, ok, "the playground bypasses rules by design")
	assert.Zero(t, admin.asked.Load())

	// GETs are not generation calls; nothing to evaluate.
	getEngine := &recordingEngine{active: map[int64]bool{7: true}}
	c4, _ := traitsRequest(t, http.MethodGet, "/v1/models", "", nil)
	RoutingTraits(getEngine)(c4)
	_, ok = router.RequestTraitsFrom(c4.Request.Context())
	require.False(t, ok)
	assert.Zero(t, getEngine.asked.Load())
}

func TestRoutingTraits_ActiveBuildsTraits(t *testing.T) {
	t.Parallel()
	engine := &recordingEngine{active: map[int64]bool{7: true}}

	openai := `{"model":"glm-5","messages":[{"role":"user","content":"季度报表汇总"},{"role":"assistant","content":"好的"}],"tools":[{"type":"function"},{"type":"function"}]}`
	c, _ := traitsRequest(t, http.MethodPost, "/v1/chat/completions", "application/json", []byte(openai))
	RoutingTraits(engine)(c)
	traits, ok := router.RequestTraitsFrom(c.Request.Context())
	require.True(t, ok)
	assert.Equal(t, "glm-5", traits.Model)
	assert.True(t, strings.Contains(traits.Prompt, "季度报表汇总") && strings.Contains(traits.Prompt, "好的"), "every message's text, newline-joined")
	assert.EqualValues(t, 2, traits.ToolCount)
	assert.Equal(t, "finance", traits.Headers.Get("X-Dept"))
	assert.EqualValues(t, 9, traits.UserID)
	assert.Equal(t, model.CallerScope{OrgID: 7, TeamID: 3, ProjectID: 5}, traits.Scope)

	// The engine was asked with the org from OrgResolve; 0 would mean the
	// global rule set.
	assert.EqualValues(t, 1, engine.asked.Load())
	assert.EqualValues(t, 7, engine.lastOrg.Load())
}

// A key call carries no signed-in user: the person a user condition matches
// is the key's holder — the same person the usage rows are charged to.
func TestRoutingTraits_KeyCallMatchesTheKeyHolder(t *testing.T) {
	t.Parallel()
	engine := &recordingEngine{active: map[int64]bool{7: true}}
	holder := int64(42)
	key := &model.APIKey{CreatedByID: &holder}

	c, _ := traitsRequest(t, http.MethodPost, "/v1/chat/completions", "application/json", []byte(`{"model":"glm-5","messages":[{"content":"hi"}]}`))
	c.Set("api_key", key)
	RoutingTraits(engine)(c)
	traits, ok := router.RequestTraitsFrom(c.Request.Context())
	require.True(t, ok)
	assert.EqualValues(t, 9, traits.UserID, "a signed-in caller wins over the key's holder")

	c2, _ := traitsRequest(t, http.MethodPost, "/v1/chat/completions", "application/json", []byte(`{"model":"glm-5","messages":[{"content":"hi"}]}`))
	c2.Set("api_key", key)
	c2.Set("user_id", int64(0))
	RoutingTraits(engine)(c2)
	traits, ok = router.RequestTraitsFrom(c2.Request.Context())
	require.True(t, ok)
	assert.EqualValues(t, holder, traits.UserID, "no signed-in caller: the key's holder")
}

func TestRoutingTraits_AnthropicBlocksAndTools(t *testing.T) {
	t.Parallel()
	engine := &recordingEngine{active: map[int64]bool{7: true}}

	blocks := `{"model":"glm-5","messages":[{"role":"user","content":[{"type":"text","text":"audit the"},{"type":"text","text":"ledger"}]}],"tools":[{"name":"grep"}]}`
	c, _ := traitsRequest(t, http.MethodPost, "/v1/messages", "application/json", []byte(blocks))
	RoutingTraits(engine)(c)
	traits, ok := router.RequestTraitsFrom(c.Request.Context())
	require.True(t, ok)
	assert.Equal(t, "glm-5", traits.Model)
	assert.Equal(t, "audit the\nledger", traits.Prompt, "block arrays contribute their text fields")
	assert.EqualValues(t, 1, traits.ToolCount)

	// The protocol-aware extractor (guardrail.ExtractContent) wins over the
	// tolerant fallback on the paths it knows.
	stringContent := `{"model":"glm-5","messages":[{"role":"user","content":"plain string content"}]}`
	c2, _ := traitsRequest(t, http.MethodPost, "/v1/messages", "application/json", []byte(stringContent))
	RoutingTraits(engine)(c2)
	traits2, ok := router.RequestTraitsFrom(c2.Request.Context())
	require.True(t, ok)
	assert.Equal(t, "plain string content", traits2.Prompt)

	// Responses-style top-level input.
	c3, _ := traitsRequest(t, http.MethodPost, "/v1/responses", "application/json", []byte(`{"model":"glm-5","input":"summarise the incident"}`))
	RoutingTraits(engine)(c3)
	traits3, ok := router.RequestTraitsFrom(c3.Request.Context())
	require.True(t, ok)
	assert.Contains(t, traits3.Prompt, "summarise the incident")
}

func TestRoutingTraits_MultipartAndBrokenBodies(t *testing.T) {
	t.Parallel()
	engine := &recordingEngine{active: map[int64]bool{7: true}}

	// A multipart upload: headers/scope traits apply, prompt traits cannot.
	c, _ := traitsRequest(t, http.MethodPost, "/v1/audio/transcriptions", "multipart/form-data; boundary=xx", []byte("--xx\r\nbinary-ish\r\n--xx--"))
	RoutingTraits(engine)(c)
	traits, ok := router.RequestTraitsFrom(c.Request.Context())
	require.True(t, ok)
	assert.Equal(t, "finance", traits.Headers.Get("X-Dept"))
	assert.Empty(t, traits.Prompt)
	assert.Empty(t, traits.Model)
	assert.Zero(t, traits.ToolCount)
	// The body itself is untouched for the handler.
	assert.NotNil(t, c.Request.Body)

	// A non-JSON body is not an error: what could be read is what the traits carry.
	c2, _ := traitsRequest(t, http.MethodPost, "/v1/chat/completions", "application/json", []byte("this is not json"))
	RoutingTraits(engine)(c2)
	traits2, ok := router.RequestTraitsFrom(c2.Request.Context())
	require.True(t, ok)
	assert.Empty(t, traits2.Model)
	assert.Empty(t, traits2.Prompt, "nothing extractable from a non-JSON body")
	assert.Zero(t, traits2.ToolCount)

	// tools present but not an array: not a tool_count signal.
	c3, _ := traitsRequest(t, http.MethodPost, "/v1/chat/completions", "application/json", []byte(`{"model":"m","tools":"auto"}`))
	RoutingTraits(engine)(c3)
	traits3, ok := router.RequestTraitsFrom(c3.Request.Context())
	require.True(t, ok)
	assert.Zero(t, traits3.ToolCount)
}

func TestRoutingTraits_OrgZeroUsesGlobalSet(t *testing.T) {
	t.Parallel()
	engine := &recordingEngine{active: map[int64]bool{0: true}}

	// A request with no org in the context (super admin / no-org key) asks
	// about org 0 — the platform-level rules.
	c, _ := traitsRequest(t, http.MethodPost, "/v1/chat/completions", "application/json", []byte(`{"model":"glm-5","messages":[{"content":"x"}]}`))
	c.Set("org_id", int64(0))
	RoutingTraits(engine)(c)
	_, ok := router.RequestTraitsFrom(c.Request.Context())
	require.True(t, ok)
	assert.EqualValues(t, 1, engine.asked.Load())
	assert.EqualValues(t, 0, engine.lastOrg.Load(), "an org-less request evaluates the global rule set")
}
