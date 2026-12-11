package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/unknownparams"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// collectingCensus captures each finished request's rows synchronously.
type collectingCensus struct {
	mu      sync.Mutex
	batches [][]unknownparams.Item
}

func (c *collectingCensus) Collect(ctx context.Context, ext *domain.ProtocolExtensions) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batches = append(c.batches, unknownparams.Report(ctx, ext))
}

// names lists the carried names of every captured row, in capture order.
func (c *collectingCensus) names() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, batch := range c.batches {
		for _, it := range batch {
			out = append(out, it.Name)
		}
	}
	return out
}

// rows indexes the captured rows by their key.
func (c *collectingCensus) rows() map[string]unknownparams.Item {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]unknownparams.Item{}
	for _, batch := range c.batches {
		for _, it := range batch {
			out[it.Key] = it
		}
	}
	return out
}

func serve(r *gin.Engine, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestUnknownParams_CountsTheTwoChatEndpointsOnly(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	census := &collectingCensus{}
	r := gin.New()
	r.Use(ReadBodyWithBudget(10<<20, NewInflightBodyBudget(0), 0))
	// Production order: the census opens before admission.
	r.Use(UnknownParams(census))
	r.Use(Admission())
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	r.POST("/v1/messages", ok)
	r.POST("/v1/chat/completions", ok)
	r.POST("/v1/embeddings", ok)
	// /v1/responses has no admission middleware: its handler (enterprise
	// edition) publishes the envelope itself.
	r.POST("/v1/responses", func(c *gin.Context) {
		ext := &domain.ProtocolExtensions{
			SourceProtocol: "openai",
			RawParams:      map[string]json.RawMessage{"future_flag": json.RawMessage(`1`)},
		}
		c.Set(AdmissionEnvelopeKey, ext)
		c.Status(http.StatusNoContent)
	})

	const carry = `{"model":"m","context_management":{"edits":[]},"future_flag":1}`
	// A stub handler never reaches an upstream: the request counts as seen only.
	require.Equal(t, http.StatusNoContent, serve(r, http.MethodPost, "/v1/messages", carry, nil).Code)
	require.Equal(t, http.StatusNoContent, serve(r, http.MethodPost, "/v1/chat/completions", carry, nil).Code)
	assert.Equal(t, []string{"context_management", "future_flag", "context_management", "future_flag"}, census.names())

	// The beta header is part of the carry on the anthropic surface.
	require.Equal(t, http.StatusNoContent, serve(r, http.MethodPost, "/v1/messages", `{"model":"m"}`,
		map[string]string{"anthropic-beta": "compact-2026-01-12"}).Code)
	assert.Equal(t, []string{"compact-2026-01-12"}, census.names()[4:])

	// A Responses request counts once its handler publishes the carry.
	require.Equal(t, http.StatusNoContent, serve(r, http.MethodPost, "/v1/responses", `{"model":"m","future_flag":1}`, nil).Code)
	assert.Equal(t, []string{"future_flag"}, census.names()[5:])

	// Everything else is out of scope: other endpoints, other methods, a body
	// with nothing unmodeled, and a request admission refuses for a malformed
	// registered param (not an unknown one).
	n := len(census.names())
	require.Equal(t, http.StatusNoContent, serve(r, http.MethodPost, "/v1/embeddings", carry, nil).Code)
	require.Equal(t, http.StatusNotFound, serve(r, http.MethodGet, "/v1/messages", "", nil).Code)
	require.Equal(t, http.StatusNoContent, serve(r, http.MethodPost, "/v1/messages", `{"model":"m","max_tokens":8}`, nil).Code)
	require.Equal(t, http.StatusBadRequest, serve(r, http.MethodPost, "/v1/chat/completions",
		`{"model":"m","future_flag":1,"enable_thinking":"yes"}`, nil).Code)
	assert.Len(t, census.names(), n, "none of those requests adds a row")
}

// A request the gateway itself turns away is counted: the refused name shows
// up as seen and refused, so the operator can see the demand a deny-list
// entry faces. The request never reaches the handler.
func TestUnknownParams_CountsWhatAdmissionRefuses(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	census := &collectingCensus{}
	r := gin.New()
	r.Use(ReadBodyWithBudget(10<<20, NewInflightBodyBudget(0), 0))
	r.Use(UnknownParams(census))
	r.Use(Admission())
	reached := false
	r.POST("/v1/chat/completions", func(c *gin.Context) { reached = true; c.Status(http.StatusNoContent) })

	resp := serve(r, http.MethodPost, "/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"web_search_options":{"search_context_size":"high"},"future_flag":1}`, nil)
	require.Equal(t, http.StatusBadRequest, resp.Code)
	assert.False(t, reached, "admission answers before the handler")

	rows := census.rows()
	assert.Equal(t, []string{"web_search_options"}, census.names(),
		"only the refused name: the request died at admission, the rest was never carried")
	assert.Equal(t, unknownparams.Item{
		Carried: unknownparams.Carried{Key: "param:web_search_options", Name: "web_search_options", Kind: unknownparams.KindParam, Shape: unknownparams.ShapeObject},
		Seen:    1,
		Refused: 1,
	}, rows["param:web_search_options"])
}

// The census also covers the handler-side admission fallback: when the body
// middleware published nothing, the handler admits the body itself and the
// envelope reaches the request the same way.
func TestUnknownParams_CoversTheHandlerAdmissionFallback(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	census := &collectingCensus{}
	r := gin.New()
	r.Use(UnknownParams(census))
	r.POST("/v1/messages", func(c *gin.Context) {
		ext, err := admission.Admit("anthropic", []byte(`{"model":"m","context_management":{"edits":[]}}`), "compact-2026-01-12")
		assert.NoError(t, err)
		c.Set(AdmissionEnvelopeKey, ext)
		c.Status(http.StatusNoContent)
	})

	require.Equal(t, http.StatusNoContent, serve(r, http.MethodPost, "/v1/messages", `{"model":"m","context_management":{"edits":[]}}`, nil).Code)
	assert.Equal(t, []string{"compact-2026-01-12", "context_management"}, census.names())
}

// A request that panics downstream still reports what it carried.
func TestUnknownParams_ReportsWhenTheHandlerPanics(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	census := &collectingCensus{}
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(ReadBodyWithBudget(10<<20, NewInflightBodyBudget(0), 0))
	r.Use(Admission())
	r.Use(UnknownParams(census))
	r.POST("/v1/messages", func(*gin.Context) { panic("boom") })

	assert.Equal(t, http.StatusInternalServerError, serve(r, http.MethodPost, "/v1/messages", `{"model":"m","speed":"fast"}`, nil).Code)
	assert.Equal(t, []string{"speed"}, census.names())
}
