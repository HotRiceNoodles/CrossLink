package provider

import (
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// streamTailTimeoutDefault is how long a stream's tail is waited for once the
// upstream has said its last word (see StreamTail).
const streamTailTimeoutDefault = 5 * time.Second

// streamTailTimeout holds the configured tail window in nanoseconds; 0
// disables it. Tests shorten it through SetStreamTailTimeout.
var streamTailTimeout = func() *atomic.Int64 {
	v := &atomic.Int64{}
	v.Store(int64(streamTailTimeoutDefault))
	return v
}()

// SetStreamTailTimeout configures the tail window (<= 0 disables it).
func SetStreamTailTimeout(d time.Duration) { streamTailTimeout.Store(int64(d)) }

// StreamTailTimeout reports the configured tail window (0 = disabled).
func StreamTailTimeout() time.Duration { return time.Duration(streamTailTimeout.Load()) }

// StreamTail ends a stream its upstream finished but did not close. Some
// OpenAI-compatible upstreams send the finish_reason chunk — on the Responses
// API, the terminal event — and then hold the connection open without a
// [DONE]: the client sat on a complete answer until the idle watchdog cut the
// stream 180 seconds later, and was told it was interrupted.
//
// Nothing a client should wait for follows the stream's last word but a usage
// chunk and the sentinel, so once armed the tail closes the body when the
// window passes and says that it did: the reader tells its own cut from the
// idle watchdog's (a stalled stream) and from a transport failure, and closes
// the stream out as the complete one it is. The idle watchdog is unaffected —
// a stream that never reaches its last word is cut by it exactly as before.
type StreamTail struct {
	body   io.Closer
	armed  atomic.Bool
	lapsed atomic.Bool

	mu    sync.Mutex
	timer *time.Timer
}

// NewStreamTail returns an unarmed tail for body. Stop it when reading ends.
func NewStreamTail(body io.Closer) *StreamTail { return &StreamTail{body: body} }

// Arm starts the window, once; calling it again is a no-op.
func (t *StreamTail) Arm() {
	if t == nil || !t.armed.CompareAndSwap(false, true) {
		return
	}
	d := StreamTailTimeout()
	if d <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.timer = time.AfterFunc(d, func() {
		t.lapsed.Store(true)
		_ = t.body.Close() // unblocks the reader; the error says nothing the lapsed flag does not
	})
}

// Lapsed reports whether the window passed and the tail closed the body.
func (t *StreamTail) Lapsed() bool { return t != nil && t.lapsed.Load() }

// Stop cancels the window once the stream ended on its own. A window that
// already passed does no harm then: it closes a body that is being closed
// anyway.
func (t *StreamTail) Stop() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.timer != nil {
		t.timer.Stop()
	}
}
