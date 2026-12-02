package service

import (
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/pkg/token"
	"github.com/stretchr/testify/assert"
)

// The five context buckets must see every text the upstream will actually
// read: Anthropic thinking blocks (keyed "thinking"), replayed OpenAI
// reasoning_content, and developer messages (OpenAI's system-level role).

func TestAnalyzeBuckets_AnthropicThinkingIsHistory(t *testing.T) {
	t.Parallel()

	const thought = "Let me think about this request carefully."
	withThought := anthropicReq(t, `{"model":"claude-3","max_tokens":100,"messages":[
		{"role":"user","content":"q1"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"`+thought+`","signature":"s"},{"type":"text","text":"a1"}]},
		{"role":"user","content":"q2"}]}`)
	without := anthropicReq(t, `{"model":"claude-3","max_tokens":100,"messages":[
		{"role":"user","content":"q1"},
		{"role":"assistant","content":[{"type":"text","text":"a1"}]},
		{"role":"user","content":"q2"}]}`)

	a, b := AnalyzeAnthropicBuckets(withThought), AnalyzeAnthropicBuckets(without)
	assert.Equal(t, token.EstimateZeroAlloc(thought), a.HistoryTokens-b.HistoryTokens,
		"the thinking block's text counts as history, exactly once")
	assert.Equal(t, b.QuestionTokens, a.QuestionTokens)
	assert.Equal(t, b.SystemTokens, a.SystemTokens)
}

func TestAnalyzeBuckets_OpenAIDeveloperRoleAndReasoning(t *testing.T) {
	t.Parallel()

	req := &domain.OpenAIRequest{Messages: []domain.OpenAIMessage{
		{Role: "developer", Content: "You are helpful."},
		{Role: "user", Content: "q1"},
		{Role: "assistant", Content: "a1", ReasoningContent: "replayed reasoning"},
		{Role: "user", Content: "q2"},
	}}
	b := AnalyzeOpenAIBuckets(req)
	assert.Equal(t, token.EstimateZeroAlloc("You are helpful."), b.SystemTokens, "developer messages are system instructions")
	assert.Equal(t, token.EstimateZeroAlloc("a1")+token.EstimateZeroAlloc("replayed reasoning"), b.HistoryTokens,
		"replayed reasoning_content is input history")
	assert.Equal(t, token.EstimateZeroAlloc("q2"), b.QuestionTokens)
}
