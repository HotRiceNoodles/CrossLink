package handler

// reasoning.effort ≡ reasoning_effort on /v1/chat/completions: real
// HandleChatCompletions over a real resolver, with a capturing provider in
// place of the upstream — proving what the user sees for each shape of the
// conflict rule, and that a rejected request never reaches the upstream.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type effortCapturingProvider struct {
	got   *domain.OpenAIRequest
	calls int
}

func (p *effortCapturingProvider) Chat(_ context.Context, req *domain.OpenAIRequest, _ string) (*domain.OpenAIResponse, error) {
	p.calls++
	cp := *req
	p.got = &cp
	return okResponse(), nil
}
func (p *effortCapturingProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, nil
}
func (p *effortCapturingProvider) Name() string { return "effort-cap" }

func TestChatCompletions_ReasoningObjectLiftedToReasoningEffort(t *testing.T) {
	cases := []struct {
		name       string
		params     string
		wantEffort string
	}{
		{"only reasoning.effort", `"reasoning":{"effort":"high"}`, "high"},
		{"both sent and equal", `"reasoning_effort":"high","reasoning":{"effort":"high"}`, "high"},
		{"openai-only value lifts too", `"reasoning":{"effort":"minimal"}`, "minimal"},
		{"native reasoning_effort is untouched", `"reasoning_effort":"low"`, "low"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &effortCapturingProvider{}
			hs := newPlanHarnessWith(t, p, p)
			w := hs.chat(t, nil, `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],`+tc.params+`}`, false, 0)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.NotNil(t, p.got, "provider was not called")
			assert.Equal(t, tc.wantEffort, p.got.ReasoningEffort)
		})
	}
}

// The one rejection left on the reasoning object: two client fields that
// disagree. The gateway does not guess between them.
func TestChatCompletions_ReasoningObjectConflictRejected(t *testing.T) {
	cases := []struct {
		name     string
		params   string
		wantText []string
	}{
		{
			"both sent and different",
			`"reasoning_effort":"low","reasoning":{"effort":"high"}`,
			[]string{"reasoning.effort", "high vs reasoning_effort=low", "send only one or make them equal"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &effortCapturingProvider{}
			hs := newPlanHarnessWith(t, p, p)
			w := hs.chat(t, nil, `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],`+tc.params+`}`, false, 0)
			require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
			for _, want := range tc.wantText {
				assert.Contains(t, w.Body.String(), want)
			}
			assert.Zero(t, p.calls, "a rejected request must never reach the upstream")
		})
	}
}

// Other subfields are no longer rejected (operator decision 2026-12-10): the
// lifted effort is the native reasoning_effort and the rest rides back inside
// reasoning, for the upstream to judge.
func TestChatCompletions_ReasoningSubfieldsReachTheUpstream(t *testing.T) {
	wire := openAIWire(t)
	hs := newPlanHarnessWith(t, wire.makeProvider(), wire.makeProvider())
	resp := hs.chat(t, nil, `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"high","summary":"auto","max_tokens":10}}`, false, 0)
	require.Equal(t, http.StatusOK, resp.Code, "body=%s", resp.Body.String())

	got, _ := wire.last()
	assert.Equal(t, `"high"`, string(got["reasoning_effort"]), "lifted into the native field")
	assert.JSONEq(t, `{"summary":"auto","max_tokens":10}`, string(got["reasoning"]), "the other subfields nest back under reasoning")
}

// Production path: the pre-cache admission MIDDLEWARE (fed by the body
// middleware) owns the verdict and publishes the envelope on the context —
// the handler must consume it from there, not only from its own fallback.
func TestChatCompletions_ReasoningObject_ThroughAdmissionMiddleware(t *testing.T) {
	p := &effortCapturingProvider{}
	hs := newPlanHarnessWith(t, p, p)
	r := gin.New()
	r.Use(middleware.ReadBodyWithBudget(10<<20, middleware.NewInflightBodyBudget(0), 0))
	r.Use(middleware.Admission())
	// Probe placed AFTER the admission middleware: a non-nil envelope here
	// proves the middleware (not the handler's own fallback) ran the verdict.
	var envelopeFromMiddleware *domain.ProtocolExtensions
	r.Use(func(c *gin.Context) {
		if v, ok := c.Get(middleware.AdmissionEnvelopeKey); ok {
			envelopeFromMiddleware, _ = v.(*domain.ProtocolExtensions)
		}
	})
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		c.Set("api_key", &model.APIKey{ID: 42, PriceMultiplier: 1})
		c.Set("request_id", fmt.Sprintf("req-reasoning-%d", time.Now().UnixNano()))
		c.Set("org_id", int64(1))
		hs.h.HandleChatCompletions(c)
	})
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	const prompt = `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],`

	// Admitted: the middleware's envelope reaches the handler, which lifts it.
	w := post(prompt + `"reasoning":{"effort":"high"}}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.NotNil(t, p.got, "provider was not called")
	assert.Equal(t, "high", p.got.ReasoningEffort)
	require.NotNil(t, envelopeFromMiddleware, "the admission middleware must own the verdict on the production path")
	if lifted, ok := admission.ExtensionParam(envelopeFromMiddleware, admission.EnvelopeReasoningEffort); !ok || lifted != "high" {
		t.Fatalf("middleware envelope carries lifted effort %q (ok=%v), want high", lifted, ok)
	}

	// Native-only stays untouched on the production path too.
	w = post(prompt + `"reasoning_effort":"low"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, "low", p.got.ReasoningEffort)

	// Conflicting efforts: the middleware answers 400 before the handler runs.
	p.calls = 0
	w = post(prompt + `"reasoning_effort":"low","reasoning":{"effort":"high"}}`)
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "high vs reasoning_effort=low")
	assert.Zero(t, p.calls, "a rejected request must never reach the upstream")
}
