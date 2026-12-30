package service

import "net/http"

// MarkGuardrailRefusal turns the usage row of a delivered response into the
// row of one the guardrail refused — blocked, held for review, or unchecked
// because the guardrail itself failed (fail-closed): the same tokens and cost,
// the status the client was answered, and — in the terms the usage middleware
// types an unanswered status by — the guardrail as what decided it. The
// gateway's handlers and the console's playground both write their refused rows
// through it, so the two cannot drift apart.
func MarkGuardrailRefusal(entry *UsageEntry, status int, message string) {
	entry.StatusCode = status
	entry.ErrorType = "other"
	switch status {
	case http.StatusBadRequest:
		entry.ErrorType = "bad_request"
	case http.StatusServiceUnavailable:
		entry.ErrorType = "service_unavailable"
	}
	entry.ErrorMessage = message
	entry.ErrorStage = "guardrail"
}
