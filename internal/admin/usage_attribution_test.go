package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type usageAttrRow struct {
	RequestID       string `json:"request_id"`
	UserName        string `json:"user_name"`
	UserDeleted     bool   `json:"user_deleted"`
	ProjectName     string `json:"project_name"`
	ProjectDeleted  bool   `json:"project_deleted"`
	ApplicationName string `json:"application_name"`
	CostCenterName  string `json:"cost_center_name"`
}

// The usage list reads the four attribution columns back: each one narrows the
// list and each one comes back as a name. A row from before the columns
// existed is filed under its key's current holder, in the filter and in the
// name alike, and a deleted owner keeps its name.
func TestUsageHandler_AttributionFiltersAndNames(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.APIKey{}, &model.User{}, &model.Role{},
		&model.Project{}, &model.Application{}, &model.CostCenter{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	alice := model.User{Username: "alice", DisplayName: "Alice Zhang"}
	bob := model.User{Username: "bob", DisplayName: "Bob Li"}
	require.NoError(t, db.Create(&alice).Error)
	require.NoError(t, db.Create(&bob).Error)

	// The project is deleted after its rows exist, as happens in production.
	project := model.Project{OrgID: 1, Name: "mobile-app", CreatedByID: alice.ID}
	require.NoError(t, db.Create(&project).Error)
	app := model.Application{OrgID: 1, ProjectID: project.ID, Name: "mobile-chat", CreatedByID: alice.ID}
	require.NoError(t, db.Create(&app).Error)
	costCenter := model.CostCenter{OrgID: 1, Name: "marketing", CreatedByID: alice.ID}
	require.NoError(t, db.Create(&costCenter).Error)

	aliceKey := model.APIKey{Name: "alice-key", KeyHash: "h-alice", KeyPrefix: "cl-al", Status: 1, CreatedByID: &alice.ID,
		ProjectID: &project.ID, ApplicationID: &app.ID}
	require.NoError(t, db.Create(&aliceKey).Error)
	bobKey := model.APIKey{Name: "bob-key", KeyHash: "h-bob", KeyPrefix: "cl-bob", Status: 1, CreatedByID: &bob.ID,
		ProjectID: &project.ID}
	require.NoError(t, db.Create(&bobKey).Error)

	now := time.Now().UTC()
	filed := model.UsageLog{
		RequestID: "req-filed", APIKeyID: &aliceKey.ID, RouteType: "openai", StatusCode: 200, CreatedAt: now,
		UserID: &alice.ID, ProjectID: &project.ID, ApplicationID: &app.ID, CostCenterID: &costCenter.ID,
	}
	// Written before user_id existed: no user of its own.
	legacy := model.UsageLog{
		RequestID: "req-legacy", APIKeyID: &aliceKey.ID, RouteType: "openai", StatusCode: 200, CreatedAt: now,
		ProjectID: &project.ID, ApplicationID: &app.ID,
	}
	other := model.UsageLog{
		RequestID: "req-other", APIKeyID: &bobKey.ID, RouteType: "openai", StatusCode: 200, CreatedAt: now,
		UserID: &bob.ID, ProjectID: &project.ID,
	}
	for _, row := range []*model.UsageLog{&filed, &legacy, &other} {
		require.NoError(t, db.Create(row).Error)
	}
	require.NoError(t, db.Delete(&project).Error)

	h := NewUsageHandler(db, "", nil)
	requestIDs := func(rows []usageAttrRow) []string {
		ids := make([]string, len(rows))
		for i := range rows {
			ids[i] = rows[i].RequestID
		}
		return ids
	}
	list := func(query string) []usageAttrRow {
		c, w := newTestContext(t, http.MethodGet, "/admin/api/usage?"+query, nil)
		setAdminContext(c, 1, 1, model.RoleAdmin)
		h.List(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data       []usageAttrRow `json:"data"`
			Pagination struct {
				Total int `json:"total"`
			} `json:"pagination"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, len(resp.Data), resp.Pagination.Total, "the count sees the same filter as the list")
		t.Logf("%s -> %v", query, requestIDs(resp.Data))
		return resp.Data
	}

	// Each exact filter keeps its own rows.
	assert.ElementsMatch(t, []string{"req-filed", "req-legacy", "req-other"}, requestIDs(list("project_id="+fmt.Sprint(project.ID))))
	assert.ElementsMatch(t, []string{"req-filed", "req-legacy"}, requestIDs(list("application_id="+fmt.Sprint(app.ID))))
	assert.ElementsMatch(t, []string{"req-filed"}, requestIDs(list("cost_center_id="+fmt.Sprint(costCenter.ID))))
	assert.ElementsMatch(t, []string{"req-other"}, requestIDs(list("user_id="+fmt.Sprint(bob.ID))))
	// The legacy row has no user: the key's current holder stands in.
	assert.ElementsMatch(t, []string{"req-filed", "req-legacy"}, requestIDs(list("user_id="+fmt.Sprint(alice.ID))))

	rows := list("cost_center_id=" + fmt.Sprint(costCenter.ID))
	require.Len(t, rows, 1)
	assert.Equal(t, "Alice Zhang", rows[0].UserName)
	assert.False(t, rows[0].UserDeleted)
	assert.Equal(t, "mobile-app", rows[0].ProjectName, "a deleted project keeps naming its rows")
	assert.True(t, rows[0].ProjectDeleted)
	assert.Equal(t, "mobile-chat", rows[0].ApplicationName)

	rows = list("request_id=req-legacy")
	require.Len(t, rows, 1)
	assert.Equal(t, "Alice Zhang", rows[0].UserName, "the legacy row is shown under the key's current holder")
	assert.Empty(t, rows[0].CostCenterName)

	// The detail endpoint resolves the same names.
	c, w := newTestContext(t, http.MethodGet, "/admin/api/usage/1", nil)
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(filed.ID)}}
	h.Get(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var detail struct {
		Data usageAttrRow `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
	assert.Equal(t, "Alice Zhang", detail.Data.UserName)
	assert.Equal(t, "mobile-app", detail.Data.ProjectName)
	assert.True(t, detail.Data.ProjectDeleted)
	assert.Equal(t, "marketing", detail.Data.CostCenterName)
}
