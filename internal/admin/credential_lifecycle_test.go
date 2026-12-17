package admin

// The lifecycle fields of upstream credentials (migration 000140) on the
// provider and plan-pool account endpoints: what a write leaves behind, what
// an unrelated write must not touch, and what the console reads back.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func patchFrom(t *testing.T, body string) lifecyclePatch {
	t.Helper()
	var p lifecyclePatch
	require.NoError(t, json.Unmarshal([]byte(body), &p))
	return p
}

func TestLifecyclePatch_AbsentKeepsNullClears(t *testing.T) {
	expiry := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	period := 90
	rotated := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	fresh := model.CredentialLifecycle{
		ExpiresAt: &expiry, RotationPeriodDays: &period, RotatedAt: &rotated,
		ExpiryRemindedAt: &rotated, RotationRemindedAt: &rotated, RejectedRemindedAt: &rotated,
	}

	// Absent fields keep everything, including the reminder marks.
	kept := fresh
	require.NoError(t, patchFrom(t, `{"display_name":"x"}`).applyLifecycleTo(&kept))
	assert.Equal(t, fresh, kept, "a write that does not mention the lifecycle leaves it alone")

	// A changed expiry drops only its own reminder mark.
	soon := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	changed := fresh
	require.NoError(t, patchFrom(t, `{"expires_at":"2026-11-30"}`).applyLifecycleTo(&changed))
	require.NotNil(t, changed.ExpiresAt)
	assert.True(t, changed.ExpiresAt.Equal(soon))
	assert.Nil(t, changed.ExpiryRemindedAt, "a new expiry reminds again")
	assert.NotNil(t, changed.RotationRemindedAt, "the other marks stay")

	// The same value again keeps the mark.
	again := changed
	mark := rotated.Add(time.Hour)
	again.ExpiryRemindedAt = &mark
	require.NoError(t, patchFrom(t, `{"expires_at":"2026-11-30T00:00:00+00:00"}`).applyLifecycleTo(&again))
	assert.NotNil(t, again.ExpiryRemindedAt, "re-sending the stored expiry is not a change")

	// null and "" clear.
	cleared := fresh
	require.NoError(t, patchFrom(t, `{"expires_at":null,"rotation_period_days":null}`).applyLifecycleTo(&cleared))
	assert.Nil(t, cleared.ExpiresAt)
	assert.Nil(t, cleared.RotationPeriodDays)
	assert.NotNil(t, cleared.RotatedAt, "the rotation record is history and stays")
	require.NoError(t, patchFrom(t, `{"expires_at":""}`).applyLifecycleTo(&fresh))
	assert.Nil(t, fresh.ExpiresAt)

	// Date formats: a calendar date is midnight UTC; an offset is normalized.
	var p model.CredentialLifecycle
	require.NoError(t, patchFrom(t, `{"expires_at":"2026-12-31"}`).applyLifecycleTo(&p))
	assert.Equal(t, "2026-12-31T00:00:00Z", p.ExpiresAt.UTC().Format(time.RFC3339))
	require.NoError(t, patchFrom(t, `{"expires_at":"2026-12-31T08:00:00+08:00"}`).applyLifecycleTo(&p))
	assert.Equal(t, "2026-12-31T00:00:00Z", p.ExpiresAt.UTC().Format(time.RFC3339))

	// A cadence recorded on a never-rotated credential starts counting now.
	var anchored model.CredentialLifecycle
	before := time.Now().UTC()
	require.NoError(t, patchFrom(t, `{"rotation_period_days":30}`).applyLifecycleTo(&anchored))
	require.NotNil(t, anchored.RotatedAt)
	assert.False(t, anchored.RotatedAt.Before(before))
	require.NotNil(t, anchored.NextRotationAt())
	assert.Equal(t, anchored.RotatedAt.Add(30*24*time.Hour).Unix(), anchored.NextRotationAt().Unix())

	// Malformed values are refused, and refuse the whole write.
	for _, body := range []string{
		`{"expires_at":"soon"}`, `{"expires_at":20261231}`, `{"expires_at":{}}`,
		`{"rotation_period_days":0}`, `{"rotation_period_days":4000}`, `{"rotation_period_days":-1}`,
		`{"rotation_period_days":"90"}`, `{"rotation_period_days":1.5}`,
	} {
		target := fresh
		err := patchFrom(t, body).applyLifecycleTo(&target)
		require.ErrorIs(t, err, errLifecycleInput, body)
		assert.Equal(t, fresh, target, "%s: nothing is half-applied", body)
	}
}

// providerPut drives PUT /providers/:id against a handler whose stored row is
// stored and whose write is captured in saved.
func providerPut(t *testing.T, stored *model.Provider, body map[string]any) (*model.Provider, *httptest.ResponseRecorder) {
	t.Helper()
	repo, _ := defaultProviderMocks()
	repo.getByIDFn = func(_ context.Context, _, _ int64) (*model.Provider, error) {
		row := *stored
		return &row, nil
	}
	var saved *model.Provider
	repo.updateFn = func(_ context.Context, p *model.Provider) error {
		saved = p
		return nil
	}
	h := newProviderHandler(repo, nil)
	c, w := newTestContext(t, http.MethodPut, "/api/v1/providers/1", body)
	setAdminContext(c, 1, 1, "admin")
	setPathParams(c, gin.Params{{Key: "id", Value: "1"}})
	h.Update(c)
	return saved, w
}

func TestProviderHandler_LifecycleFields(t *testing.T) {
	until := time.Now().Add(time.Hour).UTC()
	used := time.Now().Add(-time.Minute).UTC()
	oldRotation := time.Now().Add(-48 * time.Hour).UTC()
	stored := &model.Provider{ID: 1, Name: "test-provider", Status: 1, AdapterType: "openai_compatible", APIKey: "enc://current", DisplayName: "Old name",
		CredentialLifecycle: model.CredentialLifecycle{PrevAPIKey: "enc://previous", PrevKeyUntil: &until, PrevKeyUsedAt: &used, RotatedAt: &oldRotation}}

	saved, w := providerPut(t, stored, map[string]any{"display_name": "Renamed", "expires_at": "2026-12-31", "rotation_period_days": 90})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.NotNil(t, saved)
	assert.Equal(t, "Renamed", saved.DisplayName)
	require.NotNil(t, saved.ExpiresAt)
	assert.Equal(t, "2026-12-31T00:00:00Z", saved.ExpiresAt.UTC().Format(time.RFC3339))
	require.NotNil(t, saved.RotationPeriodDays)
	assert.Equal(t, 90, *saved.RotationPeriodDays)
	assert.True(t, saved.RotatedAt.Equal(oldRotation), "the rotation record is history: setting a cadence does not move it")
	require.NotNil(t, saved.NextRotationAt())
	// A cadence on a credential last rotated two days ago is due 88 days out.
	assert.Equal(t, oldRotation.Add(90*24*time.Hour).Unix(), saved.NextRotationAt().Unix())
	assert.Equal(t, "enc://previous", saved.PrevAPIKey, "an unrelated write keeps the grace window")

	var resp struct {
		Data map[string]any `json:"data"`
	}
	decodeResponse(t, w, &resp)
	assert.Equal(t, true, resp.Data["prev_key_active"])
	assert.Equal(t, until.Format(time.RFC3339Nano), resp.Data["prev_key_until"])
	assert.Equal(t, used.Format(time.RFC3339Nano), resp.Data["prev_key_used_at"])
	assert.Equal(t, oldRotation.Add(90*24*time.Hour).UTC().Format(time.RFC3339Nano), resp.Data["next_rotation_at"])
	assert.Equal(t, float64(90), resp.Data["rotation_period_days"])
	assert.NotContains(t, w.Body.String(), "enc://previous", "the previous key is never echoed")
	assert.NotContains(t, w.Body.String(), "enc://current")

	// Clearing the cadence leaves the rotation record.
	saved, w = providerPut(t, saved, map[string]any{"rotation_period_days": nil})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Nil(t, saved.RotationPeriodDays)
	assert.Nil(t, saved.NextRotationAt())
	require.NotNil(t, saved.RotatedAt)
	decodeResponse(t, w, &resp)
	assert.Nil(t, resp.Data["next_rotation_at"])

	// Invalid values refuse the whole write.
	for _, body := range []map[string]any{
		{"rotation_period_days": 0},
		{"rotation_period_days": 4000},
		{"expires_at": "soon"},
	} {
		_, w = providerPut(t, saved, body)
		assert.Equal(t, http.StatusBadRequest, w.Code, "%v: %s", body, w.Body.String())
		assert.Contains(t, w.Body.String(), ErrInvalidRequest)
	}

	// A direct key replacement ends the grace window and records the moment.
	saved, w = providerPut(t, stored, map[string]any{"api_key": "brand-new-key"})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, "brand-new-key", saved.APIKey, "no encStore in this fixture: stored as given")
	assert.Empty(t, saved.PrevAPIKey)
	assert.Nil(t, saved.PrevKeyUntil, saved.PrevKeyUsedAt)
	require.NotNil(t, saved.RotatedAt)
	assert.True(t, saved.RotatedAt.After(oldRotation))
	decodeResponse(t, w, &resp)
	assert.Equal(t, false, resp.Data["prev_key_active"])
}

func TestProviderHandler_CreateWithLifecycle(t *testing.T) {
	repo, _ := defaultProviderMocks()
	var created *model.Provider
	repo.createFn = func(_ context.Context, p *model.Provider) error {
		created = p
		return nil
	}
	h := newProviderHandler(repo, nil)
	call := func(body map[string]any) *httptest.ResponseRecorder {
		c, w := newTestContext(t, http.MethodPost, "/api/v1/providers", body)
		setAdminContext(c, 1, 1, "admin")
		h.Create(c)
		return w
	}
	valid := map[string]any{"name": "p", "display_name": "P", "adapter_type": "openai_compatible", "base_url": "https://api.openai.com/v1", "api_key": "k"}

	w := call(withFields(valid, map[string]any{"expires_at": "2027-01-31", "rotation_period_days": 30}))
	require.Equal(t, http.StatusCreated, w.Code, "body=%s", w.Body.String())
	require.NotNil(t, created)
	require.NotNil(t, created.ExpiresAt)
	assert.Equal(t, "2027-01-31T00:00:00Z", created.ExpiresAt.UTC().Format(time.RFC3339))
	require.NotNil(t, created.RotationPeriodDays)
	assert.Equal(t, 30, *created.RotationPeriodDays)
	require.NotNil(t, created.RotatedAt, "a new key counts as rotated the moment it is put in")
	require.NotNil(t, created.NextRotationAt())
	assert.NotContains(t, w.Body.String(), `"api_key"`, "the response never carries the key")

	for _, body := range []map[string]any{
		{"rotation_period_days": 0},
		{"expires_at": "soon"},
	} {
		created = nil
		w := call(withFields(valid, body))
		assert.Equal(t, http.StatusBadRequest, w.Code, "%v: %s", body, w.Body.String())
		assert.Nil(t, created, "nothing is created on an invalid lifecycle")
	}
}

func TestProviderHandler_ListShowsRotationState(t *testing.T) {
	repo, _ := defaultProviderMocks()
	until := time.Now().Add(time.Hour).UTC()
	lastMonth := time.Now().Add(-30 * 24 * time.Hour).UTC()
	rotated := time.Now().Add(-40 * 24 * time.Hour).UTC()
	repo.listFn = func(_ context.Context, _ int64) ([]model.Provider, error) {
		return []model.Provider{
			{ID: 1, Name: "grace", Status: 1, APIKey: "enc://current", CredentialLifecycle: model.CredentialLifecycle{PrevAPIKey: "enc://previous", PrevKeyUntil: &until}},
			{ID: 2, Name: "overdue", Status: 1, APIKey: "k", CredentialLifecycle: model.CredentialLifecycle{ExpiresAt: &lastMonth, RotationPeriodDays: intPtr(30), RotatedAt: &rotated}},
			{ID: 3, Name: "plain", Status: 1, APIKey: "k"},
		}, nil
	}
	h := newProviderHandler(repo, nil)
	c, w := newTestContext(t, http.MethodGet, "/api/v1/providers", nil)
	setAdminContext(c, 1, 1, "admin")
	h.List(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	decodeResponse(t, w, &resp)
	require.Len(t, resp.Data, 3)

	byName := map[string]map[string]any{}
	for _, row := range resp.Data {
		byName[row["name"].(string)] = row
	}
	assert.Equal(t, true, byName["grace"]["prev_key_active"])
	assert.Equal(t, until.Format(time.RFC3339Nano), byName["grace"]["prev_key_until"])
	assert.Nil(t, byName["grace"]["next_rotation_at"])
	assert.Equal(t, rotated.Add(30*24*time.Hour).UTC().Format(time.RFC3339Nano), byName["overdue"]["next_rotation_at"])
	assert.Equal(t, float64(30), byName["overdue"]["rotation_period_days"])
	assert.Equal(t, lastMonth.Format(time.RFC3339Nano), byName["overdue"]["expires_at"])
	assert.Equal(t, false, byName["overdue"]["prev_key_active"])
	for _, key := range []string{"expires_at", "rotation_period_days", "rotated_at", "prev_key_used_at"} {
		assert.NotContains(t, byName["plain"], key, "unset lifecycle fields are omitted")
	}
	assert.NotContains(t, w.Body.String(), "enc://previous")
}

func intPtr(n int) *int { return &n }

func withFields(base map[string]any, extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func TestPlanPool_CredentialLifecycleFields(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	require.NoError(t, f.db.AutoMigrate(&model.ProviderAccountAllocation{}))
	allocRepo := repository.NewProviderAccountAllocationRepo(f.db)
	f.h.SetAccountAllocations(allocRepo)
	ctx := context.Background()

	const key = "sk-plan-pack-a-0000001"
	created := createTestAccountWith(t, f, map[string]any{
		"name": "pack-a", "api_key": key, "reserved": true, "expires_at": "2026-12-31", "rotation_period_days": 90,
	})
	assert.True(t, created.Reserved)
	assert.Equal(t, 0, created.AllocationCount)
	require.NotNil(t, created.ExpiresAt)
	assert.Equal(t, "2026-12-31T00:00:00Z", created.ExpiresAt.UTC().Format(time.RFC3339))
	require.NotNil(t, created.RotationPeriodDays)
	assert.Equal(t, 90, *created.RotationPeriodDays)
	require.NotNil(t, created.RotatedAt, created.NextRotationAt)
	assert.Equal(t, created.RotatedAt.Add(90*24*time.Hour).Unix(), created.NextRotationAt.Unix())
	assert.False(t, created.PrevKeyActive)
	assert.Nil(t, created.PrevKeyUntil, created.PrevKeyUsedAt)

	// The default is a shared account with no lifecycle.
	shared := createTestAccount(t, f, "plain", "sk-plan-plain-00000001")
	assert.False(t, shared.Reserved)
	assert.Nil(t, shared.ExpiresAt, shared.RotationPeriodDays, shared.NextRotationAt)
	require.NotNil(t, shared.RotatedAt, "a new key counts as rotated the moment it is put in")

	// An unrelated update leaves the lifecycle alone.
	w := f.call(t, http.MethodPut, "/account", map[string]any{"weight": 60}, idParams("1"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	stored, err := f.accounts.GetByID(ctx, 11, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 60, stored.Weight)
	assert.True(t, stored.Reserved)
	require.NotNil(t, stored.ExpiresAt, stored.RotationPeriodDays, stored.RotatedAt)
	assert.Equal(t, 90, *stored.RotationPeriodDays)
	assert.NotContains(t, w.Body.String(), key)

	// Allocations are counted in the view, and go with the account.
	_, err = allocRepo.Upsert(ctx, &model.ProviderAccountAllocation{AccountID: created.ID, Scope: model.AllocationScopeTeam, TargetID: 5})
	require.NoError(t, err)
	_, err = allocRepo.Upsert(ctx, &model.ProviderAccountAllocation{AccountID: created.ID, Scope: model.AllocationScopeProject, TargetID: 9})
	require.NoError(t, err)
	var list struct {
		Data struct {
			Accounts []AccountView `json:"accounts"`
		} `json:"data"`
	}
	w = f.call(t, http.MethodGet, "/accounts", nil, idParams(""))
	require.Equal(t, http.StatusOK, w.Code)
	decodeResponse(t, w, &list)
	for _, a := range list.Data.Accounts {
		if a.ID == created.ID {
			assert.Equal(t, 2, a.AllocationCount)
		} else {
			assert.Equal(t, 0, a.AllocationCount)
		}
	}

	// Clearing, and the validation refusals.
	w = f.call(t, http.MethodPut, "/account", map[string]any{"expires_at": nil, "rotation_period_days": nil, "reserved": false}, idParams("1"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var cleared accountResp
	decodeResponse(t, w, &cleared)
	assert.False(t, cleared.Data.Reserved)
	assert.Nil(t, cleared.Data.ExpiresAt, cleared.Data.RotationPeriodDays, cleared.Data.NextRotationAt)
	assert.NotNil(t, cleared.Data.RotatedAt, "the rotation record stays")

	for _, tc := range []struct {
		body map[string]any
	}{
		{map[string]any{"rotation_period_days": 0}},
		{map[string]any{"rotation_period_days": 4000}},
		{map[string]any{"expires_at": "soon"}},
		{map[string]any{"expires_at": 20261231}},
	} {
		w = f.call(t, http.MethodPut, "/account", tc.body, idParams("1"))
		assert.Equal(t, http.StatusBadRequest, w.Code, "%v: %s", tc.body, w.Body.String())
		assert.Contains(t, w.Body.String(), ErrInvalidRequest)
	}

	// A rotation left its previous key in a grace window, and it had to serve:
	// the view says so; a direct key replacement ends the window.
	stored, err = f.accounts.GetByID(ctx, 11, created.ID)
	require.NoError(t, err)
	until, used := time.Now().Add(time.Hour).UTC(), time.Now().Add(-time.Minute).UTC()
	stored.PrevAPIKey, stored.PrevKeyUntil, stored.PrevKeyUsedAt = "enc://previous", &until, &used
	require.NoError(t, f.accounts.Update(ctx, stored))
	var one accountResp
	decodeResponse(t, f.call(t, http.MethodGet, "/accounts", nil, idParams("")), &list)
	for _, a := range list.Data.Accounts {
		if a.ID == created.ID {
			assert.True(t, a.PrevKeyActive)
			assert.Equal(t, until.Unix(), a.PrevKeyUntil.Unix())
			assert.Equal(t, used.Unix(), a.PrevKeyUsedAt.Unix())
		}
	}

	w = f.call(t, http.MethodPut, "/account", map[string]any{"api_key": "sk-plan-pack-a-0000002"}, idParams("1"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	decodeResponse(t, w, &one)
	assert.False(t, one.Data.PrevKeyActive)
	assert.Nil(t, one.Data.PrevKeyUntil, one.Data.PrevKeyUsedAt)
	assert.Equal(t, "sk-pla…0002", one.Data.KeyPrefix)
	stored, err = f.accounts.GetByID(ctx, 11, created.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.PrevAPIKey)
	assert.Equal(t, created.ID, stored.ID)

	// Deleting the account drops its allocations.
	w = f.call(t, http.MethodDelete, "/account", nil, idParams("1"))
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	left, err := allocRepo.ListByAccount(ctx, created.ID)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestPlanPool_ProbePrefersASharedAccount(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	reserved := createTestAccountWith(t, f, map[string]any{"name": "pack", "api_key": "sk-plan-pack-00000001", "reserved": true})
	shared := createTestAccount(t, f, "plain", "sk-plan-plain-00000001")
	ctx := context.Background()
	p := &model.Provider{ID: 11, Name: "pool", ExtraConfig: datatypes.JSON(testPlanExtra)}

	// An admin probe is nobody's allocated caller: it takes a shared account
	// even though the reserved one is first in the pool.
	key, acct, reason, err := f.h.resolvePoolCredential(ctx, p, 0)
	require.NoError(t, err)
	assert.Equal(t, "", reason)
	require.NotNil(t, acct)
	assert.Equal(t, shared.ID, acct.ID)
	assert.Equal(t, "sk-plan-plain-00000001", key)

	// With nothing else to offer, the reserved account is used.
	require.NoError(t, f.accounts.Update(ctx, &model.ProviderAccount{ID: shared.ID, ProviderID: 11, Name: "plain", APIKey: "x", Status: model.ProviderAccountDisabled, Weight: 100, Priority: 1, QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`)}))
	key, acct, reason, err = f.h.resolvePoolCredential(ctx, p, 0)
	require.NoError(t, err)
	assert.Equal(t, "", reason)
	assert.Equal(t, reserved.ID, acct.ID)
	assert.Equal(t, "sk-plan-pack-00000001", key)
}
