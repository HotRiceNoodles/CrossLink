package provider

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Account-pool circuits ride the synthesized health key "<provider>#acc:<id>"
// (router.RouteResult.HealthKey); these tests pin the isolation guarantees
// the pool relies on.

func snapshotByKey(t *testing.T, h *HealthTracker, provider, model string) *ProviderHealthSnapshot {
	t.Helper()
	for _, s := range h.Snapshot() {
		if s.Provider == provider && s.Model == model {
			return &s
		}
	}
	return nil
}

func TestRecordScopedCooldown_AccountScopeOpensOnlyTheAccountKey(t *testing.T) {
	h := NewHealthTracker()
	h.recordScopedCooldown("p#acc:1", "", "account", 30*time.Minute, kindQuotaWindow)

	assert.False(t, h.IsHealthyModel("p#acc:1", "glm-5"), "the account is cooled for every model")
	assert.False(t, h.IsHealthyModel("p#acc:1", "glm-4.7"))
	assert.True(t, h.IsHealthyModel("p#acc:2", "glm-5"), "sibling account is unaffected")
	assert.True(t, h.IsHealthyModel("p", "glm-5"), "the provider-level circuit stays closed")

	snap := snapshotByKey(t, h, "p#acc:1", "")
	require.NotNil(t, snap)
	assert.Equal(t, "quota_window", snap.Kind)
	assert.Equal(t, "open", snap.State)
}

func TestRecordScopedCooldown_ModelScopeOpensOnlyTheModelKey(t *testing.T) {
	h := NewHealthTracker()
	h.recordScopedCooldown("p#acc:1", "glm-5", "model", 30*time.Second, kindTransient)

	assert.False(t, h.IsHealthyModel("p#acc:1", "glm-5"))
	assert.True(t, h.IsHealthyModel("p#acc:1", "glm-4.7"), "sibling model on the same account stays in service")
	assert.True(t, h.IsHealthyModel("p#acc:2", "glm-5"))
	assert.True(t, h.IsHealthyModel("p", "glm-5"))

	snap := snapshotByKey(t, h, "p#acc:1", "glm-5")
	require.NotNil(t, snap)
	assert.Equal(t, "transient", snap.Kind)
}

func TestRecordScopedCooldown_BypassesThreshold(t *testing.T) {
	h := NewHealthTracker() // threshold 3 for transient failures
	h.recordScopedCooldown("p#acc:1", "", "account", time.Minute, kindQuotaWindow)
	assert.False(t, h.IsHealthyModel("p#acc:1", ""), "one definitive verdict opens the circuit")
}

func TestRecordScopedCooldown_SuccessDoesNotClearActiveQuotaWindow(t *testing.T) {
	h := NewHealthTracker()
	h.recordScopedCooldown("p#acc:1", "glm-5", "account", time.Minute, kindQuotaWindow)

	// A call that passed the health gate just before the circuit opened now
	// succeeds (the C1 race): it must not wipe the cooldown.
	h.RecordSuccessModel("p#acc:1", "glm-5")
	assert.False(t, h.IsHealthyModel("p#acc:1", "glm-5"))
}

func TestRecordScopedCooldown_HalfOpenProbeSuccessClears(t *testing.T) {
	h := NewHealthTracker()
	h.recordScopedCooldown("p#acc:1", "", "account", 20*time.Millisecond, kindQuotaWindow)
	require.False(t, h.IsHealthyModel("p#acc:1", ""))

	time.Sleep(25 * time.Millisecond)

	// Expired: the first caller becomes the half-open probe.
	assert.True(t, h.IsHealthyModel("p#acc:1", ""), "expired circuit admits the probe")
	assert.False(t, h.IsHealthyModel("p#acc:1", ""), "and only one probe is in flight")
	h.RecordSuccessModel("p#acc:1", "")
	h.ClearProbe("p#acc:1", "")

	assert.True(t, h.IsHealthyModel("p#acc:1", ""), "probe success cleared the account key")
	assert.Equal(t, CircuitClosed, h.CircuitState("p#acc:1", ""))
}

func TestRecordScopedCooldown_HalfOpenProbeFailureReArms(t *testing.T) {
	h := NewHealthTracker()
	h.recordScopedCooldown("p#acc:1", "", "account", 15*time.Millisecond, kindQuotaWindow)
	time.Sleep(20 * time.Millisecond)

	require.True(t, h.IsHealthyModel("p#acc:1", "")) // claim the probe
	// The probe got the same 429 again: re-arm for the full cooldown.
	h.recordScopedCooldown("p#acc:1", "", "account", time.Minute, kindQuotaWindow)
	h.ClearProbe("p#acc:1", "")

	assert.False(t, h.IsHealthyModel("p#acc:1", ""))
	assert.Equal(t, CircuitOpen, h.CircuitState("p#acc:1", ""))
}

func TestRecordScopedCooldown_ReArmExtendsAndKeepsKind(t *testing.T) {
	h := NewHealthTracker()
	h.recordScopedCooldown("p#acc:1", "", "account", time.Hour, kindPersistent)
	h.recordScopedCooldown("p#acc:1", "", "account", 2*time.Hour, kindQuotaWindow)

	snap := snapshotByKey(t, h, "p#acc:1", "")
	require.NotNil(t, snap)
	assert.Equal(t, "quota_window", snap.Kind, "the latest verdict owns the kind tag")
	assert.Greater(t, time.Until(snap.Until), 90*time.Minute)
}

func TestRecordScopedCooldown_DefaultsOnZeroCooldown(t *testing.T) {
	h := NewHealthTracker()
	h.recordScopedCooldown("p#acc:1", "", "account", 0, kindQuotaWindow)

	snap := snapshotByKey(t, h, "p#acc:1", "")
	require.NotNil(t, snap)
	assert.Equal(t, "open", snap.State)
	assert.Greater(t, time.Until(snap.Until), 25*time.Minute, "falls back to the persistent cooldown")
}

func TestRecordScopedCooldown_EmptyModelScopeFallsBackToAccountKey(t *testing.T) {
	h := NewHealthTracker()
	h.recordScopedCooldown("p#acc:1", "", "model", time.Minute, kindTransient)

	snap := snapshotByKey(t, h, "p#acc:1", "")
	require.NotNil(t, snap, "no model to scope to: the account key opens")
}

func TestCircuitKind_Strings(t *testing.T) {
	assert.Equal(t, "transient", kindTransient.String())
	assert.Equal(t, "persistent", kindPersistent.String())
	assert.Equal(t, "quota_window", kindQuotaWindow.String())
}
