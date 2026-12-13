package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"
)

// The fallback row the failure logger writes for a refused request carries
// the attribution AttributionResolve stamped on the context.
func TestUsageLogGatewayRejection_CarriesAttribution(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: glogger.Default.LogMode(glogger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	svc := service.NewUsageService(repository.NewUsageLogRepo(db))

	cacheCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	costCenter := int64(9)
	cache := NewTeamCache(attributionTeamRepo{team: &model.Team{CostCenterID: &costCenter}}, cacheCtx)
	holder, project, application, teamID := int64(7), int64(3), int64(4), int64(5)

	r := gin.New()
	r.Use(UsageLog(svc))
	r.Use(func(c *gin.Context) { // stands in for Auth
		c.Set("api_key", &model.APIKey{ID: 11, CreatedByID: &holder, ProjectID: &project, ApplicationID: &application, TeamID: &teamID})
		c.Set("org_id", int64(1))
	})
	r.Use(AttributionResolve(cache))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		writeGatewayError(c, http.StatusTooManyRequests, "rate_limit_error", "too many concurrent requests for this key, try again later")
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)))
	require.Equal(t, http.StatusTooManyRequests, w.Code)

	row := waitForUsageRow(t, db)
	require.Equal(t, int64(11), derefID(row.APIKeyID))
	require.Equal(t, int64(7), derefID(row.UserID), "the key holder is the person behind the row")
	require.Equal(t, int64(3), derefID(row.ProjectID))
	require.Equal(t, int64(4), derefID(row.ApplicationID))
	require.Equal(t, int64(9), derefID(row.CostCenterID), "the cost center is the key's team's")
}

func derefID(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}
