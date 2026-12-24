package guardrail

import (
	"context"
	"testing"
	"time"
)

// oversizeEvents collects what a check reports while it runs.
func oversizeEvents(s *GuardrailService) <-chan GuardrailEvent {
	events := make(chan GuardrailEvent, 8)
	s.AddHandler(func(_ context.Context, event GuardrailEvent) { events <- event })
	return events
}

// A size verdict needs something that would have inspected the text. With no
// rule for this request, oversize policy reject used to refuse it all the
// same — a guardrail acting where none applied.
func TestCheck_NoRuleApplies_IsNotOversize(t *testing.T) {
	for _, oversize := range []string{"reject", "truncate"} {
		s := oversizeBehaviorService(oversize)
		s.rules[0].Direction = string(DirectionResponse)
		events := oversizeEvents(s)

		res, err := s.Check(context.Background(), &CheckRequest{Content: oversizeTail(), Direction: DirectionRequest})
		if err != nil {
			t.Fatalf("%s: %v", oversize, err)
		}
		if res.Blocked || res.Truncated {
			t.Fatalf("%s: nothing applies to this request, got %+v", oversize, res)
		}
		select {
		case e := <-events:
			t.Fatalf("%s: nothing ran, yet an event was reported: %+v", oversize, e)
		default:
		}
	}
}

// Off is off: a model with its guardrails disabled is not refused for size.
func TestCheck_GuardrailsOffForTheModel_IsNotOversize(t *testing.T) {
	s := oversizeBehaviorService("reject")
	s.modelCfgs["m"] = modelCfgEntry{loaded: time.Now(), exists: true, config: ModelGuardrailConfig{Enabled: false}}
	events := oversizeEvents(s)

	res, err := s.Check(context.Background(), &CheckRequest{Content: oversizeTail(), Direction: DirectionRequest, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Blocked || res.Truncated {
		t.Fatalf("guardrails are off for this model, got %+v", res)
	}
	select {
	case e := <-events:
		t.Fatalf("nothing ran, yet an event was reported: %+v", e)
	default:
	}

	// Control: the same text and policy once the model's guardrails are on.
	s.modelCfgs["m"] = modelCfgEntry{loaded: time.Now(), exists: true, config: ModelGuardrailConfig{Enabled: true}}
	res, err = s.Check(context.Background(), &CheckRequest{Content: oversizeTail(), Direction: DirectionRequest, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Blocked || res.RuleName != "guardrail_oversize" {
		t.Fatalf("reject must still refuse oversize content under a rule, got %+v", res)
	}
}
