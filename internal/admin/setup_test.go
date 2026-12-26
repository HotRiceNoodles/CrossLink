package admin

import (
	"net/http"
	"testing"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newSetupHandlerForTest(t *testing.T, db *gorm.DB) *SetupHandler {
	t.Helper()
	return NewSetupHandler(db, nil)
}

func TestSetupApply_WritesAllRowsAndHotAppliesTimezone(t *testing.T) {
	db := setupReadinessTestDB(t)
	h := newSetupHandlerForTest(t, db)
	defer SetStatsTimezone("") // restore package state

	c, w := newTestContext(t, http.MethodPost, "/admin/api/system/setup/apply", map[string]any{
		"timezone": "Asia/Shanghai",
		"base_url": "https://1.2.4.8",
		"status":   "done",
	})
	h.Apply(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp struct {
		Data setupApplyResult `json:"data"`
	}
	decodeResponse(t, w, &resp)
	assert.Contains(t, resp.Data.Applied, "stats_timezone")
	assert.Contains(t, resp.Data.Applied, "gateway_base_url")
	assert.Equal(t, "done", resp.Data.Applied["setup_wizard_status"])
	assert.Contains(t, resp.Data.Applied, "setup_wizard_completed_at")
	assert.NotContains(t, resp.Data.Applied, "encryption_key")

	// Rows persisted.
	for key, want := range map[string]string{
		"stats_timezone":      "Asia/Shanghai",
		"gateway_base_url":    "https://1.2.4.8",
		"setup_wizard_status": "done",
	} {
		var row model.SystemSetting
		require.NoError(t, db.Where("key = ?", key).First(&row).Error, key)
		assert.Equal(t, want, row.Value, key)
	}

	// Go-side stats timezone hot-applied.
	assert.Equal(t, "Asia/Shanghai", statsTZName)
}

// The wizard used to mint the master key and store it in system_settings — next to the secrets
// it protects. A caller that still asks for it is refused by name, and nothing is written.
func TestSetupApply_RefusesToGenerateTheEncryptionKey(t *testing.T) {
	db := setupReadinessTestDB(t)
	h := newSetupHandlerForTest(t, db)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/system/setup/apply", map[string]any{
		"generate_encryption_key": true,
		"status":                  "done",
	})
	h.Apply(c)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

	var body struct {
		ErrorCode string `json:"error_code"`
		Error     string `json:"error"`
	}
	decodeResponse(t, w, &body)
	assert.Equal(t, ErrInvalidRequest, body.ErrorCode)
	assert.Contains(t, body.Error, "CL_ENCRYPTION_KEY")

	var count int64
	db.Model(&model.SystemSetting{}).Count(&count)
	assert.Zero(t, count, "a refused request writes nothing, not even the wizard status")
}

func TestSetupApply_Validation(t *testing.T) {
	db := setupReadinessTestDB(t)
	h := newSetupHandlerForTest(t, db)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"bad timezone", map[string]any{"timezone": "Not/AZone", "status": "done"}},
		{"bad base_url scheme", map[string]any{"base_url": "ftp://x.example.com", "status": "done"}},
		{"internal base_url", map[string]any{"base_url": "http://127.0.0.1:8080", "status": "done"}},
		{"bad status", map[string]any{"status": "finished"}},
	}
	for _, tc := range cases {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/system/setup/apply", tc.body)
		h.Apply(c)
		assert.Equal(t, http.StatusBadRequest, w.Code, tc.name)
	}
}

func TestSetupApply_PendingStatusSetsWizardRetriable(t *testing.T) {
	db := setupReadinessTestDB(t)
	h := newSetupHandlerForTest(t, db)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/system/setup/apply", map[string]any{"timezone": "UTC", "status": "pending"})
	h.Apply(c)
	require.Equal(t, http.StatusOK, w.Code)

	var row model.SystemSetting
	require.NoError(t, db.Where("key = ?", "setup_wizard_status").First(&row).Error)
	assert.Equal(t, "pending", row.Value)
	// No completed-at timestamp for pending.
	assert.Error(t, db.Where("key = ?", "setup_wizard_completed_at").First(&row).Error)
}

// The statistics time zone is chosen once, at first-time setup: it defines a
// day for the statistics and a month for usage_logs' partitions. The wizard
// offers it once; asked again for another zone — however the request comes
// in — it is refused and nothing is written. The same zone again, the wizard
// retried after its provider step failed, goes through.
func TestSetupApply_RefusesToChangeTheTimezoneOnceItIsSet(t *testing.T) {
	db := setupReadinessTestDB(t)
	h := newSetupHandlerForTest(t, db)
	defer SetStatsTimezone("") // restore package state

	c, w := newTestContext(t, http.MethodPost, "/admin/api/system/setup/apply", map[string]any{
		"timezone": "Asia/Shanghai", "status": "pending",
	})
	h.Apply(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// The wizard's retry: the same zone, completing now.
	c, w = newTestContext(t, http.MethodPost, "/admin/api/system/setup/apply", map[string]any{
		"timezone": "Asia/Shanghai", "status": "done",
	})
	h.Apply(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var row model.SystemSetting
	require.NoError(t, db.Where("key = ?", "setup_wizard_status").First(&row).Error)
	assert.Equal(t, "done", row.Value)

	// Another zone: refused, and nothing of that request is written.
	c, w = newTestContext(t, http.MethodPost, "/admin/api/system/setup/apply", map[string]any{
		"timezone": "America/New_York", "base_url": "https://1.2.4.8", "status": "done",
	})
	h.Apply(c)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	var body struct {
		ErrorCode string `json:"error_code"`
		Error     string `json:"error"`
	}
	decodeResponse(t, w, &body)
	assert.Equal(t, ErrTimezoneLocked, body.ErrorCode)
	assert.Contains(t, body.Error, "Asia/Shanghai", "the message names the zone that is set")

	// A struct of its own for each lookup: GORM adds a primary key it already
	// holds to the query.
	var tz model.SystemSetting
	require.NoError(t, db.Where("key = ?", "stats_timezone").First(&tz).Error)
	assert.Equal(t, "Asia/Shanghai", tz.Value)
	assert.Equal(t, "Asia/Shanghai", statsTZName, "the Go side is not switched either")
	var base model.SystemSetting
	assert.Error(t, db.Where("key = ?", "gateway_base_url").First(&base).Error, "not even the other settings")
}

func TestSetupSkip(t *testing.T) {
	db := setupReadinessTestDB(t)
	h := newSetupHandlerForTest(t, db)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/system/setup/skip", nil)
	h.Skip(c)
	require.Equal(t, http.StatusOK, w.Code)

	var row model.SystemSetting
	require.NoError(t, db.Where("key = ?", "setup_wizard_status").First(&row).Error)
	assert.Equal(t, "skipped", row.Value)

	// setup_needed flips false after skip.
	checker := NewReadinessChecker(db, &config.Config{})
	assert.False(t, checker.SetupNeeded(t.Context()))
}

func TestSetupApply_TimezoneHotApplyFallsBackOnInvalid(t *testing.T) {
	// Valid names only reach SetStatsTimezone; the handler rejects invalid
	// ones earlier — verify the guard holds (stats timezone unchanged).
	defer SetStatsTimezone("")
	SetStatsTimezone("")
	db := setupReadinessTestDB(t)
	h := newSetupHandlerForTest(t, db)
	c, w := newTestContext(t, http.MethodPost, "/admin/api/system/setup/apply", map[string]any{"timezone": "Mars/Olympus", "status": "done"})
	h.Apply(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, "", statsTZName)
}
