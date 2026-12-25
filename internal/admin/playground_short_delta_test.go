package admin

import (
	"context"
	"net/http"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/pkg/token"
	"github.com/stretchr/testify/assert"
)

// pgShortDeltaProvider streams short deltas and reports no usage at all. Each
// delta is three ASCII characters — zero tokens when estimated on its own.
type pgShortDeltaProvider struct{ pgStreamProvider }

func (p *pgShortDeltaProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 7)
	for _, text := range []string{"w1 ", "w2 ", "w3 ", "is ", "ok "} {
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{
			Delta: domain.OpenAIChunkDelta{Content: text},
		}}}}
	}
	stop := "stop"
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{FinishReason: &stop}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

// The playground settles on the same estimate as /v1/chat/completions: one
// over the whole stream, not one per delta that rounds every short one down.
func TestPlayground_StreamChat_ShortDeltasAreEstimatedOverTheWholeStream(t *testing.T) {
	t.Parallel()

	db, _, w := runPlaygroundChatWith(t, true, &pgShortDeltaProvider{pgStreamProvider{name: "fake"}})
	assert.Equal(t, http.StatusOK, w.Code)

	row := waitForPlaygroundRow(t, db)
	assert.Equal(t, token.Estimate("w1 w2 w3 is ok "), row.OutputTokens)
	assert.Positive(t, row.OutputTokens, "fifteen generated characters are not zero tokens")
}
