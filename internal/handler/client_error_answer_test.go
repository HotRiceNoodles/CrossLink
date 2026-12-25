package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A request the gateway could not route used to be answered as a failure of
// the gateway: /v1/messages said 500 api_error — which SDKs retry — for an
// unknown model and for a request with no model in it at all;
// /v1/chat/completions answered 404 with a bare "upstream provider error",
// no type and no code.

func postGateway(t *testing.T, h *OpenAIHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/chat/completions", h.HandleChatCompletions)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", io.LimitReader(strings.NewReader(body), 1<<20)))
	return w
}

func postMessages(t *testing.T, h *AnthropicHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 42}) })
	r.POST("/v1/messages", h.HandleMessages)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	return w
}

func decodeError(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var env struct {
		Error map[string]any `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &env), "body=%s", body)
	return env.Error
}

func TestChat_UnknownModelIsNotFoundAndSaysSo(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	usageSvc, db := newUsageSvc(t)
	reg := provider.NewRegistry()
	reg.Register("fake", &fakeNonStreamProvider{name: "fake"})
	resolver := router.NewResolver(reg, &retestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := NewOpenAIHandler(resolver, usageSvc, nil, nil, nil, nil, nil, nil)

	w := postGateway(t, h, `{"model":"no-such-model","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())
	err := decodeError(t, w.Body.Bytes())
	assert.Equal(t, "The model `no-such-model` does not exist or you do not have access to it.", err["message"])
	assert.Equal(t, "invalid_request_error", err["type"], "an OpenAI-shaped answer carries a type")
	assert.Equal(t, "model_not_found", err["code"])

	row := waitForUsageRows(t, db, 1)[0]
	assert.Equal(t, http.StatusNotFound, row.StatusCode)
	assert.Equal(t, "no-such-model", row.ModelRequested)
	assert.Equal(t, "resolve_error", row.ErrorType)
	require.NotNil(t, row.ErrorStage)
	assert.Equal(t, "resolve", *row.ErrorStage)
}

func TestChat_AModelThatIsNotNamedIsABadRequest(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	usageSvc, db := newUsageSvc(t)
	reg := provider.NewRegistry()
	reg.Register("fake", &fakeNonStreamProvider{name: "fake"})
	resolver := router.NewResolver(reg, &retestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := NewOpenAIHandler(resolver, usageSvc, nil, nil, nil, nil, nil, nil)

	for name, body := range map[string]string{
		"an empty object": `{}`,
		"messages only":   `{"messages":[{"role":"user","content":"hi"}]}`,
	} {
		w := postGateway(t, h, body)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: body=%s", name, w.Body.String())
		err := decodeError(t, w.Body.Bytes())
		assert.Equal(t, "you must provide a model parameter", err["message"], name)
		assert.Equal(t, "invalid_request_error", err["type"], name)
	}
	rows := waitForUsageRows(t, db, 2)
	for _, row := range rows {
		assert.Equal(t, http.StatusBadRequest, row.StatusCode)
		assert.Equal(t, "invalid_request_error", row.ErrorType)
	}
}

func TestMessages_UnknownModelIsNotFoundNotAnApiError(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, _ := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	h, _ := retestMessagesHandler(t, db, nil, nil, &fakeNonStreamProvider{name: "fake"})

	w := postMessages(t, h, `{"model":"no-such-model","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusNotFound, w.Code, "an SDK retries a 500; there is nothing to retry here; body=%s", w.Body.String())

	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &env))
	assert.Equal(t, "error", env.Type)
	assert.Equal(t, "not_found_error", env.Error.Type)
	assert.Equal(t, "The model `no-such-model` does not exist or you do not have access to it.", env.Error.Message)
}

func TestMessages_AModelThatIsNotNamedIsABadRequest(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, _ := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
	h, _ := retestMessagesHandler(t, db, nil, nil, &fakeNonStreamProvider{name: "fake"})

	for name, body := range map[string]string{
		"an empty object": `{}`,
		"no model":        `{"max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`,
		"streaming":       `{"max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
	} {
		w := postMessages(t, h, body)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: body=%s", name, w.Body.String())
		var env struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &env))
		assert.Equal(t, "invalid_request_error", env.Error.Type, name)
		assert.Equal(t, "model: field required", env.Error.Message, name)
	}
}
