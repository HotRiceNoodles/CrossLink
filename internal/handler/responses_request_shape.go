package handler

import (
	"encoding/json"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
)

// ---- what the request asks for ----

const responsesBackgroundUnsupported = "background responses are not supported through the gateway: the upstream runs the turn after replying and reports no usage, so the gateway can neither bill it nor let the client collect it; send the request without background"

// responsesWantsBackground reports whether the request body asks for a
// background response.
func responsesWantsBackground(raw []byte) bool {
	var v struct {
		Background bool `json:"background"`
	}
	return json.Unmarshal(raw, &v) == nil && v.Background
}

// ---- usage of a turn the upstream reported none for ----

const (
	responsesInputEstimateKey = "responses_input_estimate"
	responsesOutputTallyKey   = "responses_output_tally"
)

func responsesOutputTallyOf(c *gin.Context) *token.Tally {
	v, ok := c.Get(responsesOutputTallyKey)
	if !ok {
		return nil
	}
	tally, _ := v.(*token.Tally)
	return tally
}

// responsesEstimateOf is the usage of a 2xx turn the upstream reported no
// usage for: the input estimate stashed when the request was parsed, and the
// tally of the output text the lanes saw the upstream produce.
func responsesEstimateOf(c *gin.Context) (inputTokens, outputTokens int) {
	if v, ok := c.Get(responsesInputEstimateKey); ok {
		inputTokens, _ = v.(int)
	}
	return inputTokens, responsesOutputTallyOf(c).Estimate()
}

// responsesNoteStreamOutput counts one translated-stream delta toward the
// output tally: the reply text and the arguments of tool calls are both
// output tokens.
func responsesNoteStreamOutput(c *gin.Context, delta domain.OpenAIChunkDelta) {
	tally := responsesOutputTallyOf(c)
	tally.Add(delta.Content)
	for i := range delta.ToolCalls {
		tally.Add(delta.ToolCalls[i].Function.Arguments)
	}
}
