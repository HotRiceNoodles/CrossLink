package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tool call cut by max_tokens must still reach a Messages client. The
// arguments are half a JSON document; they used to be copied into the
// tool_use block as they were, the response would not marshal, and the
// client got a 500 "marshal failed" for an answer the upstream did give —
// with the upstream's tokens never booked.
func TestMessagesNonStream_ToolCallCutByMaxTokens_IsDelivered(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, _ := retestSetup(t, "keyword_filter", "log", `{"blocklist":["ZZZ_NO_MATCH_ZZZ"]}`)

	const cut = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_cut","type":"function",` +
		`"function":{"name":"get_weather","arguments":"{\"city\":\"Par"}}]},"finish_reason":"length"}],` +
		`"usage":{"prompt_tokens":30,"completion_tokens":12,"total_tokens":42}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(cut))
	}))
	t.Cleanup(server.Close)
	up := provider.NewOpenAICompatibleWithTransport("cut", server.URL, 10*time.Second, &http.Transport{})

	h, _ := retestMessagesHandler(t, db, nil, nil, up)
	w := retestMessagesPost(t, h, "")
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var resp domain.AnthropicResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "max_tokens", resp.StopReason, "the client is told the answer was cut")
	require.Len(t, resp.Content, 1)
	assert.Equal(t, "tool_use", resp.Content[0].Type)
	assert.Equal(t, "call_cut", resp.Content[0].ID)
	assert.Equal(t, "get_weather", resp.Content[0].Name)
	assert.JSONEq(t, `{}`, string(resp.Content[0].Input))
	assert.Equal(t, 30, resp.Usage.InputTokens)
	assert.Equal(t, 12, resp.Usage.OutputTokens)

	rows := waitForUsageRows(t, db, 1)
	assert.Equal(t, 30, rows[0].InputTokens, "the upstream's tokens are booked from its numbers")
	assert.Equal(t, 12, rows[0].OutputTokens)
}
