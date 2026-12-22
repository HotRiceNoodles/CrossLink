package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// responsesShapeFixture serves /v1/responses behind a mapping with list
// prices (0.003 in / 0.006 out per 1K), capturing the cost exactly where
// the budget middleware reads it.
type responsesShapeFixture struct {
	h    *ResponsesHandler
	db   *gorm.DB
	cost float64
}

func newResponsesShapeFixture(t *testing.T, extraCfg string, prov provider.Provider) *responsesShapeFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	reg := provider.NewRegistry()
	reg.Register(prov.Name(), prov)
	repo := &stubProviderModelRepo{data: map[string][]model.ProviderModel{
		"test-model": {{
			ID: 1, ProviderModel: "shape-model", Weight: 1, Status: 1,
			InputPrice: 0.003, OutputPrice: 0.006,
			ExtraConfig: datatypes.JSON(extraCfg), Provider: model.Provider{ID: 1, Name: prov.Name(), Status: 1},
		}},
	}}
	f := &responsesShapeFixture{db: db}
	f.h = NewResponsesHandler(routerpkg.NewResolver(reg, repo, provider.NewHealthTracker(),
		map[routerpkg.StrategyName]routerpkg.RoutingStrategy{routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{}},
		nil, nil, nil, nil), svc, nil, nil, nil, nil, nil)
	return f
}

func (f *responsesShapeFixture) post(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	capture := func(c *gin.Context) {
		c.Next()
		v, _ := c.Get("cost")
		f.cost, _ = v.(float64)
	}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", capture, f.h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

const passthrough = `{"supports_responses":true}`

// A background turn is answered before it runs: the upstream reports no
// usage and the gateway has no way to collect the result. It is refused on
// both routes rather than billed as nothing.
func TestResponses_BackgroundIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra string
	}{
		{"passthrough", passthrough},
		{"translation", ``},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			for _, body := range []string{
				`{"model":"test-model","input":"a long enough prompt","background":true}`,
				`{"model":"test-model","input":"a long enough prompt","background":true,"stream":true}`,
			} {
				up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: `{"id":"resp_bg","status":"queued","output":[],"usage":null}`}}}
				translated := &responses3BCapturingProvider{}
				prov := provider.Provider(up)
				if tc.extra == `` {
					prov = translated
				}
				f := newResponsesShapeFixture(t, tc.extra, prov)

				w := f.post(t, body)
				require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
				err := responsesErrorOf(t, w)
				assert.Equal(t, "invalid_request_error", err["code"])
				assert.Equal(t, "background", err["param"])
				assert.Contains(t, err["message"], "not supported through the gateway")
				assert.Equal(t, int64(0), up.calls.Load(), "the upstream is not asked to run it")
				assert.Nil(t, translated.got, "on either route")
				assertRefusedRow(t, waitForUsageRows(t, f.db, 1)[0], "request")
			}
		})
	}

	t.Run("background false is an ordinary request", func(t *testing.T) {
		up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: `{"id":"resp_1","object":"response","output":[]}`}}}
		f := newResponsesShapeFixture(t, passthrough, up)
		w := f.post(t, `{"model":"test-model","input":"hi","background":false}`)
		assert.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, int64(1), up.calls.Load())
	})
}

const (
	shapePrompt = "The quick brown fox jumps over the lazy dog and keeps running across the open field."
	shapeReply  = "Hello there, this is the reply the upstream produced."
)

func shapeBody(usage string) string {
	// usage is the literal "usage" member: null, an object, or nothing at all.
	b := `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + shapeReply + `"}]}]`
	if usage != "" {
		b += `,"usage":` + usage
	}
	return b + `}`
}

// The upstream's usage is what gets billed. A 2xx answer that reports none
// used to be booked as a measured zero — nothing charged, the budget
// reservation refunded — while the upstream had run the turn. Such a turn is
// now estimated from the request and from what the upstream produced, as the
// chat handlers estimate a stream that carried no usage frame.
func TestResponses_TurnWithoutUsageIsEstimated(t *testing.T) {
	wantIn, wantOut := token.Estimate(shapePrompt), token.Estimate(shapeReply)
	require.Positive(t, wantIn)
	require.Positive(t, wantOut)

	t.Run("passthrough, usage null", func(t *testing.T) {
		up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: shapeBody(`null`)}}}
		f := newResponsesShapeFixture(t, passthrough, up)
		w := f.post(t, `{"model":"test-model","input":"`+shapePrompt+`"}`)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		rows := waitForUsageRows(t, f.db, 1)
		require.Len(t, rows, 1)
		assert.Equal(t, wantIn, rows[0].InputTokens)
		assert.Equal(t, wantOut, rows[0].OutputTokens)
		wantCost := (float64(wantIn)*0.003 + float64(wantOut)*0.006) / 1000
		assert.InDelta(t, wantCost, rows[0].Cost, 1e-12, "the turn is billed")
		assert.InDelta(t, wantCost, f.cost, 1e-12, "and the budget is charged the same")
	})

	for _, usage := range []string{``, `{"input_tokens":0,"output_tokens":0,"total_tokens":0}`} {
		usage := usage
		t.Run("passthrough, usage "+map[bool]string{true: "absent", false: "all zeros"}[usage == ""], func(t *testing.T) {
			up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: shapeBody(usage)}}}
			f := newResponsesShapeFixture(t, passthrough, up)
			w := f.post(t, `{"model":"test-model","input":"`+shapePrompt+`"}`)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			rows := waitForUsageRows(t, f.db, 1)
			require.Len(t, rows, 1)
			assert.Equal(t, wantIn, rows[0].InputTokens)
			assert.Equal(t, wantOut, rows[0].OutputTokens)
		})
	}

	t.Run("passthrough stream, terminal event without usage", func(t *testing.T) {
		sse := "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_s","object":"response","status":"in_progress"}}` + "\n\n"
		for _, piece := range []string{"Hello there, ", "this is the reply ", "the upstream produced."} {
			sse += "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"` + piece + `"}` + "\n\n"
		}
		sse += "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_s","status":"completed","output":[]}}` + "\n\n"
		sse += "data: [DONE]\n\n"
		up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: sse}}}
		f := newResponsesShapeFixture(t, passthrough, up)
		w := f.post(t, `{"model":"test-model","input":"`+shapePrompt+`","stream":true}`)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		rows := waitForUsageRows(t, f.db, 1)
		require.Len(t, rows, 1)
		assert.Equal(t, wantIn, rows[0].InputTokens)
		assert.Equal(t, token.Estimate("Hello there, this is the reply the upstream produced."), rows[0].OutputTokens)
	})

	t.Run("translation, chat upstream without usage", func(t *testing.T) {
		up := &responses3BCapturingProvider{chatOverride: func() *domain.OpenAIResponse {
			return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: shapeReply}}}}
		}}
		f := newResponsesShapeFixture(t, ``, up)
		w := f.post(t, `{"model":"test-model","input":"`+shapePrompt+`"}`)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		rows := waitForUsageRows(t, f.db, 1)
		require.Len(t, rows, 1)
		assert.Equal(t, wantIn, rows[0].InputTokens)
		assert.Equal(t, wantOut, rows[0].OutputTokens)
	})

	t.Run("reported usage is billed as reported", func(t *testing.T) {
		up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200, body: shapeBody(`{"input_tokens":1000,"output_tokens":500,"total_tokens":1500}`)}}}
		f := newResponsesShapeFixture(t, passthrough, up)
		w := f.post(t, `{"model":"test-model","input":"`+shapePrompt+`"}`)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		rows := waitForUsageRows(t, f.db, 1)
		require.Len(t, rows, 1)
		assert.Equal(t, 1000, rows[0].InputTokens)
		assert.Equal(t, 500, rows[0].OutputTokens)
	})
}

func TestTokenTally_MatchesEstimateOverPieces(t *testing.T) {
	t.Parallel()
	text := "Hello there, 这是一段中文回复 with tool arguments {\"city\":\"北京\"}"
	var tally token.Tally
	for _, r := range text {
		tally.Add(string(r))
	}
	assert.Equal(t, token.Estimate(text), tally.Estimate(), "rune by rune")
	var nilTally *token.Tally
	nilTally.Add("ignored")
	assert.Zero(t, nilTally.Estimate(), "a nil tally counts nothing")
}
