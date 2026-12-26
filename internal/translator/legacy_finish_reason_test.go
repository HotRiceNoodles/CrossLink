package translator

import "testing"

// A turn that ended on the legacy `function_call` finish reason is a tool_use
// turn like any other; it used to come back as end_turn, and a client reading
// the stop reason never dispatched the call.
func TestFinishReason_LegacyFunctionCallIsAToolUse(t *testing.T) {
	t.Parallel()
	if got := finishReasonToStopReason("function_call"); got != "tool_use" {
		t.Fatalf("function_call -> %q, want tool_use", got)
	}
	if got := stopReasonFor("function_call", true); got != "tool_use" {
		t.Fatalf("stopReasonFor(function_call, tools) = %q, want tool_use", got)
	}
	for reason, want := range map[string]string{"stop": "end_turn", "length": "max_tokens", "content_filter": "refusal", "tool_calls": "tool_use", "anything-else": "end_turn"} {
		if got := finishReasonToStopReason(reason); got != want {
			t.Errorf("%s -> %q, want %q", reason, got, want)
		}
	}
}
