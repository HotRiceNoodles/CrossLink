package admin

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/debug"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/internal/settings"
	"github.com/crosslink/internal/version"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

type SystemHandler struct {
	db         *gorm.DB
	rdb        *redis.Client
	cfg        *config.AdminConfig
	usageSvc   *service.UsageService
	debugStore *debug.Store
	health     *provider.HealthTracker
	budget     *provider.RetryBudget
	auditSvc   *service.AuditService
	settings   *settings.Provider
	fullCfg    *config.Config
}

func NewSystemHandler(db *gorm.DB, rdb *redis.Client, cfg config.AdminConfig, usageSvc *service.UsageService, debugStore *debug.Store, health *provider.HealthTracker, budget *provider.RetryBudget, auditSvc *service.AuditService) *SystemHandler {
	return &SystemHandler{db: db, rdb: rdb, cfg: &cfg, usageSvc: usageSvc, debugStore: debugStore, health: health, budget: budget, auditSvc: auditSvc}
}

// ResilienceConfig holds the resilience settings stored in system_settings.
type ResilienceConfig struct {
	CircuitBreakerThreshold int `json:"circuit_breaker_threshold"` // = transient threshold
	CircuitBreakerDuration  int `json:"circuit_breaker_duration"`  // = transient cooldown base (seconds)
	RetryBudgetPerSecond    int `json:"retry_budget_per_second"`
	PersistentCooldown      int `json:"persistent_cooldown"` // seconds; quota/billing failures
	RetryAfterMin           int `json:"retry_after_min"`     // seconds; transient Retry-After clamp lower bound
	RetryAfterMax           int `json:"retry_after_max"`     // seconds; transient Retry-After clamp upper bound
	// CircuitBreakerMaxDuration caps the escalating transient cooldown
	// (base × 2^(consecutive opens - 1)), seconds.
	CircuitBreakerMaxDuration int `json:"circuit_breaker_max_duration"`
	// CircuitProbeEnabled turns on the background CircuitProber that closes
	// open circuits as soon as a cheap upstream probe succeeds. 1 = on.
	CircuitProbeEnabled int `json:"circuit_probe_enabled"`
	// CircuitProbeInterval is the probe period in seconds (min 3).
	CircuitProbeInterval int `json:"circuit_probe_interval"`
	// HealthProbeEnabled turns on the background HealthProber that sends a
	// 1-token chat to healthy (circuit-closed) channels — 000141 design §5.
	// Off by default: probes are real upstream calls that cost money and
	// quota, so the deployment opts in. The prober re-reads this while it
	// runs, so the console's switch applies without a restart.
	HealthProbeEnabled int `json:"health_probe_enabled"`
	// HealthProbeInterval is the probe period in seconds
	// (60–86400, default 300); shorter periods are clamped to 60.
	HealthProbeInterval int `json:"health_probe_interval"`
}

// LoadResilienceConfig loads resilience settings from DB, applying defaults for missing keys.
func LoadResilienceConfig(db *gorm.DB) ResilienceConfig {
	rc := ResilienceConfig{
		CircuitBreakerThreshold:   3,
		CircuitBreakerDuration:    15,
		RetryBudgetPerSecond:      100,
		PersistentCooldown:        1800,
		RetryAfterMin:             5,
		RetryAfterMax:             300,
		CircuitBreakerMaxDuration: 300,
		CircuitProbeEnabled:       1,
		CircuitProbeInterval:      10,
		HealthProbeEnabled:        0,
		HealthProbeInterval:       300,
	}
	loadInt := func(key string, target *int) {
		var s model.SystemSetting
		// Find, not First: an unset key is the normal case, and First would log
		// "record not found" for each of the eleven keys on every read — the
		// health prober re-reads them every 30 s.
		if db.Where("system_settings.key = ?", key).Limit(1).Find(&s).Error == nil && s.Value != "" {
			if v, err := strconv.Atoi(s.Value); err == nil {
				*target = v
			}
		}
	}
	loadInt("circuit_breaker_threshold", &rc.CircuitBreakerThreshold)
	loadInt("circuit_breaker_duration", &rc.CircuitBreakerDuration)
	loadInt("retry_budget_per_second", &rc.RetryBudgetPerSecond)
	loadInt("persistent_cooldown", &rc.PersistentCooldown)
	loadInt("retry_after_min", &rc.RetryAfterMin)
	loadInt("retry_after_max", &rc.RetryAfterMax)
	loadInt("circuit_breaker_max_duration", &rc.CircuitBreakerMaxDuration)
	loadInt("circuit_probe_enabled", &rc.CircuitProbeEnabled)
	loadInt("circuit_probe_interval", &rc.CircuitProbeInterval)
	loadInt("health_probe_enabled", &rc.HealthProbeEnabled)
	loadInt("health_probe_interval", &rc.HealthProbeInterval)
	// A stored interval outside the documented range falls back to the bounds
	// (the prober clamps again defensively, but the GET should not show an
	// out-of-range value).
	if rc.HealthProbeInterval < 60 {
		rc.HealthProbeInterval = 60
	}
	if rc.HealthProbeInterval > 86400 {
		rc.HealthProbeInterval = 86400
	}
	return rc
}

// RunResilienceRefreshLoop periodically reloads resilience settings from the DB and
// applies them to the HealthTracker, so cooldowns/thresholds can be tuned at runtime
// without a restart. Runs until ctx is cancelled. (HealthTracker.UpdateConfig and
// setters are no-ops-safe to call concurrently.)
func RunResilienceRefreshLoop(ctx context.Context, db *gorm.DB, health *provider.HealthTracker, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	apply := func() {
		rc := LoadResilienceConfig(db)
		health.UpdateConfig(rc.CircuitBreakerThreshold, time.Duration(rc.CircuitBreakerDuration)*time.Second)
		health.SetPersistentCooldown(time.Duration(rc.PersistentCooldown) * time.Second)
		health.SetRetryAfterBounds(time.Duration(rc.RetryAfterMin)*time.Second, time.Duration(rc.RetryAfterMax)*time.Second)
		health.SetMaxEscalation(time.Duration(rc.CircuitBreakerMaxDuration) * time.Second)
	}
	apply()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			apply()
		}
	}
}

// GetContentLog returns the content-log toggle state. Runtime state
// (UsageService) is authoritative — it reflects the startup DB load and any
// hot updates from this endpoint or the Pro overlay's /system/settings.
func (h *SystemHandler) GetContentLog(c *gin.Context) {
	enabled := false
	var s model.SystemSetting
	if h.db.Where("system_settings.key = ?", "log_content").First(&s).Error == nil {
		enabled = s.Value == "true"
	}
	if h.usageSvc != nil {
		enabled = h.usageSvc.IsContentLogEnabled()
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"enabled": enabled}})
}

// UpdateContentLog persists the content-log toggle and applies it immediately
// (hot update, no restart). Both this endpoint and the Pro overlay's
// /system/settings write the same "log_content" DB key, so the two stay in sync.
func (h *SystemHandler) UpdateContentLog(c *gin.Context) {
	var req struct {
		Enabled *bool `json:"enabled" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:update_settings", "setting", "log_content", "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "enabled must be a boolean")
		return
	}
	val := "false"
	if *req.Enabled {
		val = "true"
	}
	if err := h.db.Save(&model.SystemSetting{Key: "log_content", Value: val}).Error; err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:update_settings", "setting", "log_content", val, service.AuditDetail(map[string]any{"reason": "save_failed", "error": err.Error()}))
		}
		internalErr(c, err, "save content log setting failed")
		return
	}
	if h.usageSvc != nil {
		h.usageSvc.SetContentLogEnabled(*req.Enabled)
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "system:update_settings", "setting", "log_content", val, nil)
	}
	c.JSON(http.StatusOK, gin.H{"message": "content log setting updated"})
}

// LoadAdminPassword loads the persisted password hash from DB,
// falling back to the config value if none is stored.
func LoadAdminPassword(db *gorm.DB, cfg *config.AdminConfig) {
	var setting model.SystemSetting
	err := db.Where("system_settings.key = ?", "admin_password_hash").First(&setting).Error
	if err == nil {
		cfg.PasswordHash = setting.Value
	} else {
		hash, _ := bcrypt.GenerateFromPassword([]byte(cfg.Password), bcryptCost)
		cfg.PasswordHash = string(hash)
		if err := db.Save(&model.SystemSetting{Key: "admin_password_hash", Value: cfg.PasswordHash}).Error; err != nil {
			slog.Error("failed to persist initial admin password hash", "error", err)
		}
	}
}

func (h *SystemHandler) Info(c *gin.Context) {
	sqlDB, err := h.db.DB()
	dbStatus := "ok"
	if err != nil || sqlDB.Ping() != nil {
		dbStatus = "error"
	}

	redisStatus := "ok"
	if h.rdb != nil {
		if err := h.rdb.Ping(c.Request.Context()).Err(); err != nil {
			redisStatus = "error"
		}
	} else {
		redisStatus = "error"
	}

	data := gin.H{
		"db_status":    dbStatus,
		"redis_status": redisStatus,
		"token_expiry": h.cfg.TokenExpiry,
		"version":      version.Version,
		"commit":       version.Commit,
		"build_date":   version.Date,
	}
	// The admin username is half of the platform login and only the settings
	// page displays it; that page is the platform admin's (system:view).
	// Audit #31: this endpoint answers every signed-in viewer.
	if IsAdmin(c) {
		data["admin_username"] = h.cfg.Username
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

func (h *SystemHandler) ChangePassword(c *gin.Context) {
	// Only admin users reach this endpoint, to change their own account
	// password. Non-admin users use ChangeForcedPasswordHandler instead.
	if !IsAdmin(c) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:password_change", "setting", "admin_password", h.cfg.Username, service.AuditDetail(map[string]any{"reason": "insufficient_permissions"}))
		}
		errorResp(c, http.StatusForbidden, ErrInsufficientPermissions, "insufficient permissions")
		return
	}

	// Each refusal names its own reason. A binding tag used to answer every
	// invalid request with "new password must be at least 8 characters".
	refuse := func(reason, code, message string) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:password_change", "setting", "admin_password", h.cfg.Username, service.AuditDetail(map[string]any{"reason": reason}))
		}
		errorResp(c, http.StatusBadRequest, code, message)
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if c.ShouldBindJSON(&req) != nil {
		refuse("invalid_request", ErrInvalidRequest, "invalid request")
		return
	}
	if req.OldPassword == "" {
		refuse("old_password_required", ErrOldPasswordRequired, "old password is required")
		return
	}
	// Eight characters, not bytes: three CJK characters are three.
	if utf8.RuneCountInString(req.NewPassword) < 8 {
		refuse("password_too_short", ErrPasswordTooShort, "new password must be at least 8 characters")
		return
	}
	// bcrypt hashes 72 bytes and refuses anything longer.
	if PasswordTooLong(req.NewPassword) {
		refuse("password_too_long", ErrPasswordTooLong, "password must be at most 72 bytes")
		return
	}

	// The current password is the one that signs this account in: the
	// users row. The hash cached at boot (system_settings) is only the
	// seed — a later change such as the first-login forced change
	// rewrites the row alone and leaves it stale.
	var user model.User
	if err := h.db.WithContext(c.Request.Context()).First(&user, GetUserID(c)).Error; err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:password_change", "setting", "admin_password", h.cfg.Username, service.AuditDetail(map[string]any{"reason": "user_not_found", "error": err.Error()}))
		}
		errorResp(c, http.StatusNotFound, ErrUserNotFound, "user not found")
		return
	}

	if !verifyPassword(req.OldPassword, user.PasswordHash) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:password_change", "setting", "admin_password", h.cfg.Username, service.AuditDetail(map[string]any{"reason": "wrong_old_password"}))
		}
		errorResp(c, http.StatusForbidden, ErrIncorrectOldPassword, "old password is incorrect")
		return
	}

	if req.NewPassword == req.OldPassword {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:password_change", "setting", "admin_password", h.cfg.Username, service.AuditDetail(map[string]any{"reason": "password_unchanged"}))
		}
		errorResp(c, http.StatusBadRequest, ErrPasswordUnchanged, "new password must be different from the current password")
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcryptCost)
	if err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:password_change", "setting", "admin_password", h.cfg.Username, service.AuditDetail(map[string]any{"reason": "hash_failed", "error": err.Error()}))
		}
		internalErr(c, err, "hash password failed")
		return
	}
	hashStr := string(newHash)

	err = h.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&model.SystemSetting{Key: "admin_password_hash", Value: hashStr}).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.User{}).Where("id = ?", user.ID).Update("password_hash", hashStr).Error; err != nil {
			return err
		}
		// A password change ends every session issued before it — the current
		// one included, so the caller signs in again with the new password
		// (audit #15).
		return tx.Model(&model.User{}).Where("id = ?", user.ID).
			UpdateColumn("token_version", gorm.Expr("token_version + 1")).Error
	})
	if err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:password_change", "setting", "admin_password", h.cfg.Username, service.AuditDetail(map[string]any{"reason": "save_failed", "error": err.Error()}))
		}
		internalErr(c, err, "save password failed")
		return
	}

	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "system:password_change", "setting", "admin_password", h.cfg.Username, nil)
	}
	c.JSON(http.StatusOK, gin.H{"message": "password changed; sign in again with the new password"})
}
