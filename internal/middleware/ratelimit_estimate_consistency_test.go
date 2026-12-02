package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// The TPM reservation must see the input the upstream will read, on both wire
// protocols. Content used to be decoded as a plain string only, so every
// array-content request (OpenAI multimodal parts, any Anthropic-protocol
// body) failed to decode and fell back to the bare default reservation.

func estimateFor(t *testing.T, path string, body string) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	c.Set(BodyKey, []byte(body))
	return estimateTokens(c)
}

func TestEstimateTokens_ArrayContentAndSystemAreCounted(t *testing.T) {
	t.Parallel()

	long := "This sentence carries roughly a dozen tokens of prompt text for the reservation estimate."
	plain := estimateFor(t, "/v1/chat/completions", `{"max_tokens":100,"messages":[{"role":"user","content":"`+long+`"}]}`)
	arrayOpenAI := estimateFor(t, "/v1/chat/completions", `{"max_tokens":100,"messages":[{"role":"user","content":[{"type":"text","text":"`+long+`"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`)
	assert.Equal(t, plain, arrayOpenAI, "an OpenAI text part estimates the same as the same text as a string; media parts add nothing")

	// Anthropic protocol: top-level system + text block + thinking + tool_use + tool_result.
	anthropic := estimateFor(t, "/v1/messages", `{"max_tokens":100,"system":"`+long+`","messages":[
		{"role":"user","content":[{"type":"text","text":"`+long+`"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"`+long+`"},{"type":"tool_use","id":"t1","name":"f","input":{"q":"`+long+`"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"`+long+`"}]}]}]}`)
	want := token.Estimate(long) + token.Estimate(long) + token.Estimate(long) + token.Estimate(`{"q":"`+long+`"}`) + token.Estimate(long) + outputTokenReservation(100)
	assert.Equal(t, want, anthropic, "system, text, thinking, tool_use input and nested tool_result content each count exactly once")
}

func TestEstimateTokens_MaxCompletionTokensReservesOutput(t *testing.T) {
	t.Parallel()

	const q = `"messages":[{"role":"user","content":"What is the weather in Osaka right now?"}]`
	// Half of a 4000 cap (2000) is well above the 512 reserved when no cap is set.
	legacy := estimateFor(t, "/v1/chat/completions", `{"max_tokens":4000,`+q+`}`)
	current := estimateFor(t, "/v1/chat/completions", `{"max_completion_tokens":4000,`+q+`}`)
	assert.Equal(t, legacy, current, "max_completion_tokens is the current name of max_tokens")
	assert.Greater(t, current, 512, "the output reservation follows the requested cap")
}

func TestEstimateResponsesTokens_ItemsWithoutTypeAndFunctionCalls(t *testing.T) {
	t.Parallel()

	body := `{"max_output_tokens":100,"instructions":"be brief","input":[
		{"role":"user","content":"` + "first question" + `"},
		{"type":"function_call","name":"f","arguments":"{\"q\":\"x\"}"},
		{"type":"function_call_output","output":"tool said"}]}`
	got := estimateResponsesTokens([]byte(body))
	want := token.Estimate("be brief") + token.Estimate("first question") + token.Estimate(`{"q":"x"}`) + token.Estimate("tool said") + outputTokenReservation(100)
	assert.Equal(t, want, got, "a bare {role,content} item is a message; function_call arguments are input")
}
