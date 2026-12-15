package service

import (
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/pkg/token"
)

// Replayed reasoning is input the upstream reads, whichever of its two wire
// names it carries: reasoning_content, or reasoning on newer vLLM builds.

func reasoningHistory(reasoningContent, reasoning string) *domain.OpenAIRequest {
	return &domain.OpenAIRequest{Messages: []domain.OpenAIMessage{
		{Role: "user", Content: "q1"},
		{Role: "assistant", Content: "a1", ReasoningContent: reasoningContent, Reasoning: reasoning},
		{Role: "user", Content: "q2"},
	}}
}

func TestEstimateInputTokens_ReadsReasoningUnderEitherName(t *testing.T) {
	t.Parallel()

	const thought = "replayed reasoning the upstream will read again"
	none := estimateInputTokens(reasoningHistory("", ""))
	standard := estimateInputTokens(reasoningHistory(thought, ""))
	renamed := estimateInputTokens(reasoningHistory("", thought))

	if standard-none != token.Estimate(thought) || renamed-none != token.Estimate(thought) {
		t.Fatalf("replayed reasoning counts once under either name: none=%d standard=%d renamed=%d want delta=%d",
			none, standard, renamed, token.Estimate(thought))
	}
	if both := estimateInputTokens(reasoningHistory(thought, thought)); both != standard {
		t.Fatalf("both names present: the standard one stands, got %d want %d", both, standard)
	}
}

func TestAnalyzeBuckets_ReasoningUnderEitherNameIsHistory(t *testing.T) {
	t.Parallel()

	const thought = "replayed reasoning the upstream will read again"
	none := AnalyzeOpenAIBuckets(reasoningHistory("", ""))
	for name, req := range map[string]*domain.OpenAIRequest{
		"reasoning_content": reasoningHistory(thought, ""),
		"reasoning":         reasoningHistory("", thought),
	} {
		got := AnalyzeOpenAIBuckets(req)
		if got.HistoryTokens-none.HistoryTokens != token.EstimateZeroAlloc(thought) {
			t.Fatalf("%s: HistoryTokens delta = %d, want %d", name, got.HistoryTokens-none.HistoryTokens, token.EstimateZeroAlloc(thought))
		}
		if got.SystemTokens != none.SystemTokens || got.QuestionTokens != none.QuestionTokens {
			t.Fatalf("%s: only the history bucket may move: %+v vs %+v", name, got, none)
		}
	}
}
