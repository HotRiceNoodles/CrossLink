package middleware

import (
	"encoding/json"

	"github.com/gin-gonic/gin"
)

// RequestProbe holds the top-level request fields middlewares consult before
// a handler parses the body for real. Each of them used to scan the whole
// body for one or two of these — a scan costs about 0.7ms per 500KB of
// context — so they now share one parse per body.
type RequestProbe struct {
	// Model and Stream are the request's "model" and "stream" fields: empty
	// and false when absent.
	Model  string
	Stream bool
	// Tools is the number of entries in the request's "tools" array: 0 when
	// the field is absent or is not an array (a wrong-typed tools must not
	// turn into a match on a tool_count rule).
	Tools int
	// Valid is false when the body is not JSON; callers that used to skip on
	// a failed parse still do.
	Valid bool
}

// requestProbeKey holds the request's *RequestProbe, nil once SetBodyBytes
// has replaced the body, so the next reader parses the new one.
const requestProbeKey = "_request_probe"

// toolCounter counts a JSON array's elements without keeping them: the probe
// must not copy the tools section just to learn its length.
type toolCounter struct {
	n     int
	array bool
}

func (t *toolCounter) UnmarshalJSON(b []byte) error {
	t.array = len(b) > 0 && b[0] == '['
	if !t.array {
		return nil
	}
	var elements []toolCounter
	if err := json.Unmarshal(b, &elements); err != nil {
		return err
	}
	t.n = len(elements)
	return nil
}

func parseRequestProbe(body []byte) RequestProbe {
	var probe struct {
		Model  string      `json:"model"`
		Stream bool        `json:"stream"`
		Tools  toolCounter `json:"tools"`
	}
	p := RequestProbe{}
	if err := json.Unmarshal(body, &probe); err != nil {
		return p
	}
	p.Valid = true
	p.Model = probe.Model
	p.Stream = probe.Stream
	if probe.Tools.array {
		p.Tools = probe.Tools.n
	}
	return p
}

// RequestProbeFor returns the probe for body, parsing it unless the request
// already carries one.
func RequestProbeFor(c *gin.Context, body []byte) RequestProbe {
	if p, ok := c.Get(requestProbeKey); ok {
		if p, ok := p.(*RequestProbe); ok && p != nil {
			return *p
		}
	}
	p := parseRequestProbe(body)
	c.Set(requestProbeKey, &p)
	return p
}
