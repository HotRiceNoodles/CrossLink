package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A /v1/responses request assembled from a context template names it on its
// usage row (usage_logs.template_id), as the chat and messages rows do.
func TestResponses_RowNamesTheContextTemplate(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	usageSvc, db := newUsageSvc(t)
	h := &ResponsesHandler{usageSvc: usageSvc}
	route := &router.RouteResult{Provider: &responsesShortStream{name: "short", done: true}, ProviderModel: "m", ProviderRow: &model.Provider{ID: 1}}

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set("template_id", int64(9))
	h.logSuccess(c, route, &domain.ResponsesRequest{Model: "m"}, time.Now(), 0, 0)

	row := oneUsageRow(t, db)
	require.NotNil(t, row.TemplateID, "the template that assembled the request is on the row")
	assert.EqualValues(t, 9, *row.TemplateID)
}
