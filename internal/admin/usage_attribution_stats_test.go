package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// attrSeed is one usage row of the attribution fixture. The label fields name
// the owner each attribution column points at; "" means the column is NULL.
type attrSeed struct {
	label, key, model string
	user              string
	project, app, cc  string
	team, org         int64
	cost, billable    float64
	in, out, cacheRd  int
	cacheDiscount     float64
	old               bool // outside the default 7-day window
}

type attrFixture struct {
	h       *UsageHandler
	alice   model.User
	bob     model.User
	project model.Project
	otherP  model.Project
	app     model.Application
	cc      model.CostCenter
}

// newAttributionDB seeds, all inside the default window unless marked old:
//
//	filed     alice's key, user alice, project P, app A, cost center C
//	legacy    alice's key, no user (written before user_id existed), P, A
//	bob       bob's key,   user bob,   P, model m-b
//	free      alice's unfiled key, user alice, no project
//	other-org organization 2, project Q
//	team7     team 7, user alice, P — the only row a team-7 member may see
//	old       P, 30 days ago
//
// Organization 1 owns everything but other-org. P is deleted after its rows
// exist, as happens in production.
func newAttributionDB(t *testing.T) *attrFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.APIKey{}, &model.User{}, &model.Role{},
		&model.Project{}, &model.Application{}, &model.CostCenter{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	f := &attrFixture{}
	f.alice = model.User{Username: "alice", DisplayName: "Alice Zhang"}
	f.bob = model.User{Username: "bob"} // no display name: falls back to the username
	require.NoError(t, db.Create(&f.alice).Error)
	require.NoError(t, db.Create(&f.bob).Error)

	f.project = model.Project{OrgID: 1, Name: "mobile-app", CreatedByID: f.alice.ID}
	f.otherP = model.Project{OrgID: 2, Name: "other-org-project", CreatedByID: f.alice.ID}
	f.cc = model.CostCenter{OrgID: 1, Name: "marketing", CreatedByID: f.alice.ID}
	require.NoError(t, db.Create(&f.project).Error)
	require.NoError(t, db.Create(&f.otherP).Error)
	require.NoError(t, db.Create(&f.cc).Error)
	f.app = model.Application{OrgID: 1, ProjectID: f.project.ID, Name: "mobile-chat", CreatedByID: f.alice.ID}
	require.NoError(t, db.Create(&f.app).Error)

	keys := map[string]*int64{}
	for _, k := range []model.APIKey{
		{Name: "alice-key", KeyHash: "h-alice", KeyPrefix: "cl-al", Status: 1, CreatedByID: &f.alice.ID, ProjectID: &f.project.ID, ApplicationID: &f.app.ID},
		{Name: "bob-key", KeyHash: "h-bob", KeyPrefix: "cl-bob", Status: 1, CreatedByID: &f.bob.ID, ProjectID: &f.project.ID},
		{Name: "free-key", KeyHash: "h-free", KeyPrefix: "cl-free", Status: 1, CreatedByID: &f.alice.ID},
	} {
		require.NoError(t, db.Create(&k).Error)
		id := k.ID
		keys[k.Name] = &id
	}

	rows := []attrSeed{
		{label: "filed", key: "alice-key", model: "m-a", user: "alice", project: "mobile-app", app: "mobile-chat", cc: "marketing", org: 1,
			cost: 0.30, billable: 0.30, in: 100, out: 10},
		{label: "legacy", key: "alice-key", model: "m-a", project: "mobile-app", app: "mobile-chat", org: 1, cost: 0.10},
		{label: "bob", key: "bob-key", model: "m-b", user: "bob", project: "mobile-app", org: 1, cost: 0.50},
		{label: "free", key: "free-key", model: "m-a", user: "alice", org: 1, cost: 0.05},
		{label: "other-org", key: "alice-key", model: "m-a", project: "other-org-project", org: 2, cost: 9},
		{label: "team7", key: "alice-key", model: "m-a", user: "alice", project: "mobile-app", team: 7, org: 1,
			cost: 1.0, billable: 0.6, in: 20, out: 5, cacheRd: 50, cacheDiscount: 0.02},
		{label: "old", key: "alice-key", model: "m-a", project: "mobile-app", org: 1, cost: 2, old: true},
	}
	now := time.Now().UTC()
	for _, s := range rows {
		row := model.UsageLog{RequestID: "req-" + s.label, APIKeyID: keys[s.key], RouteType: "openai", ModelRequested: s.model,
			StatusCode: 200, OrgID: &s.org, Cost: s.cost, BillableCost: s.billable, Currency: "CNY",
			InputTokens: s.in, OutputTokens: s.out, CacheReadTokens: s.cacheRd, CreatedAt: now}
		if s.user == "alice" {
			row.UserID = &f.alice.ID
		}
		if s.user == "bob" {
			row.UserID = &f.bob.ID
		}
		switch s.project {
		case "mobile-app":
			row.ProjectID = &f.project.ID
		case "other-org-project":
			row.ProjectID = &f.otherP.ID
		}
		if s.app != "" {
			row.ApplicationID = &f.app.ID
		}
		if s.cc != "" {
			row.CostCenterID = &f.cc.ID
		}
		if s.team != 0 {
			team := s.team
			row.TeamID = &team
		}
		if s.cacheDiscount != 0 {
			d := s.cacheDiscount
			row.CacheDiscount = &d
		}
		if s.old {
			row.CreatedAt = now.AddDate(0, 0, -30)
		}
		require.NoError(t, db.Create(&row).Error)
	}
	require.NoError(t, db.Delete(&f.project).Error)
	f.h = NewUsageHandler(db, "", nil)
	return f
}

type attributionResp struct {
	Data       []AttributionStat `json:"data"`
	Pagination struct {
		Total    int64 `json:"total"`
		Page     int   `json:"page"`
		PageSize int   `json:"page_size"`
	} `json:"pagination"`
}

// serve calls the handler as the given caller: role and team decide the team
// scope, orgID the tenant scope (0 = platform). The raw recorder is returned:
// callers assert the status themselves.
func (f *attrFixture) serve(t *testing.T, query, role string, teamID, orgID int64) *httptest.ResponseRecorder {
	t.Helper()
	c, w := newTestContext(t, http.MethodGet, "/admin/api/usage/attribution?"+query, nil)
	setAdminContext(c, 1, 1, role)
	c.Set("team_id", teamID)
	if orgID != 0 {
		c.Set("org_id", orgID)
	}
	f.h.Attribution(c)
	return w
}

// get serves a 200 response as an administrator of orgID and decodes it.
func (f *attrFixture) get(t *testing.T, query string, orgID int64) attributionResp {
	t.Helper()
	w := f.serve(t, query, model.RoleAdmin, 0, orgID)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp attributionResp
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp
}

func attrByID(rows []AttributionStat) map[int64]AttributionStat {
	out := make(map[int64]AttributionStat, len(rows))
	for _, r := range rows {
		out[r.ID] = r
	}
	return out
}

// The attribution summary groups requests, tokens and cost by one owner over
// the list filters. Each dimension gets its own rows, requests without an
// owner land in the id-0 bucket, a deleted owner keeps its name, and rows
// from before user_id existed count under the holder of their key.
func TestUsageHandler_Attribution_GroupsEachDimension(t *testing.T) {
	t.Parallel()
	f := newAttributionDB(t)
	const adminOrg1 = int64(1)

	t.Run("project", func(t *testing.T) {
		resp := f.get(t, "by=project", adminOrg1)
		require.Len(t, resp.Data, 2)
		assert.Equal(t, int64(2), resp.Pagination.Total, "one project plus the unassigned bucket")
		project := resp.Data[0]
		assert.Equal(t, f.project.ID, project.ID, "most billable cost first")
		assert.Equal(t, "mobile-app", project.Name, "a deleted project keeps naming its rows")
		assert.True(t, project.Deleted)
		// filed, legacy, bob and team7.
		assert.Equal(t, int64(4), project.TotalRequests)
		assert.Equal(t, int64(135), project.TotalTokens)
		assert.InDelta(t, 1.9, project.TotalCost, 1e-9)
		assert.InDelta(t, 1.5, project.TotalBillableCost, 1e-9, "0.3 + 0.1 + 0.5 + 0.6")
		free := resp.Data[1]
		assert.Equal(t, int64(0), free.ID)
		assert.Empty(t, free.Name, "the unassigned bucket has no name")
		assert.False(t, free.Deleted)
		assert.Equal(t, int64(1), free.TotalRequests)
	})

	t.Run("application", func(t *testing.T) {
		resp := f.get(t, "by=application", adminOrg1)
		require.Len(t, resp.Data, 2)
		// bob, free and team7 carry no application, and together they cost more than the app.
		assert.Equal(t, int64(0), resp.Data[0].ID)
		assert.Equal(t, int64(3), resp.Data[0].TotalRequests)
		assert.InDelta(t, 1.15, resp.Data[0].TotalBillableCost, 1e-9, "0.5 + 0.05 + 0.6")
		app := resp.Data[1]
		assert.Equal(t, f.app.ID, app.ID)
		assert.Equal(t, "mobile-chat", app.Name)
		assert.False(t, app.Deleted)
		assert.Equal(t, int64(2), app.TotalRequests, "filed and legacy")
	})

	t.Run("cost_center", func(t *testing.T) {
		rows := attrByID(f.get(t, "by=cost_center", adminOrg1).Data)
		require.Len(t, rows, 2)
		assert.Equal(t, "marketing", rows[f.cc.ID].Name)
		assert.Equal(t, int64(1), rows[f.cc.ID].TotalRequests, "filed only")
		assert.Equal(t, int64(4), rows[0].TotalRequests, "legacy, bob, free and team7 carry no cost center")
	})

	t.Run("user", func(t *testing.T) {
		resp := f.get(t, "by=user", adminOrg1)
		require.Len(t, resp.Data, 2, "a user is always resolved, so there is no unassigned bucket")
		alice, bob := resp.Data[0], resp.Data[1]
		assert.Equal(t, f.alice.ID, alice.ID, "alice costs more and comes first")
		assert.Equal(t, "Alice Zhang", alice.Name)
		// filed (own user), legacy (the key's holder), free and team7.
		assert.Equal(t, int64(4), alice.TotalRequests, "a row from before user_id existed counts under the key's holder")
		assert.Equal(t, int64(135), alice.TotalTokens, "filed 110 + team7 25")
		assert.InDelta(t, 1.05, alice.TotalBillableCost, 1e-9, "0.3 + 0.1 + 0.05 + 0.6")
		assert.Equal(t, int64(1), alice.CacheRequests)
		assert.InDelta(t, 0.02, alice.CacheDiscount, 1e-9)
		assert.Equal(t, f.bob.ID, bob.ID)
		assert.Equal(t, "bob", bob.Name, "a user without a display name is named by the username")
		assert.Equal(t, int64(1), bob.TotalRequests)
	})
}

// The summary narrows with the list filters and the time window, and a
// person's row counts exactly what a search for that person returns.
func TestUsageHandler_Attribution_FiltersAndWindow(t *testing.T) {
	t.Parallel()
	f := newAttributionDB(t)

	t.Run("list filters narrow every dimension", func(t *testing.T) {
		resp := f.get(t, "by=project&model=m-b", 1)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, f.project.ID, resp.Data[0].ID)
		assert.Equal(t, int64(1), resp.Data[0].TotalRequests)
		assert.InDelta(t, 0.5, resp.Data[0].TotalBillableCost, 1e-9)

		// filed, legacy and team7 are alice's and in P; only filed and legacy carry the app.
		rows := attrByID(f.get(t, "by=application&project_id="+fmt.Sprint(f.project.ID)+"&user_id="+fmt.Sprint(f.alice.ID), 1).Data)
		assert.Equal(t, int64(2), rows[f.app.ID].TotalRequests)
		assert.Equal(t, int64(1), rows[0].TotalRequests)

		assert.Empty(t, f.get(t, "by=project&status=4xx", 1).Data)
	})

	t.Run("a person's row equals what a search for that person returns", func(t *testing.T) {
		var alice AttributionStat
		for _, u := range f.get(t, "by=user", 1).Data {
			if u.ID == f.alice.ID {
				alice = u
			}
		}
		var reqs int64
		var billable float64
		for _, p := range f.get(t, "by=project&user_id="+fmt.Sprint(f.alice.ID), 1).Data {
			reqs += p.TotalRequests
			billable += p.TotalBillableCost
		}
		assert.Equal(t, alice.TotalRequests, reqs)
		assert.InDelta(t, alice.TotalBillableCost, billable, 1e-9)
	})

	t.Run("default window is 7 days", func(t *testing.T) {
		assert.Equal(t, int64(4), f.get(t, "by=project", 1).Data[0].TotalRequests)
		assert.Equal(t, int64(5), f.get(t, "by=project&days=60", 1).Data[0].TotalRequests,
			"the 30-day-old row joins once the window covers it")
	})
}

// The tenant scope sees only its organization, the platform scope sees every
// organization, a team member sees the team's rows with the upstream cost
// masked, and a member without a team sees nothing.
func TestUsageHandler_Attribution_Scopes(t *testing.T) {
	t.Parallel()
	f := newAttributionDB(t)

	t.Run("tenant scope sees only its organization", func(t *testing.T) {
		resp := f.get(t, "by=project", 2)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, f.otherP.ID, resp.Data[0].ID)
		assert.Equal(t, "other-org-project", resp.Data[0].Name)
	})

	t.Run("platform scope sees every organization", func(t *testing.T) {
		resp := f.get(t, "by=project", 0)
		require.Len(t, resp.Data, 3)
		assert.Equal(t, f.otherP.ID, resp.Data[0].ID, "the other organization's single request costs the most")
		assert.Equal(t, f.project.ID, resp.Data[1].ID)
	})

	t.Run("team scope and cost masking for a team member", func(t *testing.T) {
		w := f.serve(t, "by=project", model.RoleMember, 7, 1)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp attributionResp
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Data, 1)
		row := resp.Data[0]
		assert.Equal(t, f.project.ID, row.ID)
		assert.Equal(t, int64(1), row.TotalRequests, "only team 7's row")
		assert.Equal(t, row.TotalBillableCost, row.TotalCost, "upstream cost is replaced by the billable cost")
		assert.Zero(t, row.CacheDiscount, "the upstream-basis discount is hidden")
		assert.True(t, row.Deleted, "scope does not hide the owner's state")

		w = f.serve(t, "by=user", model.RoleMember, 7, 1)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Data, 1)
		assert.Equal(t, f.alice.ID, resp.Data[0].ID)
	})

	t.Run("a member without a team sees an empty list", func(t *testing.T) {
		w := f.serve(t, "by=project", model.RoleMember, 0, 1)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), `"data":[]`)
	})

	// An org admin is not in a team; the role, not a membership, is what
	// widens their scope.
	t.Run("an org admin reads the whole organization on the billable basis", func(t *testing.T) {
		for _, team := range []int64{0, 7} {
			w := f.serve(t, "by=project", model.RoleOrgAdmin, team, 1)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var resp attributionResp
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Len(t, resp.Data, 2, "team %d: the project and the unassigned bucket", team)
			project := resp.Data[0]
			assert.Equal(t, f.project.ID, project.ID)
			assert.Equal(t, int64(4), project.TotalRequests, "filed, legacy, bob and team7")
			assert.InDelta(t, 1.5, project.TotalCost, 1e-9, "not the upstream 1.9")
			assert.Equal(t, project.TotalBillableCost, project.TotalCost, "the org admin does not read the upstream cost")
			assert.Zero(t, project.CacheDiscount, "the upstream-basis discount is hidden")
			assert.Equal(t, int64(1), resp.Data[1].TotalRequests, "the row without a project")
		}
	})
}

func TestUsageHandler_Attribution_Pagination(t *testing.T) {
	t.Parallel()
	f := newAttributionDB(t)

	resp := f.get(t, "by=user&limit=1&page=2", 1)
	require.Len(t, resp.Data, 1)
	assert.Equal(t, f.bob.ID, resp.Data[0].ID, "second page of one row each")
	assert.Equal(t, int64(2), resp.Pagination.Total, "total counts groups, not requests")
	assert.Equal(t, 2, resp.Pagination.Page)
	assert.Equal(t, 1, resp.Pagination.PageSize)

	resp = f.get(t, "by=user&limit=500", 1)
	assert.Equal(t, 100, resp.Pagination.PageSize, "the page size is capped")
}

func TestUsageHandler_Attribution_RejectsUnknownDimension(t *testing.T) {
	t.Parallel()
	f := newAttributionDB(t)
	for _, query := range []string{"", "by=team", "by=provider", "by=Project"} {
		w := f.serve(t, query, model.RoleAdmin, 0, 1)
		assert.Equal(t, http.StatusBadRequest, w.Code, "query %q: body=%s", query, w.Body.String())
		assert.Contains(t, w.Body.String(), `"error_code":"invalid_request"`, "query %q", query)
	}
}

// Nothing matching is an empty list in an envelope, not a bare empty body:
// the console reads pagination off the same response.
func TestUsageHandler_Attribution_NoMatchIsAnEmptyList(t *testing.T) {
	t.Parallel()
	f := newAttributionDB(t)
	resp := f.get(t, "by=project&model=no-such-model", 1)
	assert.Empty(t, resp.Data)
	assert.Equal(t, int64(0), resp.Pagination.Total)
	assert.Equal(t, 1, resp.Pagination.Page)
}
