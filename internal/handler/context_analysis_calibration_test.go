package handler

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The bucket estimator's numbers are corrected by what the calibration
// service learned of the estimator's bias on the model's family. It learned,
// and wrote its factor away: nothing read it, so every bucket and the
// utilization derived from it showed the raw estimate for good.
func TestBuildContextAnalysisResult_BucketsAreCorrectedByTheCalibrationFactor(t *testing.T) {
	t.Parallel()
	var req domain.OpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"gpt-4o","messages":[
		{"role":"system","content":"a reasonably long system prompt that gives the assistant its instructions"},
		{"role":"user","content":"a first question from the user of the gateway, long enough to count"},
		{"role":"assistant","content":"an answer of a similar length came back from the model before"},
		{"role":"user","content":"and the question being asked now"}]}`), &req))
	plain := BuildContextAnalysisResult(contextAnalysisInput{openaiReq: &req, modelUsed: "gpt-4o", maxTokens: 100})
	require.NotNil(t, plain)
	require.NotNil(t, plain.SystemTokens)
	require.Greater(t, *plain.SystemTokens, 0)

	t.Run("a factor of two doubles every bucket", func(t *testing.T) {
		var seenModel string
		var seenActual, seenEstimated int
		got := BuildContextAnalysisResult(contextAnalysisInput{
			openaiReq: &req, modelUsed: "gpt-4o", maxTokens: 100, maxContext: intPtrBridge(1000),
			factorFn:       func(model string) float64 { seenModel = model; return 2 },
			observeFn:      func(model string, actual, estimated int) { seenActual, seenEstimated = actual, estimated },
			inputFromUpstr: true, inputTokens: 300,
		})
		require.NotNil(t, got)
		assert.Equal(t, "gpt-4o", seenModel, "the factor is the family's of the model that served")
		assert.Equal(t, *plain.SystemTokens*2, *got.SystemTokens)
		assert.Equal(t, *plain.HistoryTokens*2, *got.HistoryTokens)
		assert.Equal(t, *plain.QuestionTokens*2, *got.QuestionTokens)
		assert.GreaterOrEqual(t, *got.ContextUtilizationBp, 2**plain.ContextUtilizationBp, "the utilization follows the corrected buckets")
		// The observation is measured against the raw estimate — the factor
		// is the estimator's bias, and must not chase its own correction.
		assert.Equal(t, 300, seenActual)
		assert.Equal(t, *plain.SystemTokens+*plain.HistoryTokens+*plain.QuestionTokens+*plain.ToolTokens+*plain.ToolOutputTokens, seenEstimated)
		// The snapshot is what the estimator said, as before.
		var snap struct {
			Buckets struct {
				SystemTokens int `json:"system_tokens"`
			} `json:"buckets"`
		}
		require.NoError(t, json.Unmarshal(got.Snapshot, &snap))
		assert.Equal(t, *plain.SystemTokens, snap.Buckets.SystemTokens)
	})

	for _, tc := range []struct {
		name   string
		factor float64
		want   float64
	}{
		{"a runaway factor is capped at four", 10, 4},
		{"a collapsed factor is floored at a quarter", 0.01, 0.25},
	} {
		got := BuildContextAnalysisResult(contextAnalysisInput{
			openaiReq: &req, modelUsed: "gpt-4o", factorFn: func(string) float64 { return tc.factor },
		})
		require.NotNil(t, got)
		assert.InDelta(t, float64(*plain.SystemTokens)*tc.want, float64(*got.SystemTokens), 0.5001, tc.name)
	}

	for name, fn := range map[string]func(string) float64{
		"no calibration wired": nil,
		"an unseen family (1)": func(string) float64 { return 1 },
		"a nonsensical factor": func(string) float64 { return 0 },
		"a negative factor":    func(string) float64 { return -2 },
	} {
		got := BuildContextAnalysisResult(contextAnalysisInput{openaiReq: &req, modelUsed: "gpt-4o", factorFn: fn})
		require.NotNil(t, got, name)
		assert.Equal(t, *plain.SystemTokens, *got.SystemTokens, "%s: the buckets stay as estimated", name)
		assert.Equal(t, *plain.ContextUtilizationBp, *got.ContextUtilizationBp, name)
	}
}
