package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestPlaygroundVideo_EncryptionNotConfiguredReturns503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	taskSvc := service.NewVideoTaskService(rdb, nil, nil, nil)
	t.Cleanup(taskSvc.Close)
	// resolver is nil on purpose: preflight must fail before calling upstream.
	h := &PlaygroundHandler{taskSvc: taskSvc}

	// VideoGenerate preflight -> 503
	{
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/admin/api/playground/video", bytes.NewBufferString(`{"model":"sora","prompt":"ocean waves"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		h.VideoGenerate(c)

		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		var resp map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, ErrEncryptionNotConfigured, resp["error_code"])
		require.Contains(t, resp["error"], "CL_ENCRYPTION_KEY")
	}

	// GetVideoStatus when a Redis task record exists -> 503
	require.NoError(t, rdb.HSet(t.Context(), "cl:video:task:video_pg1", map[string]any{
		"upstream_task_id": "up-1",
		"provider_name":    "p1",
		"api_key_enc":      "cipher",
		"org_id":           "1",
	}).Err())
	{
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "taskId", Value: "video_pg1"}}
		c.Set("org_id", int64(1))
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/playground/video/video_pg1", nil)
		h.GetVideoStatus(c)

		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		var resp map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, ErrEncryptionNotConfigured, resp["error_code"])
	}
}
