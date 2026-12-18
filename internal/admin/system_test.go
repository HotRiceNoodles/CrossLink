package admin

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/service"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupSystemTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.SystemSetting{}))
	return db
}

func TestLoadResilienceConfig_NewKeysDefaultAndOverridden(t *testing.T) {
	t.Parallel()
	db := setupSystemTestDB(t)

	// Defaults apply when keys are unset.
	rc := LoadResilienceConfig(db)
	assert.Equal(t, 1800, rc.PersistentCooldown)
	assert.Equal(t, 5, rc.RetryAfterMin)
	assert.Equal(t, 300, rc.RetryAfterMax)
	assert.Equal(t, 15, rc.CircuitBreakerDuration)     // lowered base (fast-recovery plan)
	assert.Equal(t, 300, rc.CircuitBreakerMaxDuration) // escalation cap
	assert.Equal(t, 1, rc.CircuitProbeEnabled)         // prober on by default
	assert.Equal(t, 10, rc.CircuitProbeInterval)
	// 主动探测（000141 设计 §5）默认关、间隔 300 秒：探测是真实上游调用，
	// 花钱占配额，由部署方自己开。
	assert.Equal(t, 0, rc.HealthProbeEnabled)
	assert.Equal(t, 300, rc.HealthProbeInterval)

	// Overriding persistent_cooldown is picked up.
	require.NoError(t, db.Create(&model.SystemSetting{Key: "persistent_cooldown", Value: "600"}).Error)
	rc = LoadResilienceConfig(db)
	assert.Equal(t, 600, rc.PersistentCooldown)

	// New keys are overridable too.
	require.NoError(t, db.Create(&model.SystemSetting{Key: "circuit_probe_enabled", Value: "0"}).Error)
	require.NoError(t, db.Create(&model.SystemSetting{Key: "circuit_breaker_max_duration", Value: "120"}).Error)
	require.NoError(t, db.Create(&model.SystemSetting{Key: "health_probe_enabled", Value: "1"}).Error)
	require.NoError(t, db.Create(&model.SystemSetting{Key: "health_probe_interval", Value: "900"}).Error)
	rc = LoadResilienceConfig(db)
	assert.Equal(t, 0, rc.CircuitProbeEnabled)
	assert.Equal(t, 120, rc.CircuitBreakerMaxDuration)
	assert.Equal(t, 1, rc.HealthProbeEnabled)
	assert.Equal(t, 900, rc.HealthProbeInterval)
}

// The health-probe interval is clamped to its documented 60–86400 range on
// load, so the console GET and the prober never see an out-of-range value
// (a hand-edited or stale row must not turn the probe into a tight loop).
func TestLoadResilienceConfig_HealthProbeIntervalClamped(t *testing.T) {
	t.Parallel()
	db := setupSystemTestDB(t)
	require.NoError(t, db.Create(&model.SystemSetting{Key: "health_probe_enabled", Value: "1"}).Error)
	require.NoError(t, db.Create(&model.SystemSetting{Key: "health_probe_interval", Value: "5"}).Error)
	rc := LoadResilienceConfig(db)
	assert.Equal(t, 60, rc.HealthProbeInterval)

	require.NoError(t, db.Model(&model.SystemSetting{}).Where("key = ?", "health_probe_interval").Update("value", "999999").Error)
	rc = LoadResilienceConfig(db)
	assert.Equal(t, 86400, rc.HealthProbeInterval)
}

func TestRunResilienceRefreshLoop_RunsAndStops(t *testing.T) {
	t.Parallel()
	db := setupSystemTestDB(t)
	health := provider.NewHealthTracker()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunResilienceRefreshLoop(ctx, db, health, 10*time.Millisecond)
		close(done)
	}()

	time.Sleep(30 * time.Millisecond) // allow the initial apply() to run
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("loop did not stop after cancel")
	}
	assert.True(t, health.IsHealthy("X")) // untouched health is healthy
}

func TestContentLogGetUpdate(t *testing.T) {
	t.Parallel()
	db := setupSystemTestDB(t)
	usageSvc := service.NewUsageService(nil)
	h := NewSystemHandler(db, nil, config.AdminConfig{}, usageSvc, nil, nil, nil, nil)

	// GET: defaults to disabled when no row exists.
	c, w := newTestContext(t, "GET", "/admin/api/system/content-log", nil)
	h.GetContentLog(c)
	require.Equal(t, 200, w.Code)
	var resp struct {
		Data struct {
			Enabled bool `json:"enabled"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	assert.False(t, resp.Data.Enabled)

	// PUT {"enabled": true} → 200, DB row persisted, runtime state hot-updated.
	c, w = newTestContext(t, "PUT", "/admin/api/system/content-log", map[string]any{"enabled": true})
	h.UpdateContentLog(c)
	require.Equal(t, 200, w.Code)
	var row model.SystemSetting
	require.NoError(t, db.Where("key = ?", "log_content").First(&row).Error)
	assert.Equal(t, "true", row.Value)
	assert.True(t, usageSvc.IsContentLogEnabled())

	// GET now reflects the enabled state.
	c, w = newTestContext(t, "GET", "/admin/api/system/content-log", nil)
	h.GetContentLog(c)
	require.Equal(t, 200, w.Code)
	decodeResponse(t, w, &resp)
	assert.True(t, resp.Data.Enabled)

	// PUT with missing field → 400.
	c, w = newTestContext(t, "PUT", "/admin/api/system/content-log", map[string]any{})
	h.UpdateContentLog(c)
	assert.Equal(t, 400, w.Code)

	// PUT with non-boolean value → 400.
	c, w = newTestContext(t, "PUT", "/admin/api/system/content-log", map[string]any{"enabled": "yes"})
	h.UpdateContentLog(c)
	assert.Equal(t, 400, w.Code)
}
