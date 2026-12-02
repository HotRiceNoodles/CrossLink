package handler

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

func TestVideoHandler_EncryptionNotConfiguredReturns503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	taskSvc := service.NewVideoTaskService(rdb, nil, nil, nil)
	t.Cleanup(taskSvc.Close)
	// resolver is nil on purpose: preflight must fail before route resolution or
	// upstream submission.
	h := NewVideoHandler(taskSvc, nil, nil, nil, nil, nil, nil)

	// CreateVideo preflight -> 503 with explicit code
	{
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewBufferString(`{"model":"sora","prompt":"ocean waves"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		h.CreateVideo(c)

		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		var resp map[string]map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, "encryption_not_configured", resp["error"]["code"])
		require.Contains(t, resp["error"]["message"], "CL_ENCRYPTION_KEY")
	}

	// GetVideo when a Redis task record exists -> 503 with explicit code
	require.NoError(t, rdb.HSet(t.Context(), "cl:video:task:video_abc", map[string]any{
		"upstream_task_id": "up-1",
		"provider_name":    "p1",
		"api_key_enc":      "cipher",
		"org_id":           "1",
	}).Err())
	{
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "video_abc"}}
		c.Set("org_id", int64(1))
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/videos/video_abc", nil)
		h.GetVideo(c)

		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		var resp map[string]map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, "encryption_not_configured", resp["error"]["code"])
	}
}
