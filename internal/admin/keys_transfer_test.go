package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockUserRepo struct {
	users map[int64]*model.User
}

func (m *mockUserRepo) GetByID(_ context.Context, id int64) (*model.User, error) {
	u, ok := m.users[id]
	if !ok {
		return nil, repository.ErrKeyNotFound
	}
	return u, nil
}
func (m *mockUserRepo) List(_ context.Context) ([]model.User, error)               { return nil, nil }
func (m *mockUserRepo) ListAll(_ context.Context) ([]model.User, error)            { return nil, nil }
func (m *mockUserRepo) Create(_ context.Context, _ *model.User) error              { return nil }
func (m *mockUserRepo) Update(_ context.Context, _ *model.User) error              { return nil }
func (m *mockUserRepo) Delete(_ context.Context, _ int64) error                    { return nil }
func (m *mockUserRepo) CountByRoleName(_ context.Context, _ string) (int64, error) { return 1, nil }
func (m *mockUserRepo) UpdateColumnsByID(_ context.Context, _ int64, _ map[string]any) error {
	return nil
}

func TestKeyHandler_Transfer_SuccessAndGuards(t *testing.T) {
	t.Parallel()
	org1 := int64(7)
	org2 := int64(8)
	ownerID := int64(10)
	team1 := int64(50)

	users := &mockUserRepo{users: map[int64]*model.User{
		20: {ID: 20, Username: "alice", Status: 1, OrgID: &org1},
		21: {ID: 21, Username: "disabled", Status: 0, OrgID: &org1},
		22: {ID: 22, Username: "other-org", Status: 1, OrgID: &org2},
	}}
	keyRow := &model.APIKey{ID: 99, Name: "app-key", CreatedByID: &ownerID, OrgID: &org1}

	var gotIDs []int64
	var gotTargetUser int64
	var gotTeam *int64
	ks := &mockKeySvc{
		getByIDFn: func(_ context.Context, orgID, id int64) (*model.APIKey, error) {
			if id == 99 && (orgID == 0 || orgID == org1) {
				return keyRow, nil
			}
			return nil, repository.ErrKeyNotFound
		},
		transferKeysFn: func(_ context.Context, _ int64, ids []int64, uid int64, uname string, tid *int64) ([]model.APIKey, error) {
			gotIDs = ids
			gotTargetUser = uid
			gotTeam = tid
			return []model.APIKey{{ID: 99, Name: "app-key", CreatedByID: &uid, CreatedBy: uname, TeamID: tid}}, nil
		},
	}
	teams := &mockTeamRepo{
		getByIDFn: func(_ context.Context, id int64) (*model.Team, error) {
			if id == team1 {
				return &model.Team{ID: team1, OrgID: &org1}, nil
			}
			return nil, repository.ErrKeyNotFound
		},
	}
	h := NewKeyHandler(ks, teams, nil, nil).WithUserRepo(users)

	t.Run("rejects disabled target user", func(t *testing.T) {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/keys/transfer", map[string]any{
			"key_ids":        []int64{99},
			"target_user_id": 21,
		})
		setAdminContext(c, 1, 1, model.RoleAdmin)
		c.Set("org_id", org1)
		h.Transfer(c)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("rejects cross-org target user", func(t *testing.T) {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/keys/transfer", map[string]any{
			"key_ids":        []int64{99},
			"target_user_id": 22,
		})
		setAdminContext(c, 1, 1, model.RoleAdmin)
		c.Set("org_id", org1)
		h.Transfer(c)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("transfers key to active same-org user and team", func(t *testing.T) {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/keys/transfer", map[string]any{
			"key_ids":        []int64{99},
			"target_user_id": 20,
			"target_team_id": team1,
		})
		setAdminContext(c, 1, 1, model.RoleAdmin)
		c.Set("org_id", org1)
		h.Transfer(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var body struct {
			Data struct {
				Transferred    int     `json:"transferred"`
				KeyIDs         []int64 `json:"key_ids"`
				TargetUsername string  `json:"target_username"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, 1, body.Data.Transferred)
		assert.Equal(t, []int64{99}, gotIDs)
		assert.Equal(t, int64(20), gotTargetUser)
		require.NotNil(t, gotTeam)
		assert.Equal(t, team1, *gotTeam)
		assert.Equal(t, "alice", body.Data.TargetUsername)
	})

	_ = service.ImportStatusCreated
}
