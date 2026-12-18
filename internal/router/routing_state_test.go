package router

import (
	"context"
	"net/http"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The first pin stands: a guardrail reroute pins before any rule runs, and a
// rule that later says another zone cannot move the request out of it.
func TestZonePin_FirstPinStands(t *testing.T) {
	ctx := context.Background()
	zone, _, _ := ZonePinFrom(ctx)
	assert.Empty(t, zone, "a request without routing state is free to go anywhere")

	ctx, ok := ContextWithZonePin(ctx, model.ComputeZoneInternalOwned, 0, "guardrail:secret")
	require.True(t, ok)
	zone, ruleID, rule := ZonePinFrom(ctx)
	assert.Equal(t, model.ComputeZoneInternalOwned, zone)
	assert.Equal(t, int64(0), ruleID)
	assert.Equal(t, "guardrail:secret", rule)

	// The context is wrapped the way handlers wrap it (affinity key, pricing
	// estimate): the holder is shared by pointer, so the pin survives.
	wrapped := context.WithValue(ctx, struct{ name string }{"affinity"}, "k")
	wrapped = context.WithValue(wrapped, struct{ name string }{"estimate"}, 1)
	_, took := ContextWithZonePin(wrapped, model.ComputeZoneExternalCloud, 7, "everything external")
	assert.False(t, took, "a second pin to another zone is not taken")
	zone, _, rule = ZonePinFrom(ctx)
	assert.Equal(t, model.ComputeZoneInternalOwned, zone)
	assert.Equal(t, "guardrail:secret", rule)

	_, took = ContextWithZonePin(wrapped, model.ComputeZoneInternalOwned, 0, "")
	assert.True(t, took, "the request is pinned to that zone — re-pinning the same zone reports so")

	before, _, _ := ZonePinFrom(ctx)
	ContextWithZonePin(ctx, "", 0, "")
	after, _, _ := ZonePinFrom(ctx)
	assert.Equal(t, before, after, "an empty zone is no pin")
}

// Traits ride the same holder as the pin: whichever middleware runs first
// creates it and the other reuses it.
func TestRequestTraits_ShareTheHolderWithThePin(t *testing.T) {
	ctx, ok := ContextWithZonePin(context.Background(), model.ComputeZoneInternalOwned, 0, "guardrail:x")
	require.True(t, ok)
	_, has := RequestTraitsFrom(ctx)
	assert.False(t, has, "a pin alone carries no traits")

	traits := RequestTraits{Model: "m", Prompt: "hello", Headers: http.Header{"X-Task-Type": []string{"summary"}}, ToolCount: 2, UserID: 5}
	ctx = ContextWithRequestTraits(ctx, traits)
	got, has := RequestTraitsFrom(ctx)
	require.True(t, has)
	assert.Equal(t, traits, got)
	zone, _, rule := ZonePinFrom(ctx)
	assert.Equal(t, model.ComputeZoneInternalOwned, zone, "adding traits keeps the pin")
	assert.Equal(t, "guardrail:x", rule)

	ctx = ContextWithRequestTraits(context.Background(), traits)
	_, ok = ContextWithZonePin(ctx, model.ComputeZoneExternalCloud, 3, "rule")
	require.True(t, ok)
	got, _ = RequestTraitsFrom(ctx)
	assert.Equal(t, traits, got, "a pin added after the traits keeps them")
}
