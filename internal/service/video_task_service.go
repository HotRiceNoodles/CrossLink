package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/secret"
)

var (
	ErrTaskNotFound            = errors.New("video task not found")
	ErrTaskNotReady            = errors.New("video task not completed")
	ErrTaskExpired             = errors.New("video task expired")
	ErrEncryptionNotConfigured = errors.New("video task storage requires encryption master key (CL_ENCRYPTION_KEY)")
)

const (
	videoTaskKeyPrefix   = "cl:video:task:"
	videoStatusKeyPrefix = "cl:video:status:"
	videoBilledKeyPrefix = "cl:video:billed:"
	videoPendingKey      = "cl:video:pending"
	videoTaskTTL         = 6 * time.Hour
	videoStatusTTL       = 30 * time.Minute
	videoBilledTTL       = 24 * time.Hour

	// Settlement: billing used to happen only when a client polled a task's
	// status, so a task nobody polled was never billed (audit #13).
	settlementInterval     = time.Minute
	settlementBatch        = 200
	settlementPerTaskWait  = 20 * time.Second
	videoStatusTerminalOK  = "completed"
	videoStatusTerminalErr = "failed"
)

// VideoSubmitParams holds the parameters for submitting a video task.
type VideoSubmitParams struct {
	UpstreamTaskID  string
	ProviderName    string
	APIKey          string // plaintext; will be encrypted before storage
	Model           string
	OrgID           int64
	APIKeyID        int64
	TeamID          int64
	PriceMultiplier float64
	InputPrice      float64
	// ListInputPrice is the mapping's input price before any pricing rule,
	// where one priced the route (InputPrice is then the rule's). The task's
	// row records no pricing record, so its billing line names the list price
	// from here. 0: InputPrice is the list price.
	ListInputPrice float64
	Prompt         string
	// BudgetScopes: limits collected by BudgetCheck at submission; ensureBilled
	// reports the final cost to each so budgets update at completion (within the
	// poll interval) instead of waiting for the hourly calibration.
	BudgetScopes []BudgetScope
	// Attribution is read from the request by the submitter. The row is written
	// at settlement, possibly hours later: taking the values at submission
	// keeps them what they were when the task was requested.
	Attribution Attribution
}

// VideoTaskState holds the stored task state retrieved from Redis/memory.
type VideoTaskState struct {
	UpstreamTaskID  string
	ProviderName    string
	APIKey          string // decrypted plaintext
	Model           string
	OrgID           int64
	APIKeyID        int64
	TeamID          int64
	PriceMultiplier float64
	InputPrice      float64
	ListInputPrice  float64
	BudgetScopes    []BudgetScope
	Attribution     Attribution
	CreatedAt       int64
}

// VideoTaskService manages video task lifecycle across Redis (with sync.Map fallback).
type VideoTaskService struct {
	rdb      *redis.Client
	encStore *secret.EncryptedDBStore
	registry *provider.Registry
	fallback sync.Map // used when rdb == nil

	usageSvc  *UsageService
	budgetSvc BudgetServiceInterface // optional: report completion cost to budgets

	mu     sync.Mutex
	cancel context.CancelFunc
}

// SetBudgetSvc injects the budget service for completion-time cost reporting.
func (s *VideoTaskService) SetBudgetSvc(bsvc BudgetServiceInterface) { s.budgetSvc = bsvc }

func NewVideoTaskService(rdb *redis.Client, encStore *secret.EncryptedDBStore, registry *provider.Registry, usageSvc *UsageService) *VideoTaskService {
	s := &VideoTaskService{
		rdb:      rdb,
		encStore: encStore,
		registry: registry,
		usageSvc: usageSvc,
	}

	if rdb == nil {
		// Start background cleanup for in-memory fallback
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		go s.cleanupLoop(ctx)
	}

	return s
}

// Close stops the background cleanup goroutine.
func (s *VideoTaskService) Close() {
	if s.cancel != nil {
		s.cancel()
	}
}

// CheckStorageReady verifies the task store can persist tasks before submitting
// a billable job to an upstream video provider.
func (s *VideoTaskService) CheckStorageReady() error {
	if s.rdb != nil && s.encStore == nil {
		return ErrEncryptionNotConfigured
	}
	return nil
}

// SubmitTask generates a gateway task ID, encrypts the API key, and stores the mapping.
func (s *VideoTaskService) SubmitTask(ctx context.Context, params VideoSubmitParams) (string, error) {
	gwTaskID := "video_" + uuid.New().String()[:8] + uuid.New().String()[:8]

	createdAt := time.Now().Unix()

	if s.rdb != nil {
		if s.encStore == nil {
			return "", ErrEncryptionNotConfigured
		}
		// Encrypt API key
		encKey, err := s.encStore.Encrypt(params.APIKey)
		if err != nil {
			return "", fmt.Errorf("encrypt api key: %w", err)
		}

		key := videoTaskKeyPrefix + gwTaskID
		budgetScopesJSON, _ := json.Marshal(params.BudgetScopes)
		attributionJSON, _ := json.Marshal(params.Attribution)
		fields := map[string]interface{}{
			"upstream_task_id": params.UpstreamTaskID,
			"provider_name":    params.ProviderName,
			"api_key_enc":      encKey,
			"org_id":           strconv.FormatInt(params.OrgID, 10),
			"api_key_id":       strconv.FormatInt(params.APIKeyID, 10),
			"team_id":          strconv.FormatInt(params.TeamID, 10),
			"price_multiplier": strconv.FormatFloat(params.PriceMultiplier, 'f', -1, 64),
			"input_price":      strconv.FormatFloat(params.InputPrice, 'f', -1, 64),
			// Absent in a task from before the list price was kept: read back as 0.
			"list_input_price": strconv.FormatFloat(params.ListInputPrice, 'f', -1, 64),
			"model":            params.Model,
			"created_at":       strconv.FormatInt(createdAt, 10),
			"request_prompt":   truncateString(params.Prompt, 200),
			"budget_scopes":    string(budgetScopesJSON),
			"attribution":      string(attributionJSON),
		}
		if err := s.rdb.HSet(ctx, key, fields).Err(); err != nil {
			return "", fmt.Errorf("redis hset: %w", err)
		}
		if err := s.rdb.Expire(ctx, key, videoTaskTTL).Err(); err != nil {
			return "", fmt.Errorf("redis expire: %w", err)
		}
		// Track the task for background settlement; the tracked set is what
		// the settlement loop works through.
		if err := s.rdb.SAdd(ctx, videoPendingKey, gwTaskID).Err(); err != nil {
			slog.Warn("video task pending-set write failed", "task_id", gwTaskID, "error", err)
		}
	} else {
		// Fallback: store in memory (no encryption)
		s.fallback.Store(gwTaskID, &fallbackEntry{
			state: &VideoTaskState{
				UpstreamTaskID:  params.UpstreamTaskID,
				ProviderName:    params.ProviderName,
				APIKey:          params.APIKey,
				Model:           params.Model,
				OrgID:           params.OrgID,
				APIKeyID:        params.APIKeyID,
				TeamID:          params.TeamID,
				PriceMultiplier: params.PriceMultiplier,
				InputPrice:      params.InputPrice,
				ListInputPrice:  params.ListInputPrice,
				BudgetScopes:    params.BudgetScopes,
				Attribution:     params.Attribution,
				CreatedAt:       createdAt,
			},
			expiresAt: time.Now().Add(videoTaskTTL),
		})
	}

	return gwTaskID, nil
}

// GetTask retrieves the task state, validates tenant isolation, queries the upstream
// provider for current status, handles billing dedup, and caches the status.
func (s *VideoTaskService) GetTask(ctx context.Context, gwTaskID string, orgID int64) (*domain.VideoTask, *VideoTaskState, error) {
	state, err := s.getStoredState(ctx, gwTaskID)
	if err != nil {
		return nil, nil, err
	}

	// Tenant isolation
	if state.OrgID != orgID {
		return nil, nil, ErrTaskNotFound
	}

	// Check status cache
	if s.rdb != nil {
		cachedStatus, err := s.rdb.Get(ctx, videoStatusKeyPrefix+gwTaskID).Result()
		if err == nil && cachedStatus != "" {
			var cached domain.VideoTask
			if json.Unmarshal([]byte(cachedStatus), &cached) == nil {
				// Check billing dedup for completed tasks from cache
				if cached.Status == "completed" || cached.Status == "failed" {
					s.ensureBilled(ctx, gwTaskID, state, &cached)
				}
				return &cached, state, nil
			}
		}
	}

	// Query upstream provider
	task, err := s.queryUpstream(ctx, state)
	if err != nil {
		return nil, nil, err
	}

	// Billing dedup on completion
	if task.Status == "completed" || task.Status == "failed" {
		s.ensureBilled(ctx, gwTaskID, state, task)
	}

	// Cache status
	s.cacheStatus(ctx, gwTaskID, task)

	return task, state, nil
}

// --- Background settlement (audit #13) ---
//
// Billing happened only inside GetTask, i.e. only when a client polled a
// task's status. A task nobody polled — a Playground submission whose author
// never opened the status view, an abandoned API job — was never logged and
// never reported to any budget. Every submitted task is now tracked in a
// Redis set and a background loop polls the upstream until the task reaches
// a terminal state, then bills it through the same deduplicated path.

// StartSettlement launches the background settlement loop; it returns when
// ctx is cancelled. Nothing runs without Redis: billing is disabled in the
// in-memory fallback mode anyway.
func (s *VideoTaskService) StartSettlement(ctx context.Context) {
	if s.rdb == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(settlementInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.settlePending(ctx)
			}
		}
	}()
}

// settlePending works through one batch of tracked tasks. SPop is atomic, so
// with several gateway instances each task is handled once per round. A task
// that is still running goes back into the set for the next round.
func (s *VideoTaskService) settlePending(ctx context.Context) {
	// A task that is still running goes back into the set only once the round is over. Putting it
	// straight back let the next pop in the same round take it again: one running task was asked
	// about up to settlementBatch times per round (401 status queries in two minutes, on an instance).
	var again []string
	for i := 0; i < settlementBatch; i++ {
		gwTaskID, err := s.rdb.SPop(ctx, videoPendingKey).Result()
		if err != nil || gwTaskID == "" {
			break
		}
		done := false
		if state, err := s.getStoredState(ctx, gwTaskID); err == nil && state.CreatedAt > 0 &&
			time.Since(time.Unix(state.CreatedAt, 0)) > videoTaskTTL {
			done = true // older than the task record's own lifetime: let it go
		} else {
			tctx, cancel := context.WithTimeout(ctx, settlementPerTaskWait)
			done = s.settleTask(tctx, gwTaskID)
			cancel()
		}
		if !done {
			again = append(again, gwTaskID)
		}
	}
	if len(again) > 0 {
		if err := s.rdb.SAdd(ctx, videoPendingKey, again).Err(); err != nil {
			slog.Warn("video task pending-set restore failed", "tasks", len(again), "error", err)
		}
	}
}

// settleTask polls the upstream for one tracked task — bypassing the status
// cache, which would hide a completion for up to its TTL — and bills it once
// it reached a terminal state. It reports whether the task needs no further
// attention.
func (s *VideoTaskService) settleTask(ctx context.Context, gwTaskID string) (settled bool) {
	state, err := s.getStoredState(ctx, gwTaskID)
	if err != nil {
		return true // record gone (expired/deleted): nothing left to settle
	}
	task, err := s.queryUpstream(ctx, state)
	if errors.Is(err, ErrTaskNotFound) {
		return true // provider removed: polling can never succeed again
	}
	if err != nil {
		return false // transient upstream failure: look again next round
	}
	if task.Status != videoStatusTerminalOK && task.Status != videoStatusTerminalErr {
		return false
	}
	s.ensureBilled(ctx, gwTaskID, state, task)
	s.cacheStatus(ctx, gwTaskID, task)
	return true
}

// GetContentURL returns the upstream download URL for a completed video.
// Checks status cache first to avoid unnecessary upstream queries.
func (s *VideoTaskService) GetContentURL(ctx context.Context, gwTaskID string, orgID int64) (string, error) {
	// Fast path: check status cache for already-completed tasks
	if s.rdb != nil {
		cachedStatus, err := s.rdb.Get(ctx, videoStatusKeyPrefix+gwTaskID).Result()
		if err == nil && cachedStatus != "" {
			var cached domain.VideoTask
			if json.Unmarshal([]byte(cachedStatus), &cached) == nil {
				if cached.Status == "completed" && cached.VideoURL != "" {
					// Still need tenant isolation check
					state, stateErr := s.getStoredState(ctx, gwTaskID)
					if stateErr != nil {
						return "", stateErr
					}
					if state.OrgID != orgID {
						return "", ErrTaskNotFound
					}
					return cached.VideoURL, nil
				}
			}
		}
	}

	// Slow path: full GetTask (queries upstream if needed)
	task, _, err := s.GetTask(ctx, gwTaskID, orgID)
	if err != nil {
		return "", err
	}
	if task.Status != "completed" {
		return "", ErrTaskNotReady
	}
	if task.VideoURL == "" {
		return "", ErrTaskExpired
	}
	return task.VideoURL, nil
}

// getStoredState retrieves the stored task mapping from Redis or memory fallback.
func (s *VideoTaskService) getStoredState(ctx context.Context, gwTaskID string) (*VideoTaskState, error) {
	if s.rdb != nil {
		m, err := s.rdb.HGetAll(ctx, videoTaskKeyPrefix+gwTaskID).Result()
		if err != nil {
			return nil, fmt.Errorf("redis hgetall: %w", err)
		}
		if len(m) == 0 {
			return nil, ErrTaskNotFound
		}

		// Decrypt API key
		if s.encStore == nil {
			return nil, ErrEncryptionNotConfigured
		}
		plainKey, err := s.encStore.Decrypt(m["api_key_enc"])
		if err != nil {
			slog.Warn("video task api key decryption failed", "task_id", gwTaskID, "error", err)
			return nil, ErrTaskNotFound
		}

		orgID, _ := strconv.ParseInt(m["org_id"], 10, 64)
		apiKeyID, _ := strconv.ParseInt(m["api_key_id"], 10, 64)
		teamID, _ := strconv.ParseInt(m["team_id"], 10, 64)
		priceMultiplier, _ := strconv.ParseFloat(m["price_multiplier"], 64)
		inputPrice, _ := strconv.ParseFloat(m["input_price"], 64)
		listInputPrice, _ := strconv.ParseFloat(m["list_input_price"], 64)
		createdAt, _ := strconv.ParseInt(m["created_at"], 10, 64)
		var budgetScopes []BudgetScope
		if bs := m["budget_scopes"]; bs != "" {
			_ = json.Unmarshal([]byte(bs), &budgetScopes)
		}
		// Absent for tasks submitted before attribution existed: zero values.
		var attribution Attribution
		if at := m["attribution"]; at != "" {
			_ = json.Unmarshal([]byte(at), &attribution)
		}

		return &VideoTaskState{
			UpstreamTaskID:  m["upstream_task_id"],
			ProviderName:    m["provider_name"],
			APIKey:          plainKey,
			Model:           m["model"],
			OrgID:           orgID,
			APIKeyID:        apiKeyID,
			TeamID:          teamID,
			PriceMultiplier: priceMultiplier,
			InputPrice:      inputPrice,
			ListInputPrice:  listInputPrice,
			BudgetScopes:    budgetScopes,
			Attribution:     attribution,
			CreatedAt:       createdAt,
		}, nil
	}

	// Fallback: memory
	v, ok := s.fallback.Load(gwTaskID)
	if !ok {
		return nil, ErrTaskNotFound
	}
	entry := v.(*fallbackEntry)
	if time.Now().After(entry.expiresAt) {
		s.fallback.Delete(gwTaskID)
		return nil, ErrTaskNotFound
	}
	return entry.state, nil
}

// queryUpstream looks up the provider from the registry and queries its status.
func (s *VideoTaskService) queryUpstream(ctx context.Context, state *VideoTaskState) (*domain.VideoTask, error) {
	p, ok := s.registry.Get(state.ProviderName)
	if !ok {
		slog.Warn("video task references deleted/disabled provider", "provider", state.ProviderName, "model", state.Model)
		return nil, ErrTaskNotFound
	}

	vp, ok := p.(provider.VideoProvider)
	if !ok {
		slog.Error("video task provider does not implement VideoProvider", "provider", state.ProviderName)
		return nil, fmt.Errorf("provider %q is not a video provider", state.ProviderName)
	}

	task, err := vp.GetVideoTaskStatus(ctx, state.UpstreamTaskID, state.APIKey)
	if err != nil {
		return nil, fmt.Errorf("query upstream: %w", err)
	}

	return task, nil
}

// ensureBilled performs SETNX billing dedup. Records usage on first completion.
func (s *VideoTaskService) ensureBilled(ctx context.Context, gwTaskID string, state *VideoTaskState, task *domain.VideoTask) {
	if s.rdb == nil || s.usageSvc == nil {
		return
	}
	if task.Status != "completed" {
		return
	}

	dedupeKey := videoBilledKeyPrefix + gwTaskID
	ok, err := s.rdb.SetNX(ctx, dedupeKey, 1, videoBilledTTL).Result()
	if err != nil {
		slog.Warn("video billing dedup setnx failed", "task_id", gwTaskID, "error", err)
		return
	}
	if !ok {
		return // already billed
	}

	// Log usage. A video is priced by the piece, at the mapping's input
	// price; an upstream that reports what it charged is billed that instead.
	cost := state.InputPrice
	meter := VideoMeter(cost, map[string]any{"priced_by": "video"})
	// The mapping's price before the pricing rule, where one priced the
	// route; else the price is the list price.
	listPrice := cost
	if state.ListInputPrice > 0 {
		listPrice = state.ListInputPrice
	}
	meter.ListUnitPrice = &listPrice
	if task.Usage != nil && task.Usage.Cost > 0 {
		cost = task.Usage.Cost
		// The upstream's figure has no list price of its own; what it says
		// about the video rides along.
		attrs := map[string]any{"priced_by": "upstream"}
		if task.Usage.DurationSeconds > 0 {
			attrs["duration_seconds"] = task.Usage.DurationSeconds
		}
		if task.Usage.Resolution != "" {
			attrs["resolution"] = task.Usage.Resolution
		}
		meter = VideoMeter(cost, attrs)
	}

	s.usageSvc.Submit(state.Attribution.ApplyTo(&UsageEntry{
		RouteType:       "video",
		ModelUsed:       state.Model,
		OrgID:           state.OrgID,
		APIKeyID:        state.APIKeyID,
		TeamID:          state.TeamID,
		PriceMultiplier: state.PriceMultiplier,
		StatusCode:      200,
		PrecomputedCost: cost,
		Meters:          []Meter{meter},
	}))

	// Report the customer-billable cost (upstream cost × key multiplier) to
	// each limited scope so budgets reflect video spend at completion on the
	// same basis as usage_logs.billable_cost and hourly calibration.
	if s.budgetSvc != nil {
		mult := state.PriceMultiplier
		if mult <= 0 {
			mult = 1.0
		}
		billableCost := cost * mult
		for _, sc := range state.BudgetScopes {
			if sc.Limit <= 0 {
				continue
			}
			reportCtx, reportCancel := context.WithTimeout(context.Background(), 10*time.Second)
			s.budgetSvc.ReportUsage(reportCtx, sc.Scope, sc.ID, sc.Period, billableCost)
			reportCancel()
		}
	}
}

// cacheStatus writes the task status to Redis with a short TTL.
func (s *VideoTaskService) cacheStatus(ctx context.Context, gwTaskID string, task *domain.VideoTask) {
	if s.rdb == nil {
		return
	}
	data, err := json.Marshal(task)
	if err != nil {
		return
	}
	if err := s.rdb.Set(ctx, videoStatusKeyPrefix+gwTaskID, data, videoStatusTTL).Err(); err != nil {
		slog.Warn("video status cache write failed", "task_id", gwTaskID, "error", err)
	}
}

// --- Memory fallback ---

type fallbackEntry struct {
	state     *VideoTaskState
	expiresAt time.Time
}

func (s *VideoTaskService) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			s.fallback.Range(func(key, value any) bool {
				if entry, ok := value.(*fallbackEntry); ok && now.After(entry.expiresAt) {
					s.fallback.Delete(key)
				}
				return true
			})
		}
	}
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
