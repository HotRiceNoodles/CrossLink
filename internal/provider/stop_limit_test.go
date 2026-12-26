package provider

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
)

// The OpenAI chat wire takes four stop sequences. A Messages request may carry
// more; translated, they all used to go out and the upstream refused the
// request over the fifth.
func TestMarshalChatBody_StopSequencesAreCappedAtTheWireLimit(t *testing.T) {
	t.Parallel()
	stops := []string{"one", "two", "three", "four", "five", "six"}

	var strips []upstream.ParamStrip
	req := &domain.OpenAIRequest{Model: "m", Stop: stops}
	body := marshalChatBodyWithExtensions(upstream.WithStripSink(context.Background(), &strips), "up", req)

	var wire struct {
		Stop []string `json:"stop"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if strings.Join(wire.Stop, ",") != "one,two,three,four" {
		t.Fatalf("stop on the wire = %v, want the first four", wire.Stop)
	}
	// The request itself is the caller's: its idempotency fingerprint is taken
	// again after the call, so nothing of it may change.
	if len(req.Stop.([]string)) != 6 {
		t.Fatalf("the request's stop list was changed: %v", req.Stop)
	}
	if len(strips) != 1 || strips[0].Param != "stop_sequences[4:]" || strips[0].Reason != stopLimitStripReason || strips[0].Provider != "up" {
		t.Fatalf("strips = %+v, want one record of what was left off", strips)
	}
}

func TestCapStopSequences_LeavesWhatFits(t *testing.T) {
	t.Parallel()
	six := []string{"a", "b", "c", "d", "e", "f"}
	for name, req := range map[string]*domain.OpenAIRequest{
		"within the limit":   {Stop: six[:4]},
		"a single stop":      {Stop: "end"},
		"no stop":            {},
		"an openai client's": {Stop: []any{"a", "b", "c", "d", "e"}},
	} {
		var strips []upstream.ParamStrip
		got := capStopSequences(upstream.WithStripSink(context.Background(), &strips), req, "up")
		if got != req {
			t.Errorf("%s: the request was copied although nothing was cut", name)
		}
		if len(strips) != 0 {
			t.Errorf("%s: strips = %+v, want none", name, strips)
		}
	}
}
