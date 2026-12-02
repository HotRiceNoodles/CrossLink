package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Anthropic stream's error event carries the error object under "error",
// like every other error site and like the Anthropic SDKs read it. The generic
// upstream-failure path used to emit a flat {"type":"api_error"} instead.
type failingStreamProvider struct{ name string }

func (p *failingStreamProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, errors.New("boom")
}

func (p *failingStreamProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, errors.New("upstream exploded")
}

func (p *failingStreamProvider) Name() string { return p.name }

func TestMessagesStream_UpstreamFailureUsesTheErrorEnvelope(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, _ := retestSetup(t, "keyword_filter", "log", `{"blocklist":["ZZZ_NO_MATCH_ZZZ"]}`)

	h, _ := retestMessagesHandler(t, db, nil, nil, &failingStreamProvider{name: "fake"})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	h.HandleMessages(c)

	body := w.Body.String()
	i := strings.Index(body, "event: error\n")
	require.GreaterOrEqual(t, i, 0, "an upstream failure must surface as an error event; body=%q", body)
	data := body[i+len("event: error\n"):]
	data = strings.TrimPrefix(data, "data: ")
	data = strings.TrimSpace(strings.SplitN(data, "\n", 2)[0])

	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		// A flat top level must not carry the error fields beside "type".
		TopLevelMessage string `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(data), &ev), "data line: %q", data)
	assert.Equal(t, "error", ev.Type)
	assert.Equal(t, "api_error", ev.Error.Type)
	assert.NotEmpty(t, ev.Error.Message)
	assert.Empty(t, ev.TopLevelMessage, "the error is nested under \"error\", not flat")

	// The failed stream still publishes token usage, so the TPM reservation is
	// reconciled (the cleanup used to dereference the nil result and panic).
	_, published := c.Get("input_tokens")
	assert.True(t, published, "input_tokens must be published on a failed stream")
}
