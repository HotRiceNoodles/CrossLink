package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type filingCalls struct {
	created          *service.CreateKeyInput
	filedProject     *int64
	filedApplication *int64
	updated          int
}

// newFilingHandler builds a key handler over an org-7 key 99 and records what
// reaches the key service.
func newFilingHandler(authorizer ActionAuthorizer, fileErr error) (*KeyHandler, *filingCalls) {
	calls := &filingCalls{}
	keyRow := &model.APIKey{ID: 99, Name: "app-key", OrgID: testInt64Ptr(7)}
	h := NewKeyHandler(&mockKeySvc{
		getByIDFn: func(_ context.Context, orgID, id int64) (*model.APIKey, error) {
			if id == 99 && (orgID == 0 || orgID == 7) {
				return keyRow, nil
			}
			return nil, repository.ErrKeyNotFound
		},
		createFn: func(_ context.Context, input *service.CreateKeyInput) (*service.CreateKeyResult, error) {
			calls.created = input
			if fileErr != nil {
				return nil, fileErr
			}
			return &service.CreateKeyResult{APIKey: "cl-test", ID: 99}, nil
		},
		fileKeyFn: func(_ context.Context, key *model.APIKey, projectID, applicationID *int64) error {
			calls.filedProject, calls.filedApplication = projectID, applicationID
			return fileErr
		},
		updateFn: func(_ context.Context, key *model.APIKey) error {
			calls.updated++
			return nil
		},
	}, nil, nil, nil).WithAuthorizer(authorizer)
	return h, calls
}

func filingCreate(t *testing.T, h *KeyHandler, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	c, w := newTestContext(t, http.MethodPost, "/admin/api/keys", body)
	setAdminContext(c, 1, 1, model.RoleAdmin)
	h.Create(c)
	return w
}

func filingUpdate(t *testing.T, h *KeyHandler, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	c, w := newTestContext(t, http.MethodPut, "/admin/api/keys/99", body)
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Params = gin.Params{{Key: "id", Value: "99"}}
	h.Update(c)
	return w
}

func filingErrorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var resp struct {
		Code string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	return resp.Code
}

// Naming a project or application on a key write takes project:list in the
// caller's role and in the license tier. A handler wired without an authorizer
// denies it outright; a write that names neither needs no permission.
// Not parallel: it switches the process-wide license tier.
func TestKeyHandler_FilingNeedsTheProjectListAction(t *testing.T) {
	withTier(t, "enterprise")
	withAction := stubAuthorizer{roles: map[int64]map[string]bool{1: {"project:list": true}}}
	withoutAction := stubAuthorizer{roles: map[int64]map[string]bool{1: {"key:create": true}}}

	h, calls := newFilingHandler(nil, nil)
	w := filingCreate(t, h, map[string]any{"name": "k", "project_id": 3})
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.Equal(t, ErrInsufficientPermissions, filingErrorCode(t, w))
	assert.Nil(t, calls.created, "a denied write never reaches the key service")

	h, _ = newFilingHandler(nil, nil)
	w = filingCreate(t, h, map[string]any{"name": "k"})
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	h, calls = newFilingHandler(withoutAction, nil)
	w = filingUpdate(t, h, map[string]any{"rpm_limit": 5, "application_id": 4})
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.Zero(t, calls.updated)

	h, calls = newFilingHandler(withAction, nil)
	w = filingCreate(t, h, map[string]any{"name": "k", "project_id": 3, "application_id": 0})
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.NotNil(t, calls.created)
	require.NotNil(t, calls.created.ProjectID)
	assert.Equal(t, int64(3), *calls.created.ProjectID, "the filing travels to the key service")

	h, calls = newFilingHandler(withAction, nil)
	w = filingUpdate(t, h, map[string]any{"project_id": 3, "application_id": 4})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotNil(t, calls.filedProject)
	require.NotNil(t, calls.filedApplication)
	assert.Equal(t, int64(3), *calls.filedProject)
	assert.Equal(t, int64(4), *calls.filedApplication)
	assert.Equal(t, 1, calls.updated)

	// Clearing names nothing, so it needs no permission.
	h, calls = newFilingHandler(nil, nil)
	w = filingUpdate(t, h, map[string]any{"project_id": 0})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotNil(t, calls.filedProject)
	assert.Zero(t, *calls.filedProject)

	withTier(t, "community")
	h, calls = newFilingHandler(withAction, nil)
	w = filingCreate(t, h, map[string]any{"name": "k", "project_id": 3})
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.Nil(t, calls.created, "the action is outside the community tier's action set")
}

// A rejected filing answers with its own code and never saves the key; any
// other failure from the key service stays an internal error.
func TestKeyHandler_FilingRejectionsMapToTheirCodes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{service.ErrFilingMismatch, http.StatusBadRequest, ErrFilingMismatch},
		{service.ErrProjectUnavailable, http.StatusBadRequest, ErrProjectUnavailable},
		{service.ErrApplicationUnavailable, http.StatusBadRequest, ErrApplicationUnavailable},
		{service.ErrFilingCrossOrg, http.StatusForbidden, ErrInsufficientPermissions},
		{errors.New("boom"), http.StatusInternalServerError, "internal_error"},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			h, calls := newFilingHandler(nil, tc.err)
			w := filingUpdate(t, h, map[string]any{"project_id": 0})
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, filingErrorCode(t, w))
			assert.Zero(t, calls.updated, "a rejected filing is not saved")

			h, _ = newFilingHandler(nil, tc.err)
			w = filingCreate(t, h, map[string]any{"name": "k", "project_id": 0})
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, filingErrorCode(t, w))
		})
	}
}
