package admin

// Plan-pool administration (docs/design/coding-token-plan-pool.md §9.2–9.4):
// the accounts of a provider's Coding / Token Plan pool, the built-in vendor
// presets and the batch model sync. The account list joins three sources of
// truth into one view per account — the persisted row, the local quota
// windows and the circuits/cooldowns — so the console shows why an account is
// or is not in rotation. A plaintext api_key never appears in a response.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/secret"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const maxAccountsPerBatch = 500

// SetPlanPool injects the account repository and the plan-pool runtime state.
// Called from app.go after construction (same pattern as SetHealthTracker).
// Without it, the account endpoints answer 503 and the provider list reports
// no pool state.
func (h *ProviderHandler) SetPlanPool(accounts *repository.ProviderAccountRepo, quota *router.AccountQuotaTracker, cooldowns *router.AccountCooldownStore) {
	h.accountRepo = accounts
	h.accountQuota = quota
	h.accountCooldowns = cooldowns
}

// SetAccountAllocations injects the allocation repository the account views
// count with. The allocations themselves are administered by the commercial
// overlay; here they are only reported.
func (h *ProviderHandler) SetAccountAllocations(allocs *repository.ProviderAccountAllocationRepo) {
	h.allocRepo = allocs
}

// ── views ──

type accountQuotaWindow struct {
	Requests   int64    `json:"requests"`
	Tokens     int64    `json:"tokens"`
	UsageRatio *float64 `json:"usage_ratio"` // nil: no limit tracked for this window
	Mode       string   `json:"mode,omitempty"`
}

type accountQuotaView struct {
	W5h   accountQuotaWindow `json:"w5h"`
	Week  accountQuotaWindow `json:"week"`
	Month accountQuotaWindow `json:"month"`
}

type accountCooldownView struct {
	Until            time.Time `json:"until"`
	RemainingSeconds int64     `json:"remaining_seconds"`
	Class            string    `json:"class"`
	Reason           string    `json:"reason"`
	Source           string    `json:"source"` // upstream | local
}

// AccountView is one pool account as the console sees it. quota is nil when
// no quota tracker is wired; cooldown is nil when the account is not parked.
type AccountView struct {
	ID           int64                    `json:"id"`
	Name         string                   `json:"name"`
	KeyPrefix    string                   `json:"key_prefix"`
	Weight       int                      `json:"weight"`
	Priority     int                      `json:"priority"`
	Status       int16                    `json:"status"`
	PlanTier     string                   `json:"plan_tier"`
	QuotaConfig  model.AccountQuotaConfig `json:"quota_config"`
	ExtraHeaders map[string]string        `json:"extra_headers"`
	Availability string                   `json:"availability"`
	Quota        *accountQuotaView        `json:"quota"`
	Cooldown     *accountCooldownView     `json:"cooldown"`
	LastUsedAt   *time.Time               `json:"last_used_at"`
	CreatedAt    time.Time                `json:"created_at"`
	// Lifecycle (000140): reserved keeps the account for the subjects it is
	// allocated to; expires_at is the plan's expiry and the rotation fields
	// belong to its key. prev_key_active: the key a rotation replaced is
	// still standing by; prev_key_used_at: it had to serve.
	Reserved           bool       `json:"reserved"`
	AllocationCount    int        `json:"allocation_count"`
	ExpiresAt          *time.Time `json:"expires_at"`
	RotationPeriodDays *int       `json:"rotation_period_days"`
	RotatedAt          *time.Time `json:"rotated_at"`
	NextRotationAt     *time.Time `json:"next_rotation_at"`
	PrevKeyActive      bool       `json:"prev_key_active"`
	PrevKeyUntil       *time.Time `json:"prev_key_until"`
	PrevKeyUsedAt      *time.Time `json:"prev_key_used_at"`
}

type accountSummary struct {
	Total       int `json:"total"`
	Healthy     int `json:"healthy"`
	SoftLimited int `json:"soft_limited"`
	HardLimited int `json:"hard_limited"`
	CoolingDown int `json:"cooling_down"`
	AuthInvalid int `json:"auth_invalid"`
	Disabled    int `json:"disabled"`
}

// poolProvider loads the provider of :id for the caller's org and reports
// whether its plan pool is on. It writes the error response itself.
func (h *ProviderHandler) poolProvider(c *gin.Context) (*model.Provider, bool) {
	id := parseID(c.Param("id"))
	if id == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return nil, false
	}
	if denyNoOrgScope(c) {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return nil, false
	}
	p, err := h.repo.GetByID(c.Request.Context(), GetOrgID(c), id)
	if err != nil {
		errorResp(c, http.StatusNotFound, ErrNotFound, "not found")
		return nil, false
	}
	return p, true
}

func (h *ProviderHandler) requirePlanPool(c *gin.Context, p *model.Provider) bool {
	if h.accountRepo == nil {
		errorResp(c, http.StatusServiceUnavailable, "plan_pool_unavailable", "plan pool store not wired")
		return false
	}
	if !provider.PlanEnabled(p.ExtraConfig) {
		errorResp(c, http.StatusConflict, ErrPlanModeDisabled, fmt.Sprintf("provider %q has plan_mode off: turn it on before managing its account pool", p.Name))
		return false
	}
	return true
}

func (h *ProviderHandler) accountOf(c *gin.Context, p *model.Provider) (*model.ProviderAccount, bool) {
	id := parseID(c.Param("accountId"))
	if id == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid account id")
		return nil, false
	}
	a, err := h.accountRepo.GetByID(c.Request.Context(), p.ID, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errorResp(c, http.StatusNotFound, ErrAccountNotFound, "account not found")
			return nil, false
		}
		internalErr(c, err, "load account failed")
		return nil, false
	}
	return a, true
}

// ListPlanPresets GET /admin/api/providers/plan-presets.
func (h *ProviderHandler) ListPlanPresets(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": provider.PlanPresets})
}

// ListAccounts GET /admin/api/providers/:id/accounts.
func (h *ProviderHandler) ListAccounts(c *gin.Context) {
	p, ok := h.poolProvider(c)
	if !ok {
		return
	}
	if h.accountRepo == nil {
		errorResp(c, http.StatusServiceUnavailable, "plan_pool_unavailable", "plan pool store not wired")
		return
	}
	accounts, err := h.accountRepo.ListByProvider(c.Request.Context(), p.ID)
	if err != nil {
		internalErr(c, err, "list accounts failed")
		return
	}
	now := time.Now()
	views, summary, quotaDegraded := h.accountViewsWithStatus(c.Request.Context(), p, accounts, now)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"plan_mode":      provider.PlanEnabled(p.ExtraConfig),
		"server_now":     now.UTC(),
		"quota_degraded": quotaDegraded,
		"summary":        summary,
		"accounts":       views,
	}})
}

// accountViews joins the row, the quota windows and the circuit state of each
// account. Reads of the runtime stores are best-effort: without them the view
// falls back to the persisted state instead of failing the list.
func (h *ProviderHandler) accountViews(ctx context.Context, p *model.Provider, accounts []model.ProviderAccount, now time.Time) ([]AccountView, accountSummary) {
	views, summary, _ := h.accountViewsWithStatus(ctx, p, accounts, now)
	return views, summary
}

func (h *ProviderHandler) accountViewsWithStatus(ctx context.Context, p *model.Provider, accounts []model.ProviderAccount, now time.Time) ([]AccountView, accountSummary, bool) {
	ids := make([]int64, len(accounts))
	for i := range accounts {
		ids[i] = accounts[i].ID
	}
	var usages []router.AccountUsage
	quotaDegraded := false
	if h.accountQuota != nil {
		u, err := h.accountQuota.UsageMany(ctx, ids)
		usages = u
		if err != nil || h.accountQuota.Degraded() {
			quotaDegraded = true
		}
	}
	live := map[int64]time.Time{}
	if h.accountCooldowns != nil {
		if l, err := h.accountCooldowns.CoolingDown(ctx, ids); err == nil {
			live = l
		}
	}

	// How many subjects each account is allocated to (best effort: without the
	// store, or on a read error, the count reads as zero).
	allocCounts := map[int64]int{}
	if h.allocRepo != nil && len(ids) > 0 {
		if allocs, err := h.allocRepo.ListByAccounts(ctx, ids); err == nil {
			for _, al := range allocs {
				allocCounts[al.AccountID]++
			}
		}
	}

	views := make([]AccountView, len(accounts))
	var summary accountSummary
	for i := range accounts {
		a := &accounts[i]
		var usage router.AccountUsage
		if i < len(usages) {
			usage = usages[i]
		}
		cfg := quotaConfigOf(a)
		var circuit provider.CircuitState
		if h.health != nil {
			circuit = h.health.CircuitState(provider.AccountHealthKey(p.Name, a.ID), "")
		}
		rowCooldown := a.CooldownUntil != nil && a.CooldownUntil.After(now)
		_, sharedCooldown := live[a.ID]
		availability := availabilityOf(*a, usage, cfg, circuit, rowCooldown || sharedCooldown)

		views[i] = AccountView{
			ID: a.ID, Name: a.Name, KeyPrefix: a.KeyPrefix,
			Weight: a.Weight, Priority: a.Priority, Status: a.Status, PlanTier: a.PlanTier,
			QuotaConfig:  cfg,
			ExtraHeaders: headersOf(a.ExtraHeaders),
			Availability: availability,
			LastUsedAt:   a.LastUsedAt,
			CreatedAt:    a.CreatedAt,

			Reserved: a.Reserved, AllocationCount: allocCounts[a.ID],
			ExpiresAt: a.ExpiresAt, RotationPeriodDays: a.RotationPeriodDays, RotatedAt: a.RotatedAt,
			NextRotationAt: a.NextRotationAt(),
			PrevKeyActive:  a.PrevKeyActive(now), PrevKeyUntil: a.PrevKeyUntil, PrevKeyUsedAt: a.PrevKeyUsedAt,
		}
		if h.accountQuota != nil {
			views[i].Quota = quotaViewOf(usage, cfg)
		}
		if availability == "cooling_down" || availability == "auth_invalid" {
			views[i].Cooldown = cooldownViewOf(a, live[a.ID], rowCooldown, now)
		}
		summary.Total++
		switch availability {
		case "healthy":
			summary.Healthy++
		case "soft_limited":
			summary.SoftLimited++
		case "hard_limited":
			summary.HardLimited++
		case "cooling_down":
			summary.CoolingDown++
		case "auth_invalid":
			summary.AuthInvalid++
		case "disabled":
			summary.Disabled++
		}
	}
	return views, summary, quotaDegraded
}

// availabilityOf names why an account is out of rotation, in the console's
// vocabulary. The router's own enum distinguishes half-open from cooling down
// for ordering; to an operator both mean "parked, will retry".
func availabilityOf(a model.ProviderAccount, usage router.AccountUsage, cfg model.AccountQuotaConfig, circuit provider.CircuitState, cooldownLive bool) string {
	if a.Status != model.ProviderAccountActive {
		return "disabled"
	}
	switch router.AccountAvailabilityFor(usage, cfg, circuit, cooldownLive) {
	case router.AccountHealthy:
		return "healthy"
	case router.AccountSoftLimited:
		return "soft_limited"
	case router.AccountHardLimited:
		return "hard_limited"
	}
	if a.CooldownReason == string(provider.QuotaClassAuthInvalid) {
		return "auth_invalid"
	}
	return "cooling_down"
}

func quotaConfigOf(a *model.ProviderAccount) model.AccountQuotaConfig {
	cfg, err := model.ParseAccountQuotaConfig(a.QuotaConfig)
	if err != nil {
		return model.AccountQuotaConfig{}.WithDefaults()
	}
	return cfg
}

func headersOf(raw datatypes.JSON) map[string]string {
	var m map[string]string
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return map[string]string{}
	}
	if m == nil {
		return map[string]string{}
	}
	return m
}

func quotaViewOf(u router.AccountUsage, cfg model.AccountQuotaConfig) *accountQuotaView {
	week := accountQuotaWindow{Requests: u.Requests7d, Tokens: u.Tokens7d, UsageRatio: usageRatio(u.Requests7d, cfg.LimitWeeklyRequests, u.Tokens7d, cfg.LimitWeeklyTokens)}
	if cfg.WeeklyMode == model.WeeklyModeCalendarWeek {
		week = accountQuotaWindow{Requests: u.RequestsWeek, Tokens: u.TokensWeek, UsageRatio: usageRatio(u.RequestsWeek, cfg.LimitWeeklyRequests, u.TokensWeek, cfg.LimitWeeklyTokens), Mode: model.WeeklyModeCalendarWeek}
	}
	return &accountQuotaView{
		W5h:   accountQuotaWindow{Requests: u.Requests5h, Tokens: u.Tokens5h, UsageRatio: usageRatio(u.Requests5h, cfg.Limit5hRequests, u.Tokens5h, cfg.Limit5hTokens)},
		Week:  week,
		Month: accountQuotaWindow{Requests: u.RequestsMonth, Tokens: u.TokensMonth, UsageRatio: usageRatio(u.RequestsMonth, cfg.LimitMonthlyRequests, u.TokensMonth, cfg.LimitMonthlyTokens)},
	}
}

// usageRatio is the larger of the request and the token share of a window's
// limits; nil when the window tracks neither.
func usageRatio(reqs, reqLimit, toks, tokLimit int64) *float64 {
	ratio := -1.0
	if reqLimit > 0 {
		ratio = float64(reqs) / float64(reqLimit)
	}
	if tokLimit > 0 {
		ratio = math.Max(ratio, float64(toks)/float64(tokLimit))
	}
	if ratio < 0 {
		return nil
	}
	return &ratio
}

func cooldownViewOf(a *model.ProviderAccount, sharedUntil time.Time, rowLive bool, now time.Time) *accountCooldownView {
	until := sharedUntil
	if until.IsZero() && rowLive {
		until = *a.CooldownUntil
	}
	v := &accountCooldownView{Class: a.CooldownReason, Reason: a.CooldownDetail, Source: "upstream"}
	if !until.IsZero() {
		v.Until = until.UTC()
		if d := until.Sub(now); d > 0 {
			v.RemainingSeconds = int64(d.Seconds()) + 1 // rounded up: never shown as recovered early
		}
	}
	return v
}

// ── writes ──

// accountWriteError carries a rejected account write to its HTTP response.
type accountWriteError struct {
	status int
	code   string
	msg    string
}

func (e *accountWriteError) Error() string { return e.msg }

type accountInput struct {
	Name         string            `json:"name"`
	APIKey       string            `json:"api_key"`
	Weight       int               `json:"weight"`
	Priority     int               `json:"priority"`
	Status       *int16            `json:"status"`
	PlanTier     string            `json:"plan_tier"`
	QuotaConfig  json.RawMessage   `json:"quota_config"`
	ExtraHeaders map[string]string `json:"extra_headers"`
	// Reserved keeps the account out of the shared pool (000140); absent
	// keeps the stored setting. The lifecycle fields are embedded so they
	// read "absent keeps, null clears" (lifecyclePatch).
	Reserved *bool `json:"reserved"`
	lifecyclePatch
}

// buildAccount validates the input and turns it into a row. stored is the
// row being updated (nil on create): its credential, cooldown, lifecycle and
// timestamps carry over, and an empty api_key keeps the stored key. The caller has
// already established that the provider's pool is on.
func (h *ProviderHandler) buildAccount(ctx context.Context, p *model.Provider, in accountInput, stored *model.ProviderAccount) (*model.ProviderAccount, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" && stored != nil {
		name = stored.Name
	}
	if !model.ValidAccountName(name) {
		return nil, &accountWriteError{http.StatusBadRequest, ErrInvalidRequest, fmt.Sprintf("name must be 1-%d characters", model.MaxAccountNameRunes)}
	}
	if in.Weight < 0 || in.Priority < 0 {
		return nil, &accountWriteError{http.StatusBadRequest, ErrInvalidRequest, "weight and priority must not be negative"}
	}
	if in.Status != nil && *in.Status != model.ProviderAccountActive && *in.Status != model.ProviderAccountDisabled {
		return nil, &accountWriteError{http.StatusBadRequest, ErrInvalidRequest, "status must be 1 (active) or 0 (disabled)"}
	}
	quota := []byte("{}")
	if len(in.QuotaConfig) > 0 {
		quota = in.QuotaConfig
	}
	if _, err := model.ParseAccountQuotaConfig(quota); err != nil {
		return nil, &accountWriteError{http.StatusBadRequest, ErrQuotaConfigInvalid, err.Error()}
	}
	headers := []byte("{}")
	if len(in.ExtraHeaders) > 0 {
		for k := range in.ExtraHeaders {
			if provider.IsForbiddenUpstreamHeader(k) {
				return nil, &accountWriteError{http.StatusBadRequest, ErrUpstreamHeaderForbidden, fmt.Sprintf("extra_headers: %q is a credential or hop-by-hop header and cannot be overridden", http.CanonicalHeaderKey(k))}
			}
		}
		raw, err := json.Marshal(in.ExtraHeaders)
		if err == nil {
			err = provider.ValidateUpstreamAccountHeaders(raw)
		}
		if err != nil {
			return nil, &accountWriteError{http.StatusBadRequest, ErrUpstreamHeaderInvalid, err.Error()}
		}
		headers = raw
	}

	a := &model.ProviderAccount{
		ProviderID: p.ID, Name: name,
		Weight: in.Weight, Priority: in.Priority, PlanTier: strings.TrimSpace(in.PlanTier),
		QuotaConfig: datatypes.JSON(quota), ExtraHeaders: datatypes.JSON(headers),
	}
	if a.Weight <= 0 {
		a.Weight = 100
	}
	if a.Priority <= 0 {
		a.Priority = 1
	}
	if stored != nil {
		a.ID = stored.ID
		a.KeyPrefix, a.KeyFingerprint, a.APIKey = stored.KeyPrefix, stored.KeyFingerprint, stored.APIKey
		a.CooldownUntil, a.CooldownReason, a.CooldownDetail = stored.CooldownUntil, stored.CooldownReason, stored.CooldownDetail
		a.LastUsedAt, a.CreatedAt = stored.LastUsedAt, stored.CreatedAt
		// The row is written back whole: the lifecycle and the reserved flag
		// carry over, then whatever the input changes is applied on top.
		a.CredentialLifecycle, a.Reserved = stored.CredentialLifecycle, stored.Reserved
	}
	if err := in.applyLifecycleTo(&a.CredentialLifecycle); err != nil {
		return nil, &accountWriteError{http.StatusBadRequest, ErrInvalidRequest, err.Error()}
	}
	if in.Reserved != nil {
		a.Reserved = *in.Reserved
	}
	if stored == nil {
		// A new key counts as rotated the moment it is put in.
		a.Rotate(time.Now().UTC(), 0)
	}

	plain := strings.TrimSpace(in.APIKey)
	switch {
	case plain != "":
		encrypted, err := h.encryptAccountKey(plain)
		if err != nil {
			return nil, err
		}
		a.APIKey, a.KeyPrefix, a.KeyFingerprint = encrypted, secret.MaskKey(plain), secret.FingerprintKey(plain)
		if stored != nil {
			// A direct replacement is not a rotation: the new key stands
			// alone at once and any grace window of an earlier rotation ends.
			a.Rotate(time.Now().UTC(), 0)
		}
	case stored == nil:
		return nil, &accountWriteError{http.StatusBadRequest, ErrInvalidRequest, "api_key is required"}
	}
	if stored == nil || a.Name != stored.Name {
		existing, err := h.accountRepo.FindByName(ctx, p.ID, a.Name)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if existing != nil {
			return nil, &accountWriteError{http.StatusConflict, ErrAccountNameExists, fmt.Sprintf("an account named %q already exists in this pool", a.Name)}
		}
	}
	if plain != "" {
		dup, err := h.accountRepo.FindByFingerprint(ctx, p.ID, a.KeyFingerprint)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if dup != nil && (stored == nil || dup.ID != stored.ID) {
			return nil, &accountWriteError{http.StatusConflict, ErrAccountKeyDuplicate, fmt.Sprintf("this api_key is already in the pool as account %q", dup.Name)}
		}
	}
	return a, nil
}

func (h *ProviderHandler) encryptAccountKey(plain string) (string, error) {
	if h.encStore == nil || secret.IsReference(plain) || h.encStore.IsEncrypted(plain) {
		return plain, nil
	}
	encrypted, err := h.encStore.Encrypt(plain)
	if err != nil {
		return "", &accountWriteError{http.StatusInternalServerError, "internal_error", "encrypt api_key failed"}
	}
	return encrypted, nil
}

// persistAccount writes the row. A disabled account is created active and
// then parked: Create turns a zero status into the column default (active).
func (h *ProviderHandler) persistAccount(ctx context.Context, a *model.ProviderAccount, status int16) error {
	if a.ID == 0 {
		a.Status = model.ProviderAccountActive
		if err := h.accountRepo.Create(ctx, a); err != nil {
			return err
		}
		if status != model.ProviderAccountActive {
			a.Status = status
			return h.accountRepo.Update(ctx, a)
		}
		return nil
	}
	a.Status = status
	return h.accountRepo.Update(ctx, a)
}

func (h *ProviderHandler) statusOf(in accountInput, stored *model.ProviderAccount) int16 {
	if in.Status != nil {
		return *in.Status
	}
	if stored != nil {
		return stored.Status
	}
	return model.ProviderAccountActive
}

// afterPoolChange drops the resolver's cached pool on this node and tells the
// others to reload the provider.
func (h *ProviderHandler) afterPoolChange(p *model.Provider) {
	h.cache.Invalidate()
	if h.OnRegistryChange != nil {
		h.OnRegistryChange("reload", p.Name)
	}
}

func auditAccount(a *model.ProviderAccount) map[string]any {
	// expires_at / rotation_period_days are in; the rotation record's previous
	// key is a credential and appears in no audit detail.
	return map[string]any{
		"id": a.ID, "name": a.Name, "weight": a.Weight, "priority": a.Priority, "status": a.Status, "plan_tier": a.PlanTier,
		"reserved": a.Reserved, "expires_at": a.ExpiresAt, "rotation_period_days": a.RotationPeriodDays,
		"prev_key_active": a.PrevKeyActive(time.Now()),
	}
}

// CreateAccount POST /admin/api/providers/:id/accounts.
func (h *ProviderHandler) CreateAccount(c *gin.Context) {
	var in accountInput
	if err := c.ShouldBindJSON(&in); err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	p, ok := h.poolProvider(c)
	if !ok {
		return
	}
	if !h.requirePlanPool(c, p) {
		return
	}
	a, err := h.buildAccount(c.Request.Context(), p, in, nil)
	if err != nil {
		h.accountWriteFailed(c, "provider:account:create", p, in.Name, err)
		return
	}
	if err := h.persistAccount(c.Request.Context(), a, h.statusOf(in, nil)); err != nil {
		h.accountWriteFailed(c, "provider:account:create", p, in.Name, err)
		return
	}
	h.afterPoolChange(p)
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:account:create", "provider_account", fmt.Sprintf("%d", a.ID), a.Name,
			service.AuditDetail(map[string]any{"provider_id": p.ID, "after": auditAccount(a)}))
	}
	views, _ := h.accountViews(context.Background(), p, []model.ProviderAccount{*a}, time.Now())
	c.JSON(http.StatusCreated, gin.H{"data": views[0]})
}

func (h *ProviderHandler) accountWriteFailed(c *gin.Context, action string, p *model.Provider, name string, err error) {
	var rejected *accountWriteError
	if errors.As(err, &rejected) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, action, "provider_account", "", name, service.AuditDetail(map[string]any{"reason": rejected.code, "error": rejected.msg}))
		}
		errorResp(c, rejected.status, rejected.code, rejected.msg)
		return
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFailure(c, action, "provider_account", "", name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) || isAccountUniqueViolation(err) {
		errorResp(c, http.StatusConflict, ErrConflict, "an account with this name or key already exists in the pool")
		return
	}
	internalErr(c, err, "write account failed")
}

// isAccountUniqueViolation recognizes PostgreSQL's and SQLite's duplicate-key
// errors, for the race between the pre-checks and the insert. The name
// carries "account": the commercial overlay's admin/roles.go declares a
// package-level isUniqueViolation of its own, and the merged tree rejects
// the redeclaration.
func isAccountUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, needle := range []string{"UNIQUE constraint", "duplicate key", "23505"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// BatchCreateAccounts POST /admin/api/providers/:id/accounts/batch — one
// account per line, "name,key" or just "key"; blank lines and # comments are
// ignored. Every line is inserted on its own: one bad line never rolls back
// the others.
func (h *ProviderHandler) BatchCreateAccounts(c *gin.Context) {
	var in struct {
		Lines             string            `json:"lines"`
		DefaultNamePrefix string            `json:"default_name_prefix"`
		PlanTier          string            `json:"plan_tier"`
		Weight            int               `json:"weight"`
		Priority          int               `json:"priority"`
		QuotaConfig       json.RawMessage   `json:"quota_config"`
		ExtraHeaders      map[string]string `json:"extra_headers"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	p, ok := h.poolProvider(c)
	if !ok {
		return
	}
	if !h.requirePlanPool(c, p) {
		return
	}
	lines := parseAccountLines(in.Lines)
	if len(lines) == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "lines must contain at least one api key")
		return
	}
	if len(lines) > maxAccountsPerBatch {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, fmt.Sprintf("at most %d accounts per batch", maxAccountsPerBatch))
		return
	}
	existing, err := h.accountRepo.ListByProvider(c.Request.Context(), p.ID)
	if err != nil {
		internalErr(c, err, "list accounts failed")
		return
	}
	prefix := strings.TrimSpace(in.DefaultNamePrefix)
	if prefix == "" {
		prefix = "account"
	}
	// Auto names continue the pool's numbering and skip names that are taken.
	taken := map[string]bool{}
	next := len(existing) + 1
	for _, a := range existing {
		taken[a.Name] = true
	}
	autoName := func() string {
		for {
			name := fmt.Sprintf("%s-%02d", prefix, next)
			next++
			if !taken[name] {
				return name
			}
		}
	}

	type skipRecord struct {
		Line   int    `json:"line"`
		Name   string `json:"name"`
		Reason string `json:"reason"`
	}
	type errorRecord struct {
		Line  int    `json:"line"`
		Error string `json:"error"`
	}
	var skipped []skipRecord
	var lineErrors []errorRecord
	created := make([]model.ProviderAccount, 0, len(lines))
	seenKeys := map[string]bool{}
	for _, l := range lines {
		key := strings.TrimSpace(l.key)
		if key == "" {
			lineErrors = append(lineErrors, errorRecord{l.line, "empty api key"})
			continue
		}
		fp := secret.FingerprintKey(key)
		if seenKeys[fp] {
			skipped = append(skipped, skipRecord{l.line, l.name, "duplicate api_key"})
			continue
		}
		// The name is settled only for a line that gets this far, so skipped
		// lines leave no gaps in the numbering.
		name := l.name
		if name == "" {
			name = autoName()
		} else if taken[name] {
			// An earlier line of this batch owns the name; its row is not in
			// the database yet, so buildAccount's lookup cannot see it.
			lineErrors = append(lineErrors, errorRecord{l.line, fmt.Sprintf("an account named %q is created by an earlier line", name)})
			continue
		}
		taken[name] = true
		seenKeys[fp] = true
		a, err := h.buildAccount(c.Request.Context(), p, accountInput{
			Name: name, APIKey: key, Weight: in.Weight, Priority: in.Priority, PlanTier: in.PlanTier,
			QuotaConfig: in.QuotaConfig, ExtraHeaders: in.ExtraHeaders,
		}, nil)
		if err != nil {
			var rejected *accountWriteError
			if errors.As(err, &rejected) && rejected.code == ErrAccountKeyDuplicate {
				skipped = append(skipped, skipRecord{l.line, name, "duplicate api_key"})
			} else if errors.As(err, &rejected) {
				lineErrors = append(lineErrors, errorRecord{l.line, rejected.msg})
			} else {
				internalErr(c, err, "write account failed")
				return
			}
			continue
		}
		if err := h.persistAccount(c.Request.Context(), a, model.ProviderAccountActive); err != nil {
			if isAccountUniqueViolation(err) {
				lineErrors = append(lineErrors, errorRecord{l.line, "an account with this name already exists"})
				continue
			}
			internalErr(c, err, "write account failed")
			return
		}
		created = append(created, *a)
	}
	if len(created) > 0 {
		h.afterPoolChange(p)
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:account:create", "provider", fmt.Sprintf("%d", p.ID), p.Name,
			service.AuditDetail(map[string]any{"batch": true, "created": len(created), "skipped": len(skipped), "errors": len(lineErrors)}))
	}
	views, _ := h.accountViews(context.Background(), p, created, time.Now())
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{
		"created":  len(created),
		"skipped":  skipped,
		"errors":   lineErrors,
		"accounts": views,
	}})
}

type accountLine struct {
	line      int
	name, key string
}

func parseAccountLines(s string) []accountLine {
	var out []accountLine
	for i, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		l := accountLine{line: i + 1, key: line}
		if name, key, found := strings.Cut(line, ","); found {
			l.name, l.key = strings.TrimSpace(name), strings.TrimSpace(key)
		}
		out = append(out, l)
	}
	return out
}

// UpdateAccount PUT /admin/api/providers/:id/accounts/:accountId — every
// field optional; api_key empty or absent keeps the stored key.
func (h *ProviderHandler) UpdateAccount(c *gin.Context) {
	var in accountInput
	if err := c.ShouldBindJSON(&in); err != nil {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	p, ok := h.poolProvider(c)
	if !ok {
		return
	}
	if !h.requirePlanPool(c, p) {
		return
	}
	stored, ok := h.accountOf(c, p)
	if !ok {
		return
	}
	before := auditAccount(stored)
	// A field the request leaves out keeps its stored value. An empty object
	// is a real value: "quota_config": {} drops the limits, "extra_headers": {}
	// drops the headers.
	if in.Weight == 0 {
		in.Weight = stored.Weight
	}
	if in.Priority == 0 {
		in.Priority = stored.Priority
	}
	if in.PlanTier == "" {
		in.PlanTier = stored.PlanTier
	}
	if len(in.QuotaConfig) == 0 {
		in.QuotaConfig = json.RawMessage(stored.QuotaConfig)
	}
	if in.ExtraHeaders == nil {
		in.ExtraHeaders = headersOf(stored.ExtraHeaders)
	}

	a, err := h.buildAccount(c.Request.Context(), p, in, stored)
	if err != nil {
		h.accountWriteFailed(c, "provider:account:update", p, stored.Name, err)
		return
	}
	if err := h.persistAccount(c.Request.Context(), a, h.statusOf(in, stored)); err != nil {
		h.accountWriteFailed(c, "provider:account:update", p, stored.Name, err)
		return
	}
	h.afterPoolChange(p)
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:account:update", "provider_account", fmt.Sprintf("%d", a.ID), a.Name,
			service.AuditDetail(map[string]any{"provider_id": p.ID, "before": before, "after": auditAccount(a), "key_rotated": strings.TrimSpace(in.APIKey) != ""}))
	}
	views, _ := h.accountViews(context.Background(), p, []model.ProviderAccount{*a}, time.Now())
	c.JSON(http.StatusOK, gin.H{"data": views[0]})
}

// DeleteAccount DELETE /admin/api/providers/:id/accounts/:accountId — soft
// delete with the tombstone rename (the (provider, name) key spans deleted
// rows), plus the account's circuits and shared cooldown. Session bindings to
// the account are left to expire: the resolver re-picks when the bound
// account is gone.
func (h *ProviderHandler) DeleteAccount(c *gin.Context) {
	p, ok := h.poolProvider(c)
	if !ok {
		return
	}
	a, ok := h.accountOf(c, p)
	if !ok {
		return
	}
	a.Name = fmt.Sprintf("%s#del#%d", a.Name, a.ID)
	if err := h.accountRepo.Update(c.Request.Context(), a); err != nil {
		slog.Warn("account delete: tombstone rename failed (proceeding with delete)", "id", a.ID, "error", err)
	}
	// The persisted cooldown is cleared through the live row, so this has to
	// happen before the soft delete hides it.
	h.clearAccountState(c.Request.Context(), p, a)
	if err := h.accountRepo.Delete(c.Request.Context(), p.ID, a.ID); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "provider:account:delete", "provider_account", fmt.Sprintf("%d", a.ID), a.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
		}
		internalErr(c, err, "delete account failed")
		return
	}
	h.deleteAccountAllocations(c.Request.Context(), a.ID)
	h.afterPoolChange(p)
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:account:delete", "provider_account", fmt.Sprintf("%d", a.ID), a.Name,
			service.AuditDetail(map[string]any{"provider_id": p.ID, "before": map[string]any{"id": a.ID}}))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": true}})
}

// deletePoolAccounts soft-deletes a provider's accounts once the provider row
// is gone, so no account outlives its pool. p carries the provider's live
// (registered) name: the circuits are keyed by it. A row that fails to delete
// is logged and left behind rather than failing the provider delete; the
// count returned is what the audit trail records.
func (h *ProviderHandler) deletePoolAccounts(ctx context.Context, p *model.Provider) int {
	if h.accountRepo == nil {
		return 0
	}
	accounts, err := h.accountRepo.ListByProvider(ctx, p.ID)
	if err != nil {
		slog.Warn("provider delete: listing accounts failed, pool left behind", "provider_id", p.ID, "error", err)
		return 0
	}
	deleted := 0
	for i := range accounts {
		a := &accounts[i]
		a.Name = fmt.Sprintf("%s#del#%d", a.Name, a.ID)
		if err := h.accountRepo.Update(ctx, a); err != nil {
			slog.Warn("provider delete: account tombstone rename failed (proceeding with delete)", "account_id", a.ID, "error", err)
		}
		h.clearAccountState(ctx, p, a)
		if err := h.accountRepo.Delete(ctx, p.ID, a.ID); err != nil {
			slog.Warn("provider delete: account delete failed", "account_id", a.ID, "error", err)
			continue
		}
		h.deleteAccountAllocations(ctx, a.ID)
		deleted++
	}
	return deleted
}

// deleteAccountAllocations drops the directed allocations of an account that
// was just deleted. Best effort: a row left behind belongs to an account no
// pool will ever load again.
func (h *ProviderHandler) deleteAccountAllocations(ctx context.Context, accountID int64) {
	if h.allocRepo == nil {
		return
	}
	if err := h.allocRepo.DeleteByAccount(ctx, accountID); err != nil {
		slog.Warn("account delete: allocations not removed", "account_id", accountID, "error", err)
	}
}

// clearAccountState drops an account's circuits and its shared cooldown.
func (h *ProviderHandler) clearAccountState(ctx context.Context, p *model.Provider, a *model.ProviderAccount) {
	if h.health != nil {
		h.health.ForceClearPrefix(provider.AccountHealthKey(p.Name, a.ID))
	}
	if h.accountCooldowns != nil {
		if err := h.accountCooldowns.Clear(ctx, a.ID); err != nil {
			slog.Warn("account cooldown clear failed", "account_id", a.ID, "error", err)
		}
	}
}

// ResetAccountCooldown POST /admin/api/providers/:id/accounts/:accountId/reset-cooldown.
// Explicit operator intent, like the circuit reset: the next real failure
// re-opens the circuit normally.
func (h *ProviderHandler) ResetAccountCooldown(c *gin.Context) {
	p, ok := h.poolProvider(c)
	if !ok {
		return
	}
	a, ok := h.accountOf(c, p)
	if !ok {
		return
	}
	h.clearAccountState(c.Request.Context(), p, a)
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "provider:account:reset-cooldown", "provider_account", fmt.Sprintf("%d", a.ID), a.Name,
			service.AuditDetail(map[string]any{"provider_id": p.ID, "provider": p.Name, "account_id": a.ID, "class": a.CooldownReason}))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"cleared": true, "account_id": a.ID}})
}

// TestAccount POST /admin/api/providers/:id/accounts/:accountId/test — a
// 1-token probe with this account's key and its effective header policy,
// whatever the account's state. Not routed through the engine, so it counts
// against no local quota window and binds no session.
func (h *ProviderHandler) TestAccount(c *gin.Context) {
	var in struct {
		Model string `json:"model"`
	}
	_ = c.ShouldBindJSON(&in) // the body is optional
	p, ok := h.poolProvider(c)
	if !ok {
		return
	}
	a, ok := h.accountOf(c, p)
	if !ok {
		return
	}
	apiKey, err := h.resolveAccountKey(c.Request.Context(), a)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "reason": "secret_resolve_failed", "error": "failed to resolve api_key: " + err.Error(),
			"account": accountProbeView(a)}})
		return
	}
	modelName := in.Model
	if modelName == "" {
		if m, merr := h.modelRepo.FirstByProviderID(c.Request.Context(), p.ID); merr == nil {
			modelName = m.ProviderModel
		}
	}
	cp, ok := h.resolvedProviderRow(c, p, gin.H{})
	if !ok {
		return
	}
	h.runProviderProbe(c, p, &cp, apiKey, a, modelName)
}

// accountProbeView is the account descriptor probe responses carry.
func accountProbeView(a *model.ProviderAccount) gin.H {
	cooling := a.CooldownUntil != nil && a.CooldownUntil.After(time.Now())
	return gin.H{"id": a.ID, "name": a.Name, "cooling_down": cooling}
}

// accountHeadersOf is the account's extra_headers, empty for no account.
func accountHeadersOf(a *model.ProviderAccount) []byte {
	if a == nil {
		return nil
	}
	return a.ExtraHeaders
}

// resolveAccountKey turns a stored account key into the plaintext an adapter
// call needs (enc:// and env:// both go through the resolver).
func (h *ProviderHandler) resolveAccountKey(ctx context.Context, a *model.ProviderAccount) (string, error) {
	if h.secretResolver == nil {
		return a.APIKey, nil
	}
	return h.secretResolver.Resolve(ctx, a.APIKey)
}

// resolvePoolCredential returns the credential an admin probe of provider p
// should use (docs/design §9.3):
//
//   - p is not a plan pool, or has no account store: ("", nil, "", nil) —
//     the caller proceeds with the provider's own key, as it always did;
//   - accountID is given: that account, whatever its state (the admin asked
//     for exactly this key); a missing id surfaces as gorm.ErrRecordNotFound;
//   - otherwise the first usable account: enabled, not cooling down, its
//     circuit closed.
//
// reason is non-empty when the pool has no credential to offer.
func (h *ProviderHandler) resolvePoolCredential(ctx context.Context, p *model.Provider, accountID int64) (apiKey string, acct *model.ProviderAccount, reason string, err error) {
	if !provider.PlanEnabled(p.ExtraConfig) || h.accountRepo == nil {
		return "", nil, "", nil
	}
	if accountID > 0 {
		a, err := h.accountRepo.GetByID(ctx, p.ID, accountID)
		if err != nil {
			return "", nil, "", err
		}
		key, kerr := h.resolveAccountKey(ctx, a)
		if kerr != nil {
			return "", a, "secret_resolve_failed", nil
		}
		return key, a, "", nil
	}
	accounts, err := h.accountRepo.ListActive(ctx, p.ID)
	if err != nil {
		return "", nil, "", err
	}
	if len(accounts) == 0 {
		return "", nil, "no_active_account", nil
	}
	ids := make([]int64, len(accounts))
	for i := range accounts {
		ids[i] = accounts[i].ID
	}
	live := map[int64]time.Time{}
	if h.accountCooldowns != nil {
		if l, err := h.accountCooldowns.CoolingDown(ctx, ids); err == nil {
			live = l
		}
	}
	now := time.Now()
	// An admin probe is nobody's allocated caller, so it takes a shared
	// account first and falls back to a reserved one only when the pool has
	// nothing else to offer (000140).
	for pass := 0; pass < 2; pass++ {
		for i := range accounts {
			a := &accounts[i]
			if a.Reserved == (pass == 0) {
				continue
			}
			_, shared := live[a.ID]
			rowCooling := a.CooldownUntil != nil && a.CooldownUntil.After(now)
			open := h.health != nil && h.health.CircuitState(provider.AccountHealthKey(p.Name, a.ID), "") != provider.CircuitClosed
			if shared || rowCooling || open {
				continue
			}
			key, kerr := h.resolveAccountKey(ctx, a)
			if kerr != nil {
				return "", a, "secret_resolve_failed", nil
			}
			return key, a, "", nil
		}
	}
	return "", nil, "all_accounts_cooling_down", nil
}

// resolvedProviderRow returns a copy of p with its api_key and the sensitive
// extra_config fields resolved — the row an admin probe constructs its
// adapter from. base is merged into the "success:false" response on failure
// (each probe adds its own shape fields).
func (h *ProviderHandler) resolvedProviderRow(c *gin.Context, p *model.Provider, base gin.H) (model.Provider, bool) {
	cp := *p
	if h.secretResolver == nil {
		return cp, true
	}
	probeFailure := func(msg string) {
		out := gin.H{"success": false, "error": msg}
		for k, v := range base {
			out[k] = v
		}
		c.JSON(http.StatusOK, gin.H{"data": out})
	}
	resolved, err := h.secretResolver.Resolve(c.Request.Context(), cp.APIKey)
	if err != nil {
		probeFailure("failed to resolve api_key: " + err.Error())
		return cp, false
	}
	cp.APIKey = resolved
	if len(cp.ExtraConfig) == 0 {
		return cp, true
	}
	var config map[string]any
	if json.Unmarshal(cp.ExtraConfig, &config) != nil {
		return cp, true
	}
	if err := h.secretResolver.ResolveExtraConfigSecrets(c.Request.Context(), config); err != nil {
		probeFailure("failed to resolve extra_config: " + err.Error())
		return cp, false
	}
	if data, err := json.Marshal(config); err == nil {
		cp.ExtraConfig = data
	} else {
		slog.Warn("marshal extra_config failed in admin probe", "error", err)
	}
	return cp, true
}

// poolCredentialForProbe applies the plan-pool credential rule to a probe of
// p: the key and account to use, or the reason the pool has none. It writes
// the response itself when the probe cannot continue.
func (h *ProviderHandler) poolCredentialForProbe(c *gin.Context, p *model.Provider, accountID int64, action string, base gin.H) (apiKey string, acct *model.ProviderAccount, ok bool) {
	key, a, reason, err := h.resolvePoolCredential(c.Request.Context(), p, accountID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errorResp(c, http.StatusNotFound, ErrAccountNotFound, "account not found")
			return "", nil, false
		}
		internalErr(c, err, "resolve plan pool credential failed")
		return "", nil, false
	}
	if reason != "" {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, action, "provider", fmt.Sprintf("%d", p.ID), p.Name, service.AuditDetail(map[string]any{"reason": reason}))
		}
		out := gin.H{"success": false, "reason": reason, "error": "no usable account in the plan pool"}
		for k, v := range base {
			out[k] = v
		}
		c.JSON(http.StatusOK, gin.H{"data": out})
		return "", nil, false
	}
	return key, a, true
}

// runProviderProbe makes the 1-token test call with apiKey and writes the
// probe response. A pool probe (acct != nil) sends the account's effective
// header policy and names the account it used; it is a direct adapter call,
// so it counts against no local quota window and binds no session.
func (h *ProviderHandler) runProviderProbe(c *gin.Context, p *model.Provider, row *model.Provider, apiKey string, acct *model.ProviderAccount, modelName string) {
	prov, err := provider.NewFromModel(row, 10*time.Second)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "error": "unsupported provider type: " + p.AdapterType}})
		return
	}
	ctx := c.Request.Context()
	if acct != nil {
		if policy, _ := provider.ParseUpstreamHeaderPolicy(p.ExtraConfig, acct.ExtraHeaders); policy != nil {
			ctx = provider.ContextWithUpstreamHeaders(ctx, policy)
		}
	}
	if modelName == "" {
		modelName = "test"
	}
	maxTokens := 1
	start := time.Now()
	resp, err := prov.Chat(ctx, &domain.OpenAIRequest{
		Model: modelName, MaxTokens: &maxTokens,
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
	}, apiKey)
	latency := time.Since(start).Milliseconds()

	var out gin.H
	targetType, targetID, targetName := "provider", fmt.Sprintf("%d", p.ID), p.Name
	if acct != nil {
		targetType, targetID, targetName = "provider_account", fmt.Sprintf("%d", acct.ID), acct.Name
	}
	if err != nil {
		slog.Error("provider test failed", "error", err, "provider_id", p.ID, "account_id", accountIDOf(acct))
		if h.auditSvc != nil {
			/* 连通失败落真实失败状态（此前 success+success:false 让失败 KPI/快速标签漏计） */
			h.auditSvc.LogFailure(c, "provider:test", targetType, targetID, targetName, service.AuditDetail(map[string]any{"provider_id": p.ID, "success": false, "model": modelName, "latency_ms": latency}))
		}
		out = gin.H{"success": false, "error": "connection failed", "latency_ms": latency}
	} else {
		if h.auditSvc != nil {
			h.auditSvc.LogFromContext(c, "provider:test", targetType, targetID, targetName, service.AuditDetail(map[string]any{"provider_id": p.ID, "success": true, "model": modelName, "latency_ms": latency}))
		}
		h.logTestUsage(p, modelName, resp, latency, GetOrgID(c), accountIDOf(acct), middleware.UsageAttribution(c))
		out = gin.H{"success": true, "status": http.StatusOK, "latency_ms": latency, "model": resp.Model}
	}
	if acct != nil {
		out["account"] = accountProbeView(acct)
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

func accountIDOf(a *model.ProviderAccount) int64 {
	if a == nil {
		return 0
	}
	return a.ID
}
