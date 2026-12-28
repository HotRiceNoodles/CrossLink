package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/license"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

type KeyHandler struct {
	keySvc     KeyService
	teamRepo   TeamRepository
	userRepo   UserRepository
	authorizer ActionAuthorizer
	rdb        *redis.Client
	auditSvc   *service.AuditService
}

// OnKeyCreated is set ONCE at startup by commercial edition to dispatch key emails.
// Nil in Community — no email is sent.
// NOT safe for concurrent writes — do not reassign at runtime.
var OnKeyCreated func(keyName, email, rawKey, lang string)

func NewKeyHandler(keySvc KeyService, teamRepo TeamRepository, rdb *redis.Client, auditSvc *service.AuditService) *KeyHandler {
	return &KeyHandler{keySvc: keySvc, teamRepo: teamRepo, rdb: rdb, auditSvc: auditSvc}
}

func (h *KeyHandler) WithUserRepo(userRepo UserRepository) *KeyHandler {
	h.userRepo = userRepo
	return h
}

// WithAuthorizer wires the RBAC action checker that decides whether the
// caller may file a key under a project. nil fails CLOSED: a handler without
// an authorizer is a wiring bug, not a licence to skip the check.
func (h *KeyHandler) WithAuthorizer(a ActionAuthorizer) *KeyHandler {
	h.authorizer = a
	return h
}

// canFileKeys reports whether the caller may choose the project and
// application a key is filed under.
func (h *KeyHandler) canFileKeys(c *gin.Context) bool {
	const action = "project:list"
	return h.authorizer != nil && h.authorizer.HasPermission(GetRoleID(c), action) && license.TierAllowsAction(action)
}

// asksFiling reports whether a key request names a project or application.
func asksFiling(projectID, applicationID *int64) bool {
	return (projectID != nil && *projectID != 0) || (applicationID != nil && *applicationID != 0)
}

// filingRejection names the error code a rejected project or application is
// answered with. The second result is false for any other error.
func filingRejection(err error) (string, bool) {
	switch {
	case errors.Is(err, service.ErrFilingCrossOrg):
		return ErrInsufficientPermissions, true
	case errors.Is(err, service.ErrProjectUnavailable):
		return ErrProjectUnavailable, true
	case errors.Is(err, service.ErrApplicationUnavailable):
		return ErrApplicationUnavailable, true
	case errors.Is(err, service.ErrFilingMismatch):
		return ErrFilingMismatch, true
	}
	return "", false
}

// filingErrorResp answers a rejected project or application. It reports false
// for any other error, which the caller handles as its own.
func filingErrorResp(c *gin.Context, err error) bool {
	code, rejected := filingRejection(err)
	if !rejected {
		return false
	}
	status := http.StatusBadRequest
	if code == ErrInsufficientPermissions {
		status = http.StatusForbidden
	}
	errorResp(c, status, code, err.Error())
	return true
}

// denyFiling answers a key write that names a project or application the
// caller is not allowed to choose.
func (h *KeyHandler) denyFiling(c *gin.Context, action, resourceID, name string) {
	if h.auditSvc != nil {
		h.auditSvc.LogFailure(c, action, "key", resourceID, name, service.AuditDetail(map[string]any{"reason": "permission_denied", "action": "project:list"}))
	}
	errorResp(c, http.StatusForbidden, ErrInsufficientPermissions, "insufficient permissions")
}

// checkKeyOwnership verifies the caller has access to the key.
// Admin sees all; an org admin manages every key of their own organization;
// anyone else must be a member of the key's team.
func (h *KeyHandler) checkKeyOwnership(c *gin.Context, key *model.APIKey) bool {
	if IsAdmin(c) {
		return true
	}
	if orgID := GetOrgID(c); ReadsWholeOrg(c) && orgID > 0 && key.OrgID != nil && *key.OrgID == orgID {
		return true
	}
	if key.TeamID == nil {
		return key.CreatedByID != nil && *key.CreatedByID == GetUserID(c)
	}
	_, err := h.teamRepo.GetMember(c.Request.Context(), *key.TeamID, GetUserID(c))
	return err == nil
}

// keyLimit is a request's rate limit under its field name.
type keyLimit struct {
	name  string
	value *int
}

// negativeLimit names the first of the limits that is below zero, or "" when
// none is. Zero means "no limit" for each of them, so a negative one is a
// mistake rather than a tighter limit. A limit the request left out is not
// looked at.
func negativeLimit(limits ...keyLimit) string {
	for _, l := range limits {
		if l.value != nil && *l.value < 0 {
			return l.name
		}
	}
	return ""
}

func (h *KeyHandler) Create(c *gin.Context) {
	var input struct {
		Name          string   `json:"name" binding:"required,max=64"`
		Email         string   `json:"email" binding:"omitempty,email"`
		Lang          string   `json:"lang"`
		AllowedModels []string `json:"allowed_models"`
		AllowedRoutes []string `json:"allowed_routes"`
		TPMLimit      int      `json:"tpm_limit"`
		RPMLimit      int      `json:"rpm_limit"`
		MaxBudget     float64  `json:"max_budget"`
		BudgetPeriod  string   `json:"budget_period"`
		MaxCalls      int      `json:"max_calls"`
		CallPeriod    string   `json:"call_period"`
		// In-flight requests allowed for this key at once, per process.
		// 0 follows the deployment's key-level limit.
		ConcurrencyLimit int        `json:"concurrency_limit"`
		ExpiresAt        *time.Time `json:"expires_at"`
		PriceMultiplier  *float64   `json:"price_multiplier"`
		// Filing under a project and application. 0 = none. A lone application
		// brings its project along.
		ProjectID     *int64 `json:"project_id"`
		ApplicationID *int64 `json:"application_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	if asksFiling(input.ProjectID, input.ApplicationID) && !h.canFileKeys(c) {
		h.denyFiling(c, "key:create", "", input.Name)
		return
	}
	if input.ExpiresAt != nil && input.ExpiresAt.Before(time.Now()) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "expires_at must be in the future")
		return
	}
	if input.BudgetPeriod != "" && !isValidPeriod(input.BudgetPeriod) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "budget_period_invalid"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBudgetPeriodInvalid, "budget_period must be daily, weekly, or monthly")
		return
	}
	if input.MaxBudget < 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "budget_negative"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBudgetNegative, "max_budget must be >= 0")
		return
	}
	if input.CallPeriod != "" && !isValidPeriod(input.CallPeriod) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "budget_period_invalid"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBudgetPeriodInvalid, "call_period must be daily, weekly, or monthly")
		return
	}
	if input.MaxCalls < 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "budget_period_invalid"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBudgetPeriodInvalid, "max_calls must be >= 0")
		return
	}
	if input.ConcurrencyLimit < 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "concurrency_limit must be >= 0")
		return
	}
	if name := negativeLimit(keyLimit{"tpm_limit", &input.TPMLimit}, keyLimit{"rpm_limit", &input.RPMLimit}); name != "" {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, name+" must be >= 0")
		return
	}
	if input.PriceMultiplier != nil && (*input.PriceMultiplier < 0.01 || *input.PriceMultiplier > 10) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "price_multiplier must be between 0.01 and 10")
		return
	}

	result, err := h.keySvc.Create(c.Request.Context(), &service.CreateKeyInput{
		Name:             input.Name,
		Email:            input.Email,
		AllowedModels:    input.AllowedModels,
		AllowedRoutes:    input.AllowedRoutes,
		TPMLimit:         input.TPMLimit,
		RPMLimit:         input.RPMLimit,
		MaxBudget:        input.MaxBudget,
		BudgetPeriod:     input.BudgetPeriod,
		MaxCalls:         input.MaxCalls,
		CallPeriod:       input.CallPeriod,
		ConcurrencyLimit: input.ConcurrencyLimit,
		ExpiresAt:        input.ExpiresAt,
		PriceMultiplier:  input.PriceMultiplier,
		CreatedByID:      GetUserID(c),
		TeamID:           GetTeamID(c),
		OrgID:            GetOrgID(c),
		ProjectID:        input.ProjectID,
		ApplicationID:    input.ApplicationID,
	})
	if err != nil {
		reason := "internal_error"
		if code, rejected := filingRejection(err); rejected {
			reason = code
		}
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:create", "key", "", input.Name, service.AuditDetail(map[string]any{"reason": reason, "error": err.Error()}))
		}
		if filingErrorResp(c, err) {
			return
		}
		internalErr(c, err, "create key failed")
		return
	}

	if h.auditSvc != nil {
		// The row names the key it created, by id as well as by name: names are
		// not unique, and every later row about the key (update, regenerate,
		// delete) carries the id.
		h.auditSvc.LogFromContext(c, "key:create", "key", fmt.Sprintf("%d", result.ID), input.Name, service.AuditDetail(map[string]any{"after": map[string]any{"name": input.Name, "key_prefix": result.KeyPrefix, "max_calls": input.MaxCalls, "call_period": input.CallPeriod, "concurrency_limit": input.ConcurrencyLimit, "project_id": result.ProjectID, "application_id": result.ApplicationID}}))
	}

	emailSent := false
	if input.Email != "" && OnKeyCreated != nil {
		OnKeyCreated(input.Name, input.Email, result.APIKey, input.Lang)
		emailSent = true
	}

	c.JSON(http.StatusCreated, gin.H{
		"data": gin.H{
			"key":        result.APIKey,
			"key_prefix": result.KeyPrefix,
			"email_sent": emailSent,
			"message":    "Save this key now. It will not be shown again.",
		},
	})
}

func (h *KeyHandler) List(c *gin.Context) {
	var keys []model.APIKey
	var err error
	// An org admin lists their organization's keys, team or no team, as the
	// platform admin does (org 0 = every organization).
	if ReadsWholeOrg(c) {
		keys, err = h.keySvc.List(c.Request.Context(), GetOrgID(c))
	} else {
		keys, err = h.keySvc.ListByTeam(c.Request.Context(), GetTeamID(c))
	}
	if err != nil {
		internalErr(c, err, "list keys failed")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": keys})
}

func (h *KeyHandler) Update(c *gin.Context) {
	id := parseID(c.Param("id"))
	if id == 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "invalid_id"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}

	var input struct {
		Name             *string    `json:"name"`
		Status           *int16     `json:"status"`
		TPMLimit         *int       `json:"tpm_limit"`
		RPMLimit         *int       `json:"rpm_limit"`
		MaxBudget        *float64   `json:"max_budget"`
		BudgetPeriod     *string    `json:"budget_period"`
		MaxCalls         *int       `json:"max_calls"`
		CallPeriod       *string    `json:"call_period"`
		ConcurrencyLimit *int       `json:"concurrency_limit"`
		AllowedModels    *[]string  `json:"allowed_models"`
		AllowedRoutes    *[]string  `json:"allowed_routes"`
		ExpiresAt        *time.Time `json:"expires_at"`
		PriceMultiplier  *float64   `json:"price_multiplier"`
		// Absent leaves the filing unchanged; 0 clears it. A changed project
		// without an application files the key under the project alone.
		ProjectID     *int64 `json:"project_id"`
		ApplicationID *int64 `json:"application_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	if asksFiling(input.ProjectID, input.ApplicationID) && !h.canFileKeys(c) {
		h.denyFiling(c, "key:update", fmt.Sprintf("%d", id), "")
		return
	}

	if input.ExpiresAt != nil && input.ExpiresAt.Before(time.Now()) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "expires_at must be in the future")
		return
	}
	var trimmedName string
	if input.Name != nil {
		trimmedName = strings.TrimSpace(*input.Name)
		if trimmedName == "" || utf8.RuneCountInString(trimmedName) > 64 {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "name must be between 1 and 64 characters")
			return
		}
	}
	if input.BudgetPeriod != nil && !isValidPeriod(*input.BudgetPeriod) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "budget_period_invalid"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBudgetPeriodInvalid, "budget_period must be daily, weekly, or monthly")
		return
	}
	if input.CallPeriod != nil && !isValidPeriod(*input.CallPeriod) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "budget_period_invalid"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBudgetPeriodInvalid, "call_period must be daily, weekly, or monthly")
		return
	}
	if input.MaxCalls != nil && *input.MaxCalls < 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "budget_period_invalid"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBudgetPeriodInvalid, "max_calls must be >= 0")
		return
	}
	if input.ConcurrencyLimit != nil && *input.ConcurrencyLimit < 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "concurrency_limit must be >= 0")
		return
	}
	if input.MaxBudget != nil && *input.MaxBudget < 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "budget_negative"}))
		}
		errorResp(c, http.StatusBadRequest, ErrBudgetNegative, "max_budget must be >= 0")
		return
	}
	if name := negativeLimit(keyLimit{"tpm_limit", input.TPMLimit}, keyLimit{"rpm_limit", input.RPMLimit}); name != "" {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, name+" must be >= 0")
		return
	}
	if input.PriceMultiplier != nil && (*input.PriceMultiplier < 0.01 || *input.PriceMultiplier > 10) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "price_multiplier must be between 0.01 and 10")
		return
	}

	orgID := GetOrgID(c)
	key, err := h.keySvc.GetByID(c.Request.Context(), orgID, id)
	if err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "key_not_found", "error": err.Error()}))
		}
		errorResp(c, http.StatusNotFound, ErrKeyNotFound, "key not found")
		return
	}

	if !h.checkKeyOwnership(c, key) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"reason": "insufficient_permissions"}))
		}
		errorResp(c, http.StatusForbidden, ErrInsufficientPermissions, "insufficient permissions")
		return
	}

	before := map[string]any{"name": key.Name, "status": key.Status, "tpm_limit": key.TPMLimit, "rpm_limit": key.RPMLimit, "max_budget": key.MaxBudget, "budget_period": key.BudgetPeriod, "allowed_models": string(key.AllowedModels), "allowed_routes": string(key.AllowedRoutes), "max_calls": key.MaxCalls, "call_period": key.CallPeriod, "concurrency_limit": key.ConcurrencyLimit, "expires_at": key.ExpiresAt, "price_multiplier": key.PriceMultiplier, "project_id": key.ProjectID, "application_id": key.ApplicationID}

	// A request that names neither leaves the filing alone.
	if input.ProjectID != nil || input.ApplicationID != nil {
		err := h.keySvc.FileKey(c.Request.Context(), key, input.ProjectID, input.ApplicationID)
		if err != nil {
			reason := "internal_error"
			if code, rejected := filingRejection(err); rejected {
				reason = code
			}
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", key.ID), key.Name, service.AuditDetail(map[string]any{"reason": reason, "error": err.Error()}))
			}
			if filingErrorResp(c, err) {
				return
			}
			internalErr(c, err, "update key failed")
			return
		}
	}

	if input.Name != nil {
		key.Name = trimmedName
	}
	if input.Status != nil {
		key.Status = *input.Status
	}
	if input.TPMLimit != nil {
		key.TPMLimit = *input.TPMLimit
	}
	if input.RPMLimit != nil {
		key.RPMLimit = *input.RPMLimit
	}
	if input.MaxBudget != nil {
		key.MaxBudget = *input.MaxBudget
	}
	if input.BudgetPeriod != nil {
		key.BudgetPeriod = *input.BudgetPeriod
	}
	if input.MaxCalls != nil {
		key.MaxCalls = *input.MaxCalls
	}
	if input.CallPeriod != nil {
		key.CallPeriod = *input.CallPeriod
	}
	if input.ConcurrencyLimit != nil {
		key.ConcurrencyLimit = *input.ConcurrencyLimit
	}
	if input.PriceMultiplier != nil {
		key.PriceMultiplier = *input.PriceMultiplier
	}
	if input.AllowedModels != nil {
		data, err := json.Marshal(*input.AllowedModels)
		if err != nil {
			slog.Warn("marshal allowed models failed", "error", err)
		}
		key.AllowedModels = data
	}
	if input.AllowedRoutes != nil {
		data, err := json.Marshal(*input.AllowedRoutes)
		if err != nil {
			slog.Warn("marshal allowed routes failed", "error", err)
		}
		key.AllowedRoutes = data
	}
	if input.ExpiresAt != nil {
		key.ExpiresAt = input.ExpiresAt
		// 重新激活：设置未来过期时间且未显式禁用 → 自动启用
		if input.ExpiresAt.After(time.Now()) && input.Status == nil {
			key.Status = 1
		}
	}

	if err := h.keySvc.Update(c.Request.Context(), key); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:update", "key", fmt.Sprintf("%d", key.ID), key.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
		}
		internalErr(c, err, "update key failed")
		return
	}

	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "key:update", "key", fmt.Sprintf("%d", key.ID), key.Name, service.AuditDetail(map[string]any{"before": before, "after": map[string]any{"name": key.Name, "status": key.Status, "tpm_limit": key.TPMLimit, "rpm_limit": key.RPMLimit, "max_budget": key.MaxBudget, "budget_period": key.BudgetPeriod, "allowed_models": string(key.AllowedModels), "allowed_routes": string(key.AllowedRoutes), "max_calls": key.MaxCalls, "call_period": key.CallPeriod, "concurrency_limit": key.ConcurrencyLimit, "expires_at": key.ExpiresAt, "price_multiplier": key.PriceMultiplier, "project_id": key.ProjectID, "application_id": key.ApplicationID}}))
	}
	c.JSON(http.StatusOK, gin.H{"data": key})
}

func (h *KeyHandler) Delete(c *gin.Context) {
	id := parseID(c.Param("id"))
	if id == 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:delete", "key", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "invalid_id"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}

	orgID := GetOrgID(c)
	key, err := h.keySvc.GetByID(c.Request.Context(), orgID, id)
	if err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:delete", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "key_not_found", "error": err.Error()}))
		}
		errorResp(c, http.StatusNotFound, ErrKeyNotFound, "key not found")
		return
	}

	if !h.checkKeyOwnership(c, key) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:delete", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"reason": "insufficient_permissions"}))
		}
		errorResp(c, http.StatusForbidden, ErrInsufficientPermissions, "insufficient permissions")
		return
	}

	// Clear Redis budget and call counters for this key
	if h.rdb != nil {
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		for _, pattern := range []string{
			fmt.Sprintf("budget:key:%d:*", id),
			fmt.Sprintf("calls:key:%d:*", id),
		} {
			var cursor uint64
			for {
				keys, next, err := h.rdb.Scan(bgCtx, cursor, pattern, 100).Result()
				if err != nil {
					break
				}
				for _, k := range keys {
					h.rdb.Del(bgCtx, k)
				}
				cursor = next
				if cursor == 0 {
					break
				}
			}
		}
		cancel()
	}

	if err := h.keySvc.Delete(c.Request.Context(), id); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:delete", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
		}
		internalErr(c, err, "delete key failed")
		return
	}

	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "key:delete", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"before": map[string]any{"name": key.Name}}))
	}
	c.JSON(http.StatusOK, gin.H{"data": "deleted"})
}

func (h *KeyHandler) Regenerate(c *gin.Context) {
	id := parseID(c.Param("id"))
	if id == 0 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:regenerate", "key", c.Param("id"), "", service.AuditDetail(map[string]any{"reason": "invalid_id"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidID, "invalid id")
		return
	}

	orgID := GetOrgID(c)
	key, err := h.keySvc.GetByID(c.Request.Context(), orgID, id)
	if err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:regenerate", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": "key_not_found", "error": err.Error()}))
		}
		errorResp(c, http.StatusNotFound, ErrKeyNotFound, "key not found")
		return
	}

	if !h.checkKeyOwnership(c, key) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:regenerate", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"reason": "insufficient_permissions"}))
		}
		errorResp(c, http.StatusForbidden, ErrInsufficientPermissions, "insufficient permissions")
		return
	}

	result, err := h.keySvc.Regenerate(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, repository.ErrKeyNotFound) || errors.Is(err, repository.ErrHashNotFound) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "key:regenerate", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"reason": "key_not_found", "error": err.Error()}))
			}
			errorResp(c, http.StatusNotFound, ErrKeyNotFound, "key not found")
			return
		}
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:regenerate", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"reason": "internal_error", "error": err.Error()}))
		}
		slog.Error("regenerate key failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "key:regenerate", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"key_name": key.Name, "key_prefix": result.KeyPrefix}))
	}

	emailSent := false
	if key.Email != nil && *key.Email != "" && OnKeyCreated != nil {
		OnKeyCreated(key.Name, *key.Email, result.APIKey, "")
		emailSent = true
	}

	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"key":        result.APIKey,
			"key_prefix": result.KeyPrefix,
			"email_sent": emailSent,
			"message":    "Save this key now. It will not be shown again.",
		},
	})
}

// Import registers existing vendor keys as gateway keys as-is (equal-value
// keys) so migrating apps only change base_url. Batch endpoint: every item is
// processed independently and reported per-item.
//
// Audit red line: the plaintext vendor key must never reach the audit log —
// only name/prefix/vendor/status are recorded.
func (h *KeyHandler) Import(c *gin.Context) {
	var input struct {
		Keys []service.ImportKeyItem `json:"keys" binding:"required,min=1,max=100,dive"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:import", "key", "", "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}

	results := h.keySvc.Import(c.Request.Context(), &service.ImportKeysInput{
		Items:       input.Keys,
		CreatedByID: GetUserID(c),
		OrgID:       GetOrgID(c),
		TeamID:      GetTeamID(c),
	})

	created := 0
	detail := make([]map[string]any, 0, len(results))
	for _, r := range results {
		item := map[string]any{"index": r.Index, "status": r.Status}
		if r.Status == service.ImportStatusCreated {
			created++
			item["name"] = r.Name
			item["key_prefix"] = r.KeyPrefix
		} else if r.Reason != "" {
			item["reason"] = r.Reason
		}
		if len(r.MissingModels) > 0 {
			item["missing_models"] = r.MissingModels
		}
		detail = append(detail, item)
	}

	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "key:import", "key", "", "", service.AuditDetail(map[string]any{
			"total":   len(results),
			"created": created,
			"items":   detail,
		}))
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"created": created,
		"results": results,
	}})
}

// Transfer reassigns ownership (and optionally team) of one or more API keys
// to another active user in the same organization.
func (h *KeyHandler) Transfer(c *gin.Context) {
	var input struct {
		KeyIDs       []int64 `json:"key_ids" binding:"required,min=1,max=200"`
		TargetUserID int64   `json:"target_user_id" binding:"required,gt=0"`
		TargetTeamID *int64  `json:"target_team_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:transfer", "key", "", "", service.AuditDetail(map[string]any{"reason": ErrInvalidRequest, "error": err.Error()}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
		return
	}
	if h.userRepo == nil {
		errorResp(c, http.StatusServiceUnavailable, ErrInvalidRequest, "user repository unavailable")
		return
	}
	orgID := GetOrgID(c)
	targetUser, err := h.userRepo.GetByID(c.Request.Context(), input.TargetUserID)
	if err != nil {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:transfer", "key", "", "", service.AuditDetail(map[string]any{"reason": ErrUserNotFound, "target_user_id": input.TargetUserID}))
		}
		errorResp(c, http.StatusBadRequest, ErrUserNotFound, "target user not found")
		return
	}
	if targetUser.Status != 1 {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:transfer", "key", "", targetUser.Username, service.AuditDetail(map[string]any{"reason": "target_user_disabled", "target_user_id": input.TargetUserID}))
		}
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "target user is disabled")
		return
	}
	if orgID != 0 && (targetUser.OrgID == nil || *targetUser.OrgID != orgID) {
		if h.auditSvc != nil {
			h.auditSvc.LogFailure(c, "key:transfer", "key", "", targetUser.Username, service.AuditDetail(map[string]any{"reason": ErrInsufficientPermissions}))
		}
		errorResp(c, http.StatusForbidden, ErrInsufficientPermissions, "target user is not in the same organization")
		return
	}
	if input.TargetTeamID != nil && *input.TargetTeamID > 0 && h.teamRepo != nil {
		team, err := h.teamRepo.GetByID(c.Request.Context(), *input.TargetTeamID)
		if err != nil || (orgID != 0 && (team.OrgID == nil || *team.OrgID != orgID)) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "key:transfer", "key", "", "", service.AuditDetail(map[string]any{"reason": "invalid_target_team", "target_team_id": *input.TargetTeamID}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "target team not found in organization")
			return
		}
	}

	seen := make(map[int64]struct{}, len(input.KeyIDs))
	dedupIDs := make([]int64, 0, len(input.KeyIDs))
	for _, id := range input.KeyIDs {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		key, err := h.keySvc.GetByID(c.Request.Context(), orgID, id)
		if err != nil {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "key:transfer", "key", fmt.Sprintf("%d", id), "", service.AuditDetail(map[string]any{"reason": ErrKeyNotFound}))
			}
			errorResp(c, http.StatusNotFound, ErrKeyNotFound, "api key not found")
			return
		}
		if !h.checkKeyOwnership(c, key) {
			if h.auditSvc != nil {
				h.auditSvc.LogFailure(c, "key:transfer", "key", fmt.Sprintf("%d", id), key.Name, service.AuditDetail(map[string]any{"reason": ErrInsufficientPermissions}))
			}
			errorResp(c, http.StatusForbidden, ErrInsufficientPermissions, "insufficient permissions to transfer key")
			return
		}
		dedupIDs = append(dedupIDs, id)
	}
	if len(dedupIDs) == 0 {
		errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "no valid key_ids provided")
		return
	}

	transferred, err := h.keySvc.TransferKeys(c.Request.Context(), orgID, dedupIDs, targetUser.ID, targetUser.Username, input.TargetTeamID)
	if err != nil {
		internalErr(c, err, "transfer api keys failed")
		return
	}
	ids := make([]int64, len(transferred))
	for i, k := range transferred {
		ids[i] = k.ID
	}
	if h.auditSvc != nil {
		h.auditSvc.LogFromContext(c, "key:transfer", "key", "", targetUser.Username, service.AuditDetail(map[string]any{
			"key_ids":         ids,
			"target_user_id":  targetUser.ID,
			"target_username": targetUser.Username,
			"target_team_id":  input.TargetTeamID,
			"transferred":     len(transferred),
		}))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"transferred":     len(transferred),
		"key_ids":         ids,
		"target_user_id":  targetUser.ID,
		"target_username": targetUser.Username,
	}})
}

func isValidPeriod(p string) bool {
	return p == "daily" || p == "weekly" || p == "monthly"
}
