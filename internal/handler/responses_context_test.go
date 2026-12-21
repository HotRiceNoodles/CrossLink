package handler

import (
	"net/http"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// /v1/responses usage rows carry the five-bucket context analysis the chat
// rows carry, and feed the calibration of the token estimate — on the
// upstream's own input count only, never on an estimate.

const responsesAnalysedBody = `{"model":"test-model","instructions":"You are terse.",` +
	`"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],` +
	`"input":[{"role":"user","content":"find the weather"},{"role":"assistant","content":"18C"},{"role":"user","content":"and tomorrow?"}]}`

func requireContextAnalysis(t *testing.T, row *model.UsageLog) {
	t.Helper()
	require.NotNil(t, row.AnalysisFlags, "the row is analysed")
	require.NotNil(t, row.SystemTokens)
	require.NotNil(t, row.HistoryTokens)
	require.NotNil(t, row.QuestionTokens)
	require.NotNil(t, row.ToolTokens)
	assert.Equal(t, token.EstimateZeroAlloc("You are terse."), *row.SystemTokens, "the instructions")
	assert.Equal(t, token.EstimateZeroAlloc("find the weather")+token.EstimateZeroAlloc("18C"), *row.HistoryTokens, "the earlier turns")
	assert.Equal(t, token.EstimateZeroAlloc("and tomorrow?"), *row.QuestionTokens, "the trailing user item")
	assert.NotZero(t, *row.ToolTokens, "the declared tools")
	assert.Nil(t, row.ContextWindow, "the mapping names no context window")
}

func TestResponses_UsageRowCarriesTheContextAnalysis(t *testing.T) {
	// The passthrough: the upstream reports its own input count, so the
	// calibration learns from the turn.
	up := &responsesScriptedProvider{name: "raw", answers: []responsesAnswer{{status: 200,
		body: `{"id":"resp_1","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":321,"output_tokens":10}}`}}}
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})
	calibration := service.NewCalibrationService(nil)
	f.h.calibration = calibration

	w := f.postBody(t, responsesAnalysedBody)
	rows := f.row(t, 1)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	requireContextAnalysis(t, &rows[len(rows)-1])
	assert.NotEqual(t, 1.0, calibration.Factor("raw-model"), "321 real input tokens against the estimate teach the calibration")

	// The translation: this upstream reports no usage, so the turn is
	// estimated. The analysis describes the request all the same; an
	// estimate is never fed back as if it were a measurement.
	translated := &verdictProvider{name: "translated"}
	f = newResponsesRefusalFixture(t, responsesRouteSpec{name: translated.name, prov: translated, weight: 1})
	calibration = service.NewCalibrationService(nil)
	f.h.calibration = calibration

	w = f.postBody(t, responsesAnalysedBody)
	rows = f.row(t, 1)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	requireContextAnalysis(t, &rows[len(rows)-1])
	assert.Equal(t, 1.0, calibration.Factor("translated-model"), "an estimate is not an observation")
}

// A continuation refers to context the upstream stored. The gateway cannot
// analyse what it cannot see: the row is left unanalysed, and the turn does
// not reach the calibration.
func TestResponses_ContinuationIsLeftUnanalysed(t *testing.T) {
	f := newResponsesContinuationFixture(t)
	calibration := service.NewCalibrationService(nil)
	f.h.calibration = calibration

	w, rows := f.post(t, 7, responsesAnalysedBody)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	requireContextAnalysis(t, &rows[len(rows)-1])
	learned := calibration.Factor("raw-a-model")
	require.NotEqual(t, 1.0, learned)

	_, rows = f.post(t, 7, `{"model":"test-model","input":"a much longer follow-up question, written out in full this time","previous_response_id":"`+f.a.issued()+`"}`)
	continuation := rows[len(rows)-1]
	assert.Nil(t, continuation.AnalysisFlags, "a continuation is not analysed")
	assert.Nil(t, continuation.SystemTokens)
	assert.Nil(t, continuation.ContextUtilizationBp)
	assert.Equal(t, learned, calibration.Factor("raw-a-model"), "and teaches the calibration nothing")
}
