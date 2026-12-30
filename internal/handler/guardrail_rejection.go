package handler

import (
	"net/http"

	"github.com/crosslink/internal/service"
)

// guardrailRejection is a response the guardrail refused after the upstream had
// already generated it — blocked, held for review, or unchecked because the
// guardrail itself failed (fail-closed).
//
// The upstream generated and billed that response whoever gets to see it, so
// the request is booked like a delivered one: the tokens reach the ledger, the
// budget and the TPM counter. Only the status says the answer was refused, and
// the row names the guardrail as the reason. (The row the usage middleware
// writes for an unanswered 400 carries no tokens and names no model.)
type guardrailRejection struct {
	status  int    // HTTP status answered
	kind    string // error type in the client's envelope
	message string
	rule    string // the rule that decided; "" when the guardrail itself failed
}

func blockedByGuardrail(rule string) guardrailRejection {
	return guardrailRejection{status: http.StatusBadRequest, kind: "guardrail_blocked", message: "blocked by guardrail", rule: rule}
}

func pendingGuardrailReview(rule string) guardrailRejection {
	return guardrailRejection{status: http.StatusBadRequest, kind: "guardrail_review", message: "blocked by guardrail: pending manual review", rule: rule}
}

func guardrailUnavailable() guardrailRejection {
	return guardrailRejection{status: http.StatusServiceUnavailable, kind: "guardrail_error", message: "guardrail service unavailable"}
}

// markRefused turns the usage row of a delivered response into the row of a
// refused one: the same tokens and cost, the refusal's status, and — in the
// terms the usage middleware types an unanswered status by — what decided it.
// The status and the error fields are service.MarkGuardrailRefusal, which the
// console's playground writes its refused rows through as well.
func (r guardrailRejection) markRefused(entry *service.UsageEntry) {
	service.MarkGuardrailRefusal(entry, r.status, r.message)
	entry.GuardrailTriggered = r.rule != ""
	entry.GuardrailRule = r.rule
}
