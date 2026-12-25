package translator

import (
	"testing"

	"github.com/crosslink/pkg/token"
)

// The output estimate is taken over everything the stream carried. Delta by
// delta, a delta of three ASCII characters or fewer is zero tokens: this
// stream used to estimate to nothing although the upstream generated 12
// characters.
func TestStreamTranslator_ShortDeltasAreEstimatedOverTheWholeStream(t *testing.T) {
	t.Parallel()

	st := NewStreamTranslator("msg_short", "claude-sonnet-4", 9)
	for _, text := range []string{"w1 ", "w2 ", "w3 ", "go "} {
		st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"content":"` + text + `"},"finish_reason":null}]}`))
	}

	if got, want := st.OutputTokens(), token.Estimate("w1 w2 w3 go "); got != want {
		t.Fatalf("OutputTokens() = %d, want %d (one estimate over the whole stream)", got, want)
	}
	if st.OutputTokens() == 0 {
		t.Fatal("OutputTokens() = 0 for twelve generated characters")
	}
}
