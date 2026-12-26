package handler

import (
	"encoding/json"
	"time"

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
	// responsesFirstTokenKey holds the moment the model's first output of a
	// stream reached the gateway.
	responsesFirstTokenKey = "responses_first_token_at"
)

// noteResponsesFirstToken records, once, that the model's first output of a
// stream has arrived. It is the stream's time to first token — the usage
// row's first_token_ms, as the chat and messages streams record theirs; the
// endpoint recorded none, so the dashboards, DataLens and the resilience
// matrix had nothing for the Responses protocol. The time is taken when the
// output reaches the gateway, not the client: under a strict guardrail the
// client receives the whole stream at its end, and a first-token time equal
// to the latency would say nothing about the upstream.
func noteResponsesFirstToken(c *gin.Context) {
	if _, ok := c.Get(responsesFirstTokenKey); !ok {
		c.Set(responsesFirstTokenKey, time.Now())
	}
}

// responsesFirstTokenMs is the time from start to the model's first output of
// the stream; 0 when none arrived, which the usage row carries as none.
func responsesFirstTokenMs(c *gin.Context, start time.Time) int64 {
	v, ok := c.Get(responsesFirstTokenKey)
	if !ok {
		return 0
	}
	at, _ := v.(time.Time)
	return firstTokenMsValue(start, at)
}

// responsesChunkWrote reports whether a translated-stream delta carries
// anything the model wrote — the chat stream's own rule for its first token:
// reply text, reasoning, a refusal, a tool call's name or arguments.
func responsesChunkWrote(delta domain.OpenAIChunkDelta) bool {
	if delta.Content != "" || delta.ReasoningContent != "" || delta.Reasoning != "" || delta.Refusal != "" {
		return true
	}
	for i := range delta.ToolCalls {
		if delta.ToolCalls[i].Function.Name != "" || delta.ToolCalls[i].Function.Arguments != "" {
			return true
		}
	}
	return false
}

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
// output tally: the reply text, a refusal and the arguments of tool calls are
// all output tokens.
func responsesNoteStreamOutput(c *gin.Context, delta domain.OpenAIChunkDelta) {
	tally := responsesOutputTallyOf(c)
	tally.Add(delta.Content)
	tally.Add(delta.Refusal)
	for i := range delta.ToolCalls {
		tally.Add(delta.ToolCalls[i].Function.Arguments)
	}
}
