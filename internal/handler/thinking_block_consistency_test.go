package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/gin-gonic/gin"
)

// A thinking block keys its text as "thinking", never "text". The non-stream
// /v1/messages path used to read it as text, so the response guardrail never
// saw any reasoning, a mask wrote a stray text field beside the untouched
// reasoning, and the content log dropped it.

func thinkingResponse(reasoning string) *fakeNonStreamProvider {
	return &fakeNonStreamProvider{name: "retest", resp: &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{
			Role: "assistant", Content: "Here is my answer.", ReasoningContent: reasoning,
		}}},
	}}
}

func TestMessagesNonStream_ThinkingIsGuardrailChecked(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)

	h, _ := retestMessagesHandler(t, db, gs, nil, thinkingResponse("first the SECRET step"))
	w := retestMessagesPost(t, h, "")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "guardrail_blocked") {
		t.Fatalf("thinking text bypassed the response guardrail: %d %s", w.Code, w.Body.String())
	}
}

func TestMessagesNonStream_MaskRewritesTheThinkingField(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "credential_detection", "mask", `{}`)
	cred := "sk_live_" + strings.Repeat("a", 30)

	h, _ := retestMessagesHandler(t, db, gs, nil, thinkingResponse("call with "+cred+" now"))
	w := retestMessagesPost(t, h, "")
	if w.Code != http.StatusOK {
		t.Fatalf("messages mask path failed: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "sk_live_") {
		t.Fatalf("credential survived in the thinking block: %s", w.Body.String())
	}
	var resp domain.AnthropicResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("masked response is not valid JSON: %v", err)
	}
	var thinking *domain.ContentBlock
	for i := range resp.Content {
		if resp.Content[i].Type == "thinking" {
			thinking = &resp.Content[i]
		}
	}
	if thinking == nil {
		t.Fatalf("no thinking block in the response: %s", w.Body.String())
	}
	if thinking.Text != "" {
		t.Fatalf("thinking block gained a stray text field: %+v", thinking)
	}
	if thinking.Thinking == "" {
		t.Fatal("thinking text was dropped instead of masked")
	}
}

func TestExtractGuardrailTextFromBody_IncludesThinking(t *testing.T) {
	t.Parallel()

	body := `{"content":[{"type":"thinking","thinking":"the plan","signature":"sig"},{"type":"text","text":"the answer"},` +
		`{"type":"tool_use","id":"t1","name":"f","input":{"a":1}}]}`
	got := extractGuardrailTextFromBody([]byte(body), "/v1/messages")
	for _, want := range []string{"the plan", "the answer", `{"a":1}`} {
		if !strings.Contains(got, want) {
			t.Errorf("checkable text %q missing from %q", want, got)
		}
	}
}
