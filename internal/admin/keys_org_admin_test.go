package admin

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// An org admin manages the keys of their organization — the rule the usage
// page and DataLens already follow (SeesWholeOrg). The key handlers used to
// know only the platform admin and "member of the key's team", so an org
// admin, who is in no team, listed nothing and could open no key.

func TestKeyHandler_List_OrgAdminListsTheOrganization(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		role                  string
		orgID, teamID         int64
		wantByOrg, wantByTeam []int64 // nil = that listing was not asked for
	}{
		{"org admin inside their organization", model.RoleOrgAdmin, 9, 0, []int64{9}, nil},
		{"org admin who is in a team too", model.RoleOrgAdmin, 9, 7, []int64{9}, nil},
		{"org admin with no organization", model.RoleOrgAdmin, 0, 0, nil, []int64{0}},
		{"team member", model.RoleMember, 9, 7, nil, []int64{7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			keySvc, _ := defaultKeyMocks()
			var byOrg, byTeam []int64
			keySvc.listFn = func(_ context.Context, orgID int64) ([]model.APIKey, error) {
				byOrg = append(byOrg, orgID)
				return nil, nil
			}
			keySvc.listByTeamFn = func(_ context.Context, teamID int64) ([]model.APIKey, error) {
				byTeam = append(byTeam, teamID)
				return nil, nil
			}
			c, w := newTestContext(t, http.MethodGet, "/admin/api/keys", nil)
			setAdminContext(c, 1, 1, tc.role)
			c.Set("org_id", tc.orgID)
			c.Set("team_id", tc.teamID)

			newKeyHandler(keySvc, nil).List(c)

			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, tc.wantByOrg, byOrg, "listed by organization")
			assert.Equal(t, tc.wantByTeam, byTeam, "listed by team")
		})
	}
}

func TestKeyHandler_Update_OrgAdminManagesTheOrganizationsKeys(t *testing.T) {
	t.Parallel()
	otherCreator := int64(77)
	for _, tc := range []struct {
		name    string
		role    string
		orgID   int64
		keyOrg  *int64
		want    int
		updated bool
	}{
		{"a key of their organization", model.RoleOrgAdmin, 9, testInt64Ptr(9), http.StatusOK, true},
		{"a key of another organization", model.RoleOrgAdmin, 9, testInt64Ptr(8), http.StatusForbidden, false},
		{"a key of no organization", model.RoleOrgAdmin, 9, nil, http.StatusForbidden, false},
		{"an org admin with no organization", model.RoleOrgAdmin, 0, testInt64Ptr(9), http.StatusForbidden, false},
		{"a team member is not an org admin", model.RoleMember, 9, testInt64Ptr(9), http.StatusForbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			keySvc, teamRepo := defaultKeyMocks()
			// Nobody here is a member of the key's team, and nobody made it.
			teamRepo.getMemberFn = func(context.Context, int64, int64) (*model.TeamMember, error) {
				return nil, gorm.ErrRecordNotFound
			}
			keySvc.getByIDFn = func(context.Context, int64, int64) (*model.APIKey, error) {
				return &model.APIKey{ID: 1, Name: "k", OrgID: tc.keyOrg, CreatedByID: &otherCreator}, nil
			}
			updated := false
			keySvc.updateFn = func(_ context.Context, _ *model.APIKey) error {
				updated = true
				return nil
			}
			c, w := newTestContext(t, http.MethodPut, "/admin/api/keys/1", map[string]any{"name": "renamed"})
			setAdminContext(c, 1, 1, tc.role)
			c.Set("org_id", tc.orgID)
			setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

			newKeyHandler(keySvc, teamRepo).Update(c)

			assert.Equal(t, tc.want, w.Code, w.Body.String())
			assert.Equal(t, tc.updated, updated)
		})
	}
}

// Zero means "no limit" for every key limit, so a negative one is a mistake
// and not a tighter limit: both are refused, on create as on update.
func TestKeyHandler_RefusesNegativeLimits(t *testing.T) {
	t.Parallel()

	t.Run("create", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			body map[string]any
			want int
		}{
			{"negative tpm", map[string]any{"name": "k", "tpm_limit": -1}, http.StatusBadRequest},
			{"negative rpm", map[string]any{"name": "k", "rpm_limit": -5}, http.StatusBadRequest},
			{"zero tpm is no limit", map[string]any{"name": "k", "tpm_limit": 0}, http.StatusCreated},
			{"positive tpm", map[string]any{"name": "k", "tpm_limit": 1000}, http.StatusCreated},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				keySvc, _ := defaultKeyMocks()
				created := false
				keySvc.createFn = func(_ context.Context, _ *service.CreateKeyInput) (*service.CreateKeyResult, error) {
					created = true
					return &service.CreateKeyResult{APIKey: "cl-testkey", KeyPrefix: "cl-te"}, nil
				}
				c, w := newTestContext(t, http.MethodPost, "/admin/api/keys", tc.body)
				setAdminContext(c, 1, 1, model.RoleAdmin)

				newKeyHandler(keySvc, nil).Create(c)

				require.Equal(t, tc.want, w.Code, w.Body.String())
				assert.Equal(t, tc.want == http.StatusCreated, created)
				if tc.want == http.StatusBadRequest {
					var resp map[string]any
					decodeResponse(t, w, &resp)
					assert.Equal(t, ErrInvalidRequest, resp["error_code"])
				}
			})
		}
	})

	t.Run("update", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			body map[string]any
			want int
			code string
		}{
			{"negative tpm", map[string]any{"tpm_limit": -1}, http.StatusBadRequest, ErrInvalidRequest},
			{"negative rpm", map[string]any{"rpm_limit": -5}, http.StatusBadRequest, ErrInvalidRequest},
			{"negative budget", map[string]any{"max_budget": -10.0}, http.StatusBadRequest, ErrBudgetNegative},
			{"zero tpm is no limit", map[string]any{"tpm_limit": 0}, http.StatusOK, ""},
			{"positive budget", map[string]any{"max_budget": 12.5}, http.StatusOK, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				keySvc, _ := defaultKeyMocks()
				updated := false
				keySvc.updateFn = func(_ context.Context, _ *model.APIKey) error {
					updated = true
					return nil
				}
				c, w := newTestContext(t, http.MethodPut, "/admin/api/keys/1", tc.body)
				setAdminContext(c, 1, 1, model.RoleAdmin)
				setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

				newKeyHandler(keySvc, nil).Update(c)

				require.Equal(t, tc.want, w.Code, w.Body.String())
				assert.Equal(t, tc.want == http.StatusOK, updated)
				if tc.code != "" {
					var resp map[string]any
					decodeResponse(t, w, &resp)
					assert.Equal(t, tc.code, resp["error_code"])
				}
			})
		}
	})
}

func TestKeyHandler_Update_Name(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		body     map[string]any
		wantCode int
		wantName string
	}{
		{"omitted leaves name untouched", map[string]any{"tpm_limit": 100}, http.StatusOK, "old-key"},
		{"trimmed rename succeeds", map[string]any{"name": "  prod-gateway  "}, http.StatusOK, "prod-gateway"},
		{"64 runes succeeds", map[string]any{"name": strings.Repeat("键", 64)}, http.StatusOK, strings.Repeat("键", 64)},
		{"empty string rejected", map[string]any{"name": ""}, http.StatusBadRequest, "old-key"},
		{"whitespace only rejected", map[string]any{"name": "   \t "}, http.StatusBadRequest, "old-key"},
		{"65 runes rejected", map[string]any{"name": strings.Repeat("键", 65)}, http.StatusBadRequest, "old-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			keySvc, _ := defaultKeyMocks()
			keySvc.getByIDFn = func(_ context.Context, _ int64, id int64) (*model.APIKey, error) {
				return &model.APIKey{ID: id, Name: "old-key", Status: 1}, nil
			}
			var saved *model.APIKey
			keySvc.updateFn = func(_ context.Context, k *model.APIKey) error {
				cp := *k
				saved = &cp
				return nil
			}
			c, w := newTestContext(t, http.MethodPut, "/admin/api/keys/1", tc.body)
			setAdminContext(c, 1, 1, model.RoleAdmin)
			setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

			newKeyHandler(keySvc, nil).Update(c)

			require.Equal(t, tc.wantCode, w.Code, w.Body.String())
			if tc.wantCode == http.StatusOK {
				require.NotNil(t, saved)
				assert.Equal(t, tc.wantName, saved.Name)
				var resp struct {
					Data model.APIKey `json:"data"`
				}
				decodeResponse(t, w, &resp)
				assert.Equal(t, tc.wantName, resp.Data.Name)
			} else {
				assert.Nil(t, saved)
				var resp map[string]any
				decodeResponse(t, w, &resp)
				assert.Equal(t, ErrInvalidRequest, resp["error_code"])
			}
		})
	}
}
