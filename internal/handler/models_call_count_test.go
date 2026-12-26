package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"
)

// Listing models asks no model anything: like every other request that reaches
// no upstream, it does not consume the key's call limit. It used to — a client
// that lists models to find out what it may call spent a call per listing.
func TestListModels_DoesNotConsumeTheCallLimit(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: glogger.Default.LogMode(glogger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderModel{}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	NewModelsHandler(db).ListModels(c)

	assert.Equal(t, http.StatusOK, w.Code)
	skip, ok := c.Get("skip_call_count")
	require.True(t, ok, "the listing must tell the budget settle it reaches no upstream")
	assert.True(t, skip.(bool))
}
