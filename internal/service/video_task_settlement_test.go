package service

// Audit #13: Playground video submissions carried neither the caller's team
// nor the budget scopes, and billing happened only when a client polled the
// task — so Playground video spend sat outside every team budget, and any
// task nobody polled was never billed at all.

import (
	"context"
	"encoding/base64"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/secret"
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// stubVideoProvider answers GetVideoTaskStatus from a mutable status.
type stubVideoProvider struct {
	mu      sync.Mutex
	status  string
	failing bool
	queries int // GetVideoTaskStatus calls
	usage   *domain.VideoUsage
}

func (p *stubVideoProvider) queryCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queries
}

func (p *stubVideoProvider) Name() string { return "stub-video" }
func (p *stubVideoProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, assert.AnError
}
func (p *stubVideoProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, assert.AnError
}
func (p *stubVideoProvider) SubmitVideoTask(context.Context, *domain.VideoRequest, string) (*domain.VideoTask, error) {
	return &domain.VideoTask{TaskID: "up-1", Status: "processing", Model: "vid"}, nil
}
func (p *stubVideoProvider) GetVideoTaskStatus(context.Context, string, string) (*domain.VideoTask, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries++
	if p.failing {
		return nil, assert.AnError
	}
	return &domain.VideoTask{TaskID: "up-1", Status: p.status, Model: "vid", VideoURL: "https://v/1.mp4", Usage: p.usage}, nil
}

func (p *stubVideoProvider) setStatus(status string, failing bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status, p.failing = status, failing
}

// recordingBudget captures completion-time budget reports.
type recordingBudget struct {
	BudgetServiceInterface // the other methods are not exercised here
	mu                     sync.Mutex
	reports                []budgetReport
}

type budgetReport struct {
	scope, id, period string
	cost              float64
}

func (b *recordingBudget) ReportUsage(_ context.Context, scope, targetID, period string, cost float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reports = append(b.reports, budgetReport{scope, targetID, period, cost})
}

func (b *recordingBudget) snapshot() []budgetReport {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]budgetReport(nil), b.reports...)
}

type videoEnv struct {
	svc    *VideoTaskService
	db     *gorm.DB
	rdb    *redis.Client
	stub   *stubVideoProvider
	budget *recordingBudget
}

func newVideoEnv(t *testing.T) *videoEnv {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	encStore, err := secret.NewEncryptedDBStore(base64.StdEncoding.EncodeToString(make([]byte, 32)), cp)
	require.NoError(t, err)
	stub := &stubVideoProvider{status: "processing"}
	reg := provider.NewRegistry()
	reg.Register("stub-video", stub)
	svc := NewVideoTaskService(rdb, encStore, reg, NewUsageService(repository.NewUsageLogRepo(db)))
	budget := &recordingBudget{}
	svc.SetBudgetSvc(budget)
	return &videoEnv{svc: svc, db: db, rdb: rdb, stub: stub, budget: budget}
}

func (e *videoEnv) usageRows(t *testing.T) []model.UsageLog {
	t.Helper()
	var rows []model.UsageLog
	require.NoError(t, e.db.Order("id DESC").Find(&rows).Error)
	return rows
}

func (e *videoEnv) tracked(ctx context.Context) []string {
	members, _ := e.rdb.SMembers(ctx, videoPendingKey).Result()
	return members
}

// A task nobody ever polls is still billed and reported once it completes,
// with the cost landing on the team the submission was scoped to.
func TestVideoSettlement_BillsWithoutClientPoll(t *testing.T) {
	t.Parallel()
	e := newVideoEnv(t)
	ctx := context.Background()

	id, err := e.svc.SubmitTask(ctx, VideoSubmitParams{
		UpstreamTaskID: "up-1", ProviderName: "stub-video", APIKey: "vendor-key", Model: "vid",
		OrgID: 9, TeamID: 7, InputPrice: 1.5,
		BudgetScopes: []BudgetScope{{Scope: "team", ID: "7", Period: "monthly", Limit: 10}},
	})
	require.NoError(t, err)

	// Still running: one settlement round leaves it tracked and unbilled.
	e.svc.settlePending(ctx)
	assert.Empty(t, e.usageRows(t), "a running task is not billed")
	assert.Equal(t, []string{id}, e.tracked(ctx))

	e.stub.setStatus("completed", false)
	e.svc.settlePending(ctx)

	rows := e.usageRows(t)
	require.Len(t, rows, 1, "the completed task is billed with no client poll")
	require.NotNil(t, rows[0].TeamID)
	assert.Equal(t, int64(7), *rows[0].TeamID, "the cost lands on the caller's team")
	assert.InDelta(t, 1.5, rows[0].Cost, 1e-9)
	assert.Equal(t, []budgetReport{{"team", "7", "monthly", 1.5}}, e.budget.snapshot(), "and is reported to the team budget")
	assert.Empty(t, e.tracked(ctx), "a settled task leaves the tracked set")

	// Further rounds and a later client poll must not bill twice.
	e.svc.settlePending(ctx)
	_, _, err = e.svc.GetTask(ctx, id, 9)
	require.NoError(t, err)
	assert.Len(t, e.usageRows(t), 1)
	assert.Len(t, e.budget.snapshot(), 1)
}

func TestVideoSettlement_ReportsBillableCostWithMultiplier(t *testing.T) {
	t.Parallel()
	e := newVideoEnv(t)
	ctx := context.Background()

	_, err := e.svc.SubmitTask(ctx, VideoSubmitParams{
		UpstreamTaskID: "up-mult", ProviderName: "stub-video", APIKey: "vendor-key", Model: "vid",
		OrgID: 9, TeamID: 7, InputPrice: 1.5, PriceMultiplier: 2.0,
		BudgetScopes: []BudgetScope{{Scope: "team", ID: "7", Period: "monthly", Limit: 10}},
	})
	require.NoError(t, err)

	e.stub.setStatus("completed", false)
	e.svc.settlePending(ctx)

	rows := e.usageRows(t)
	require.Len(t, rows, 1)
	assert.InDelta(t, 1.5, rows[0].Cost, 1e-9)
	assert.InDelta(t, 3.0, rows[0].BillableCost, 1e-9)
	assert.Equal(t, []budgetReport{{"team", "7", "monthly", 3.0}}, e.budget.snapshot(), "budget report must use billable_cost")
}

// The usage row of a completed task carries the attribution read when the
// task was submitted, not whatever the key points at by the time it settles.
func TestVideoSettlement_RowCarriesTheSubmittedAttribution(t *testing.T) {
	t.Parallel()
	e := newVideoEnv(t)
	ctx := context.Background()

	_, err := e.svc.SubmitTask(ctx, VideoSubmitParams{
		UpstreamTaskID: "up-attr", ProviderName: "stub-video", APIKey: "vendor-key", Model: "vid",
		OrgID: 9, APIKeyID: 11, TeamID: 7, InputPrice: 1.5,
		Attribution: Attribution{UserID: 7, ProjectID: 3, ApplicationID: 4, CostCenterID: 9},
	})
	require.NoError(t, err)

	e.stub.setStatus("completed", false)
	e.svc.settlePending(ctx)

	rows := e.usageRows(t)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].APIKeyID)
	assert.Equal(t, int64(11), *rows[0].APIKeyID)
	require.NotNil(t, rows[0].UserID)
	assert.Equal(t, int64(7), *rows[0].UserID)
	require.NotNil(t, rows[0].ProjectID)
	assert.Equal(t, int64(3), *rows[0].ProjectID)
	require.NotNil(t, rows[0].ApplicationID)
	assert.Equal(t, int64(4), *rows[0].ApplicationID)
	require.NotNil(t, rows[0].CostCenterID)
	assert.Equal(t, int64(9), *rows[0].CostCenterID)
}

// A transient upstream failure keeps the task tracked; a record that has
// expired is dropped instead of being polled forever.
func TestVideoSettlement_KeepsRunningAndDropsHopeless(t *testing.T) {
	t.Parallel()
	e := newVideoEnv(t)
	ctx := context.Background()

	_, err := e.svc.SubmitTask(ctx, VideoSubmitParams{UpstreamTaskID: "up-1", ProviderName: "stub-video", APIKey: "k", Model: "vid", OrgID: 9, InputPrice: 1})
	require.NoError(t, err)

	e.stub.setStatus("processing", true)
	e.svc.settlePending(ctx)
	assert.Len(t, e.tracked(ctx), 1, "an upstream error is transient: the task stays tracked")

	keys, _ := e.rdb.Keys(ctx, videoTaskKeyPrefix+"*").Result()
	require.Len(t, keys, 1)
	require.NoError(t, e.rdb.Del(ctx, keys[0]).Err())
	e.svc.settlePending(ctx)
	assert.Empty(t, e.tracked(ctx), "a task whose record is gone is dropped")
	assert.Empty(t, e.usageRows(t))
}

// A running task is asked about once per round. It used to go back into the set right after each
// check, so the next pop of the same round took it again: settlementBatch upstream queries per
// round for one task.
func TestVideoSettlement_ARunningTaskIsAskedAboutOncePerRound(t *testing.T) {
	t.Parallel()
	e := newVideoEnv(t)
	ctx := context.Background()

	_, err := e.svc.SubmitTask(ctx, VideoSubmitParams{UpstreamTaskID: "up-1", ProviderName: "stub-video", APIKey: "k", Model: "vid", OrgID: 9, InputPrice: 1})
	require.NoError(t, err)

	e.svc.settlePending(ctx)
	assert.Equal(t, 1, e.stub.queryCount(), "upstream status queries in one round")
	assert.Len(t, e.tracked(ctx), 1, "still running: stays tracked for the next round")

	e.svc.settlePending(ctx)
	assert.Equal(t, 2, e.stub.queryCount(), "once per round")

	e.stub.setStatus("completed", false)
	e.svc.settlePending(ctx)
	assert.Empty(t, e.tracked(ctx))
	assert.Len(t, e.usageRows(t), 1)
}

func TestVideoTaskService_EncryptionNotConfigured(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	// Redis enabled without an encryption master key must fail fast with
	// ErrEncryptionNotConfigured on preflight, SubmitTask, and GetTask.
	svc := NewVideoTaskService(rdb, nil, nil, nil)
	t.Cleanup(svc.Close)

	require.ErrorIs(t, svc.CheckStorageReady(), ErrEncryptionNotConfigured)

	_, err := svc.SubmitTask(context.Background(), VideoSubmitParams{
		UpstreamTaskID: "up-no-enc",
		ProviderName:   "stub-video",
		APIKey:         "sk-secret",
		Model:          "vid",
		OrgID:          1,
	})
	require.ErrorIs(t, err, ErrEncryptionNotConfigured)

	require.NoError(t, rdb.HSet(context.Background(), videoTaskKeyPrefix+"video_1234", map[string]any{
		"upstream_task_id": "up-1",
		"provider_name":    "stub-video",
		"api_key_enc":      "cipher",
		"org_id":           "1",
	}).Err())
	_, _, err = svc.GetTask(context.Background(), "video_1234", 1)
	require.ErrorIs(t, err, ErrEncryptionNotConfigured)

	// In-memory fallback (rdb == nil) does not require an encryption store.
	memSvc := NewVideoTaskService(nil, nil, nil, nil)
	t.Cleanup(memSvc.Close)
	require.NoError(t, memSvc.CheckStorageReady())
}
