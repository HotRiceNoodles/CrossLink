package admin

import (
	"net/http"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
)

// A playground answer the output guardrail refuses was generated — and billed
// by the upstream. Its usage row is written all the same, and says the answer
// was refused the way the gateway's rows do:
//
//   - a non-stream answer: the status the console was answered — 400 when the
//     guardrail blocked it, 503 when the guardrail itself failed under a
//     fail-closed policy — with the error fields naming the guardrail;
//   - a stream: it was already answering 200 when the guardrail stopped it, so
//     the status stays and the row says how the stream ended.
type pgRefusal struct {
	status  int    // what the console was answered; 200 for a stream
	message string // the message the console got; "" for a stream
}

// pgRefusalKey holds the refusal on the request, for the row its path writes
// when it returns: the playground's Responses paths answer from one function
// (pgResponsesGuardBlocked, pgCopySSEGuarded) and write their row from another.
const pgRefusalKey = "pg_refusal"

func pgRefuse(c *gin.Context, status int, message string) {
	c.Set(pgRefusalKey, &pgRefusal{status: status, message: message})
}

// pgRefuseStream notes that the guardrail stopped this request's stream.
func pgRefuseStream(c *gin.Context) { pgRefuse(c, http.StatusOK, "") }

// pgRefusalOf is the refusal noted on the request; nil for a delivered answer.
// It is read before the request is left — a path that writes its row from a
// goroutine passes the value along, it does not read the request there.
func pgRefusalOf(c *gin.Context) *pgRefusal {
	if v, ok := c.Get(pgRefusalKey); ok {
		if r, ok := v.(*pgRefusal); ok {
			return r
		}
	}
	return nil
}

// pgStreamStoppedByOutputGate says whether the route's output gate ended this
// stream (incremental stream inspection): the gate fails the handler's writes
// and cancels the request, which reads like a client that left.
func pgStreamStoppedByOutputGate(c *gin.Context) bool {
	return middleware.StreamStoppedByGate(c)
}

// pgEstimatedUsage is the usage of a Responses turn the upstream reported none
// for — a stream the output gate stopped before its usage frame, which is the
// chat upstream's last message: the input estimated from what was asked and
// the output from the text the upstream produced up to there. It is how the
// gateway's /v1/responses books a turn it has no usage for
// (handler.responsesEstimateOf), so the turn is on the ledger and billed
// instead of reading like a measured zero.
func pgEstimatedUsage(req *PlaygroundResponsesRequest, output *token.Tally) pgResponsesUsage {
	return pgResponsesUsage{
		measured:     true,
		estimated:    true,
		inputTokens:  token.Estimate(string(req.Input)) + token.Estimate(req.Instructions),
		outputTokens: output.Estimate(),
	}
}

// pgTallyDelta counts one chat delta toward a stream's output estimate — the
// fields StreamChat counts: the reply text, the reasoning, refusals and tool
// calls.
func pgTallyDelta(tally *token.Tally, delta domain.OpenAIChunkDelta) {
	tally.Add(delta.Content)
	tally.Add(delta.ReasoningContent)
	tally.Add(delta.Refusal)
	for _, tc := range delta.ToolCalls {
		tally.Add(tc.Function.Name)
		tally.Add(tc.Function.Arguments)
	}
}

// applyTo writes the refusal on the usage row.
func (r *pgRefusal) applyTo(entry *service.UsageEntry) {
	if r.status == http.StatusOK {
		entry.StreamEnd = model.StreamEndGuardrailStopped
		return
	}
	service.MarkGuardrailRefusal(entry, r.status, r.message)
}

// pgStreamEndKey holds how a playground stream ended (a model.StreamEnd*
// value), for the row its path writes (see pgStreamEnded).
const pgStreamEndKey = "pg_stream_end"

// pgStreamEnded records how a playground stream ended, for its usage row, in
// model.StreamEndOf's terms: whether the upstream's terminal marker arrived,
// and whether the client went away. A refusal noted on the request
// (pgRefuseStream) says the guardrail stopped it by itself, and outranks this.
func pgStreamEnded(c *gin.Context, terminal, clientGone bool) {
	c.Set(pgStreamEndKey, model.StreamEndOf(terminal, false, clientGone))
}

// pgStreamEndOf is the end recorded on the request; "" when none was, as for
// a non-stream request.
func pgStreamEndOf(c *gin.Context) string { return c.GetString(pgStreamEndKey) }
