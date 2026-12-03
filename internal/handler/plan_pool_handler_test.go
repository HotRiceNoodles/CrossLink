package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"fmt"
	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"

	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Plan pools through the real handlers (docs/design/
// coding-token-plan-pool.md §6, §8.4.2, §8.5): a request whose chain starts in
// a pool is served by the pool's accounts with their own keys, reserves its
// pay-as-you-go budget only when it actually overflows, and the usage row says
// which account served it and whether it overflowed.

// keyedProvider records the upstream key of every call and answers with fn
// (or stream for StreamChat; nil stream = a one-chunk stream carrying usage).
// It is also a VideoProvider: a video submission records its key the same way
// and answers with a pending task.
type keyedProvider struct {
	name   string
	mu     sync.Mutex
	keys   []string
	fn     func(key string) (*domain.OpenAIResponse, error)
	stream func(key string) (<-chan domain.SSEChunk, error)
}

func (p *keyedProvider) Chat(_ context.Context, _ *domain.OpenAIRequest, key string) (*domain.OpenAIResponse, error) {
	p.mu.Lock()
	p.keys = append(p.keys, key)
	p.mu.Unlock()
	return p.fn(key)
}

func (p *keyedProvider) StreamChat(_ context.Context, _ *domain.OpenAIRequest, key string) (<-chan domain.SSEChunk, error) {
	p.mu.Lock()
	p.keys = append(p.keys, key)
	p.mu.Unlock()
	if p.stream != nil {
		return p.stream(key)
	}
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Role: "assistant", Content: "ok"}}}}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

func (p *keyedProvider) Name() string { return p.name }

func (p *keyedProvider) SubmitVideoTask(_ context.Context, req *domain.VideoRequest, key string) (*domain.VideoTask, error) {
	p.mu.Lock()
	p.keys = append(p.keys, key)
	p.mu.Unlock()
	return &domain.VideoTask{TaskID: "up-1", Status: "pending", Model: req.Model}, nil
}

func (p *keyedProvider) GetVideoTaskStatus(context.Context, string, string) (*domain.VideoTask, error) {
	return nil, errors.New("not implemented")
}

func (p *keyedProvider) called() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.keys...)
}

// recordingToucher remembers the accounts whose last-used stamp was written.
type recordingToucher struct {
	mu  sync.Mutex
	ids []int64
}

func (r *recordingToucher) TouchLastUsed(_ context.Context, id int64, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, id)
	return nil
}

func (r *recordingToucher) touched() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.ids...)
}

// poolRepo serves "glm-5" from a plan provider (a two-account pool) with a
// pay-as-you-go provider behind it. The plan is prepaid (no prices); the
// overflow costs 0.01 in / 0.02 out per 1K.
type poolRepo struct {
	pool, payg model.ProviderModel
}

func (m *poolRepo) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	if name != "glm-5" {
		return nil, nil
	}
	return []model.ProviderModel{m.pool, m.payg}, nil
}

type poolAccountsSource struct{}

func (poolAccountsSource) ListActive(context.Context, int64) ([]model.ProviderAccount, error) {
	return []model.ProviderAccount{
		{ID: 7, ProviderID: 11, Name: "seven", APIKey: "acct-7", Weight: 1, Status: model.ProviderAccountActive, QuotaConfig: []byte(`{}`), ExtraHeaders: []byte(`{}`)},
		{ID: 8, ProviderID: 11, Name: "eight", APIKey: "acct-8", Weight: 100, Status: model.ProviderAccountActive, QuotaConfig: []byte(`{}`), ExtraHeaders: []byte(`{}`)},
	}, nil
}

var errPoolExhausted = &provider.ProviderError{StatusCode: 429, Code: "1308", Message: "已达到 5小时 的使用上限", ErrorType: provider.ErrorRateLimit}

func okResponse() *domain.OpenAIResponse {
	return &domain.OpenAIResponse{
		Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}},
		Usage:   domain.OpenAIUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
	}
}

// planHarness is the OpenAI and Anthropic handlers over a real resolver with
// a real account pool, plus the plan-pool runtime the settlement path writes to.
type planHarness struct {
	h         *OpenAIHandler
	anthropic *AnthropicHandler
	db        *gorm.DB
	c         *gin.Context
	pool      *keyedProvider
	payg      *keyedProvider
	quota     *router.AccountQuotaTracker
	affinity  *router.AccountAffinity
	touch     *recordingToucher
	// reservedWhileInPool: whether a budget reservation existed each time a
	// pool account was called (it must not — the plan is prepaid).
	reservedWhileInPool []bool
}

func newPlanHarness(t *testing.T, poolFn func(hs *planHarness, key string) (*domain.OpenAIResponse, error)) *planHarness {
	t.Helper()
	pool, payg := &keyedProvider{name: "pool"}, &keyedProvider{name: "payg"}
	hs := newPlanHarnessWith(t, pool, payg)
	hs.pool, hs.payg = pool, payg
	pool.fn = func(key string) (*domain.OpenAIResponse, error) {
		_, reserved := hs.c.Get("budget_reservations")
		hs.reservedWhileInPool = append(hs.reservedWhileInPool, reserved)
		return poolFn(hs, key)
	}
	payg.fn = func(string) (*domain.OpenAIResponse, error) { return okResponse(), nil }
	return hs
}

// newPlanHarnessWith is newPlanHarness over the given upstream providers, for
// tests that need a real adapter instead of the ctx-blind keyedProvider.
func newPlanHarnessWith(t *testing.T, poolUpstream, paygUpstream provider.Provider) *planHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	// :memory: gives every pooled connection its own database — pin one.
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	poolProvider := model.Provider{ID: 11, Name: "pool", Status: 1, APIKey: "provider-key", ExtraConfig: datatypes.JSON(`{"plan_mode":true,"plan_preset":"zhipu_coding"}`)}
	paygProvider := model.Provider{ID: 12, Name: "payg", Status: 1, APIKey: "payg-key", AdapterType: "openai_compatible"}
	// The pool is the primary (weight > 0); a weight of 0 marks the
	// pay-as-you-go mapping as the fallback behind it, as in production.
	repo := &poolRepo{
		pool: model.ProviderModel{ID: 1, ProviderID: 11, ModelName: "glm-5", ProviderModel: "glm-5", Weight: 100, Priority: 1, Status: 1, RoutingStrategy: "weighted_random", Provider: poolProvider},
		payg: model.ProviderModel{ID: 2, ProviderID: 12, ModelName: "glm-5", ProviderModel: "glm-5", Weight: 0, Priority: 2, Status: 1, InputPrice: 0.01, OutputPrice: 0.02, Provider: paygProvider},
	}

	hs := &planHarness{
		db:       db,
		quota:    router.NewAccountQuotaTracker(nil),
		affinity: router.NewAccountAffinity(nil),
		touch:    &recordingToucher{},
	}

	reg := provider.NewRegistry()
	reg.Register("pool", poolUpstream)
	reg.Register("payg", paygUpstream)
	resolver := router.NewResolver(reg, repo, provider.NewHealthTracker(), map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	resolver.SetAccountPool(poolAccountsSource{}, hs.quota, nil, hs.affinity)

	service.SetPlanPoolRuntime(&service.PlanPoolRuntime{
		Cooldowns: router.NewAccountCooldownStore(nil, nil),
		Quota:     hs.quota, Affinity: hs.affinity, Touch: hs.touch,
	})
	t.Cleanup(func() { service.SetPlanPoolRuntime(nil) })

	budgetSvc := service.NewBudgetService(rdb)
	hs.h = &OpenAIHandler{
		resolver:  resolver,
		health:    resolver.Health(),
		usageSvc:  service.NewUsageService(repository.NewUsageLogRepo(db)),
		budgetSvc: budgetSvc,
	}
	hs.anthropic = &AnthropicHandler{
		svc:       service.NewGatewayService(resolver, nil, nil, nil, nil),
		resolver:  resolver,
		usageSvc:  service.NewUsageService(repository.NewUsageLogRepo(db)),
		budgetSvc: budgetSvc,
	}
	return hs
}

// post drives one request through handle. limit is the key's budget for the
// period; a scope is only configured when withScope is set (no scopes =
// budgets off).
func (hs *planHarness) post(t *testing.T, headers map[string]string, path, body string, withScope bool, limit float64, handle func(*gin.Context)) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	c.Set("api_key", &model.APIKey{ID: 42, PriceMultiplier: 1, MaxBudget: limit, BudgetPeriod: "monthly"})
	if withScope {
		c.Set("budget_scopes", []service.BudgetScope{{Scope: "key", ID: "42", Period: "monthly", Limit: limit}})
	}
	c.Set("request_id", fmt.Sprintf("req-plan-%d", time.Now().UnixNano()))
	c.Set("org_id", int64(1))
	hs.c = c
	handle(c)
	return w
}

// chat posts one /v1/chat/completions request.
func (hs *planHarness) chat(t *testing.T, headers map[string]string, body string, withScope bool, limit float64) *httptest.ResponseRecorder {
	t.Helper()
	return hs.post(t, headers, "/v1/chat/completions", body, withScope, limit, hs.h.HandleChatCompletions)
}

// messages posts one /v1/messages request.
func (hs *planHarness) messages(t *testing.T, headers map[string]string, body string, withScope bool, limit float64) *httptest.ResponseRecorder {
	t.Helper()
	return hs.post(t, headers, "/v1/messages", body, withScope, limit, hs.anthropic.HandleMessages)
}

const (
	planBody         = `{"model":"glm-5","messages":[{"role":"user","content":"hi"}]}`
	planStreamBody   = `{"model":"glm-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	planMessagesBody = `{"model":"glm-5","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`
)

// usageRows returns the usage_logs rows written so far (submitUsage is async).
func (hs *planHarness) usageRows(t *testing.T) []model.UsageLog {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var rows []model.UsageLog
		require.NoError(t, hs.db.Order("id").Find(&rows).Error)
		if len(rows) > 0 || time.Now().After(deadline) {
			return rows
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPlanPool_OverflowReservesOnceAtTheBoundary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return nil, errPoolExhausted
	})

	w := hs.chat(t, nil, planBody, true, 0.05)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	// Both accounts were tried with their own keys, then the request overflowed.
	poolKeys := hs.pool.called()
	require.Len(t, poolKeys, 2)
	assert.ElementsMatch(t, []string{"acct-7", "acct-8"}, poolKeys, "each account calls upstream with its own key")
	assert.Equal(t, []string{"payg-key"}, hs.payg.called())
	assert.Equal(t, []bool{false, false}, hs.reservedWhileInPool, "nothing is reserved while the pool serves")

	// The reservation was made once, at the boundary, for the pay-as-you-go
	// candidate — and is what settlement reconciles.
	resVal, ok := hs.c.Get("budget_reservations")
	require.True(t, ok, "the overflow gate reserved before the pay-as-you-go call")
	res := resVal.(*service.BudgetReservations)
	assert.InDelta(t, 0.02, res.Reserved["key"], 1e-3, "1000 default output tokens at 0.02/1K, plus the one priced input token")

	rows := hs.usageRows(t)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].ProviderID)
	assert.Equal(t, int64(12), *rows[0].ProviderID)
	assert.Nil(t, rows[0].ProviderAccountID, "the pay-as-you-go provider's own key served")
	assert.True(t, rows[0].PlanOverflow)
	assert.False(t, rows[0].AffinityHit)
	assert.Equal(t, http.StatusOK, rows[0].StatusCode)
}

func TestPlanPool_ServedByThePoolWithoutAnyReservation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return okResponse(), nil
	})

	w := hs.chat(t, map[string]string{"X-Session-ID": "sess-1"}, planBody, true, 0.05)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	assert.Len(t, hs.pool.called(), 1)
	assert.Empty(t, hs.payg.called())
	_, reserved := hs.c.Get("budget_reservations")
	assert.False(t, reserved, "a request the pool serves is free: no reservation at admission, none at overflow")

	rows := hs.usageRows(t)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].ProviderAccountID)
	accountID := *rows[0].ProviderAccountID
	assert.Contains(t, []int64{7, 8}, accountID)
	assert.False(t, rows[0].PlanOverflow)

	// Settlement: the request counts against the account's local windows, the
	// session is bound to that account for its next request, and the row's
	// last-used stamp is written.
	require.Eventually(t, func() bool {
		usage, err := hs.quota.Usage(context.Background(), accountID)
		return err == nil && usage.Requests5h == 1 && usage.Tokens5h == 150
	}, 3*time.Second, 10*time.Millisecond, "one request, 150 tokens, recorded on the serving account")
	sessKey := router.AffinityKey("sid", "sess-1")
	assert.Eventually(t, func() bool {
		return hs.affinity.Lookup(context.Background(), 11, sessKey, time.Minute) == accountID
	}, 3*time.Second, 10*time.Millisecond, "the session is bound to the account that served it")
	assert.Eventually(t, func() bool { return len(hs.touch.touched()) == 1 && hs.touch.touched()[0] == accountID },
		3*time.Second, 10*time.Millisecond, "last-used stamp written for the serving account")
}

func TestPlanPool_AffinityPrefersTheBoundAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// The request carries the session's id only as the affinity signal.
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return okResponse(), nil
	})
	// Account 7 carries a fraction of account 8's weight; only the binding can
	// put it first.
	require.NoError(t, hs.affinity.Bind(context.Background(), 11, router.AffinityKey("sid", "sess-9"), 7, time.Minute))

	w := hs.chat(t, map[string]string{"X-Session-ID": "sess-9"}, planBody, false, 0)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, []string{"acct-7"}, hs.pool.called(), "the bound account served")

	rows := hs.usageRows(t)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].ProviderAccountID)
	assert.Equal(t, int64(7), *rows[0].ProviderAccountID)
	assert.True(t, rows[0].AffinityHit)
}

func TestPlanPool_OverflowRefusedByTheBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return nil, errPoolExhausted
	})

	// The key's remaining budget cannot cover the pay-as-you-go estimate.
	w := hs.chat(t, nil, planBody, true, 0.005)
	require.Equal(t, http.StatusTooManyRequests, w.Code, "body=%s", w.Body.String())

	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "overflow_budget_exceeded", body.Error.Type)
	assert.Contains(t, body.Error.Message, "pay-as-you-go overflow would exceed the budget")

	assert.Empty(t, hs.payg.called(), "no pay-as-you-go call without the gate's consent")
	_, reserved := hs.c.Get("budget_reservations")
	assert.False(t, reserved, "a refused gate leaves no reservation behind")
	_, exceeded := hs.c.Get("budget_exceeded")
	assert.True(t, exceeded)

	rows := hs.usageRows(t)
	require.Len(t, rows, 1)
	assert.Equal(t, http.StatusTooManyRequests, rows[0].StatusCode)
	assert.Equal(t, "overflow_budget_exceeded", rows[0].ErrorType)
	require.NotNil(t, rows[0].ErrorStage)
	assert.Equal(t, "budget", *rows[0].ErrorStage)
	require.NotNil(t, rows[0].ProviderID)
	assert.Equal(t, int64(11), *rows[0].ProviderID, "attributed to the pool account that failed last")
	require.NotNil(t, rows[0].ProviderAccountID)
	assert.Contains(t, []int64{7, 8}, *rows[0].ProviderAccountID)
	assert.False(t, rows[0].PlanOverflow, "the request never reached pay-as-you-go")
	// The timeline names the accounts that failed and the candidate that was
	// refused.
	require.NotNil(t, rows[0].Attempts)
	var attempts []map[string]any
	require.NoError(t, json.Unmarshal(rows[0].Attempts, &attempts))
	require.Len(t, attempts, 3)
	for _, a := range attempts[:2] {
		assert.Equal(t, "quota_5h", a["quota_class"])
		assert.Contains(t, []any{float64(7), float64(8)}, a["account_id"])
		assert.Contains(t, []any{"seven", "eight"}, a["account_name"])
	}
	assert.Equal(t, true, attempts[2]["skipped"])
	assert.Equal(t, "overflow_budget_exceeded", attempts[2]["skipped_reason"])
}

func TestPlanPool_StreamIsSettledToo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return okResponse(), nil
	})

	w := hs.chat(t, nil, planStreamBody, false, 0)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "data:")

	rows := hs.usageRows(t)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].ProviderAccountID)
	accountID := *rows[0].ProviderAccountID
	assert.False(t, rows[0].PlanOverflow)
	// The stream's usage frame (100 in + 50 out) reaches the account's
	// windows once the stream is over.
	require.Eventually(t, func() bool {
		usage, err := hs.quota.Usage(context.Background(), accountID)
		return err == nil && usage.Requests5h == 1 && usage.Tokens5h == 150
	}, 3*time.Second, 10*time.Millisecond)
}

// TestPlanPool_RealAdaptersStreamToTheEnd drives a stream through the real
// handlers and real adapters: every inbound protocol against every upstream
// protocol. The upstream holds its second half back past the connect phase — a
// stream bound to anything the engine releases on connect is cut right there,
// and the client gets stream_interrupted instead of the answer.
func TestPlanPool_RealAdaptersStreamToTheEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const openAIFirst = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hel\"}}]}\n\n"
	const openAIRest = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"
	const anthropicFirst = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"glm-5\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hel\"}}\n\n"
	const anthropicRest = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"lo\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":2}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

	upstreams := []struct {
		name     string
		provider func(*testing.T, string) provider.Provider
		first    string
		rest     string
	}{
		{
			name: "openai_compatible",
			provider: func(_ *testing.T, baseURL string) provider.Provider {
				return provider.NewOpenAICompatible("pool", baseURL, 5*time.Second)
			},
			first: openAIFirst,
			rest:  openAIRest,
		},
		{
			name: "anthropic",
			provider: func(t *testing.T, baseURL string) provider.Provider {
				p, err := provider.NewAnthropicProvider("pool", baseURL, "", []byte(`{"api_version":"2023-06-01"}`), 5*time.Second)
				require.NoError(t, err)
				return p
			},
			first: anthropicFirst,
			rest:  anthropicRest,
		},
	}
	inbounds := []struct {
		name  string
		post  func(*planHarness, *testing.T) *httptest.ResponseRecorder
		wants []string
	}{
		{
			name: "chat_completions",
			post: func(hs *planHarness, t *testing.T) *httptest.ResponseRecorder {
				return hs.chat(t, nil, planStreamBody, false, 0)
			},
			wants: []string{`"content":"hel"`, `"content":"lo"`, "data: [DONE]"},
		},
		{
			name: "messages",
			post: func(hs *planHarness, t *testing.T) *httptest.ResponseRecorder {
				return hs.messages(t, nil, `{"model":"glm-5","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, false, 0)
			},
			wants: []string{`"text":"hel"`, `"text":"lo"`, "event: message_stop"},
		},
	}

	for _, up := range upstreams {
		for _, in := range inbounds {
			t.Run(in.name+"_in__"+up.name+"_up", func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, up.first)
					w.(http.Flusher).Flush()
					select {
					case <-time.After(150 * time.Millisecond):
					case <-r.Context().Done():
						return
					}
					fmt.Fprint(w, up.rest)
				}))
				t.Cleanup(srv.Close)

				payg := &keyedProvider{name: "payg", fn: func(string) (*domain.OpenAIResponse, error) { return okResponse(), nil }}
				hs := newPlanHarnessWith(t, up.provider(t, srv.URL), payg)

				w := in.post(hs, t)
				require.Equal(t, http.StatusOK, w.Code)
				body := w.Body.String()
				assert.NotContains(t, body, "stream_interrupted", "a healthy pool stream must not be reported as interrupted")
				for _, want := range in.wants {
					assert.Contains(t, body, want)
				}
				assert.Empty(t, payg.called(), "the pool account served; no overflow")
			})
		}
	}
}

// TestPlanPool_VideoSubmissionIsSettled: /v1/videos switches across a pool's
// accounts the way chat does, so a submission has to count against the
// account that served it. The video usage row carries no account id (the task
// is billed when it completes), which makes this the pool's only record.
func TestPlanPool_VideoSubmissionIsSettled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return okResponse(), nil
	})
	// In-memory task store: no Redis, so no encryption needed and the
	// storage preflight passes.
	taskSvc := service.NewVideoTaskService(nil, nil, nil, nil)
	t.Cleanup(taskSvc.Close)
	h := NewVideoHandler(taskSvc, hs.h.resolver, hs.h.health, nil, nil, nil, nil)

	body := `{"model":"glm-5","prompt":"ocean waves"}`
	w := hs.post(t, map[string]string{"X-Session-ID": "sess-video"}, "/v1/videos", body, true, 0.05, h.CreateVideo)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	calls := hs.pool.called()
	require.Len(t, calls, 1, "one pool account, called with its own key")
	assert.Empty(t, hs.payg.called(), "a served submission never overflows")
	served := map[string]int64{"acct-7": 7, "acct-8": 8}[calls[0]]
	require.Eventually(t, func() bool {
		usage, err := hs.quota.Usage(context.Background(), served)
		return err == nil && usage.Requests5h == 1 && usage.Tokens5h == 0
	}, 3*time.Second, 10*time.Millisecond, "the submission counts as one request, no tokens")
	other := int64(15 - served)
	usage, err := hs.quota.Usage(context.Background(), other)
	require.NoError(t, err)
	assert.Zero(t, usage.Requests5h, "the sibling is untouched")
}

func TestPlanPool_AnthropicPathCarriesThePool(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return okResponse(), nil
	})
	// The Anthropic handler routes through GatewayService: the affinity key
	// and the deferred reservation ride c.Request.Context() into it.
	require.NoError(t, hs.affinity.Bind(context.Background(), 11, router.AffinityKey("sid", "sess-2"), 7, time.Minute))

	w := hs.messages(t, map[string]string{"X-Session-ID": "sess-2"}, planMessagesBody, true, 0.05)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, []string{"acct-7"}, hs.pool.called(), "the bound account served")
	_, reserved := hs.c.Get("budget_reservations")
	assert.False(t, reserved)

	rows := hs.usageRows(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "anthropic", rows[0].RouteType)
	require.NotNil(t, rows[0].ProviderAccountID)
	assert.Equal(t, int64(7), *rows[0].ProviderAccountID)
	assert.True(t, rows[0].AffinityHit)
	assert.False(t, rows[0].PlanOverflow)
}

func TestPlanPool_AnthropicOverflowRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return nil, errPoolExhausted
	})

	// max_tokens is 32, so the estimate is 32 × 0.02/1K ≈ 0.00064: a limit of
	// 0.0001 cannot cover it.
	w := hs.messages(t, nil, planMessagesBody, true, 0.0001)
	require.Equal(t, http.StatusTooManyRequests, w.Code, "body=%s", w.Body.String())
	var body struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "error", body.Type)
	assert.Equal(t, "overflow_budget_exceeded", body.Error.Type)
	assert.Empty(t, hs.payg.called())
	require.Len(t, hs.pool.called(), 2)

	rows := hs.usageRows(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "overflow_budget_exceeded", rows[0].ErrorType)
	require.NotNil(t, rows[0].ProviderAccountID, "attributed to the pool account that failed last")
	assert.False(t, rows[0].PlanOverflow)
}

func TestPlanPool_PaygStartStillReservesAtAdmission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// A chain that starts pay-as-you-go is reserved at admission as before;
	// the same chain starting in the pool is not.
	hs := newPlanHarness(t, func(_ *planHarness, _ string) (*domain.OpenAIResponse, error) {
		return okResponse(), nil
	})
	payg := &router.RouteResult{IsPlanPool: false, InputPrice: 0.01, OutputPrice: 0.02}
	pool := &router.RouteResult{IsPlanPool: true, AccountID: 7}

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("api_key", &model.APIKey{ID: 42, PriceMultiplier: 1})
	c.Set("budget_scopes", []service.BudgetScope{{Scope: "key", ID: "42", Period: "monthly", Limit: 0.05}})
	c.Set("request_id", "req-payg-first")
	require.True(t, reserveBudgetPlanAware(c, hs.h.budgetSvc, 100, 500, []*router.RouteResult{payg, pool}))
	_, reserved := c.Get("budget_reservations")
	assert.True(t, reserved, "a pay-as-you-go start reserves its ceiling now, as before")
	assert.Nil(t, service.OverflowGateFrom(c.Request.Context()), "and carries no deferred gate")

	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c2.Set("api_key", &model.APIKey{ID: 42, PriceMultiplier: 1})
	c2.Set("budget_scopes", []service.BudgetScope{{Scope: "key", ID: "43", Period: "monthly", Limit: 0.05}})
	c2.Set("request_id", "req-pool-first")
	require.True(t, reserveBudgetPlanAware(c2, hs.h.budgetSvc, 100, 500, []*router.RouteResult{pool, payg}))
	_, reserved = c2.Get("budget_reservations")
	assert.False(t, reserved, "a pool start reserves nothing at admission")
	require.NotNil(t, service.OverflowGateFrom(c2.Request.Context()), "and defers it to the gate")

	// The gate prices the pay-as-you-go candidates only.
	require.NoError(t, service.OverflowGateFrom(c2.Request.Context()).BeforeOverflow(context.Background(), []*router.RouteResult{payg}))
	resVal, ok := c2.Get("budget_reservations")
	require.True(t, ok)
	assert.InDelta(t, (100*0.01+500*0.02)/1000, resVal.(*service.BudgetReservations).Reserved["key"], 1e-9)
}

func TestAffinityKey_SignalsInOrder(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	contextWith := func(headers map[string]string, key *model.APIKey) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for k, v := range headers {
			c.Request.Header.Set(k, v)
		}
		if key != nil {
			c.Set("api_key", key)
		}
		return c
	}
	pck := &domain.ProtocolExtensions{Params: map[string]json.RawMessage{"dialect.prompt_cache_key": json.RawMessage(`"cache-ns-1"`)}}
	key := &model.APIKey{ID: 42}

	t.Run("openai", func(t *testing.T) {
		// The session header outranks the cache namespace, which outranks the
		// end-user id, which outranks (key, model).
		assert.Equal(t, router.AffinityKey("sid", "s-1"), affinityKeyOpenAI(
			contextWith(map[string]string{"X-Session-ID": "s-1"}, key),
			&domain.OpenAIRequest{Model: "m", User: "u", Extensions: pck}))
		assert.Equal(t, router.AffinityKey("pck", "cache-ns-1"), affinityKeyOpenAI(
			contextWith(nil, key), &domain.OpenAIRequest{Model: "m", User: "u", Extensions: pck}))
		assert.Equal(t, router.AffinityKey("user", "u"), affinityKeyOpenAI(
			contextWith(nil, key), &domain.OpenAIRequest{Model: "m", User: "u"}))
		assert.Equal(t, router.AffinityKey("caller", "key:42:m:glm-5"), affinityKeyOpenAI(
			contextWith(nil, key), &domain.OpenAIRequest{Model: "glm-5"}))
		assert.Equal(t, router.AffinityKey("caller", "root:m:glm-5"), affinityKeyOpenAI(
			contextWith(nil, nil), &domain.OpenAIRequest{Model: "glm-5"}), "no API key in context: the model alone")
	})

	t.Run("anthropic", func(t *testing.T) {
		assert.Equal(t, router.AffinityKey("sid", "s-1"), affinityKeyAnthropic(
			contextWith(map[string]string{"X-Session-ID": "s-1"}, key),
			&domain.AnthropicRequest{Model: "m", Metadata: &domain.AnthropicMetadata{UserID: "u"}, Extensions: pck}))
		assert.Equal(t, router.AffinityKey("pck", "cache-ns-1"), affinityKeyAnthropic(
			contextWith(nil, key), &domain.AnthropicRequest{Model: "m", Metadata: &domain.AnthropicMetadata{UserID: "u"}, Extensions: pck}))
		assert.Equal(t, router.AffinityKey("user", "u"), affinityKeyAnthropic(
			contextWith(nil, key), &domain.AnthropicRequest{Model: "m", Metadata: &domain.AnthropicMetadata{UserID: "u"}}))
		assert.Equal(t, router.AffinityKey("caller", "key:42:m:m"), affinityKeyAnthropic(
			contextWith(nil, key), &domain.AnthropicRequest{Model: "m"}))
	})

	t.Run("raw ids never reach the key", func(t *testing.T) {
		k := affinityKeyOpenAI(contextWith(map[string]string{"X-Session-ID": "user-42@example.com"}, key), &domain.OpenAIRequest{Model: "m"})
		assert.NotContains(t, k, "example.com")
		assert.Contains(t, k, "sid:")
	})

	t.Run("withAffinityKey stores it on the request, before Resolve reads it", func(t *testing.T) {
		c := contextWith(map[string]string{"X-Session-ID": "s-1"}, key)
		withAffinityKey(c, affinityKeyOpenAI(c, &domain.OpenAIRequest{Model: "m"}))
		assert.Equal(t, router.AffinityKey("sid", "s-1"), router.AffinityKeyFrom(c.Request.Context()))
		empty := contextWith(nil, key)
		withAffinityKey(empty, "")
		assert.Equal(t, "", router.AffinityKeyFrom(empty.Request.Context()))
	})
}

func TestOverflowError_Mapping(t *testing.T) {
	t.Parallel()
	exceeded := &service.OverflowBlockedError{Scope: "org", Err: service.ErrOverflowBudgetExceeded}
	unavailable := &service.OverflowBlockedError{Err: service.ErrOverflowEnforcementUnavailable}
	upstream := &provider.ProviderError{StatusCode: 429, Message: "slow down", ErrorType: provider.ErrorRateLimit}

	assert.Equal(t, http.StatusTooManyRequests, mapProviderErrorStatus(exceeded))
	assert.Equal(t, http.StatusServiceUnavailable, mapProviderErrorStatus(unavailable))
	assert.Equal(t, http.StatusTooManyRequests, mapProviderErrorStatus(upstream), "an upstream 429 is still passed through")

	assert.Equal(t, exceeded.ClientMessage(), safeProviderError(exceeded))
	body := openAIErrorBody(exceeded)
	errObj := body["error"].(gin.H)
	assert.Equal(t, "overflow_budget_exceeded", errObj["type"])
	assert.Equal(t, exceeded.ClientMessage(), errObj["message"])
	assert.Equal(t, gin.H{"error": map[string]string{"message": "slow down"}}, openAIErrorBody(upstream), "non-overflow errors keep their shape")

	det := errorInfo(unavailable)
	assert.Equal(t, "budget", det.Stage)
	assert.Equal(t, "budget_enforcement_unavailable", det.Type)
	assert.Zero(t, det.UpstreamStatus, "the gateway's verdict, not an upstream status")
	assert.Equal(t, "overflow_budget_exceeded", failureErrorType(exceeded))
	assert.Equal(t, "provider_error", failureErrorType(upstream))

	assert.Equal(t, "overflow_budget_exceeded", anthropicErrorType(exceeded))
	assert.Equal(t, "rate_limit_error", anthropicErrorType(upstream))
	assert.Equal(t, "api_error", anthropicErrorType(assert.AnError))
	assert.Equal(t, http.StatusServiceUnavailable, gatewayErrorStatus(unavailable))
}

func TestAttemptsJSON_PlanFields(t *testing.T) {
	t.Parallel()
	attempts := []service.FallbackAttempt{
		{ProviderName: "pool", ProviderModel: "glm-5", AccountID: 7, AccountName: "seven", ErrorType: provider.ErrorRateLimit, Error: assert.AnError, QuotaClass: "quota_5h", UpstreamStatus: 429},
		{ProviderName: "pool", ProviderModel: "glm-5", AccountID: 8, AccountName: "eight", ErrorType: provider.ErrorServer, Error: assert.AnError, Skipped: true, SkippedReason: "cooling_down"},
		{ProviderName: "payg", ProviderModel: "glm-5", Success: true},
	}
	raw := attemptsJSON(attempts)
	require.NotNil(t, raw)
	assert.JSONEq(t, `[
		{"provider":"pool","model":"glm-5","error_type":"rate_limit","upstream_status":429,"latency_ms":0,"success":false,"account_id":7,"account_name":"seven","quota_class":"quota_5h"},
		{"provider":"pool","model":"glm-5","error_type":"server","latency_ms":0,"success":false,"skipped":true,"skipped_reason":"cooling_down","account_id":8,"account_name":"eight"},
		{"provider":"payg","model":"glm-5","latency_ms":0,"success":true}
	]`, string(raw))

	// A plain single-account success stays a NULL column.
	assert.Nil(t, attemptsJSON([]service.FallbackAttempt{{ProviderName: "payg", Success: true}}))
}
