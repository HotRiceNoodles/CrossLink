package admin

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Rows of requests the gateway rejected before it knew the model (failed
// auth, forbidden, rate-limited) name no model. They must stay out of the
// per-model ranking even when they outnumber every real model, while the
// request and error totals keep counting them.
func TestUsageModelDistribution_LeavesOutRowsWithoutModel(t *testing.T) {
	t.Parallel()
	db, h := cacheBreakdownDB(t)
	noModel := model.UsageLog{
		RouteType: "openai", ModelRequested: service.UsageNoModel, ModelUsed: service.UsageNoModel,
		StatusCode: 401, ErrorType: "auth_failure", Currency: "CNY", CreatedAt: time.Now(),
	}
	// A fresh struct per insert: Create backfills the autoincrement id.
	for i := 0; i < 20; i++ {
		row := noModel
		require.NoError(t, db.Create(&row).Error)
	}
	// Empty-string model_requested (e.g. integrity_probe rows) must also be
	// excluded from the per-model ranking while remaining in overall totals.
	for i := 0; i < 5; i++ {
		require.NoError(t, db.Create(&model.UsageLog{
			RouteType: "integrity_probe", ModelRequested: "", ModelUsed: "",
			StatusCode: 200, Currency: "CNY", CreatedAt: time.Now(),
		}).Error)
	}

	w := doGet(t, "/admin/api/usage/models?days=7", h.ModelDistribution)
	var resp struct {
		Data []ModelDist `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data, 2, "model-a and model-b only; body=%s", w.Body.String())
	for _, m := range resp.Data {
		assert.NotEqual(t, service.UsageNoModel, m.Model)
		assert.NotEmpty(t, m.Model)
	}

	w = doGet(t, "/admin/api/usage/stats", h.Stats)
	var totals struct {
		Data struct {
			TotalRequests int64   `json:"total_requests"`
			ErrorRate     float64 `json:"error_rate"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &totals))
	assert.Equal(t, int64(30), totals.Data.TotalRequests, "5 fixture rows + 20 rejected + 5 probe rows")
	assert.InDelta(t, 20.0/30.0, totals.Data.ErrorRate, 1e-9, "the rejected requests are still failures of the gateway")
}

// The list endpoint is the log: a row without a model stays reachable there,
// and a model filter never matches it.
func TestUsageList_KeepsRowsWithoutModel(t *testing.T) {
	t.Parallel()
	db, h := cacheBreakdownDB(t)
	require.NoError(t, db.Create(&model.UsageLog{
		RouteType: "openai", ModelRequested: service.UsageNoModel, ModelUsed: service.UsageNoModel,
		StatusCode: 403, ErrorType: "forbidden", Currency: "CNY", CreatedAt: time.Now(),
	}).Error)

	w := doGet(t, "/admin/api/usage", h.List)
	assert.Contains(t, w.Body.String(), `"model_requested":"`+service.UsageNoModel+`"`)
}
