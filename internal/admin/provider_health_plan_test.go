package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProviderCircuits_SplitsPlanAccountKeys：套餐池账号电路的键是合成键
// "<provider>#acc:<id>"；视图把它拆成 provider + account_id 两个普通字段，
// 不把合成键原样透给前端，也不与同服务商的 Provider 级电路混淆。
func TestProviderCircuits_SplitsPlanAccountKeys(t *testing.T) {
	tracker := provider.NewHealthTracker()
	tracker.RecordQuotaWindowCooldown("pool#acc:7", "", "account", 30*time.Minute)
	tracker.RecordCause("pool#acc:7", "", "rate_limit", "5-hour usage limit reached")
	tracker.RecordPersistentFailure("pool", "glm-5", "model", 30*time.Minute)

	h := newHealthTestHandler(t, tracker)
	c, w := newTestContext(t, http.MethodGet, "/admin/api/providers/health", nil)
	setAdminContext(c, 1, 1, "admin")
	h.Circuits(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Circuits []struct {
				Provider     string `json:"provider"`
				Model        string `json:"model"`
				AccountID    int64  `json:"account_id"`
				State        string `json:"state"`
				Kind         string `json:"kind"`
				ErrorMessage string `json:"error_message"`
			} `json:"circuits"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	if len(resp.Data.Circuits) != 2 {
		t.Fatalf("circuits = %+v, want 2", resp.Data.Circuits)
	}
	var accountRow, providerRow *struct {
		Provider     string `json:"provider"`
		Model        string `json:"model"`
		AccountID    int64  `json:"account_id"`
		State        string `json:"state"`
		Kind         string `json:"kind"`
		ErrorMessage string `json:"error_message"`
	}
	for i := range resp.Data.Circuits {
		r := &resp.Data.Circuits[i]
		if r.AccountID != 0 {
			accountRow = r
		} else {
			providerRow = r
		}
	}
	if accountRow == nil || providerRow == nil {
		t.Fatalf("rows = %+v", resp.Data.Circuits)
	}
	if accountRow.Provider != "pool" || accountRow.AccountID != 7 || accountRow.State != "open" || accountRow.Kind != "quota_window" {
		t.Fatalf("account row = %+v", accountRow)
	}
	if accountRow.ErrorMessage != "5-hour usage limit reached" {
		t.Fatalf("account row message = %q", accountRow.ErrorMessage)
	}
	if providerRow.Provider != "pool" || providerRow.Model != "glm-5" || providerRow.Kind != "persistent" {
		t.Fatalf("provider row = %+v", providerRow)
	}
}

// TestResetCircuit_AccountTarget：熔断视图给出的是 provider + account_id，按这两个
// 字段解除一个账号的电路与冷却。同池其它账号与 Provider 级电路不动；账号 id 只在
// 调用方组织内的服务商下解析，解析不到就是 404。
func TestResetCircuit_AccountTarget(t *testing.T) {
	f := newPlanPoolFixture(t, testPlanExtra)
	alice := createTestAccount(t, f, "alice", "sk-plan-alice-000001")
	bob := createTestAccount(t, f, "bob", "sk-plan-bob-000001")
	f.repo.listFn = func(ctx context.Context, orgID int64) ([]model.Provider, error) {
		var rows []model.Provider
		err := f.db.WithContext(ctx).Where("org_id = ?", orgID).Find(&rows).Error
		return rows, err
	}
	f.health.RecordQuotaWindowCooldown(provider.AccountHealthKey("pool", alice.ID), "", "account", time.Hour)
	f.health.RecordQuotaWindowCooldown(provider.AccountHealthKey("pool", bob.ID), "", "account", time.Hour)
	f.health.RecordPersistentFailure("pool", "glm-5", "model", time.Hour)
	until := time.Now().Add(time.Hour)
	require.NoError(t, f.accounts.SetCooldown(context.Background(), alice.ID, &until, "quota_5h", "limit"))

	reset := func(body map[string]any) *httptest.ResponseRecorder {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/providers/health/reset", body)
		setAdminContext(c, 1, 1, "admin")
		c.Set("org_id", int64(1))
		f.h.ResetCircuit(c)
		return w
	}

	w := reset(map[string]any{"provider": "nope", "account_id": alice.ID})
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), ErrNotFound)
	w = reset(map[string]any{"provider": "pool", "account_id": 999})
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), ErrAccountNotFound)
	w = reset(map[string]any{"provider": "pool", "account_id": -1})
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, provider.CircuitOpen, f.health.CircuitState(provider.AccountHealthKey("pool", alice.ID), ""), "a refused reset clears nothing")

	w = reset(map[string]any{"provider": "pool", "account_id": alice.ID})
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"reset":true`)
	assert.Equal(t, provider.CircuitClosed, f.health.CircuitState(provider.AccountHealthKey("pool", alice.ID), ""))
	row, err := f.accounts.GetByID(context.Background(), 11, alice.ID)
	require.NoError(t, err)
	assert.Nil(t, row.CooldownUntil, "the persisted cooldown went too")
	assert.Equal(t, provider.CircuitOpen, f.health.CircuitState(provider.AccountHealthKey("pool", bob.ID), ""), "the sibling keeps its circuit")
	assert.Equal(t, provider.CircuitOpen, f.health.CircuitState("pool", "glm-5"), "a provider-level circuit is not the account's")

	// Without account_id the reset stays on the provider's own circuits: it
	// closes pool|glm-5 and touches no account.
	w = reset(map[string]any{"provider": "pool", "model": "glm-5"})
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, provider.CircuitClosed, f.health.CircuitState("pool", "glm-5"))
	assert.Equal(t, provider.CircuitOpen, f.health.CircuitState(provider.AccountHealthKey("pool", bob.ID), ""))
}
