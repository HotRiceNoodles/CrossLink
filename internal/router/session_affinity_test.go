package router

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newSessionRedis(t *testing.T) (*miniredis.Miniredis, *SessionAffinity) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, NewSessionAffinity(rdb)
}

func TestSessionAffinity_BindResolveRenewExpire(t *testing.T) {
	t.Parallel()
	mr, sa := newSessionRedis(t)
	ctx := context.Background()

	assert.Equal(t, "", sa.ResolveSession(ctx, 7, "sess_1"), "nothing bound yet")
	sa.BindSession(ctx, 7, "sess_1", "openai")
	assert.Equal(t, "openai", sa.ResolveSession(ctx, 7, "sess_1"))

	// A lookup renews the one-hour window, so a conversation that keeps going
	// never loses its binding halfway.
	mr.FastForward(50 * time.Minute)
	require.Equal(t, "openai", sa.ResolveSession(ctx, 7, "sess_1"))
	mr.FastForward(50 * time.Minute)
	assert.Equal(t, "openai", sa.ResolveSession(ctx, 7, "sess_1"), "renewed by the lookup 50 minutes ago")
	mr.FastForward(61 * time.Minute)
	assert.Equal(t, "", sa.ResolveSession(ctx, 7, "sess_1"), "expired after an hour without a lookup")

	sa.BindSession(ctx, 7, "", "openai")
	assert.Equal(t, "", sa.ResolveSession(ctx, 7, ""), "no id: nothing to bind or look up")
	assert.Equal(t, "", sa.ResolveSession(ctx, 7, "sess_2"), "bindings do not leak between ids")
}

// A session belongs to the API key that named it. Two keys using one value
// are two sessions: one key cannot read the other's pin, or renew it, or
// have its own routing decided by it.
func TestSessionAffinity_ASessionBelongsToItsKey(t *testing.T) {
	t.Parallel()
	mr, sa := newSessionRedis(t)
	ctx := context.Background()
	a := &RouteResult{Provider: &mockProvider{name: "a"}}
	b := &RouteResult{Provider: &mockProvider{name: "b"}}
	chain := []*RouteResult{a, b}

	sa.BindSession(ctx, 7, "shared", "b")
	assert.Equal(t, "", sa.ResolveSession(ctx, 8, "shared"), "another key does not see the pin")
	assert.Equal(t, "", sa.ResolveSession(ctx, 0, "shared"), "nor a request without a key")

	kept := ApplySessionAffinity(ctx, 8, "shared", chain, sa)
	require.Len(t, kept, 2)
	assert.Same(t, a, kept[0], "the other key's routing is not decided by it")
	pinned := ApplySessionAffinity(ctx, 7, "shared", chain, sa)
	assert.Same(t, b, pinned[0], "the key that named the session is pinned")

	// The other key's session of the same name is its own.
	sa.BindSession(ctx, 8, "shared", "a")
	assert.Equal(t, "a", sa.ResolveSession(ctx, 8, "shared"))
	assert.Equal(t, "b", sa.ResolveSession(ctx, 7, "shared"), "the first key's pin is untouched")
	assert.Equal(t, 2, len(mr.Keys()), "two records")
}

// A response id is remembered with the key it was handed to, for days, and
// renewed while the conversation goes on.
func TestResponseBinding_RemembersWhoMayContinue(t *testing.T) {
	t.Parallel()
	mr, sa := newSessionRedis(t)
	ctx := context.Background()

	_, _, err := sa.ResponseOf(ctx, "resp_1")
	require.ErrorIs(t, err, ErrResponseUnknown, "nothing issued yet")

	sa.BindResponse(ctx, "resp_1", "openai", 7)
	provider, owner, err := sa.ResponseOf(ctx, "resp_1")
	require.NoError(t, err)
	assert.Equal(t, "openai", provider)
	assert.Equal(t, int64(7), owner)

	mr.FastForward(6 * 24 * time.Hour)
	_, _, err = sa.ResponseOf(ctx, "resp_1")
	require.NoError(t, err, "kept for days")
	mr.FastForward(6 * 24 * time.Hour)
	_, _, err = sa.ResponseOf(ctx, "resp_1")
	require.NoError(t, err, "renewed by the lookup six days ago")
	mr.FastForward(8 * 24 * time.Hour)
	_, _, err = sa.ResponseOf(ctx, "resp_1")
	assert.ErrorIs(t, err, ErrResponseUnknown, "forgotten after a week without a turn")

	sa.BindResponse(ctx, "", "openai", 7)
	_, _, err = sa.ResponseOf(ctx, "")
	assert.ErrorIs(t, err, ErrResponseUnknown, "no id: nothing to bind or look up")
	_, _, err = sa.ResponseOf(ctx, "resp_2")
	assert.ErrorIs(t, err, ErrResponseUnknown, "records do not leak between ids")
}

// A client-named session and a response id are separate records: naming
// somebody's response id as a session reads nothing of it, and pins nothing.
func TestSessionAffinity_SessionsAndResponsesAreApart(t *testing.T) {
	t.Parallel()
	_, sa := newSessionRedis(t)
	ctx := context.Background()

	sa.BindResponse(ctx, "resp_1", "openai", 7)
	assert.Equal(t, "", sa.ResolveSession(ctx, 7, "resp_1"), "a response record pins no session")

	sa.BindSession(ctx, 7, "resp_9", "other")
	_, _, err := sa.ResponseOf(ctx, "resp_9")
	assert.ErrorIs(t, err, ErrResponseUnknown, "a session record answers for no response")
}

// A store that cannot answer is no verdict on the id: the handler tells the
// two apart.
func TestResponseOf_StoreDownIsNotAnAnswer(t *testing.T) {
	t.Parallel()
	mr, sa := newSessionRedis(t)
	sa.BindResponse(context.Background(), "resp_1", "openai", 7)
	mr.Close()

	_, _, err := sa.ResponseOf(context.Background(), "resp_1")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrResponseUnknown)
}

// An identifier past the cap is neither stored nor looked up.
func TestSessionAffinity_IdentifierCap(t *testing.T) {
	t.Parallel()
	_, sa := newSessionRedis(t)
	ctx := context.Background()
	long := strings.Repeat("x", maxIdentifierLen+1)

	sa.BindResponse(ctx, long, "openai", 7)
	sa.BindSession(ctx, 7, long, "openai")
	_, _, err := sa.ResponseOf(ctx, long)
	assert.ErrorIs(t, err, ErrResponseUnknown)
	assert.Equal(t, "", sa.ResolveSession(ctx, 7, long))

	atCap := strings.Repeat("x", maxIdentifierLen)
	sa.BindResponse(ctx, atCap, "openai", 7)
	provider, _, err := sa.ResponseOf(ctx, atCap)
	require.NoError(t, err)
	assert.Equal(t, "openai", provider, "the cap itself is kept")
}

// Without Redis there is no store: nothing is kept, nothing is claimed, and
// a nil store answers the same questions without a panic.
func TestSessionAffinity_NoStore(t *testing.T) {
	t.Parallel()
	var absent *SessionAffinity
	for _, sa := range []*SessionAffinity{absent, NewSessionAffinity(nil)} {
		assert.False(t, sa.Enabled())
		sa.BindResponse(context.Background(), "resp_1", "openai", 7)
		sa.BindSession(context.Background(), 7, "s1", "openai")
		_, _, err := sa.ResponseOf(context.Background(), "resp_1")
		assert.ErrorIs(t, err, ErrResponseUnknown)
		assert.Equal(t, "", sa.ResolveSession(context.Background(), 7, "s1"))
	}
}

func TestApplySessionAffinity_PutsBoundProviderFirst(t *testing.T) {
	t.Parallel()
	_, sa := newSessionRedis(t)
	ctx := context.Background()
	a := &RouteResult{Provider: &mockProvider{name: "a"}}
	b := &RouteResult{Provider: &mockProvider{name: "b"}}
	c := &RouteResult{Provider: &mockProvider{name: "c"}}
	chain := []*RouteResult{a, b, c}

	same := ApplySessionAffinity(ctx, 7, "", chain, sa)
	require.Len(t, same, 3)
	assert.Same(t, a, same[0], "no session id: the chain stays as routed")

	sa.BindSession(ctx, 7, "sess_1", "b")
	got := ApplySessionAffinity(ctx, 7, "sess_1", chain, sa)
	require.Len(t, got, 3)
	assert.Same(t, b, got[0], "the provider that holds the conversation goes first")
	assert.Same(t, a, got[1])
	assert.Same(t, c, got[2])
	assert.Same(t, a, chain[0], "the caller's chain is left untouched")

	// A binding to a provider that is no longer a candidate changes nothing:
	// the rest of the chain is used as routed.
	rest := []*RouteResult{a, c}
	kept := ApplySessionAffinity(ctx, 7, "sess_1", rest, sa)
	require.Len(t, kept, 2)
	assert.Same(t, a, kept[0])
	assert.Same(t, c, kept[1])

	// Without Redis there is nothing to look up, so nothing to reorder.
	for _, affinity := range []*SessionAffinity{NewSessionAffinity(nil), nil} {
		kept := ApplySessionAffinity(ctx, 7, "sess_1", chain, affinity)
		require.Len(t, kept, 3)
		assert.Same(t, b, kept[1], "the chain is used as routed")
	}
}

func TestPinProvider(t *testing.T) {
	t.Parallel()
	a := &RouteResult{Provider: &mockProvider{name: "a"}}
	b := &RouteResult{Provider: &mockProvider{name: "b"}}
	chain := []*RouteResult{a, b}

	// The slice itself, not a copy: a chain with nothing to pin is handed
	// back as routed.
	assert.Equal(t, fmt.Sprintf("%p", chain), fmt.Sprintf("%p", PinProvider(chain, "")), "no provider to pin")
	assert.Equal(t, fmt.Sprintf("%p", chain), fmt.Sprintf("%p", PinProvider(chain, "nobody")), "not in the chain: as routed")
	got := PinProvider(chain, "b")
	require.Len(t, got, 2)
	assert.Same(t, b, got[0])
	assert.Same(t, a, got[1])
	assert.Same(t, a, chain[0], "the caller's chain is left untouched")
}
