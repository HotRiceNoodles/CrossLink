package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// chatCapProvider answers chat and stream requests alike.
type chatCapProvider struct{ name string }

func (p *chatCapProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}

func (p *chatCapProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 2)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{Content: "ok"}}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

func (p *chatCapProvider) Name() string { return p.name }

// newChatGuardExceedHandler serves /v1/chat/completions behind a mapping with
// a cap of one request per minute, through a real router.
func newChatGuardExceedHandler(t *testing.T, hook func(orgID int64, providerName, model, dim string)) (*OpenAIHandler, *gorm.DB, func(stream bool) *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	// The handler files usage asynchronously: a nil service panics in the writer.
	svc, db := newUsageSvc(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })

	h := NewOpenAIHandler(newImageTestResolverFor(t, `{"rpm":1}`, &chatCapProvider{name: "fake"}), svc, nil, nil, nil, nil, nil, nil)
	h.SetGuardRDB(rdb)
	h.SetGuardExceed(hook)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", &model.APIKey{ID: 7})
		c.Set("org_id", int64(7))
	})
	r.POST("/v1/chat/completions", h.HandleChatCompletions)
	return h, db, func(stream bool) *httptest.ResponseRecorder {
		body := `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
		if stream {
			body = `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
}

// The chat endpoint keeps per-(provider, model) dispatch caps like every other
// gateway endpoint, and its exceedances reach the installed hook. It used to
// count alone: a model running over its cap on /v1/chat/completions raised no
// alert anywhere.
func TestChatGuardExceedHook_ReceivesTheDispatchIdentity(t *testing.T) {
	for _, stream := range []bool{false, true} {
		stream := stream
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var seen []responsesExceedRecord
			_, db, post := newChatGuardExceedHandler(t, func(orgID int64, providerName, model, dim string) {
				seen = append(seen, responsesExceedRecord{orgID: orgID, provider: providerName, model: model, dim: dim})
			})

			// The first dispatch of a minute bucket is within the cap. A minute
			// rollover between two posts only delays the exceed to the next pair.
			for i := 0; i < 6 && len(seen) == 0; i++ {
				w := post(stream)
				require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
				waitForUsageRows(t, db, i+1)
			}
			require.Len(t, seen, 1, "one over-cap dispatch, one call")
			assert.Equal(t, responsesExceedRecord{orgID: 7, provider: "fake", model: "img-1", dim: "rpm"}, seen[0])
		})
	}
}

// Without a hook the counters still run and an over-cap dispatch is served as
// usual: that is the Community wiring.
func TestChatGuardExceedHook_Optional(t *testing.T) {
	_, db, post := newChatGuardExceedHandler(t, nil)
	for i := 0; i < 3; i++ {
		w := post(false)
		require.Equal(t, http.StatusOK, w.Code, "post %d: body=%s", i, w.Body.String())
		waitForUsageRows(t, db, i+1)
	}
}
