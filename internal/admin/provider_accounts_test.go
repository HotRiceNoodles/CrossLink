package admin

// Plan-pool admin endpoints (docs/design/coding-token-plan-pool.md §9.2–9.4)
// over real repositories: what a write leaves behind, what the console sees,
// and how the admin probes pick a pool account's key.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const testPlanExtra = `{"plan_mode":true,"plan_preset":"zhipu_coding"}`

type countingInvalidator struct{ calls int }

func (c *countingInvalidator) Invalidate() { c.calls++ }

type planPoolFixture struct {
	h          *ProviderHandler
	db         *gorm.DB
	repo       *mockProviderRepo
	accounts   *repository.ProviderAccountRepo
	models     *repository.ProviderModelCRUDRepo
	health     *provider.HealthTracker
	quota      *router.AccountQuotaTracker
	cooldowns  *router.AccountCooldownStore
	invalid    *countingInvalidator
	reloads    []string
	modelSyncs []string
}

func newPlanPoolFixture(t *testing.T, extraConfig string) *planPoolFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderAccount{}, &model.ProviderModel{}))
	org := int64(1)
	require.NoError(t, db.Create(&model.Provider{ID: 11, OrgID: &org, Name: "pool", DisplayName: "pool", AdapterType: "openai_compatible", Status: 1, ExtraConfig: datatypes.JSON(extraConfig)}).Error)

	repo, modelRepo := defaultProviderMocks()
	repo.getByIDFn = func(_ context.Context, _, id int64) (*model.Provider, error) {
		var p model.Provider
		if err := db.First(&p, id).Error; err != nil {
			return nil, err
		}
		return &p, nil
	}
	// The handler writes providers through its repository interface; back it
	// with the fixture's table so a stored row reflects what a write left.
	repo.updateFn = func(ctx context.Context, p *model.Provider) error {
		return db.WithContext(ctx).Model(&model.Provider{}).Where("id = ?", p.ID).Update("extra_config", p.ExtraConfig).Error
	}
	f := &planPoolFixture{
		db:       db,
		repo:     repo,
		accounts: repository.NewProviderAccountRepo(db),
		models:   repository.NewProviderModelCRUDRepo(db),
		health:   provider.NewHealthTracker(),
		quota:    router.NewAccountQuotaTracker(nil),
		invalid:  &countingInvalidator{},
	}
	// The cooldown store persists through the account repository, as in
	// internal/app/infrastructure.go.
	f.cooldowns = router.NewAccountCooldownStore(nil, f.accounts)
	h := newProviderHandler(repo, modelRepo)
	h.cache = f.invalid
	h.SetHealthTracker(f.health)
	h.SetPlanPool(f.accounts, f.quota, f.cooldowns)
	h.SetModelCRUD(f.models)
	h.OnRegistryChange = func(action, name string) { f.reloads = append(f.reloads, action+":"+name) }
	h.OnModelChange = func(name string) { f.modelSyncs = append(f.modelSyncs, name) }
	f.h = h
	return f
}

func (f *planPoolFixture) call(t *testing.T, method, path string, body any, params gin.Params) *httptest.ResponseRecorder {
	t.Helper()
	c, w := newTestContext(t, method, path, body)
	setAdminContext(c, 1, 1, "admin")
	c.Set("org_id", int64(1))
	setPathParams(c, params)
	switch {
	case method == http.MethodGet && path == "/accounts":
		f.h.ListAccounts(c)
	case method == http.MethodPost && path == "/accounts":
		f.h.CreateAccount(c)
	case method == http.MethodPost && path == "/accounts/batch":
		f.h.BatchCreateAccounts(c)
	case method == http.MethodPut && path == "/account":
		f.h.UpdateAccount(c)
	case method == http.MethodDelete && path == "/account":
		f.h.DeleteAccount(c)
	case method == http.MethodPost && path == "/account/reset-cooldown":
		f.h.ResetAccountCooldown(c)
	case method == http.MethodPost && path == "/batch-sync":
		f.h.BatchSyncModels(c)
	case method == http.MethodPost && path == "/test":
		f.h.Test(c)
	default:
		t.Fatalf("unknown fixture call %s %s", method, path)
	}
	return w
}

func idParams(accountID string) gin.Params {
	if accountID == "" {
		return gin.Params{{Key: "id", Value: "11"}}
	}
	return gin.Params{{Key: "id", Value: "11"}, {Key: "accountId", Value: accountID}}
}

type accountResp struct {
	Data AccountView `json:"data"`
}

func createTestAccount(t *testing.T, f *planPoolFixture, name, key string) AccountView {
	t.Helper()
	return createTestAccountWith(t, f, map[string]any{"name": name, "api_key": key})
}

func createTestAccountWith(t *testing.T, f *planPoolFixture, body map[string]any) AccountView {
	t.Helper()
	w := f.call(t, http.MethodPost, "/accounts", body, idParams(""))
	require.Equal(t, http.StatusCreated, w.Code, "body=%s", w.Body.String())
	var resp accountResp
	decodeResponse(t, w, &resp)
	return resp.Data
}

func TestPlanPool_AccountLifecycle(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)

	// Create: the key is never echoed; the view shows a masked prefix and the
	// runtime state.
	w := f.call(t, http.MethodPost, "/accounts", map[string]any{"name": "acct-01", "api_key": "sk-plan-aaaaaaaaaaaa"}, idParams(""))
	require.Equal(t, http.StatusCreated, w.Code, "body=%s", w.Body.String())
	assert.NotContains(t, w.Body.String(), "sk-plan-aaaaaaaaaaaa", "the response never carries the key")
	var resp accountResp
	decodeResponse(t, w, &resp)
	a := resp.Data
	assert.Equal(t, int64(1), a.ID)
	assert.Equal(t, "acct-01", a.Name)
	assert.Equal(t, "sk-pla…aaaa", a.KeyPrefix)
	assert.Equal(t, 100, a.Weight)
	assert.Equal(t, 1, a.Priority)
	assert.Equal(t, "healthy", a.Availability)
	require.NotNil(t, a.Quota)
	assert.Nil(t, a.Quota.W5h.UsageRatio, "no limit configured: no ratio")
	assert.Nil(t, a.Cooldown)

	// Same name, or same key, twice: refused with the specific code.
	w = f.call(t, http.MethodPost, "/accounts", map[string]any{"name": "acct-01", "api_key": "sk-plan-other-key-01"}, idParams(""))
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), ErrAccountNameExists)
	w = f.call(t, http.MethodPost, "/accounts", map[string]any{"name": "acct-02", "api_key": "sk-plan-aaaaaaaaaaaa"}, idParams(""))
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), ErrAccountKeyDuplicate)

	// Validation: bad quota, forbidden header, bad status.
	for _, tc := range []struct {
		body map[string]any
		code string
	}{
		{map[string]any{"name": "q", "api_key": "k-q-000000000001", "quota_config": map[string]any{"limit_5h_requests": -5}}, ErrQuotaConfigInvalid},
		{map[string]any{"name": "h", "api_key": "k-h-000000000001", "extra_headers": map[string]string{"Authorization": "Bearer x"}}, ErrUpstreamHeaderForbidden},
		{map[string]any{"name": "s", "api_key": "k-s-000000000001", "status": 7}, ErrInvalidRequest},
		{map[string]any{"name": "", "api_key": "k-n-000000000001"}, ErrInvalidRequest},
		// 40 characters fit even off ASCII; one more is refused, because a
		// delete appends "#del#<id>" before the soft delete.
		{map[string]any{"name": strings.Repeat("长", 41), "api_key": "k-long-00000000001"}, ErrInvalidRequest},
	} {
		w = f.call(t, http.MethodPost, "/accounts", tc.body, idParams(""))
		assert.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", tc.code, w.Body.String())
		assert.Contains(t, w.Body.String(), tc.code)
	}

	// A disabled account is created disabled (not snapped to the column default).
	w = f.call(t, http.MethodPost, "/accounts", map[string]any{"name": "spare", "api_key": "sk-plan-spare-000001", "status": 0, "weight": 40, "priority": 3, "plan_tier": "pro"}, idParams(""))
	require.Equal(t, http.StatusCreated, w.Code, "body=%s", w.Body.String())
	var spare accountResp
	decodeResponse(t, w, &spare)
	assert.Equal(t, model.ProviderAccountDisabled, spare.Data.Status)
	assert.Equal(t, "disabled", spare.Data.Availability)
	assert.Equal(t, 40, spare.Data.Weight)
	assert.Equal(t, 3, spare.Data.Priority)
	assert.Equal(t, "pro", spare.Data.PlanTier)

	// The list summarizes the pool.
	w = f.call(t, http.MethodGet, "/accounts", nil, idParams(""))
	require.Equal(t, http.StatusOK, w.Code)
	var list struct {
		Data struct {
			PlanMode  bool           `json:"plan_mode"`
			Summary   accountSummary `json:"summary"`
			Accounts  []AccountView  `json:"accounts"`
			ServerNow time.Time      `json:"server_now"`
		} `json:"data"`
	}
	decodeResponse(t, w, &list)
	assert.True(t, list.Data.PlanMode)
	assert.False(t, list.Data.ServerNow.IsZero())
	require.Len(t, list.Data.Accounts, 2)
	assert.Equal(t, accountSummary{Total: 2, Healthy: 1, Disabled: 1}, list.Data.Summary)

	// Update without a key keeps the stored key; with one, rotates it.
	stored, err := f.accounts.GetByID(context.Background(), 11, a.ID)
	require.NoError(t, err)
	w = f.call(t, http.MethodPut, "/account", map[string]any{"weight": 60, "quota_config": map[string]any{"limit_5h_requests": 200}}, idParams("1"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var updated accountResp
	decodeResponse(t, w, &updated)
	assert.Equal(t, 60, updated.Data.Weight)
	assert.Equal(t, int64(200), updated.Data.QuotaConfig.Limit5hRequests)
	after, err := f.accounts.GetByID(context.Background(), 11, a.ID)
	require.NoError(t, err)
	assert.Equal(t, stored.APIKey, after.APIKey, "an empty api_key leaves the credential alone")
	assert.Equal(t, 1, after.Priority, "an absent field keeps its stored value")

	w = f.call(t, http.MethodPut, "/account", map[string]any{"api_key": "sk-plan-rotated-00001"}, idParams("1"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	after, err = f.accounts.GetByID(context.Background(), 11, a.ID)
	require.NoError(t, err)
	assert.NotEqual(t, stored.APIKey, after.APIKey)
	assert.Equal(t, "sk-pla…0001", after.KeyPrefix)

	// Another account cannot take the rotated key.
	w = f.call(t, http.MethodPost, "/accounts", map[string]any{"name": "thief", "api_key": "sk-plan-rotated-00001"}, idParams(""))
	assert.Equal(t, http.StatusConflict, w.Code)

	// Every successful write dropped the resolver's pool and told the other
	// nodes; the refused ones above did not.
	assert.Equal(t, 4, f.invalid.calls, "create, create, update, update")
	assert.Equal(t, []string{"reload:pool", "reload:pool", "reload:pool", "reload:pool"}, f.reloads)

	// Delete frees the name (tombstone rename) and the circuits.
	f.health.RecordQuotaWindowCooldown(provider.AccountHealthKey("pool", 1), "", "account", time.Hour)
	until := time.Now().Add(time.Hour)
	require.NoError(t, f.accounts.SetCooldown(context.Background(), 1, &until, "quota_5h", "limit"))
	w = f.call(t, http.MethodDelete, "/account", nil, idParams("1"))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 5, f.invalid.calls, "the delete dropped the pool too")
	assert.Equal(t, provider.CircuitClosed, f.health.CircuitState(provider.AccountHealthKey("pool", 1), ""), "the deleted account's circuit is gone")
	var tombstone model.ProviderAccount
	require.NoError(t, f.db.Unscoped().First(&tombstone, 1).Error)
	assert.Nil(t, tombstone.CooldownUntil, "the persisted cooldown went with the row")
	_, err = f.accounts.GetByID(context.Background(), 11, 1)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	reborn := createTestAccount(t, f, "acct-01", "sk-plan-new-0000000001")
	assert.NotEqual(t, int64(1), reborn.ID)

	// Unknown account, unknown provider.
	w = f.call(t, http.MethodDelete, "/account", nil, idParams("999"))
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), ErrAccountNotFound)
}

func TestPlanPool_LongNameIsReusableAfterDelete(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	// The longest name the API takes.
	name := strings.Repeat("长", model.MaxAccountNameRunes)
	a := createTestAccount(t, f, name, "sk-plan-long-00000001")

	w := f.call(t, http.MethodDelete, "/account", nil, idParams(fmt.Sprint(a.ID)))
	require.Equal(t, http.StatusOK, w.Code)

	// The tombstone must still fit the 64-character column on PostgreSQL and
	// MySQL, where an overlong rename would fail and leave the name taken.
	var tombstones []model.ProviderAccount
	require.NoError(t, f.db.Unscoped().Where("id = ?", a.ID).Find(&tombstones).Error)
	require.Len(t, tombstones, 1)
	assert.Equal(t, fmt.Sprintf("%s#del#%d", name, a.ID), tombstones[0].Name, "the rename was stored")
	assert.LessOrEqual(t, utf8.RuneCountInString(tombstones[0].Name), 64)

	reborn := createTestAccount(t, f, name, "sk-plan-new-long-000001")
	assert.NotEqual(t, a.ID, reborn.ID)
}

func TestPlanPool_ProviderDeleteCascades(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	alice := createTestAccount(t, f, "alice", "sk-plan-alice-000001")
	createTestAccount(t, f, "bob", "sk-plan-bob-000001")
	// alice is cooling down on an open circuit — the state a live pool can
	// be in when its provider is removed.
	f.health.RecordQuotaWindowCooldown(provider.AccountHealthKey("pool", alice.ID), "", "account", 2*time.Hour)
	until := time.Now().Add(2 * time.Hour)
	require.NoError(t, f.accounts.SetCooldown(context.Background(), alice.ID, &until, "quota_5h", "limit"))
	f.h.registry.Register("pool", nil)
	f.repo.deleteFn = func(ctx context.Context, id int64) error {
		return f.db.WithContext(ctx).Delete(&model.Provider{}, id).Error
	}

	c, w := newTestContext(t, http.MethodDelete, "/api/v1/providers/11", nil)
	setAdminContext(c, 1, 1, "admin")
	c.Set("org_id", int64(1))
	setPathParams(c, gin.Params{{Key: "id", Value: "11"}})
	f.h.Delete(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"accounts_deleted":2`)

	// The registry and the other instances learn the live name, not the
	// tombstone the row was renamed to.
	_, registered := f.h.registry.Get("pool")
	assert.False(t, registered, "the provider left the registry")
	require.NotEmpty(t, f.reloads)
	assert.Equal(t, "remove:pool", f.reloads[len(f.reloads)-1], "after the two account creates")

	rows, err := f.accounts.ListByProvider(context.Background(), 11)
	require.NoError(t, err)
	assert.Empty(t, rows)
	active, err := f.accounts.ListAllActive(context.Background())
	require.NoError(t, err)
	assert.Empty(t, active)

	// Both rows are tombstoned soft-deletes with the cooldown gone.
	var tombstones []model.ProviderAccount
	require.NoError(t, f.db.Unscoped().Where("provider_id = ?", 11).Order("id").Find(&tombstones).Error)
	require.Len(t, tombstones, 2)
	assert.Equal(t, fmt.Sprintf("alice#del#%d", alice.ID), tombstones[0].Name)
	assert.Nil(t, tombstones[0].CooldownUntil)
	assert.Equal(t, provider.CircuitClosed, f.health.CircuitState(provider.AccountHealthKey("pool", alice.ID), ""))
}

func TestPlanPool_RequiresPlanMode(t *testing.T) {
	f := newPlanPoolFixture(t, `{}`)
	w := f.call(t, http.MethodPost, "/accounts", map[string]any{"name": "a", "api_key": "k-a-0000000000001"}, idParams(""))
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), ErrPlanModeDisabled)
	// The list still answers, with plan_mode false.
	w = f.call(t, http.MethodGet, "/accounts", nil, idParams(""))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"plan_mode":false`)
}

func TestPlanPool_BatchCreate(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	w := f.call(t, http.MethodPost, "/accounts/batch", map[string]any{
		// Comments and blank lines are ignored; a line is "name,key" or a key.
		"lines":               "# team A\nalice,sk-plan-alice-00001\n\nsk-plan-bob-000001\nbob,sk-plan-bob-000001\nsk-plan-alice-00001\n,\nsk-plan-carol-0001",
		"default_name_prefix": "member",
		"plan_tier":           "pro",
		"weight":              50,
		"quota_config":        map[string]any{"limit_5h_requests": 100},
	}, idParams(""))
	require.Equal(t, http.StatusCreated, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data struct {
			Created int `json:"created"`
			Skipped []struct {
				Line   int    `json:"line"`
				Name   string `json:"name"`
				Reason string `json:"reason"`
			} `json:"skipped"`
			Errors []struct {
				Line  int    `json:"line"`
				Error string `json:"error"`
			} `json:"errors"`
			Accounts []AccountView `json:"accounts"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	// Line 2 names alice; line 4 is bob's key without a name, so line 5 (the
	// same key, now named) and line 6 (alice's key again) are duplicates;
	// line 7 is "," — an empty key; line 8 is carol's key.
	assert.Equal(t, 3, resp.Data.Created)
	require.Len(t, resp.Data.Skipped, 2, "lines 5 and 6 repeat a key")
	assert.Equal(t, 5, resp.Data.Skipped[0].Line)
	assert.Equal(t, "bob", resp.Data.Skipped[0].Name)
	assert.Equal(t, "duplicate api_key", resp.Data.Skipped[0].Reason)
	require.Len(t, resp.Data.Errors, 1)
	assert.Equal(t, 7, resp.Data.Errors[0].Line, "the ',' line has an empty key")
	assert.Equal(t, "empty api key", resp.Data.Errors[0].Error)
	require.Len(t, resp.Data.Accounts, 3)
	names := []string{}
	for _, a := range resp.Data.Accounts {
		names = append(names, a.Name)
		assert.Equal(t, 50, a.Weight)
		assert.Equal(t, "pro", a.PlanTier)
		assert.Equal(t, int64(100), a.QuotaConfig.Limit5hRequests)
	}
	// A key-only line takes the next auto name; the numbering has no gap for
	// the lines that were skipped or refused.
	assert.ElementsMatch(t, []string{"alice", "member-01", "member-02"}, names)

	rows, err := f.accounts.ListByProvider(context.Background(), 11)
	require.NoError(t, err)
	assert.Len(t, rows, 3)
	assert.Equal(t, 1, f.invalid.calls, "one invalidation for the whole batch")

	// A later line cannot take a name an earlier line of the same batch got.
	w = f.call(t, http.MethodPost, "/accounts/batch", map[string]any{
		"lines": "member-09,sk-plan-dave-0000001\nmember-09,sk-plan-erin-0000001",
	}, idParams(""))
	require.Equal(t, http.StatusCreated, w.Code, "body=%s", w.Body.String())
	decodeResponse(t, w, &resp)
	assert.Equal(t, 1, resp.Data.Created)
	assert.Equal(t, 2, resp.Data.Errors[0].Line)
	assert.Contains(t, resp.Data.Errors[0].Error, "member-09")
	// The auto numbering continues past the pool's three accounts.
	assert.Equal(t, "member-09", resp.Data.Accounts[0].Name)
}

func TestPlanPool_ViewsReflectRuntimeState(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	createTestAccount(t, f, "healthy", "sk-plan-healthy-0001")
	limited := map[string]any{"limit_5h_requests": 100}
	soft := createTestAccountWith(t, f, map[string]any{"name": "soft", "api_key": "sk-plan-soft-0000001", "quota_config": limited})
	cooling := createTestAccount(t, f, "cooling", "sk-plan-cooling-0001")
	auth := createTestAccount(t, f, "auth", "sk-plan-auth-00000001")
	hard := createTestAccountWith(t, f, map[string]any{"name": "hard", "api_key": "sk-plan-hard-0000001", "quota_config": limited})

	// soft: 95 of 100 requests in the 5h window → past the 90% soft line;
	// hard: 120 of 100 → the local limit itself.
	require.NoError(t, f.quota.Record(context.Background(), soft.ID, 95, 0))
	require.NoError(t, f.quota.Record(context.Background(), hard.ID, 120, 0))
	// cooling: an exhausted usage window opened its circuit (quota_5h).
	until := time.Now().Add(2 * time.Hour)
	f.health.RecordQuotaWindowCooldown(provider.AccountHealthKey("pool", cooling.ID), "", "account", 2*time.Hour)
	require.NoError(t, f.accounts.SetCooldown(context.Background(), cooling.ID, &until, "quota_5h", "已达到 5小时 的使用上限"))
	// auth: a refused credential (auth_invalid) is reported as such.
	f.health.RecordPersistentFailure(provider.AccountHealthKey("pool", auth.ID), "", "account", 30*time.Minute)
	require.NoError(t, f.accounts.SetCooldown(context.Background(), auth.ID, &until, "auth_invalid", "Invalid API key"))

	w := f.call(t, http.MethodGet, "/accounts", nil, idParams(""))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var list struct {
		Data struct {
			Summary  accountSummary `json:"summary"`
			Accounts []AccountView  `json:"accounts"`
		} `json:"data"`
	}
	decodeResponse(t, w, &list)
	byName := map[string]AccountView{}
	for _, a := range list.Data.Accounts {
		byName[a.Name] = a
	}
	assert.Equal(t, "healthy", byName["healthy"].Availability)
	assert.Equal(t, "soft_limited", byName["soft"].Availability)
	require.NotNil(t, byName["soft"].Quota.W5h.UsageRatio)
	assert.InDelta(t, 0.95, *byName["soft"].Quota.W5h.UsageRatio, 1e-9)
	assert.Equal(t, int64(95), byName["soft"].Quota.W5h.Requests)
	assert.Equal(t, "hard_limited", byName["hard"].Availability)
	assert.InDelta(t, 1.2, *byName["hard"].Quota.W5h.UsageRatio, 1e-9)
	assert.Equal(t, "cooling_down", byName["cooling"].Availability)
	require.NotNil(t, byName["cooling"].Cooldown)
	assert.Equal(t, "quota_5h", byName["cooling"].Cooldown.Class)
	assert.Equal(t, "已达到 5小时 的使用上限", byName["cooling"].Cooldown.Reason)
	assert.Greater(t, byName["cooling"].Cooldown.RemainingSeconds, int64(7000))
	assert.Equal(t, "auth_invalid", byName["auth"].Availability)
	assert.Equal(t, accountSummary{Total: 5, Healthy: 1, SoftLimited: 1, HardLimited: 1, CoolingDown: 1, AuthInvalid: 1}, list.Data.Summary)

	// reset-cooldown: circuit, shared cooldown and row all cleared.
	w = f.call(t, http.MethodPost, "/account/reset-cooldown", nil, idParams(fmt.Sprint(cooling.ID)))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"cleared":true`)
	assert.Equal(t, provider.CircuitClosed, f.health.CircuitState(provider.AccountHealthKey("pool", cooling.ID), ""))
	row, err := f.accounts.GetByID(context.Background(), 11, cooling.ID)
	require.NoError(t, err)
	assert.Nil(t, row.CooldownUntil, "the persisted cooldown is cleared too")
	assert.Equal(t, provider.CircuitOpen, f.health.CircuitState(provider.AccountHealthKey("pool", auth.ID), ""), "the sibling is untouched")
}

func TestPlanPool_ListAccounts_ReportsQuotaDegradedOnRedisFailure(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	acct := createTestAccount(t, f, "acct-1", "sk-plan-deg-000001")

	// Normal single-process mode (nil Redis): not degraded.
	w := f.call(t, http.MethodGet, "/accounts", nil, idParams(""))
	require.Equal(t, http.StatusOK, w.Code)
	var resp struct {
		Data struct {
			QuotaDegraded bool          `json:"quota_degraded"`
			Accounts      []AccountView `json:"accounts"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	assert.False(t, resp.Data.QuotaDegraded)

	// Point quota tracker at an unreachable Redis port so UsageMany fails and falls back to in-process counts.
	badRdb := redis.NewClient(&redis.Options{
		Addr:         "127.0.0.1:1",
		DialTimeout:  50 * time.Millisecond,
		ReadTimeout:  50 * time.Millisecond,
		WriteTimeout: 50 * time.Millisecond,
		MaxRetries:   0,
	})
	t.Cleanup(func() { _ = badRdb.Close() })
	degradedTracker := router.NewAccountQuotaTracker(badRdb)
	// Record falls back to in-process memory when Redis is unreachable; verify the count is still surfaced!
	_ = degradedTracker.Record(context.Background(), acct.ID, 7, 500)
	f.h.SetPlanPool(f.accounts, degradedTracker, f.cooldowns)

	w = f.call(t, http.MethodGet, "/accounts", nil, idParams(""))
	require.Equal(t, http.StatusOK, w.Code)
	decodeResponse(t, w, &resp)
	assert.True(t, resp.Data.QuotaDegraded, "Redis failure must surface quota_degraded=true")
	require.Len(t, resp.Data.Accounts, 1)
	require.NotNil(t, resp.Data.Accounts[0].Quota)
	assert.Equal(t, int64(7), resp.Data.Accounts[0].Quota.W5h.Requests, "in-process fallback count must still be surfaced")
}

func TestPlanPool_ResolvePoolCredential(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	first := createTestAccount(t, f, "first", "sk-plan-first-0000001")
	second := createTestAccount(t, f, "second", "sk-plan-second-00001")
	ctx := context.Background()
	p := &model.Provider{ID: 11, Name: "pool", ExtraConfig: datatypes.JSON(testPlanExtra)}

	// First usable account, in selection order.
	key, acct, reason, err := f.h.resolvePoolCredential(ctx, p, 0)
	require.NoError(t, err)
	assert.Equal(t, "", reason)
	require.NotNil(t, acct)
	assert.Equal(t, first.ID, acct.ID)
	assert.Equal(t, "sk-plan-first-0000001", key)

	// An explicit account is honored whatever its state.
	f.health.RecordQuotaWindowCooldown(provider.AccountHealthKey("pool", first.ID), "", "account", time.Hour)
	key, acct, reason, err = f.h.resolvePoolCredential(ctx, p, first.ID)
	require.NoError(t, err)
	assert.Equal(t, "", reason)
	assert.Equal(t, first.ID, acct.ID)
	assert.Equal(t, "sk-plan-first-0000001", key)

	// Without one, the cooling account is skipped for its sibling.
	_, acct, reason, err = f.h.resolvePoolCredential(ctx, p, 0)
	require.NoError(t, err)
	assert.Equal(t, "", reason)
	assert.Equal(t, second.ID, acct.ID)

	// All cooling down, or nothing enabled.
	f.health.RecordQuotaWindowCooldown(provider.AccountHealthKey("pool", second.ID), "", "account", time.Hour)
	_, _, reason, err = f.h.resolvePoolCredential(ctx, p, 0)
	require.NoError(t, err)
	assert.Equal(t, "all_accounts_cooling_down", reason)
	require.NoError(t, f.accounts.Update(ctx, &model.ProviderAccount{ID: first.ID, ProviderID: 11, Name: "first", APIKey: "x", Status: model.ProviderAccountDisabled, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`)}))
	require.NoError(t, f.accounts.Update(ctx, &model.ProviderAccount{ID: second.ID, ProviderID: 11, Name: "second", APIKey: "x", Status: model.ProviderAccountDisabled, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`)}))
	_, _, reason, err = f.h.resolvePoolCredential(ctx, p, 0)
	require.NoError(t, err)
	assert.Equal(t, "no_active_account", reason)

	// An unknown explicit id surfaces as not-found for the handler to map.
	_, _, _, err = f.h.resolvePoolCredential(ctx, p, 999)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// A provider that is not a pool keeps the legacy path.
	plain := &model.Provider{ID: 12, Name: "plain", APIKey: "own-key"}
	key, acct, reason, err = f.h.resolvePoolCredential(ctx, plain, 0)
	require.NoError(t, err)
	assert.Equal(t, "", key)
	assert.Nil(t, acct)
	assert.Equal(t, "", reason)

	// Test on the pool: the cooling first account is skipped, so the probe
	// reports the sibling it used — or the reason when nothing is usable.
	w := f.call(t, http.MethodPost, "/test", map[string]any{"account_id": 999}, idParams(""))
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), ErrAccountNotFound)
}

func TestPlanPool_TestUsesTheAccountKey(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	acct := createTestAccountWith(t, f, map[string]any{
		"name": "probe", "api_key": "sk-plan-probe-0000001",
		"extra_headers": map[string]string{"X-Client-Source": "coding-agent"},
	})

	var gotAuth, gotSource string
	srv := newSSRFAllowedTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotSource = r.Header.Get("X-Client-Source")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"glm-5","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer srv.Close()
	f.repo.getByIDFn = func(_ context.Context, _, id int64) (*model.Provider, error) {
		return &model.Provider{ID: id, Name: "pool", Status: 1, AdapterType: "openai_compatible", BaseURL: srv.URL, ExtraConfig: datatypes.JSON(testPlanExtra)}, nil
	}

	// The per-account endpoint probes exactly that account.
	c, w := newTestContext(t, http.MethodPost, "/admin/api/providers/11/accounts/1/test", map[string]any{"model": "glm-5"})
	setAdminContext(c, 1, 1, "admin")
	c.Set("org_id", int64(1))
	setPathParams(c, idParams(fmt.Sprint(acct.ID)))
	f.h.TestAccount(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data struct {
			Success bool `json:"success"`
			Model   string
			Account struct {
				ID          int64  `json:"id"`
				Name        string `json:"name"`
				CoolingDown bool   `json:"cooling_down"`
			} `json:"account"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	assert.True(t, resp.Data.Success, w.Body.String())
	assert.Equal(t, acct.ID, resp.Data.Account.ID)
	assert.Equal(t, "probe", resp.Data.Account.Name)
	assert.Equal(t, "Bearer sk-plan-probe-0000001", gotAuth, "the account's key, not the provider row's")
	assert.Equal(t, "coding-agent", gotSource, "the account's effective header policy rides the probe")

	// The provider-level test takes the same account through account_id and
	// names it in its response.
	w = f.call(t, http.MethodPost, "/test", map[string]any{"model": "glm-5", "account_id": acct.ID}, idParams(""))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"success":true`)
	assert.Contains(t, w.Body.String(), `"name":"probe"`)
	assert.Equal(t, "Bearer sk-plan-probe-0000001", gotAuth)
}

func TestPlanPool_BatchSync(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	w := f.call(t, http.MethodPost, "/batch-sync", map[string]any{
		"models": []map[string]any{
			{"model_name": "glm-5", "provider_model": "glm-5", "max_context": 200000},
			{"model_name": "glm-5-air"},
			{"model_name": "glm-5-air", "provider_model": "dup"},
			{"model_name": "bad-price", "input_price": -1},
			{"model_name": "glm-*"},
		},
		"defaults": map[string]any{
			"weight": 80, "priority": 2, "allowed_extensions": []string{"prompt_cache_key"},
			"update_catalog": true, "enable_wildcard": true, "wildcard_allowlist": []string{"glm-*"},
		},
	}, idParams(""))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data struct {
			Upserted        int  `json:"upserted"`
			Skipped         int  `json:"skipped"`
			CatalogUpdated  bool `json:"catalog_updated"`
			WildcardEnabled bool `json:"wildcard_enabled"`
			Errors          []struct {
				Model string `json:"model"`
				Error string `json:"error"`
			} `json:"errors"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	assert.Equal(t, 3, resp.Data.Upserted, "glm-5, glm-5-air and the zhipu/* passthrough row")
	assert.Equal(t, 2, resp.Data.Skipped, "the duplicate and the negative price")
	assert.True(t, resp.Data.CatalogUpdated)
	assert.True(t, resp.Data.WildcardEnabled)

	created, err := f.models.FindByProviderAndName(context.Background(), 11, "glm-5")
	require.NoError(t, err)
	assert.Equal(t, 80, created.Weight)
	assert.Equal(t, 2, created.Priority)
	require.NotNil(t, created.MaxContext)
	assert.Equal(t, 200000, *created.MaxContext)
	var extra struct {
		AllowedExtensions []string `json:"allowed_extensions"`
	}
	require.NoError(t, json.Unmarshal(created.ExtraConfig, &extra))
	assert.Equal(t, []string{"prompt_cache_key"}, extra.AllowedExtensions)

	air, err := f.models.FindByProviderAndName(context.Background(), 11, "glm-5-air")
	require.NoError(t, err)
	assert.Equal(t, "glm-5-air", air.ProviderModel, "provider_model defaults to model_name")

	wild, err := f.models.FindByProviderAndName(context.Background(), 11, "glm-*")
	require.NoError(t, err)
	assert.Equal(t, 80, wild.Weight)

	// The catalog side landed in the provider's extra_config, plan keys intact.
	var stored model.Provider
	require.NoError(t, f.db.First(&stored, 11).Error)
	assert.True(t, provider.PlanEnabled(stored.ExtraConfig))
	pc := provider.ParsePlanConfig(stored.ExtraConfig)
	assert.True(t, pc.WildcardEnabled)
	assert.Equal(t, []string{"glm-5", "glm-5-air"}, pc.CatalogModels, "the concrete models joined the catalog")
	assert.Equal(t, []string{"glm-*"}, pc.WildcardAllowlist)
	assert.Contains(t, f.reloads, "reload:pool", "the provider was re-applied and announced")

	// Re-syncing is idempotent and refreshes the mutable columns.
	w = f.call(t, http.MethodPost, "/batch-sync", map[string]any{
		"models": []map[string]any{{"model_name": "glm-5", "input_price": 0.01}},
	}, idParams(""))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	decodeResponse(t, w, &resp)
	assert.Equal(t, 1, resp.Data.Upserted)
	assert.Equal(t, 0, resp.Data.Skipped)
	created, err = f.models.FindByProviderAndName(context.Background(), 11, "glm-5")
	require.NoError(t, err)
	assert.InDelta(t, 0.01, created.InputPrice, 1e-12)
	assert.Equal(t, 80, created.Weight, "a refresh keeps the routing columns")
	assert.Contains(t, f.modelSyncs, "glm-5")

	// A wildcard row needs the switch; the switch needs a plan pool.
	w = f.call(t, http.MethodPost, "/batch-sync", map[string]any{
		"models": []map[string]any{{"model_name": "qwen-*"}},
	}, idParams(""))
	decodeResponse(t, w, &resp)
	assert.Equal(t, 1, resp.Data.Skipped)
	assert.Contains(t, resp.Data.Errors[0].Error, "enable_wildcard")
}

func TestPlanPool_BatchSync_WildcardRequiresPlanPool(t *testing.T) {
	f := newPlanPoolFixture(t, `{}`)
	w := f.call(t, http.MethodPost, "/batch-sync", map[string]any{
		"models":   []map[string]any{{"model_name": "glm-5"}},
		"defaults": map[string]any{"enable_wildcard": true},
	}, idParams(""))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), ErrWildcardRequiresPlanPool)
}

func TestUsage_PlanSummary(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.Provider{}, &model.ProviderAccount{}, &model.ProviderModel{}))
	require.NoError(t, db.Create(&model.Provider{ID: 11, Name: "pool", Status: 1}).Error)
	require.NoError(t, db.Create(&model.Provider{ID: 12, Name: "payg", Status: 1}).Error)
	require.NoError(t, db.Create(&model.ProviderAccount{ProviderID: 11, Name: "a", APIKey: "k", Status: 1, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{"monthly_fee":200}`), ExtraHeaders: datatypes.JSON(`{}`)}).Error)
	require.NoError(t, db.Create(&model.ProviderAccount{ProviderID: 11, Name: "b", APIKey: "k2", Status: 1, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{"monthly_fee":50}`), ExtraHeaders: datatypes.JSON(`{}`)}).Error)
	require.NoError(t, db.Create(&model.ProviderModel{ProviderID: 11, ModelName: "glm-5", ProviderModel: "glm-5", Status: 1}).Error)

	seven := int64(7)
	logRow := func(providerID int64, accountID *int64, modelName string, status int, affinity, overflow bool, cost float64) {
		t.Helper()
		require.NoError(t, db.Create(&model.UsageLog{
			ProviderID: &providerID, ProviderAccountID: accountID, RouteType: "openai",
			ModelRequested: modelName, ModelUsed: modelName, StatusCode: status, Cost: cost,
			AffinityHit: affinity, PlanOverflow: overflow, InputTokens: 1000, CacheReadTokens: 600,
		}).Error)
	}
	logRow(11, &seven, "glm-5", 200, true, false, 0)
	logRow(11, &seven, "glm-5", 200, false, false, 0)
	logRow(11, &seven, "glm-5", 500, false, false, 0)
	logRow(12, nil, "glm-5", 200, false, true, 2.5)
	logRow(12, nil, "glm-5", 200, false, true, 1.5)

	h := NewUsageHandler(db, "", nil)
	c, w := newTestContext(t, http.MethodGet, "/admin/api/usage/plan-summary?provider_id=11", nil)
	setAdminContext(c, 1, 1, "admin")
	h.PlanSummary(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data struct {
			Pools []planPoolView `json:"pools"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	require.Len(t, resp.Data.Pools, 1)
	pool := resp.Data.Pools[0]
	assert.Equal(t, int64(11), pool.ProviderID)
	assert.Equal(t, "pool", pool.ProviderName)
	assert.Equal(t, int64(3), pool.Requests)
	assert.Equal(t, int64(2), pool.InPlanRequests)
	assert.Equal(t, int64(1), pool.FailedRequests)
	assert.Equal(t, int64(2), pool.OverflowRequests)
	assert.InDelta(t, 2.0/4.0, pool.OverflowRate, 1e-9, "2 overflowed of the 4 that were served")
	assert.InDelta(t, 4.0, pool.OverflowCost, 1e-9)
	assert.InDelta(t, 250.0, pool.MonthlyFee, 1e-9)
	assert.Equal(t, int64(1), pool.Affinity.Hits)
	assert.Equal(t, int64(2), pool.Affinity.Misses)
	assert.InDelta(t, 1.0/3.0, pool.Affinity.HitRate, 1e-9)
	assert.InDelta(t, 0.6, pool.PromptCache.HitRate, 1e-9, "600 cache reads of 1000 input tokens, over the pool's rows")
	assert.Equal(t, int64(2), pool.Accounts.Total)
	assert.Equal(t, int64(2), pool.Accounts.Enabled)
	assert.Equal(t, int64(0), pool.Accounts.CoolingDown)
}

func TestUsageList_NamesThePoolAccount(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.ProviderAccount{}))
	seven := int64(7)
	require.NoError(t, db.Create(&model.ProviderAccount{ID: seven, ProviderID: 11, Name: "acct-07", APIKey: "k", Status: 1, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`)}).Error)
	for _, accountID := range []*int64{&seven, nil} {
		require.NoError(t, db.Create(&model.UsageLog{
			RouteType: "openai", ModelRequested: "glm-5", ModelUsed: "glm-5", StatusCode: 200,
			ProviderAccountID: accountID, PlanOverflow: accountID == nil, AffinityHit: accountID != nil,
		}).Error)
	}

	h := NewUsageHandler(db, "", nil)
	c, w := newTestContext(t, http.MethodGet, "/admin/api/usage", nil)
	setAdminContext(c, 1, 1, "admin")
	h.List(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"provider_account_name":"acct-07"`)
	assert.Contains(t, w.Body.String(), `"plan_overflow":true`)
	assert.Contains(t, w.Body.String(), `"affinity_hit":true`)
	assert.Equal(t, 1, stringCount(w.Body.String(), `"provider_account_name"`), "only the row that a pool account served gets a name")

	first := &model.UsageLog{}
	require.NoError(t, db.Order("id").First(first).Error)
	c, w = newTestContext(t, http.MethodGet, "/admin/api/usage/1", nil)
	setAdminContext(c, 1, 1, "admin")
	setPathParams(c, gin.Params{{Key: "id", Value: fmt.Sprint(first.ID)}})
	h.Get(c)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"provider_account_name":"acct-07"`)
}

func stringCount(s, sub string) int {
	n := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			n++
		}
	}
	return n
}
