package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// /health is the readiness probe: ready while the database answers, and not
// ready the moment the process begins to drain — so a pod that is shutting
// down leaves the Service's endpoints on the probe's say-so too, not only
// on Kubernetes' asynchronous removal (docs/design/stateless-scale-out.md §4).
func TestHealthReadinessReflectsDraining(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	dm := NewDrainingManager()
	r := gin.New()
	r.GET("/health", healthCheck(db, dm))

	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
		return w
	}
	w := get()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"status":"ok"}`, w.Body.String())

	// The shutdown path: Drain sets the flag and waits for what is in flight
	// (nothing here), exactly as the SIGTERM handler calls it.
	done := make(chan int64, 1)
	go func() { done <- dm.Drain(5 * time.Second) }()
	waitForDrain(t, dm)
	w = get()
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "a draining pod is not ready")
	assert.JSONEq(t, `{"status":"draining"}`, w.Body.String())
	assert.Equal(t, int64(0), <-done)
}

func waitForDrain(t *testing.T, dm *DrainingManager) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if dm.IsDraining() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the drain never started")
}
