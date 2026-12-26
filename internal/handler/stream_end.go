package handler

import (
	"errors"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
)

// streamEndKey holds on the request how its stream ended (a model.StreamEnd*
// value). The /v1/responses rows are written by one function from what the
// handler stashed on the request, like the token counts.
const streamEndKey = "stream_end"

// noteStreamEnd records on the request how its stream ended. The first verdict
// stands: a stream the guardrail ended stays its doing when the relay then
// fails to write the error to a client that already left.
func noteStreamEnd(c *gin.Context, end string) {
	if _, ok := c.Get(streamEndKey); !ok {
		c.Set(streamEndKey, end)
	}
}

// streamEndOf names how a stream ended, for usage_logs.stream_end.
//
// terminal: the upstream's terminal marker arrived. guardrailStopped: the
// output guardrail ended the stream. clientGone: the client went away, or a
// write to it failed. A stream that is none of these broke off — the upstream
// cut it, went silent until a timeout, exceeded a cap, or carried an error
// frame. The guardrail's verdict comes first: a stream it ended is its doing,
// whoever left afterwards.
func streamEndOf(terminal, guardrailStopped, clientGone bool) string {
	switch {
	case guardrailStopped:
		return model.StreamEndGuardrailStopped
	case clientGone:
		return model.StreamEndClientDisconnected
	case terminal:
		return model.StreamEndCompleted
	default:
		return model.StreamEndInterrupted
	}
}

// rawStreamEnd names how a /v1/responses passthrough stream ended. The relay
// returns nil for a stream that ran to its end (one the guardrail ended has
// its verdict recorded already) and an error for one that stopped before. A
// stream whose terminal event went out completed even when what followed it —
// the [DONE] line, the upstream's EOF — did not: the client that closed the
// connection on reading it, or the upstream that dropped it, changed nothing
// the client was still waiting for.
func rawStreamEnd(c *gin.Context, err error) string {
	switch {
	case err == nil, c.GetBool(responsesRawTerminalKey):
		return model.StreamEndCompleted
	case errors.Is(err, errResponsesClientGone), c.Request.Context().Err() != nil:
		return model.StreamEndClientDisconnected
	}
	return model.StreamEndInterrupted
}
