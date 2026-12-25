package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A stream whose deltas are all short (three ASCII characters or fewer) and
// that carries no usage frame. Such a delta estimates to zero tokens on its
// own, so estimating delta by delta booked no output at all and — the
// first-token clock being tied to the first whole estimated token — no
// first-token latency either. Both are now taken over the whole stream.

const shortDeltasText = "w1 w2 w3 is ok "

func shortDeltaFrames() []domain.SSEChunk {
	frames := make([]domain.SSEChunk, 0, 6)
	for _, text := range []string{"w1 ", "w2 ", "w3 ", "is ", "ok "} {
		frames = append(frames, deltaChunk(domain.OpenAIChunkDelta{Content: text}, ""))
	}
	return frames
}

func TestOpenAIStream_ShortDeltasAreEstimatedOverTheWholeStream(t *testing.T) {
	t.Parallel()

	frames := append(shortDeltaFrames(), deltaChunk(domain.OpenAIChunkDelta{}, "stop"))
	_, row := runFramesStream(t, frames)

	assert.Equal(t, token.Estimate(shortDeltasText), row.OutputTokens, "one estimate over every delta, not one per delta")
	assert.Positive(t, row.OutputTokens, "fifteen ASCII characters are not zero tokens")
	require.NotNil(t, row.FirstTokenMs, "the first delta is the first token although it estimates to zero on its own")
}

// The same stream, cut by the upstream before it finished: what was generated
// is still estimated, and it still has a first token.
func TestOpenAIStream_ShortDeltasSurviveATruncatedStream(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	// The upstream holds its first frame for a while: a first token in the
	// same millisecond as the request would be stored as "not measured".
	routes := []*router.RouteResult{{Provider: &framesStreamProvider{frames: shortDeltaFrames(), cut: true, firstDelay: 15 * time.Millisecond},
		ProviderModel: "synthetic", ProviderRow: &model.Provider{}}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Request.Header.Set("Accept", "text/event-stream")
	h.handleStream(c, routes, &domain.OpenAIRequest{Stream: true, Model: "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "cut-test")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "stream_interrupted", "a stream without [DONE] is announced as cut")

	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond, "usage row must be written")
	require.Len(t, rows, 1)
	assert.Equal(t, token.Estimate(shortDeltasText), rows[0].OutputTokens)
	require.NotNil(t, rows[0].FirstTokenMs, "the generated deltas were delivered before the cut")
	assert.GreaterOrEqual(t, *rows[0].FirstTokenMs, 10)
}
