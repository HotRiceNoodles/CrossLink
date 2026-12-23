package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestReadBody_CachesBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader("hello"))

	ReadBody(1024)(c)

	got := GetBodyBytes(c)
	if string(got) != "hello" {
		t.Errorf("GetBodyBytes() = %q, want %q", string(got), "hello")
	}

	// Body should be re-readable
	body2 := make([]byte, 5)
	n, _ := c.Request.Body.Read(body2)
	if n != 5 || string(body2) != "hello" {
		t.Error("request body should be re-readable")
	}
}

func TestReadBody_ExceedsMaxSize(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Full chain with a downstream sentinel: an oversized body must abort
	// with 413 BEFORE any downstream handler runs — never silently truncated
	// and never forwarded.
	forwarded := false
	r := gin.New()
	r.Use(ReadBody(10))
	r.POST("/", func(c *gin.Context) {
		forwarded = true
		c.Status(http.StatusNoContent)
	})

	w := httptest.NewRecorder()
	body := strings.Repeat("x", 100)
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413 for oversized body, got code=%d", w.Code)
	}
	if forwarded {
		t.Error("oversized body was forwarded to a downstream handler")
	}
	if got := GetBodyBytes(&gin.Context{Request: httptest.NewRequest(http.MethodPost, "/", nil)}); got != nil {
		// sanity: GetBodyBytes with no cached body stays nil
		t.Errorf("GetBodyBytes() = %d bytes, want nil", len(got))
	}
}

// The client gets the limit in its protocol's envelope and the operator gets a
// log line naming both sizes: a bare 413 says only "Request Entity Too Large"
// and leaves nothing to find afterwards.
func TestReadBody_TooLargeIsTypedAndLogged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var logs bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(orig) })

	r := gin.New()
	r.Use(ReadBody(10))
	r.POST("/v1/messages", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	cases := []struct {
		name        string
		unknownLen  bool
		wantRequest int64
	}{
		{"declared length", false, 100},
		{"undeclared length", true, 11},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(strings.Repeat("x", 100)))
			if tc.unknownLen {
				req.ContentLength = -1
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("code = %d, want 413", w.Code)
			}
			var env struct {
				Error struct{ Type, Message string } `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatalf("body is not the error envelope: %v (%q)", err, w.Body.String())
			}
			if env.Error.Type != "request_too_large" {
				t.Errorf("error.type = %q, want request_too_large", env.Error.Type)
			}
			if want := fmt.Sprintf("request body of %d bytes exceeds the limit of 10 bytes", tc.wantRequest); env.Error.Message != want {
				t.Errorf("error.message = %q, want %q", env.Error.Message, want)
			}
			for _, field := range []string{"request body exceeds the per-request limit", "limit_bytes=10", fmt.Sprintf("request_bytes=%d", tc.wantRequest)} {
				if !strings.Contains(logs.String(), field) {
					t.Errorf("log line lacks %q: %s", field, logs.String())
				}
			}
		})
	}
}

func TestGetBodyBytes_NoBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	got := GetBodyBytes(c)
	if got != nil {
		t.Errorf("GetBodyBytes() = %v, want nil", got)
	}
}
