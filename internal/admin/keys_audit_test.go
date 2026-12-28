package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The audit row of a created key names the key by its id, as the rows about
// the key that follow it do: the name alone does not identify it (names are
// not unique), and the plaintext is never written.
func TestKeyHandler_Create_AuditRowNamesTheKeyByID(t *testing.T) {
	t.Parallel()
	env := newConcurrencyLimitEnv(t)
	keySvc, _ := defaultKeyMocks()
	keySvc.createFn = func(_ context.Context, _ *service.CreateKeyInput) (*service.CreateKeyResult, error) {
		return &service.CreateKeyResult{APIKey: "cl-plaintext-secret", KeyPrefix: "cl-plai", ID: 42}, nil
	}
	h := NewKeyHandler(keySvc, nil, nil, env.audit)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/keys", map[string]any{"name": "bot-key"})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	h.Create(c)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	env.stop()
	env.audit.Wait()
	var logs []model.AuditLog
	require.NoError(t, env.db.Order("id ASC").Find(&logs).Error)
	require.Len(t, logs, 1)
	row := logs[0]
	assert.Equal(t, "key:create", row.Action)
	assert.Equal(t, "success", row.Status)
	assert.Equal(t, "42", row.ResourceID, "resource_id names the key the row is about")
	assert.Equal(t, "bot-key", row.ResourceName)
	var detail map[string]any
	require.NoError(t, json.Unmarshal(row.Detail, &detail), row.Detail)
	after, ok := detail["after"].(map[string]any)
	require.True(t, ok, "detail.after: %s", row.Detail)
	assert.Equal(t, "cl-plai", after["key_prefix"])
	assert.NotContains(t, string(row.Detail), "cl-plaintext-secret", "the audit trail never carries the plaintext key")
}
