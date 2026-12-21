package handler

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// Caps and ends of the raw passthrough relay (3A). A translated stream gets
// them from the engine and the provider's stream reader; the relay copies the
// upstream's bytes itself and used to have none of them — one line was
// buffered without bound, a silent upstream held the relay for as long as the
// client stayed, nothing bounded the stream in time, and a relay that broke
// after its first byte fell through to the next route with the response
// header already sent.

// responsesMaxSSELineBytes caps one SSE line of the relay — the same 4 MB cap
// as the provider readers. A hostile or broken upstream that never sends a
// newline must not grow a single buffer without bound.
const responsesMaxSSELineBytes = 4 << 20

var (
	errResponsesLineTooLong = errors.New("upstream stream line exceeds the size limit")
	errResponsesClientGone  = errors.New("client disconnected")
)

// responsesSSEReader hands out the upstream's lines one at a time, each at
// most responsesMaxSSELineBytes. A line is assembled from buffer-sized slices
// and dropped as soon as it outgrows the cap, so an unterminated one is never
// buffered whole.
type responsesSSEReader struct {
	br      *bufio.Reader
	pending []byte
}

func newResponsesSSEReader(r io.Reader) *responsesSSEReader {
	return &responsesSSEReader{br: bufio.NewReaderSize(r, 64<<10)}
}

// readLine returns the next line with its newline. At EOF with bytes left it
// returns those bytes and io.EOF; with nothing left, nil and io.EOF. Any
// other error means the relay must stop. The slice is only valid until the
// next call.
func (r *responsesSSEReader) readLine() ([]byte, error) {
	for {
		slice, err := r.br.ReadSlice('\n')
		if len(r.pending)+len(slice) > responsesMaxSSELineBytes {
			r.pending = nil
			return nil, errResponsesLineTooLong
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			r.pending = append(r.pending, slice...)
			continue
		}
		if len(r.pending) == 0 {
			return slice, err
		}
		r.pending = append(r.pending, slice...)
		line := r.pending
		r.pending = nil
		return line, err
	}
}

// responsesStreamContext bounds one passthrough stream in time, as the engine
// bounds a translated one: the upstream request is made under this context,
// so when the cap passes the body read ends.
func responsesStreamContext(parent context.Context) (context.Context, context.CancelFunc) {
	if max := service.StreamMaxDuration(); max > 0 {
		return context.WithTimeout(parent, max)
	}
	return context.WithCancel(parent)
}

// responsesRelayError is how a relay reports that it stopped before the
// upstream ended the stream. told says whether the client was already told
// (the stream's own error frame was written); when it was not — the client is
// gone, or the upstream's body simply failed — the caller decides.
type responsesRelayError struct {
	cause error
	told  bool
}

func (e *responsesRelayError) Error() string { return e.cause.Error() }
func (e *responsesRelayError) Unwrap() error { return e.cause }

// responsesRelayStopped wraps the reason a relay stopped. The client is not
// told here.
func responsesRelayStopped(cause error) error {
	return &responsesRelayError{cause: cause}
}

// relayResponsesLine forwards one line to the client and flushes. A failed
// write means nobody is listening: the caller stops pulling the upstream,
// which would otherwise keep generating until EOF.
func relayResponsesLine(c *gin.Context, line []byte) error {
	if _, err := c.Writer.Write(line); err != nil {
		return responsesRelayStopped(errResponsesClientGone)
	}
	if flusher, ok := c.Writer.(http.Flusher); ok {
		flusher.Flush()
	}
	return nil
}

// relayResponsesEvent forwards one re-emitted SSE event (the guarded relay
// writes the upstream's events back out under its own framing). An empty typ
// is a bare data: line — the upstream framed it without an event name, and
// so does the relay.
func relayResponsesEvent(c *gin.Context, typ string, payload json.RawMessage) error {
	frame := make([]byte, 0, len(typ)+len(payload)+20)
	if typ != "" {
		frame = append(frame, "event: "...)
		frame = append(frame, typ...)
		frame = append(frame, '\n')
	}
	frame = append(frame, "data: "...)
	frame = append(frame, payload...)
	frame = append(frame, '\n', '\n')
	return relayResponsesLine(c, frame)
}

// writeResponsesStreamInterrupted ends the client's stream with an error
// event, so a relay that stopped early is not mistaken for a complete answer.
func writeResponsesStreamInterrupted(c *gin.Context, message string) {
	payload, err := json.Marshal(map[string]string{"type": "error", "code": "stream_interrupted", "message": message})
	if err != nil {
		return
	}
	_ = relayResponsesEvent(c, "error", payload)
	_ = relayResponsesLine(c, []byte("data: [DONE]\n\n"))
}

// responsesRelayEnd closes out a relay that returned err after the response
// header was sent. Nothing is retried from here: a second stream cannot be
// appended to a response whose first bytes are gone. The client is told why
// the stream stopped, unless it left or was already told.
func responsesRelayEnd(c *gin.Context, err error, streamCtx context.Context) {
	var stopped *responsesRelayError
	if !errors.As(err, &stopped) || stopped.told {
		return
	}
	if c.Request.Context().Err() != nil {
		return // the client is gone; nothing to tell
	}
	if errors.Is(streamCtx.Err(), context.DeadlineExceeded) {
		writeResponsesStreamInterrupted(c, "stream exceeded the maximum duration")
		return
	}
	// The cause stays in the server log: a read error can quote the transport.
	slog.Warn("responses 3A stream: relay stopped before the upstream ended the stream",
		"error", stopped.cause)
	writeResponsesStreamInterrupted(c, "upstream stream ended prematurely")
}
