package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// A body is parsed once however many middlewares ask about it, and parsed
// again once SetBodyBytes replaces it.
func TestRequestProbeFor_ParsedOncePerBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"m1","stream":true,"tools":[{"name":"a"},{"name":"b"},{"name":"c"}],"messages":[]}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	SetBodyBytes(c, body)

	first := RequestProbeFor(c, body)
	want := RequestProbe{Model: "m1", Stream: true, Tools: 3, Valid: true}
	if first != want {
		t.Fatalf("first probe = %+v, want %+v", first, want)
	}
	if second := RequestProbeFor(c, GetBodyBytes(c)); second != want {
		t.Fatalf("cached probe = %+v, want %+v", second, want)
	}

	// A rewrite invalidates the cache: the next reader sees the new body,
	// not the old probe.
	if !SetBodyBytes(c, []byte(`{"model":"m2","stream":false,"tools":[]}`)) {
		t.Fatal("SetBodyBytes refused a smaller body")
	}
	if got := RequestProbeFor(c, GetBodyBytes(c)); got != (RequestProbe{Model: "m2", Valid: true}) {
		t.Fatalf("probe after rewrite = %+v, want model m2, no stream, no tools", got)
	}
}

func TestParseRequestProbe(t *testing.T) {
	cases := []struct {
		name string
		body string
		want RequestProbe
	}{
		{"full", `{"model":"m","stream":true,"tools":[{},{}]}`, RequestProbe{Model: "m", Stream: true, Tools: 2, Valid: true}},
		{"bare object", `{}`, RequestProbe{Valid: true}},
		{"tools not an array", `{"tools":{"a":1}}`, RequestProbe{Valid: true}},
		{"tools is a string", `{"tools":"abc"}`, RequestProbe{Valid: true}},
		{"empty tools", `{"tools":[]}`, RequestProbe{Valid: true}},
		{"nested arrays in tools do not inflate the count", `{"tools":[{"schema":{"enum":[1,2,3]}},{}]}`, RequestProbe{Tools: 2, Valid: true}},
		{"not JSON", `not json`, RequestProbe{}},
		{"truncated", `{"model":"m"`, RequestProbe{}},
		{"empty body", ``, RequestProbe{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRequestProbe([]byte(tc.body)); got != tc.want {
				t.Fatalf("parseRequestProbe() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
