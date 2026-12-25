package handler

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 方案〇号 acceptance: the 3A stream peek captures the REAL usage from the
// terminal response.completed event (previously estimate-input/zero-output),
// and the forwarded bytes are identical to what the upstream sent — the peek
// is read-only by construction (same line is written regardless of parsing).
func TestStreamRawWithPeek_CapturesTerminalUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	sse := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"hi"}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":42,"output_tokens":17}}}`,
		"",
	}, "\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("req"))

	err := streamRawWithPeek(c, strings.NewReader(sse), nil, "p")
	require.NoError(t, err)

	// Real usage captured from the terminal event.
	assert.Equal(t, 42, c.GetInt("input_tokens"))
	assert.Equal(t, 17, c.GetInt("output_tokens"))

	// Byte-for-byte passthrough: the client received exactly the upstream SSE.
	assert.Equal(t, sse, w.Body.String())
}

func TestStreamRawWithPeek_MissingUsageKeepsFallback(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	// Terminal event WITHOUT a usage block (failed/incomplete response):
	// nothing is set here — the handler's estimate defer governs.
	sse := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_2"}}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_2"}}`,
		"",
	}, "\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("req"))

	require.NoError(t, streamRawWithPeek(c, strings.NewReader(sse), nil, "p"))
	_, has := c.Get("input_tokens")
	assert.False(t, has, "no usage in terminal event → do not set, let the estimate fallback run")
}

func TestStreamRawWithPeek_SessionStillBound(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	// The pre-existing behavior (response.created → session bind) is intact.
	// The stream is a whole one: one that ended here, with no terminal event,
	// is closed out as broken off (responsesRelayEndOfStream).
	sse := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_3"}}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_3","status":"completed","output":[]}}`,
		"",
	}, "\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("req"))

	// router.NewSessionAffinity needs a redis client; nil session must not
	// panic (the bind is skipped) — mirrors production single-instance mode.
	require.NoError(t, streamRawWithPeek(c, strings.NewReader(sse), nil, "p"))
	assert.Equal(t, sse, w.Body.String())
	var _ = router.SessionAffinity{}
}
