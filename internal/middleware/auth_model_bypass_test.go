package middleware

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/datatypes"

	"github.com/crosslink/internal/model"
)

// Audit #10: the model allowlist used to be skipped on ANY request declaring
// a multipart Content-Type, while the JSON handlers parse the cached body
// regardless of Content-Type — a model-restricted key could call any model by
// adding one header. The exemption is now decided by the route.
func TestRequireModel_SpoofedMultipartHeaderStillEnforced(t *testing.T) {
	t.Parallel()
	r := setupRouter()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", &model.APIKey{AllowedModels: datatypes.JSON(`["gpt-4"]`)})
		c.Next()
	})
	r.Use(RequireModel())
	r.POST("/v1/chat/completions", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	for _, body := range []string{`{"model":"claude-3"}`, `{"model":"gpt-4"}`} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "multipart/form-data; boundary=spoofed")
		r.ServeHTTP(w, req)

		want := http.StatusForbidden
		if strings.Contains(body, "gpt-4") {
			want = http.StatusOK // the allowlist still admits an allowed model
		}
		if w.Code != want {
			t.Errorf("body %s with a spoofed multipart header: status %d, want %d", body, w.Code, want)
		}
	}
}

// File-upload routes keep the exemption: there the model lives in a form
// field RequireModel cannot parse.
func TestRequireModel_UploadRouteKeepsMultipartExemption(t *testing.T) {
	t.Parallel()
	r := setupRouter()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", &model.APIKey{AllowedModels: datatypes.JSON(`["gpt-4"]`)})
		c.Next()
	})
	r.Use(RequireModel())
	r.POST("/v1/audio/transcriptions", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader(`{"model":"claude-3"}`))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("multipart on an upload route: status %d, want 200 (exempt from the JSON model check)", w.Code)
	}
}

// Audit #10: a multipart body is never valid JSON on a non-upload route — the
// only way one arrives is a spoofed Content-Type. Refuse it before anything
// is buffered; real upload routes keep their passthrough.
func TestReadBodyWithBudget_MultipartRefusedOnNonUploadRoute(t *testing.T) {
	t.Parallel()
	r := newBudgetRouter(NewInflightBodyBudget(1<<20), 10<<20)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, chunkedMultipart(t, "/v1/chat/completions", -1))
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("multipart on a JSON route: status %d, want 415: %s", w.Code, w.Body.String())
	}

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, chunkedMultipart(t, "/v1/audio/transcriptions", -1))
	if w2.Code != http.StatusOK {
		t.Fatalf("multipart on an upload route: status %d, want 200: %s", w2.Code, w2.Body.String())
	}
}

// isFileUploadPath used to be a prefix test, so the two JSON routes under
// /v1/images and /v1/audio (commercial) took the upload branch as well: no
// 415, RequireModel skipped, and a handler that unmarshals whatever body it
// is handed — the audit #10 bypass, intact on exactly those routes. Walk the
// gateway chain (ReadBodyWithBudget → RequireModel → handler) for them.
func TestGatewayChain_ImageAndSpeechRoutesAreNotUploadRoutes(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/v1/images/generations", "/v1/audio/speech"} {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("api_key", &model.APIKey{AllowedModels: datatypes.JSON(`["gpt-image-1"]`)})
			c.Next()
		})
		r.Use(ReadBodyWithBudget(10<<20, nil, 0))
		r.Use(RequireModel())
		r.POST(path, func(c *gin.Context) {
			var req struct {
				Model string `json:"model"`
			}
			raw, _ := io.ReadAll(c.Request.Body) // the image and audio handlers parse the body themselves
			_ = json.Unmarshal(raw, &req)
			c.String(http.StatusOK, req.Model)
		})

		for _, tc := range []struct {
			name        string
			contentType string
			body        string
			want        int
		}{
			{"spoofed multipart header", "multipart/form-data; boundary=spoofed", `{"model":"dall-e-3"}`, http.StatusUnsupportedMediaType},
			{"json, model outside the allowlist", "application/json", `{"model":"dall-e-3"}`, http.StatusForbidden},
			{"json, allowed model", "application/json", `{"model":"gpt-image-1"}`, http.StatusOK},
		} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			r.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("%s, %s: status %d, want %d: %s", path, tc.name, w.Code, tc.want, w.Body.String())
			}
		}
	}
}

func TestIsFileUploadPath_IsExact(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		"/v1/images/edits":         true,
		"/v1/audio/transcriptions": true,
		"/v1/audio/translations":   true,
		"/v1/images/generations":   false,
		"/v1/audio/speech":         false,
		"/v1/images/edits/":        false,
		"/v1/images/files/abc":     false,
	} {
		if got := isFileUploadPath(path); got != want {
			t.Errorf("isFileUploadPath(%q) = %v, want %v", path, got, want)
		}
	}
}
