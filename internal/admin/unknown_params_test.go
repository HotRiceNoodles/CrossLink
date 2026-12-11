package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/unknownparams"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnknownParamsHandler(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	rec := unknownparams.NewRecorder(rdb)
	contextManagement := unknownparams.Carried{Key: "param:context_management", Name: "context_management", Kind: unknownparams.KindParam, Shape: unknownparams.ShapeObject}
	rec.Record([]unknownparams.Item{
		{Carried: contextManagement, Seen: 1, Forwarded: 1, Rejected: 1,
			RejectedBy: []unknownparams.Rejection{{Provider: "zhipu-anthropic", Model: "glm-5", Count: 1}}},
		{Carried: contextManagement, Seen: 1, Forwarded: 1},
		{Carried: contextManagement, Seen: 1, Stripped: 1},
		// Turned away by the gateway itself: seen and refused, nothing else.
		{Carried: unknownparams.Carried{Key: "param:web_search_options", Name: "web_search_options", Kind: unknownparams.KindParam, Shape: unknownparams.ShapeObject},
			Seen: 4, Refused: 4},
	})
	require.Eventually(t, func() bool {
		s, err := rec.Summary(t.Context(), 1)
		return err == nil && s.Total == 2
	}, 5*time.Second, 5*time.Millisecond)

	get := func(target string, rec *unknownparams.Recorder) (*httptest.ResponseRecorder, map[string]any) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, target, nil)
		UnknownParamsHandler(rec)(c)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w, body
	}

	t.Run("default range is seven days", func(t *testing.T) {
		w, body := get("/admin/api/gateway/unknown-params", rec)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		data := body["data"].(map[string]any)
		assert.Equal(t, float64(7), data["days"])
		assert.Equal(t, float64(2), data["total"])
		params := data["params"].([]any)
		require.Len(t, params, 2)

		// Most seen first: the gateway-refused name.
		refused := params[0].(map[string]any)
		delete(refused, "last_seen")
		assert.Equal(t, map[string]any{
			"name": "web_search_options", "kind": "param", "shape": "object",
			"seen": float64(4), "forwarded": float64(0), "stripped": float64(0),
			"refused": float64(4), "rejected": float64(0),
		}, refused, "a gateway refusal names no upstream")

		row := params[1].(map[string]any)
		lastSeen := row["last_seen"]
		delete(row, "last_seen")
		assert.Equal(t, map[string]any{
			"name": "context_management", "kind": "param", "shape": "object",
			"seen": float64(3), "forwarded": float64(2), "stripped": float64(1), "refused": float64(0), "rejected": float64(1),
			// The upstream that refused, so the operator knows which one does not take it.
			"rejected_by": []any{map[string]any{"provider": "zhipu-anthropic", "model": "glm-5", "count": float64(1)}},
		}, row, "the Redis identity is not part of the contract")
		assert.Positive(t, lastSeen)
	})

	t.Run("an explicit range inside the retention window", func(t *testing.T) {
		for _, raw := range []string{"1", "35"} {
			days, err := strconv.Atoi(raw)
			require.NoError(t, err)
			w, body := get("/admin/api/gateway/unknown-params?days="+raw, rec)
			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, float64(days), body["data"].(map[string]any)["days"])
		}
	})

	t.Run("an invalid range is a 400 naming the parameter", func(t *testing.T) {
		for _, days := range []string{"0", "-1", "36", "abc", "1.5"} {
			w, body := get("/admin/api/gateway/unknown-params?days="+days, rec)
			require.Equal(t, http.StatusBadRequest, w.Code, "days=%s", days)
			assert.Equal(t, ErrUnknownParamsDaysRange, body["error_code"], "days=%s", days)
			assert.Contains(t, body["error"], "between 1 and 35")
		}
	})

	t.Run("without redis the census is empty, not an error", func(t *testing.T) {
		w, body := get("/admin/api/gateway/unknown-params", unknownparams.NewRecorder(nil))
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, map[string]any{"days": float64(7), "total": float64(0), "params": []any{}}, body["data"])
	})

	t.Run("a redis outage is reported, not shown as an empty census", func(t *testing.T) {
		dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
		t.Cleanup(func() { _ = dead.Close() })
		w, body := get("/admin/api/gateway/unknown-params", unknownparams.NewRecorder(dead))
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Equal(t, ErrUnknownParamsUnavailable, body["error_code"])
	})
}
