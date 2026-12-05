package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func TestGuardrailCopyAndSecurityProfiles_WriteAuditLogs(t *testing.T) {
	t.Parallel()
	orgID := int64(7)
	env := newM3AEnv(t, false, orgID)
	db := env.db
	require.NoError(t, db.AutoMigrate(
		&model.AuditLog{},
		&guardrail.SecurityProfile{},
		&guardrail.SecurityProfileVersion{},
		&guardrail.SecurityProfileBinding{},
	))
	// manageableKeys issues a hand-written api_keys query (org / expires_at /
	// status / deleted_at); mirror the minimal table the sibling test uses.
	require.NoError(t, db.Exec("CREATE TABLE api_keys (id integer,org_id integer,team_id integer,created_by_id integer,expires_at datetime,status integer,deleted_at datetime)").Error)
	require.NoError(t, db.Exec("INSERT INTO api_keys(id,org_id,status) VALUES (11,7,1)").Error)
	// manageableKeys additionally demands the caller's role hold key:update
	// (newM3AEnv's role_permissions is the bare (role_id, action) table).
	require.NoError(t, db.Exec("INSERT INTO role_permissions VALUES(1,'key:update')").Error)

	auditCtx, auditCancel := context.WithCancel(context.Background())
	auditSvc := service.NewAuditService(repository.NewAuditLogRepo(db, dialect.NewSQLiteDialect(dialect.DBConfig{})), auditCtx)
	h := NewGuardrailHandler(db, env.svcA, auditSvc)
	// Seed a keyword rule to copy and an API key to bind.
	rule := guardrail.GuardrailRule{
		Name:   "orig-kw",
		Type:   "keyword_filter",
		Action: "block",
		Config: datatypes.JSON(`{"blocklist":["secret"]}`),
		OrgID:  &orgID,
	}
	require.NoError(t, db.Create(&rule).Error)
	const boundKeyID = 11

	// 1. CopyRule
	c, w := newTestContext(t, http.MethodPost, "/admin/api/guardrails/1/copy", map[string]any{"name": "copied-kw"})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Set("org_id", orgID)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", rule.ID)}}
	h.CopyRule(c)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	// 2. saveProfile (create)
	c, w = newTestContext(t, http.MethodPost, "/admin/api/prompt-security/profiles", map[string]any{
		"name":    "finance-app",
		"purpose": "internal finance QA",
	})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Set("org_id", orgID)
	h.saveProfile(c)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var created struct {
		Data guardrail.SecurityProfile `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))

	// 3. saveProfile (update)
	c, w = newTestContext(t, http.MethodPut, "/admin/api/prompt-security/profiles/x", map[string]any{
		"name":     "finance-app-v2",
		"purpose":  "internal finance QA updated",
		"revision": created.Data.Revision,
	})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Set("org_id", orgID)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.Data.ID)}}
	h.saveProfile(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// 4. publishProfile
	c, w = newTestContext(t, http.MethodPost, "/admin/api/prompt-security/profiles/x/publish", map[string]any{
		"revision": created.Data.Revision + 1,
	})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Set("org_id", orgID)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.Data.ID)}}
	h.publishProfile(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// 5. bindProfile then unbindProfile
	c, w = newTestContext(t, http.MethodPut, "/admin/api/prompt-security/bindings", map[string]any{
		"profile_id":  created.Data.ID,
		"api_key_ids": []int64{boundKeyID},
	})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Set("org_id", orgID)
	h.bindProfile(c)
	// Direct handler invocation skips the router's final WriteHeaderNow, so a
	// bare c.Status(204) would otherwise read back as the recorder default 200.
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())

	c, w = newTestContext(t, http.MethodPut, "/admin/api/prompt-security/bindings", map[string]any{
		"profile_id":  0,
		"api_key_ids": []int64{boundKeyID},
	})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Set("org_id", orgID)
	h.bindProfile(c)
	// Direct handler invocation skips the router's final WriteHeaderNow, so a
	// bare c.Status(204) would otherwise read back as the recorder default 200.
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())

	// 6. deleteProfile
	c, w = newTestContext(t, http.MethodDelete, "/admin/api/prompt-security/profiles/x", nil)
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Set("org_id", orgID)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.Data.ID)}}
	h.deleteProfile(c)
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())

	auditCancel()
	auditSvc.Wait()

	var logs []model.AuditLog
	require.NoError(t, db.Order("id ASC").Find(&logs).Error)
	actions := make([]string, len(logs))
	for i, l := range logs {
		actions[i] = l.Action
		assert.Equal(t, "success", l.Status)
	}
	assert.Equal(t, []string{
		"guardrail:copy",
		"security_profile:create",
		"security_profile:update",
		"security_profile:publish",
		"security_profile:bind",
		"security_profile:bind",
		"security_profile:delete",
	}, actions)
}
