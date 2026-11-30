package admin

// Audits #26 / #30: the behavior ledger had no tenant scope at all — lists
// took an optional org_id filter, by-id lookups and verdicts used the bare
// primary key, and status/coverage aggregated every tenant. A tenant role
// holding behavior:view/manage could read and settle other orgs' anomalies
// and fingerprints, and learn every active (entity_type, entity_id) in the
// deployment.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/crosslink/internal/model"
)

// asCaller injects the identity JWTAuthMiddleware would have resolved.
func asCaller(roleName string, orgID int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set("user_id", int64(1))
		c.Set("username", "tester")
		c.Set("role_name", roleName)
		c.Set("org_id", orgID)
		c.Next()
	}
}

func newBehaviorLedgerRouter(db *gorm.DB, roleName string, orgID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	h := NewBehaviorHandler(db, nil, func() bool { return true })
	r := gin.New()
	r.Use(asCaller(roleName, orgID))
	r.GET("/behavior/anomalies", h.ListAnomalies)
	r.GET("/behavior/anomalies/:id", h.GetAnomaly)
	r.POST("/behavior/anomalies/:id/confirm", h.Confirm)
	r.POST("/behavior/anomalies/:id/dismiss", h.Dismiss)
	r.GET("/behavior/fingerprints", h.ListFingerprints)
	r.POST("/behavior/fingerprints/:id/approve", h.ApproveFingerprint)
	r.GET("/behavior/status", h.Status)
	r.GET("/behavior/coverage", h.Coverage)
	return r
}

func ledgerCall(r *gin.Engine, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func TestBehaviorLedger_TenantScoped(t *testing.T) {
	t.Parallel()
	db := newBehaviorTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.APIKey{}))

	org7, org8 := int64(7), int64(8)
	key7, key8 := int64(101), int64(801)
	now := time.Now().UTC()

	for _, k := range []struct {
		id  int64
		org int64
	}{{key7, org7}, {key8, org8}} {
		org := k.org
		require.NoError(t, db.Create(&model.APIKey{ID: k.id, Name: "k", KeyPrefix: "cl-k", KeyHash: "h-" + strconv.FormatInt(k.id, 10), Status: 1, OrgID: &org}).Error)
	}
	// One open anomaly per org plus one on the other org's org-entity.
	anomalies := []model.BehaviorAnomaly{
		{EventFingerprint: "fp-7", EntityType: "key", EntityID: key7, OrgID: &org7},
		{EventFingerprint: "fp-8", EntityType: "key", EntityID: key8, OrgID: &org8},
		{EventFingerprint: "fp-8-org", EntityType: "org", EntityID: org8, OrgID: &org8},
	}
	for i := range anomalies {
		a := &anomalies[i]
		a.MergeBucket, a.Band, a.Status = now.Unix()/14400, "suspicious", "open"
		a.FirstSeenAt, a.LastHitAt, a.WindowStart, a.WindowEnd = now, now, now, now.Add(time.Hour)
		require.NoError(t, db.Create(a).Error)
	}
	fingerprints := []model.BehaviorFingerprint{
		{EntityType: "key", EntityID: key7, DimensionSet: "ds-7", Template: "{}", Status: "candidate"},
		{EntityType: "key", EntityID: key8, DimensionSet: "ds-8", Template: "{}", Status: "candidate"},
	}
	for i := range fingerprints {
		require.NoError(t, db.Create(&fingerprints[i]).Error)
	}
	for _, key := range []int64{key7, key8} {
		require.NoError(t, db.Create(&model.BehaviorRollup{EntityType: "key", EntityID: key, Metric: "request_rate", BucketTs: now}).Error)
		require.NoError(t, db.Create(&model.BehaviorBaseline{
			EntityType: "key", EntityID: key, Metric: "request_rate", BucketKey: "9",
			WindowStart: now, WindowEnd: now, ComputedAt: now,
		}).Error)
	}
	require.NoError(t, db.Create(&model.BehaviorJobLock{Job: "learn", OwnerToken: "t", Fence: 1, LeaseUntil: now.Add(time.Minute)}).Error)

	// A tenant role in org 7: sees org 7's key only.
	tenant := newBehaviorLedgerRouter(db, model.RoleMember, org7)

	var list struct {
		Data  []model.BehaviorAnomaly `json:"data"`
		Total int64                   `json:"total"`
	}
	w := ledgerCall(tenant, http.MethodGet, "/behavior/anomalies")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Data, 1, "org 7 must see only its own anomaly")
	assert.Equal(t, key7, list.Data[0].EntityID)
	// The org_id query filter must not widen a tenant's view: still its own
	// single row, none of org 8's.
	w = ledgerCall(tenant, http.MethodGet, "/behavior/anomalies?org_id=8")
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Data, 1)
	assert.Equal(t, key7, list.Data[0].EntityID, "org_id=8 must not hand org 8's rows to org 7")

	for _, foreign := range anomalies[1:] {
		id := strconv.FormatInt(foreign.ID, 10)
		assert.Equal(t, http.StatusNotFound, ledgerCall(tenant, http.MethodGet, "/behavior/anomalies/"+id).Code,
			"another org's anomaly must not be readable")
		assert.Equal(t, http.StatusNotFound, ledgerCall(tenant, http.MethodPost, "/behavior/anomalies/"+id+"/dismiss").Code,
			"another org's anomaly must not be settleable")
	}
	var still model.BehaviorAnomaly
	require.NoError(t, db.First(&still, anomalies[1].ID).Error)
	assert.Equal(t, "open", still.Status, "a refused verdict must not change the row")

	var fps struct {
		Data  []model.BehaviorFingerprint `json:"data"`
		Total int64                       `json:"total"`
	}
	w = ledgerCall(tenant, http.MethodGet, "/behavior/fingerprints")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &fps))
	require.Len(t, fps.Data, 1)
	assert.Equal(t, key7, fps.Data[0].EntityID)
	assert.Equal(t, http.StatusNotFound, ledgerCall(tenant, http.MethodPost, "/behavior/fingerprints/"+strconv.FormatInt(fingerprints[1].ID, 10)+"/approve").Code)

	var status struct {
		Data struct {
			Jobs   []map[string]any `json:"jobs"`
			Counts map[string]int64 `json:"counts"`
		} `json:"data"`
	}
	w = ledgerCall(tenant, http.MethodGet, "/behavior/status")
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
	assert.Empty(t, status.Data.Jobs, "job locks are global runtime state")
	assert.Equal(t, map[string]int64{
		"rollups": 1, "baselines": 1, "seen_categories": 0,
		"anomalies_total": 1, "anomalies_open": 1, "fingerprints_candidate": 1,
	}, status.Data.Counts)

	var coverage struct {
		Data []struct {
			EntityType string `json:"entity_type"`
			EntityID   int64  `json:"entity_id"`
		} `json:"data"`
	}
	w = ledgerCall(tenant, http.MethodGet, "/behavior/coverage")
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &coverage))
	require.Len(t, coverage.Data, 1)
	assert.Equal(t, key7, coverage.Data[0].EntityID)

	// The platform admin still sees everything.
	admin := newBehaviorLedgerRouter(db, model.RoleAdmin, 0)
	w = ledgerCall(admin, http.MethodGet, "/behavior/anomalies")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	assert.Len(t, list.Data, 3)
	require.NoError(t, json.Unmarshal(ledgerCall(admin, http.MethodGet, "/behavior/status").Body.Bytes(), &status))
	assert.Len(t, status.Data.Jobs, 1)

	// A non-admin without an org has no tenant scope at all: nothing matches.
	orgless := newBehaviorLedgerRouter(db, model.RoleViewer, 0)
	w = ledgerCall(orgless, http.MethodGet, "/behavior/anomalies")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	assert.Empty(t, list.Data)
	require.NoError(t, json.Unmarshal(ledgerCall(orgless, http.MethodGet, "/behavior/coverage").Body.Bytes(), &coverage))
	assert.Empty(t, coverage.Data)
}

// Coverage concatenates the tenant condition into raw SQL. For the platform
// admin the condition is empty, which used to leave a dangling AND (the
// console's coverage page answered 500); and unbracketed, the OR in the
// tenant condition let its key branch bypass the window and metric filters.
func TestBehaviorCoverage_AdminListedAndTenantKeepsTheFilters(t *testing.T) {
	t.Parallel()
	db := newBehaviorTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.APIKey{}))

	org7, org8 := int64(7), int64(8)
	key7, key8 := int64(101), int64(801)
	now := time.Now().UTC()
	for _, k := range []struct {
		id  int64
		org int64
	}{{key7, org7}, {key8, org8}} {
		org := k.org
		require.NoError(t, db.Create(&model.APIKey{ID: k.id, Name: "k", KeyPrefix: "cl-k", KeyHash: "h-" + strconv.FormatInt(k.id, 10), Status: 1, OrgID: &org}).Error)
	}
	rollups := []model.BehaviorRollup{
		{EntityType: "key", EntityID: key7, Metric: "request_rate", Granularity: "hour", BucketTs: now},
		{EntityType: "key", EntityID: key8, Metric: "request_rate", Granularity: "hour", BucketTs: now},
		{EntityType: "key", EntityID: key7, Metric: "model:gpt", Granularity: "hour", BucketTs: now},
		{EntityType: "key", EntityID: key7, Metric: "error_rate", Granularity: "day", BucketTs: now},
		{EntityType: "key", EntityID: key7, Metric: "error_rate", Granularity: "hour", BucketTs: now.Add(-30 * 24 * time.Hour)},
	}
	for i := range rollups {
		require.NoError(t, db.Create(&rollups[i]).Error)
	}

	type coverRow struct {
		EntityID      int64 `json:"entity_id"`
		RollupMetrics int   `json:"rollup_metrics"`
	}
	coverageOf := func(roleName string, orgID int64) []coverRow {
		w := ledgerCall(newBehaviorLedgerRouter(db, roleName, orgID), http.MethodGet, "/behavior/coverage")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out struct {
			Data []coverRow `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out.Data
	}

	// Only the first rollup of each key is an hourly, in-window, non-model metric.
	want := []coverRow{{EntityID: key7, RollupMetrics: 1}, {EntityID: key8, RollupMetrics: 1}}
	assert.Equal(t, want, coverageOf(model.RoleAdmin, 0))

	tenant := coverageOf(model.RoleMember, org7)
	assert.Equal(t, want[:1], tenant, "org 7 sees its own key, and the filters still apply to it")

	assert.Empty(t, coverageOf(model.RoleViewer, 0))
}
