package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestRecovery_NoPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(Recovery())
	r.GET("/", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

// Recovery is mounted on the whole engine, so a panic answers in the envelope
// of whichever route family broke — never one vendor's shape everywhere.
func TestRecovery_PanicRecovered(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct{ name, path, want string }{
		{"OpenAI route", "/v1/chat/completions", `{"error":{"code":"api_error","message":"internal server error","type":"api_error"}}`},
		{"Anthropic route", "/v1/messages", `{"type":"error","error":{"type":"api_error","message":"internal server error"}}`},
		{"admin route", "/admin/api/keys", `{"error":"internal server error","error_code":"api_error"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.Use(Recovery())
			r.GET(tc.path, func(c *gin.Context) {
				panic("something broke")
			})

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))

			assert.Equal(t, http.StatusInternalServerError, w.Code)
			assert.JSONEq(t, tc.want, w.Body.String())
		})
	}
}
