package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On the SSE wire the space after a field's colon is optional. The Responses
// relay used to require it: "data:{…}" lines slipped past the guardrail
// un-inspected in window mode (and were swallowed in strict mode), and the
// usage peek never saw them.

func TestResponsesSSEPayload_SpaceIsOptional(t *testing.T) {
	t.Parallel()

	for _, line := range []string{"data: {\"a\":1}\n", "data:{\"a\":1}\r\n", "data:  {\"a\":1}\n"} {
		payload, ok := responsesSSEPayload(line)
		require.True(t, ok, line)
		assert.JSONEq(t, `{"a":1}`, string(payload), line)
	}
	for _, line := range []string{"event: response.created\n", "data: [DONE]\n", "data:[DONE]\n", "data:\n", ": keep-alive\n"} {
		_, ok := responsesSSEPayload(line)
		assert.False(t, ok, line)
	}
}

func TestResponsesRelay_FieldLinesWithoutSpaceAreRelayedAndPeeked(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	sse := "event:response.created\ndata:{\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n" +
		"event:response.completed\ndata:{\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"usage\":{\"input_tokens\":42,\"output_tokens\":17}}}\n\n"
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("req"))

	require.NoError(t, streamRawWithPeek(c, strings.NewReader(sse), nil, "p"))
	assert.Equal(t, sse, w.Body.String(), "byte-for-byte passthrough")
	assert.Equal(t, 42, c.GetInt("input_tokens"), "the terminal usage is read off a no-space data line")
	assert.Equal(t, 17, c.GetInt("output_tokens"))
}

func TestResponsesGuardedRelay_FieldLinesWithoutSpaceAreInspected(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	svc := codexResponsesService(t, false)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	sse := "event:response.completed\ndata:{\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"SECRET\"}]}]}}\n\n"
	require.NoError(t, streamRawGuarded(c, strings.NewReader(sse), nil, "synthetic", newResponsesStreamGate(svc, "", 1, 1, 1)))
	assert.NotContains(t, w.Body.String(), "SECRET", "a no-space data line must not bypass the strict gate")
	assert.Contains(t, w.Body.String(), "guardrail_blocked")
}
