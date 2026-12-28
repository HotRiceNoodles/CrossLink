package translator

import (
	"bytes"
	"encoding/json"
	"errors"
)

// The passthrough does not re-encode a body — a request's key order, number
// spellings and fields the gateway does not model reach the upstream as they
// were written, and an answer's reach the client the same way — so when a model
// name has to change, only the bytes of that one value are spliced out for
// another, and every other byte stays. Two directions:
//
//   - the request names the model the mapping serves, not the one the client
//     asked for (ResponsesBodyForUpstream);
//   - the answer names the model the client asked for, not the one the upstream
//     served (ResponsesAnswerForClient, ResponsesEventForClient) — as the
//     translated, chat and messages lanes build their answers around it.

// ResponsesBodyForUpstream returns the bytes of a Responses request to forward
// to the upstream that serves upstreamModel: the client's body, with the model
// it asked for replaced by that one.
//
// requestedModel is the model the client asked for, as the caller decoded it;
// when it is already the upstream's, the body is returned as it is.
//
// The body must be what the callers have already validated: a JSON object
// whose top-level "model" is a string. Every top-level field named "model" —
// the API's spelling, with JSON escapes in the key read as the characters they
// encode — is replaced, so the upstream reads the same model whichever of a
// repeated field it would take. A model under another field ("Model", or one
// nested in the input) is not the request's and is left alone; the gateway
// refuses such a body before it gets here.
//
// Anything else — a body that is not such an object, whole and nothing but
// whitespace after it — is returned as it is: the callers have turned those
// away already, and forwarding the client's bytes is what the passthrough did
// before.
//
// What it costs: the body is read token by token with the encoding/json
// decoder, which is what finds a key however it is spelled. That allocates a
// string per token — about 5 ms per megabyte of small tokens (2026-12-27),
// nothing next to the upstream call for a body that size, and paid only when
// the two names differ.
func ResponsesBodyForUpstream(body []byte, requestedModel, upstreamModel string) []byte {
	if requestedModel == upstreamModel {
		return body
	}
	return objectWithModel(body, nil, upstreamModel)
}

// ResponsesAnswerForClient returns the bytes of an upstream's answer to a
// passthrough request — a completed response object, or one with the status
// failed — with the model it names, its top-level "model", replaced by model:
// the name the client asked for. The answer used to reach the client naming
// the upstream's model, which a mapping may give another name than the one it
// is asked for, while the other lanes echo the client's own.
//
// An answer that names no model, names one that is not a string, or already
// names model is returned as it is. A model under another field, or nested in
// the answer (a tool's parameters, the metadata), is not the answer's and is
// left alone.
func ResponsesAnswerForClient(answer []byte, model string) []byte {
	return objectWithModel(answer, nil, model)
}

// ResponsesEventForClient is ResponsesAnswerForClient for one event of a
// passthrough stream. An event names the model in the response object it
// carries — "response.model", on response.created, in_progress, completed,
// incomplete and failed — and nowhere else: a delta carries text, not the
// response. An event without such an object is returned as it is.
func ResponsesEventForClient(event []byte, model string) []byte {
	return objectWithModel(event, []string{"response"}, model)
}

// objectWithModel returns body with every string field named "model" inside
// the object at path carrying model: the body itself when path is empty, else
// the object under its field path[0], and so on — each time that field occurs.
// The body is returned as it is — the same slice — when there is no such field
// or it already carries model, and when the body is not a JSON object that
// reads cleanly from end to end with that object in it.
func objectWithModel(body []byte, path []string, model string) []byte {
	spans := modelFieldSpans(body, path)
	if len(spans) == 0 {
		return body
	}
	renamed := false
	for _, span := range spans {
		renamed = renamed || span.value != model
	}
	if !renamed {
		return body
	}
	lit, err := json.Marshal(model)
	if err != nil {
		return body
	}
	out := make([]byte, 0, len(body)+len(spans)*(len(lit)-1))
	from := 0
	for _, span := range spans {
		out = append(out, body[from:span.from]...)
		out = append(out, lit...)
		from = span.to
	}
	return append(out, body[from:]...)
}

// modelSpan is one string value of a field named "model": where its bytes
// begin and end in the body, and what they read as.
type modelSpan struct {
	from, to int
	value    string
}

// modelFieldSpans gives the spans of the model fields inside the object at
// path (see objectWithModel). Nil when the body could not be read as a JSON
// object from end to end, or when a value was not where the reading said it
// is: nothing is replaced then. An object missing from the body simply has no
// fields to give.
func modelFieldSpans(body []byte, path []string) []modelSpan {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	spans, err := modelFields(dec, body, path)
	if err != nil {
		return nil
	}
	// The object read must be the whole body: its '}' ends it, and nothing may
	// follow but whitespace.
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil
	}
	for _, b := range body[dec.InputOffset():] {
		if !isJSONSpace(b) {
			return nil
		}
	}
	return spans
}

// modelFields reads the rest of the object the decoder is inside (its '{' is
// consumed) and gives the model fields in the object at path below it: the
// object's own when path is empty; otherwise those in every object that is
// the value of a field named path[0]. Other values are only consumed.
func modelFields(dec *json.Decoder, body []byte, path []string) ([]modelSpan, error) {
	var spans []modelSpan
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		field, ok := tok.(string)
		if !ok {
			return nil, errNotReadAsObject
		}
		afterKey := int(dec.InputOffset())
		tok, err = dec.Token()
		if err != nil {
			return nil, err
		}
		if delim, ok := tok.(json.Delim); ok {
			// A compound value. An object that lies on the path is read
			// itself; everything else is consumed whole, whatever is in it.
			if delim == '{' && len(path) > 0 && field == path[0] {
				inner, err := modelFields(dec, body, path[1:])
				if err != nil {
					return nil, err
				}
				spans = append(spans, inner...)
				if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
					return nil, errNotReadAsObject
				}
				continue
			}
			if err := skipModelledCompound(dec); err != nil {
				return nil, err
			}
			continue
		}
		if field != "model" || len(path) > 0 {
			continue
		}
		value, ok := tok.(string)
		if !ok {
			continue // a model that is not a string is not one to rename
		}
		start, ok := modelledValueStart(body, afterKey)
		if !ok {
			return nil, errNotReadAsObject
		}
		end := int(dec.InputOffset())
		// The bytes read as the value must be the value read.
		var read string
		if end <= start || end > len(body) || json.Unmarshal(body[start:end], &read) != nil || read != value {
			return nil, errNotReadAsObject
		}
		spans = append(spans, modelSpan{from: start, to: end, value: value})
	}
	return spans, nil
}

// errNotReadAsObject is what modelFields reports when the body is not the
// object the reading took it for: a key that is not a string, a value that is
// not where the decoder said it is. The callers only forward the fact.
var errNotReadAsObject = errors.New("body did not read as a JSON object")

// modelledValueStart gives where the value of a field begins: after the
// field's key, its colon and the whitespace around them.
func modelledValueStart(body []byte, afterKey int) (int, bool) {
	at := afterKey
	for at < len(body) && isJSONSpace(body[at]) {
		at++
	}
	if at >= len(body) || body[at] != ':' {
		return 0, false
	}
	at++
	for at < len(body) && isJSONSpace(body[at]) {
		at++
	}
	if at >= len(body) {
		return 0, false
	}
	return at, true
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// skipModelledCompound consumes the rest of an object or an array whose
// opening delimiter was already read. It keeps its own depth instead of
// recursing, so a deeply nested document cannot exhaust the stack.
func skipModelledCompound(dec *json.Decoder) error {
	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}
