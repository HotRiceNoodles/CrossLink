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

func TestUsageHandler_RequestAndSessionFilters_AndDisplayNames(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}, &model.APIKey{}, &model.Team{}, &model.Provider{}, &model.ProviderAccount{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	team := model.Team{Name: "platform-team", DisplayName: "Platform Billing"}
	require.NoError(t, db.Create(&team).Error)
	prov := model.Provider{Name: "openai-main", DisplayName: "OpenAI Primary", BaseURL: "https://api.example.com", Status: 1}
	require.NoError(t, db.Create(&prov).Error)
	key := model.APIKey{Name: "billing-bot", KeyHash: "hash-usage-1", KeyPrefix: "cl-bill", Status: 1, TeamID: &team.ID}
	require.NoError(t, db.Create(&key).Error)

	now := time.Now().UTC()
	row1 := model.UsageLog{
		RequestID: "req-alpha-001", SessionID: "sess-xyz-1",
		APIKeyID: &key.ID, TeamID: &team.ID, ProviderID: &prov.ID,
		RouteType: "openai", ModelRequested: "gpt-4o", ModelUsed: "gpt-4o",
		StatusCode: 200, CreatedAt: now,
	}
	row2 := model.UsageLog{
		RequestID: "req-beta-002", SessionID: "sess-xyz-2",
		APIKeyID: &key.ID, TeamID: &team.ID, ProviderID: &prov.ID,
		RouteType: "openai", ModelRequested: "gpt-4o", ModelUsed: "gpt-4o",
		StatusCode: 200, CreatedAt: now,
	}
	require.NoError(t, db.Create(&row1).Error)
	require.NoError(t, db.Create(&row2).Error)
	// Older than the list's default 30-day window: a lookup by id must still find it.
	oldRow := model.UsageLog{
		RequestID: "req-old-045", SessionID: "sess-old-1",
		APIKeyID: &key.ID, TeamID: &team.ID, ProviderID: &prov.ID,
		RouteType: "openai", ModelRequested: "gpt-4o", ModelUsed: "gpt-4o",
		StatusCode: 200, CreatedAt: now.AddDate(0, 0, -45),
	}
	require.NoError(t, db.Create(&oldRow).Error)

	h := NewUsageHandler(db, "", nil)

	// Filter by request_id
	c, w := newTestContext(t, http.MethodGet, "/admin/api/usage?request_id=req-alpha-001", nil)
	setAdminContext(c, 1, 1, model.RoleAdmin)
	h.List(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var listResp struct {
		Data []struct {
			RequestID    string `json:"request_id"`
			APIKeyName   string `json:"api_key_name"`
			APIKeyPrefix string `json:"api_key_prefix"`
			TeamName     string `json:"team_name"`
			ProviderName string `json:"provider_name"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listResp))
	require.Len(t, listResp.Data, 1)
	assert.Equal(t, "req-alpha-001", listResp.Data[0].RequestID)
	assert.Equal(t, "billing-bot", listResp.Data[0].APIKeyName)
	assert.Equal(t, "cl-bill", listResp.Data[0].APIKeyPrefix)
	assert.Equal(t, "Platform Billing", listResp.Data[0].TeamName)
	assert.Equal(t, "OpenAI Primary", listResp.Data[0].ProviderName)

	// Filter by session_id
	c, w = newTestContext(t, http.MethodGet, "/admin/api/usage?session_id=sess-xyz-2", nil)
	setAdminContext(c, 1, 1, model.RoleAdmin)
	h.List(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listResp))
	require.Len(t, listResp.Data, 1)
	assert.Equal(t, "req-beta-002", listResp.Data[0].RequestID)

	// Get detail also includes display names
	c, w = newTestContext(t, http.MethodGet, "/admin/api/usage/1", nil)
	setAdminContext(c, 1, 1, model.RoleAdmin)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", row1.ID)}}
	h.Get(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var detailResp struct {
		Data struct {
			APIKeyName   string `json:"api_key_name"`
			TeamName     string `json:"team_name"`
			ProviderName string `json:"provider_name"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detailResp))
	assert.Equal(t, "billing-bot", detailResp.Data.APIKeyName)
	assert.Equal(t, "Platform Billing", detailResp.Data.TeamName)
	assert.Equal(t, "OpenAI Primary", detailResp.Data.ProviderName)
}

// The default 30-day list window (U-04 scan bound) must not hide a row the
// user is looking up by an exact, indexed id — however old it is.
func TestUsageHandler_ExactIdLookupIgnoresDefaultWindow(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	oldRow := model.UsageLog{
		RequestID: "req-old-045", SessionID: "sess-old-1",
		RouteType: "openai", ModelRequested: "gpt-4o", ModelUsed: "gpt-4o",
		StatusCode: 200, CreatedAt: time.Now().UTC().AddDate(0, 0, -45),
	}
	require.NoError(t, db.Create(&oldRow).Error)
	h := NewUsageHandler(db, "", nil)

	// total comes from a separate COUNT query: it must see the same filters as
	// the list, or the pagination total is an unbounded scan of the whole table.
	list := func(url string) (int, int) {
		c, w := newTestContext(t, http.MethodGet, url, nil)
		setAdminContext(c, 1, 1, model.RoleAdmin)
		h.List(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data []model.UsageLog `json:"data"`
		}
		var page struct {
			Pagination struct {
				Total int `json:"total"`
			} `json:"pagination"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		return len(resp.Data), page.Pagination.Total
	}

	rows, total := list("/admin/api/usage")
	assert.Equal(t, 0, rows, "the default window bounds an unfiltered list")
	assert.Equal(t, 0, total, "and its pagination count")
	rows, total = list("/admin/api/usage?request_id=req-old-045")
	assert.Equal(t, 1, rows, "an exact request id reaches past the window")
	assert.Equal(t, 1, total)
	rows, _ = list("/admin/api/usage?session_id=sess-old-1")
	assert.Equal(t, 1, rows, "so does an exact session id")
}
