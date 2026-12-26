package admin

import (
	"errors"
	"net/http"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// timezoneLockedError comes out of the wizard's transaction when it is asked
// for a statistics time zone other than the one set at first-time setup;
// current is that one.
type timezoneLockedError struct{ current string }

func (e timezoneLockedError) Error() string {
	return "the statistics time zone is already set to " + e.current
}

// SetupHandler persists first-run setup wizard settings to system_settings.
// All writes go to the KV table (docker-friendly, no yaml round-trip); the
// stats timezone is hot-applied for the Go side, the DB session side picks
// the row up on next restart (two-phase resolution in cmd/server/main.go).
//
// The master encryption key is not among them: it belongs to the deployment's
// configuration (CL_ENCRYPTION_KEY, written by `crosslink init`), never to the
// database that holds the ciphertexts.
type SetupHandler struct {
	db       *gorm.DB
	auditSvc *service.AuditService // nil in Community
}

func NewSetupHandler(db *gorm.DB, auditSvc *service.AuditService) *SetupHandler {
	return &SetupHandler{db: db, auditSvc: auditSvc}
}

type setupApplyRequest struct {
	Timezone string `json:"timezone"`
	BaseURL  string `json:"base_url"`
	// GenerateEncryptionKey asked the wizard to mint a key server-side. That is
	// gone: the key landed in system_settings, next to the secrets it protects.
	// The field stays so such a request is refused by name, not ignored.
	GenerateEncryptionKey bool   `json:"generate_encryption_key"`
	Status                string `json:"status"` // done | pending
}

type setupApplyResult struct {
	Applied map[string]string `json:"applied"`
}

// Apply upserts all collected settings in one transaction and hot-applies the
// stats timezone. Status "pending" keeps the wizard retriable when the
// provider commit failed but base settings should persist.
func (h *SetupHandler) Apply(c *gin.Context) {
	var input setupApplyRequest
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:setup_apply", "setting", "setup", "wizard", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	if input.GenerateEncryptionKey {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:setup_apply", "setting", "setup", "wizard", service.AuditDetail(map[string]any{"reason": "encryption_key_generation_removed"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest,
			"the wizard no longer generates the encryption key: provide it at install time via CL_ENCRYPTION_KEY / secret_manager.encryption_key (`crosslink init` writes one), then restart")
		return
	}
	if input.Status != "done" && input.Status != "pending" {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:setup_apply", "setting", "setup", "wizard", service.AuditDetail(map[string]any{"reason": "invalid_status"}))
		}
		errorResp(c, http.StatusBadRequest, ErrSetupStatusInvalid, "status must be done or pending")
		return
	}
	if input.Timezone != "" {
		if _, err := time.LoadLocation(input.Timezone); err != nil {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "system:setup_apply", "setting", "setup", "wizard", service.AuditDetail(map[string]any{"reason": "invalid_timezone"}))
			}
			errorResp(c, http.StatusBadRequest, ErrTimezoneInvalid, "timezone must be a valid IANA name, e.g. Asia/Shanghai")
			return
		}
	}
	if baseURL, urlMsg := validateOutboundURL("base_url", input.BaseURL); urlMsg != "" {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:setup_apply", "setting", "setup", "wizard", service.AuditDetail(map[string]any{"reason": "invalid_base_url"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBaseURLInvalid, urlMsg)
		return
	} else {
		input.BaseURL = baseURL
	}

	applied := map[string]string{}
	now := time.Now().UTC().Format(time.RFC3339)
	err := h.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if input.Timezone != "" {
			// The statistics time zone is chosen once, at first-time setup. It
			// defines a day for the statistics and a month for usage_logs'
			// partitions, so a second choice would cut both differently. The
			// wizard offers it once; a different zone is refused however the
			// request comes in. The same zone again — the wizard retried after
			// its provider step failed — goes through.
			var rows []model.SystemSetting
			if err := tx.Where("system_settings.key = ?", "stats_timezone").Limit(1).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) > 0 && rows[0].Value != input.Timezone {
				return timezoneLockedError{current: rows[0].Value}
			}
			if err := tx.Save(&model.SystemSetting{Key: "stats_timezone", Value: input.Timezone, UpdatedAt: time.Now().UTC()}).Error; err != nil {
				return err
			}
			applied["stats_timezone"] = input.Timezone
		}
		if input.BaseURL != "" {
			if err := tx.Save(&model.SystemSetting{Key: "gateway_base_url", Value: input.BaseURL, UpdatedAt: time.Now().UTC()}).Error; err != nil {
				return err
			}
			applied["gateway_base_url"] = input.BaseURL
		}
		if err := tx.Save(&model.SystemSetting{Key: "setup_wizard_status", Value: input.Status, UpdatedAt: time.Now().UTC()}).Error; err != nil {
			return err
		}
		applied["setup_wizard_status"] = input.Status
		if input.Status == "done" {
			if err := tx.Save(&model.SystemSetting{Key: "setup_wizard_completed_at", Value: now, UpdatedAt: time.Now().UTC()}).Error; err != nil {
				return err
			}
			applied["setup_wizard_completed_at"] = now
		}
		return nil
	})
	if err != nil {
		var locked timezoneLockedError
		if errors.As(err, &locked) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "system:setup_apply", "setting", "stats_timezone", "wizard", service.AuditDetail(map[string]any{"reason": "timezone_locked", "current": locked.current}))
			}
			errorResp(c, http.StatusConflict, ErrTimezoneLocked,
				"the statistics time zone was set to "+locked.current+" at first-time setup and cannot be changed: it defines the days of the statistics and the months of the usage-log partitions")
			return
		}
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:setup_apply", "setting", "setup", "wizard", service.AuditDetail(map[string]any{"reason": "apply_failed", "error": err.Error()}))
		}
		internalErr(c, err, "apply setup settings failed")
		return
	}

	// Hot-apply the Go-side stats timezone immediately; the DB session
	// timezone follows on next restart via the two-phase resolution.
	if input.Timezone != "" {
		SetStatsTimezone(input.Timezone)
	}

	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "system:setup_apply", "setting", "setup", "wizard", service.AuditDetail(applied))
	}
	c.JSON(http.StatusOK, gin.H{"data": setupApplyResult{Applied: applied}})
}

// Skip records that the wizard was dismissed without completion.
// setup_needed turns false permanently; the readiness report keeps a
// reminder item and the dashboard banner stays until the wizard completes.
func (h *SetupHandler) Skip(c *gin.Context) {
	if err := h.db.WithContext(c.Request.Context()).Save(&model.SystemSetting{Key: "setup_wizard_status", Value: "skipped", UpdatedAt: time.Now().UTC()}).Error; err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "system:setup_skip", "setting", "setup_wizard_status", "wizard", service.AuditDetail(map[string]any{"reason": "save_failed", "error": err.Error()}))
		}
		internalErr(c, err, "record setup skip failed")
		return
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "system:setup_skip", "setting", "setup_wizard_status", "wizard", nil)
	}
	c.JSON(http.StatusOK, gin.H{"message": "setup wizard skipped"})
}
