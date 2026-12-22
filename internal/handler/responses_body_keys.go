package handler

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/crosslink/internal/router"
)

// ---- fields the gateway and the upstream could read differently ----

// routeListHasResponses reports whether any route of the final chain forwards
// the request body as it is.
func routeListHasResponses(routes []*router.RouteResult) bool {
	for _, r := range routes {
		if routeSupportsResponses(r) {
			return true
		}
	}
	return false
}

// responsesFieldIssue is a field of a passthrough request body that the
// gateway and the upstream could read differently, and why.
type responsesFieldIssue struct {
	field string // with the object it sits in ("Model", "input[].Content")
	// misspelled: the field folds onto a name the gateway reads without being
	// it ("Store", "TOOLS", "max_output_tokenſ"). Otherwise it is given more
	// than once inside one object, spelled the same or differing only in case.
	misspelled bool
}

// responsesFieldIssueOf returns the first field of a passthrough request body
// that the gateway and the upstream could read differently.
//
// The gateway reads the body with Go's decoder, which matches field names
// without regard to case (Unicode simple folding: ſ reads as s) and lets a
// later field overwrite an earlier one, while the raw route forwards the
// original bytes to an upstream that may read them strictly. So a field
// given twice — `{"model":"a","Model":"b"}` is routed, priced and authorized
// as "b" and could be run as "a" — and a field spelled unlike the API spells
// it — `{"Store":false}` is read as `store` by the gateway, which admits it
// on a mapping that turned storing off, and as no field at all by the
// upstream, which stores. A field folded onto `tools` or `input` matters
// twice: the gateway descends into it, the scan below does not, so whatever
// is repeated inside would be read by the gateway alone.
//
// Only the objects the gateway reads by name are compared: the body's own
// fields, tools[] (and the chat-shaped function object inside an entry), and
// input[] (and the content[] parts inside an entry). Elsewhere two keys that
// differ in case are two properties — a tool's parameters schema, the
// metadata — and are left alone.
func responsesFieldIssueOf(raw []byte) (responsesFieldIssue, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return responsesFieldIssue{}, false
	}
	return scanResponsesFields(dec, "")
}

// responsesAmbiguousKey is responsesFieldIssueOf with the reason left out.
func responsesAmbiguousKey(raw []byte) (string, bool) {
	issue, found := responsesFieldIssueOf(raw)
	return issue.field, found
}

// scanResponsesFields reads the rest of an object whose fields the gateway
// reads by name (its '{' is consumed) and returns the first field in it, or
// in the objects nested the same way below it, that the two sides could read
// differently. where names the object in the request; "" is the body itself.
func scanResponsesFields(dec *json.Decoder, where string) (responsesFieldIssue, bool) {
	var seen []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return responsesFieldIssue{}, false
		}
		field, _ := tok.(string)
		if _, misspelled := responsesMisspelled(where, field); misspelled {
			return responsesFieldIssue{field: responsesFieldNamed(where, field), misspelled: true}, true
		}
		for _, prior := range seen {
			if strings.EqualFold(prior, field) {
				return responsesFieldIssue{field: responsesFieldNamed(where, field)}, true
			}
		}
		seen = append(seen, field)
		if nested, dup := scanResponsesValue(dec, responsesNestedObjects(where, field)); dup {
			return nested, true
		}
	}
	_, _ = dec.Token() // the object's '}'
	return responsesFieldIssue{}, false
}

// responsesFieldNamed gives a field with the object it sits in; the body's own
// fields go by their name alone.
func responsesFieldNamed(where, field string) string {
	if where == "" {
		return field
	}
	return where + "." + field
}

// responsesKnownFields are the field names the gateway reads itself, in the
// spelling the API uses, for each object it reads by name: the body (""), a
// tool entry and the function object inside it, an input item and the content
// parts inside it. A field that folds onto one of them without being it is
// read by the gateway as that field and by an upstream that matches names
// strictly as no field at all. The names are the object's own: the gateway
// reads no "type" or "name" of the body itself, so a vendor's extension field
// spelled that way there is free like any other it does not read.
var responsesKnownFields = map[string][]string{
	// the body
	"": {
		"model", "input", "instructions", "max_output_tokens",
		"previous_response_id", "store", "stream", "tools",
		"tool_choice", "temperature", "top_p", "reasoning",
		"user", "metadata", "background", "conversation",
		"prompt", "stream_options", "service_tier",
	},
	// a tool entry, and the function object inside it
	"tools[]":          {"type", "name", "description", "parameters", "strict", "function"},
	"tools[].function": {"name", "description", "parameters", "strict"},
	// an input item, and the content parts inside it
	"input[]":           {"type", "role", "content", "call_id", "name", "arguments", "output", "id", "file_id", "summary", "encrypted_content"},
	"input[].content[]": {"type", "text", "image_url", "file", "file_id"},
	// the stream options, which the gateway reads to refuse an obfuscated stream
	"stream_options": {"include_obfuscation"},
}

// responsesMisspelled reports whether field is not spelled as the API spells
// a field the gateway reads in the object where, yet folds onto it. The API's
// own spelling is returned with it.
func responsesMisspelled(where, field string) (string, bool) {
	for _, known := range responsesKnownFields[where] {
		if strings.EqualFold(field, known) {
			return known, field != known
		}
	}
	return "", false
}

// responsesNestedObjects names the objects under one field that the gateway
// reads by name as well. "" when the value is JSON the gateway passes on
// unread (a tool's parameters, the metadata, ...).
func responsesNestedObjects(where, field string) string {
	switch {
	case where == "" && field == "tools":
		return "tools[]"
	case where == "tools[]" && field == "function":
		return "tools[].function"
	case where == "" && field == "input":
		return "input[]"
	case where == "input[]" && field == "content":
		return "input[].content[]"
	case where == "" && field == "stream_options":
		return "stream_options"
	}
	return ""
}

// scanResponsesValue reads exactly one JSON value. When nested is not "", an
// object — or an array of objects — is checked field by field; any other
// value, and everything below an unread one, is only consumed.
func scanResponsesValue(dec *json.Decoder, nested string) (responsesFieldIssue, bool) {
	tok, err := dec.Token()
	if err != nil {
		return responsesFieldIssue{}, false
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return responsesFieldIssue{}, false // a scalar
	}
	switch delim {
	case '{':
		if nested != "" {
			return scanResponsesFields(dec, nested)
		}
	case '[':
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return responsesFieldIssue{}, false
			}
			if tok == json.Delim('{') && nested != "" {
				if issue, dup := scanResponsesFields(dec, nested); dup {
					return issue, true
				}
				continue
			}
			if _, isDelim := tok.(json.Delim); !isDelim {
				continue // a scalar element
			}
			// An object below an unread field, or a nested array: consume it.
			if err := skipResponsesValue(dec, 1); err != nil {
				return responsesFieldIssue{}, false
			}
		}
		_, _ = dec.Token() // ']'
		return responsesFieldIssue{}, false
	}
	_ = skipResponsesValue(dec, 1)
	return responsesFieldIssue{}, false
}

// skipResponsesValue consumes the rest of a value whose opening delimiter
// was already read, comparing nothing. It keeps its own depth instead of
// recursing, so a deeply nested document cannot exhaust the stack.
func skipResponsesValue(dec *json.Decoder, depth int) error {
	for depth > 0 {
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
