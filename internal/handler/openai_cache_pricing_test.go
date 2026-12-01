package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Prompt-cache pricing on /v1/chat/completions (both paths): the mapping's
// extra_config multipliers are the only thing that moves the billed cost off
// list price, and the adjustment lands on usage_logs.cache_discount as a
// signed value. Upstream usage is fixed: 100 input tokens (40 of them cache
// reads, 10 cache writes — both are subsets of the input) and 50 output tokens.
const (
	cachePricingInTok  = 100
	cachePricingOutTok = 50
	cachePricingRead   = 40
	cachePricingWrite  = 10
	// input ¥2 / 1K, output ¥8 / 1K → list price 0.2 + 0.4
	cachePricingInPrice  = 2.0
	cachePricingOutPrice = 8.0
	cachePricingListCost = 0.6
)

func cachePricingUsage() domain.OpenAIUsage {
	return domain.OpenAIUsage{
		PromptTokens: cachePricingInTok, CompletionTokens: cachePricingOutTok, TotalTokens: cachePricingInTok + cachePricingOutTok,
		PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: cachePricingRead},
		CacheCreationTokens: cachePricingWrite,
	}
}

type cachePricingNonStreamProvider struct {
	fakeNonStreamProvider
}

func (p *cachePricingNonStreamProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	p.calls++
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
		Usage:   cachePricingUsage(),
	}, nil
}

type cachePricingStreamProvider struct{}

func (p *cachePricingStreamProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, nil
}
func (p *cachePricingStreamProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	go func() {
		defer close(ch)
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "hi"}}}}}
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{
			PromptTokens: cachePricingInTok, CompletionTokens: cachePricingOutTok,
			PromptTokensDetails: &domain.PromptTokensDetails{CachedTokens: cachePricingRead},
			CacheCreationTokens: cachePricingWrite,
		}}}
		ch <- domain.SSEChunk{Done: true}
	}()
	return ch, nil
}
func (p *cachePricingStreamProvider) Name() string { return "cache-pricing-stream" }

func cachePricingDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	// The usage row is written by a background goroutine; a single connection
	// keeps the private :memory: db shared with the test's reads.
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	return db
}

func cachePricingRoutes(p provider.Provider, extra string) []*router.RouteResult {
	return []*router.RouteResult{{
		Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{},
		InputPrice: cachePricingInPrice, OutputPrice: cachePricingOutPrice,
		ExtraConfig: json.RawMessage(extra),
	}}
}

type cachePricingCase struct {
	name  string
	extra string
	cost  float64
	// discnt is list price − billed cost: positive = saved, negative = paid extra
	discnt float64
}

var cachePricingCases = []cachePricingCase{
	// Default: list price, nothing saved — the pre-existing OpenAI-route billing.
	{"default is list price", "", cachePricingListCost, 0},
	// Unrelated keys must not move the price.
	{"unrelated keys ignored", `{"num_retries":2}`, cachePricingListCost, 0},
	// read 0.5×: −2*40*0.5/1000 = −0.04
	{"read multiplier", `{"cache_read_multiplier":0.5}`, cachePricingListCost - 0.04, 0.04},
	// write 2×: +2*10*1/1000 = +0.02
	{"write multiplier", `{"cache_write_multiplier":2}`, cachePricingListCost + 0.02, -0.02},
	// both: −0.04 + 0.02 = −0.02
	{"both multipliers", `{"cache_read_multiplier":0.5,"cache_write_multiplier":2}`, cachePricingListCost - 0.02, 0.02},
}

func TestOpenAINonStream_CachePricing(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	for _, tc := range cachePricingCases {
		t.Run(tc.name, func(t *testing.T) {
			db := cachePricingDB(t)
			p := &cachePricingNonStreamProvider{}
			h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			h.handleNonStream(c, cachePricingRoutes(p, tc.extra), &domain.OpenAIRequest{Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			// Budget settlement reads the precomputed cost: it must be the
			// cache-adjusted number, not list price.
			got, ok := c.Get("cost")
			require.True(t, ok, "precomputed cost must be on the context")
			assert.InDelta(t, tc.cost, got.(float64), 1e-9)

			var rows []model.UsageLog
			require.Eventually(t, func() bool {
				db.Order("id").Find(&rows)
				return len(rows) >= 1
			}, 2*time.Second, 10*time.Millisecond, "usage row must be written")
			require.Len(t, rows, 1)
			assert.InDelta(t, tc.cost, rows[0].Cost, 1e-9, "billed cost")
			require.NotNil(t, rows[0].CacheDiscount, "token-priced rows always record the discount (0 included)")
			assert.InDelta(t, tc.discnt, *rows[0].CacheDiscount, 1e-9, "signed discount")
			assert.Equal(t, cachePricingRead, rows[0].CacheReadTokens)
			assert.Equal(t, cachePricingWrite, rows[0].CacheCreationTokens)
		})
	}
}

func TestOpenAIStream_CachePricing(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	for _, tc := range cachePricingCases {
		t.Run(tc.name, func(t *testing.T) {
			db := cachePricingDB(t)
			p := &cachePricingStreamProvider{}
			h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			c.Request.Header.Set("Accept", "text/event-stream")
			h.handleStream(c, cachePricingRoutes(p, tc.extra), &domain.OpenAIRequest{Stream: true, Model: "synthetic", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			got, ok := c.Get("cost")
			require.True(t, ok, "precomputed cost must be on the context")
			assert.InDelta(t, tc.cost, got.(float64), 1e-9)

			var rows []model.UsageLog
			require.Eventually(t, func() bool {
				db.Order("id").Find(&rows)
				return len(rows) >= 1
			}, 2*time.Second, 10*time.Millisecond, "usage row must be written")
			require.Len(t, rows, 1)
			assert.InDelta(t, tc.cost, rows[0].Cost, 1e-9, "billed cost")
			require.NotNil(t, rows[0].CacheDiscount)
			assert.InDelta(t, tc.discnt, *rows[0].CacheDiscount, 1e-9, "signed discount")
		})
	}
}
