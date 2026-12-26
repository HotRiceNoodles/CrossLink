package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// What a request may make the upstream do on the operator's credential.
//
// The raw passthrough (3A) sends the request as the client wrote it — and
// that credential reaches more than the model: the operator's built-in tools
// (billed to the operator per call), the files it uploaded, the responses
// and prompts it stored, its MCP connectors. None of that is the client's to
// use by reference. So:
//
//   - tools: a request may carry function tools. A built-in tool needs the
//     mapping to allow it (extra_config responses_builtin_tools) — the
//     operator's call, once its price is set. A translation cannot serve one
//     at all; it used to be dropped without a word.
//   - a built-in tool's storage is the operator's too: file_search searches
//     the vector stores, code_interpreter reuses the containers, that the
//     request names by id. A mapping may list the ones it releases to
//     clients (extra_config responses_builtin_tool_resources); a request
//     naming another is refused. With no list the tool is allowed as a
//     whole — any of the account's.
//   - store: the upstream may store the exchange (the API's default, and
//     what a continuation needs) unless the mapping turns it off
//     (responses_store: false) — then only store:false requests pass.
//   - a file_id, a conversation or a prompt names a resource of the
//     operator's account: refused outright, wherever in the input it sits.
//   - an item_reference, and a reasoning item sent back by its id alone,
//     makes the upstream fetch what it stored: allowed only for what this
//     gateway issued to the same key (continuationOf).
//   - a previous_response_id continues only a response this gateway handed
//     to the same key.
//   - an obfuscated stream cannot be checked on the way out: refused.

const (
	responsesConversationUnsupported  = "conversation is not supported: this gateway issues no conversations, and a conversation id names one stored in the operator's upstream account"
	responsesPromptUnsupported        = "prompt is not supported: it names a prompt object stored in the operator's upstream account; send the instructions inline"
	responsesFileIDUnsupported        = "file_id is not supported: it names a file stored in the operator's upstream account; send the file inline (file_data or file_url)"
	responsesItemReferenceUnsupported = "item_reference is not supported: it names an item stored in the operator's upstream account; send the item inline"
	responsesInputShapeUnsupported    = "input must be a string or an array of items"
	responsesBodyUnreadable           = "the request body could not be read"
	responsesObfuscationUnsupported   = "stream_options.include_obfuscation is not supported: the gateway cannot check an obfuscated stream"
	responsesStoreDisabled            = "stored responses are disabled on this model; send the request with store:false"
	responsesReplayedItemForeign      = "the reasoning item %q was not issued to this key: an item is replayed with the key it was issued to — drop it, or continue with previous_response_id"
)

var (
	responsesBuiltinDisallowed     = "tool type %q is not allowed on this model: only function tools are"
	responsesBuiltinUntranslatable = "tool type %q cannot be served by this model: its upstream does not speak the Responses API, and a built-in tool cannot be translated"
	responsesToolResourceForeign   = "tool %q names the resource %q, which this model does not release to clients"
)

// responsesAdmission is why a route cannot carry a request.
type responsesAdmission struct {
	param   string
	message string
}

// responsesPassthroughPolicy is what one passthrough mapping lets through.
type responsesPassthroughPolicy struct {
	builtinTools map[string]bool
	// builtinResources are the ids of the operator's storage a built-in tool
	// may be told to use (vector store ids, container ids). Empty: not
	// restricted.
	builtinResources map[string]bool
	store            bool
}

func responsesPolicyOf(route *router.RouteResult) responsesPassthroughPolicy {
	var raw struct {
		BuiltinTools     []string `json:"responses_builtin_tools"`
		BuiltinResources []string `json:"responses_builtin_tool_resources"`
		Store            *bool    `json:"responses_store"`
	}
	_ = json.Unmarshal(route.ExtraConfig, &raw)
	policy := responsesPassthroughPolicy{builtinTools: map[string]bool{}, store: raw.Store == nil || *raw.Store}
	for _, typ := range raw.BuiltinTools {
		policy.builtinTools[typ] = true
	}
	for _, id := range raw.BuiltinResources {
		if id != "" {
			if policy.builtinResources == nil {
				policy.builtinResources = map[string]bool{}
			}
			policy.builtinResources[id] = true
		}
	}
	return policy
}

// responsesToolResourceFields are the built-in tool parameters that name the
// operator's storage. file_search searches the vector stores it lists;
// code_interpreter keeps its files in the containers it lists.
var responsesToolResourceFields = map[string]bool{"vector_store_ids": true, "container_ids": true}

// responsesToolResources is what the request's tools name in those
// parameters: a tool type and an id per naming, in the order the tools and
// their fields sit in the request. Read raw, with field names folded as a
// lenient decoder folds them; a parameter that is a single string counts as
// one naming. Nothing is read from a tools value that is not an array, nor
// from a tool that is not an object: the upstream could run no built-in
// tool of either.
func responsesToolResources(rawBody []byte) [][2]string {
	var body struct {
		Tools json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(rawBody, &body) != nil {
		return nil
	}
	var tools []json.RawMessage
	if json.Unmarshal(body.Tools, &tools) != nil {
		return nil
	}
	var out [][2]string
	for _, raw := range tools {
		var tool map[string]json.RawMessage
		if json.Unmarshal(raw, &tool) != nil {
			continue
		}
		var toolType string
		for name, value := range tool {
			if strings.EqualFold(name, "type") {
				_ = json.Unmarshal(value, &toolType)
			}
		}
		names := make([]string, 0, len(tool))
		for name := range tool {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if !responsesToolResourceFields[strings.ToLower(name)] {
				continue
			}
			value := tool[name]
			var list []string
			var one string
			switch {
			case json.Unmarshal(value, &list) == nil:
			case json.Unmarshal(value, &one) == nil:
				list = []string{one}
			default:
				continue
			}
			for _, id := range list {
				if id != "" {
					out = append(out, [2]string{toolType, id})
				}
			}
		}
	}
	return out
}

// responsesAdmit narrows the chain to the routes that can carry the request
// as written, so that nothing is dropped from it on the way to an upstream.
// When no route can, the admission returned says why the first one could not.
func (h *ResponsesHandler) responsesAdmit(c *gin.Context, req *domain.ResponsesRequest, rawBody []byte, routes []*router.RouteResult) ([]*router.RouteResult, *responsesAdmission) {
	if refusal := responsesNamedReference(rawBody, req.Input); refusal != nil {
		return nil, refusal
	}
	if refusal := h.responsesReplayedItems(c, req.Input); refusal != nil {
		return nil, refusal
	}
	var builtin []string
	for _, t := range req.Tools {
		if t.Type != "" && t.Type != "function" {
			builtin = append(builtin, t.Type)
		}
	}
	// store defaults to true upstream, as it does in the API.
	storeWanted := req.Store == nil || *req.Store
	// What the tools name of the operator's storage. A mapping that lists
	// what it releases refuses the rest; one that lists nothing releases
	// whatever its allowed tools are given.
	resources := responsesToolResources(rawBody)

	var kept []*router.RouteResult
	var refusal *responsesAdmission
	for _, r := range routes {
		var why *responsesAdmission
		if !routeSupportsResponses(r) {
			// A translation builds its own request; stored state is not its
			// to keep, and a built-in tool is not its to run.
			if len(builtin) > 0 {
				why = &responsesAdmission{param: "tools", message: fmt.Sprintf(responsesBuiltinUntranslatable, builtin[0])}
			}
		} else {
			policy := responsesPolicyOf(r)
			for _, typ := range builtin {
				if !policy.builtinTools[typ] {
					why = &responsesAdmission{param: "tools", message: fmt.Sprintf(responsesBuiltinDisallowed, typ)}
					break
				}
			}
			if why == nil && len(policy.builtinResources) > 0 {
				for _, named := range resources {
					if !policy.builtinResources[named[1]] {
						why = &responsesAdmission{param: "tools", message: fmt.Sprintf(responsesToolResourceForeign, named[0], named[1])}
						break
					}
				}
			}
			if why == nil && storeWanted && !policy.store {
				why = &responsesAdmission{param: "store", message: responsesStoreDisabled}
			}
		}
		if why == nil {
			kept = append(kept, r)
		} else if refusal == nil {
			refusal = why
		}
	}
	if len(kept) == 0 {
		return nil, refusal
	}
	return kept, nil
}

// responsesNamedReference reports the first thing in the body that refers to a
// resource of the operator's upstream account by name or id: a conversation, a
// prompt, a file anywhere in the input, an item by reference. The input's
// shape is checked on the way: the gateway reads a string or an item array,
// and anything else it would not read at all.
func responsesNamedReference(rawBody, input json.RawMessage) *responsesAdmission {
	// Every field is read raw. Typed, a value of an unexpected type failed the
	// whole read — and with it every check in here.
	var body struct {
		Conversation json.RawMessage `json:"conversation"`
		Prompt       json.RawMessage `json:"prompt"`
		StreamOpts   json.RawMessage `json:"stream_options"`
	}
	if json.Unmarshal(rawBody, &body) != nil {
		return &responsesAdmission{param: "body", message: responsesBodyUnreadable}
	}
	set := func(v json.RawMessage) bool { return len(v) > 0 && string(v) != "null" }
	if set(body.Conversation) {
		return &responsesAdmission{param: "conversation", message: responsesConversationUnsupported}
	}
	if set(body.Prompt) {
		return &responsesAdmission{param: "prompt", message: responsesPromptUnsupported}
	}
	var streamOpts struct {
		Obfuscation json.RawMessage `json:"include_obfuscation"`
	}
	_ = json.Unmarshal(body.StreamOpts, &streamOpts)
	// Anything but an outright false asks for it: the flag is the client's to
	// spell, and an obfuscated stream cannot be checked on the way out.
	if set(streamOpts.Obfuscation) && string(streamOpts.Obfuscation) != "false" {
		return &responsesAdmission{param: "stream_options.include_obfuscation", message: responsesObfuscationUnsupported}
	}
	if len(input) == 0 {
		return nil // nothing to refer with; the upstream answers the missing input
	}
	walk, ok := responsesWalkInput(input)
	if !ok {
		return &responsesAdmission{param: "input", message: responsesInputShapeUnsupported}
	}
	if walk.fileIDs > 0 {
		return &responsesAdmission{param: "input", message: responsesFileIDUnsupported}
	}
	if walk.itemRefs > 0 {
		return &responsesAdmission{param: "input", message: responsesItemReferenceUnsupported}
	}
	return nil
}

// responsesReplayedItems holds a reasoning item sent back by its id alone to
// the rule a continuation is held to: the upstream fetches what it stored
// under the operator's credential, so the item must have been issued to this
// key. An item that carries its own encrypted content needs no lookup. An
// item issued before this record was kept is refused once; the client then
// continues without it or starts the turn over.
func (h *ResponsesHandler) responsesReplayedItems(c *gin.Context, input json.RawMessage) *responsesAdmission {
	// Only an item array can carry a replayed item (a bare string cannot).
	if !bytes.HasPrefix(bytes.TrimLeft(input, " \t\r\n"), []byte("[")) || !h.session.Enabled() {
		return nil
	}
	walk, ok := responsesWalkInput(input)
	if !ok || len(walk.reasoningIDs) == 0 {
		return nil
	}
	owner := apiKeyIDOf(c)
	for _, id := range walk.reasoningIDs {
		allowed, _ := h.continuationOf(c.Request.Context(), c, id)
		if allowed {
			continue
		}
		slog.Warn("responses: a reasoning item replayed by id was not issued to this key",
			"key_id", owner)
		return &responsesAdmission{param: "input", message: fmt.Sprintf(responsesReplayedItemForeign, id)}
	}
	return nil
}

// responsesInputWalk is what an input refers to, read to any depth.
type responsesInputWalk struct {
	fileIDs      int      // objects naming a file by id, wherever they sit
	itemRefs     int      // items of type item_reference
	reasoningIDs []string // reasoning items replayed by id, without their encrypted content
}

// responsesWalkFrame is one object or array being read. What an object says
// about itself is kept as it was said at any time, not as it stands at the
// end: two spellings of one field, or one repeated, are each something an
// upstream may read — the field scanner only descends into the items and
// parts of the input, and names fold here as they do for a lenient decoder.
type responsesWalkFrame struct {
	object    bool
	key       string   // an object: the field whose value is being read
	needValue bool     // an object: a key was read and its value has not
	itemRef   bool     // some "type" said item_reference
	reasoning bool     // some "type" said reasoning
	ids       []string // every non-empty "id", in order
	encrypted bool     // some non-empty "encrypted_content"
	fileNamed bool     // some non-empty "file_id"
}

// responsesWalkInput reads the input (a string, or an array of items) to any
// depth without recursing, and reports what it refers to. false when it is
// neither — a bare object, a number — or nested too deeply to read.
func responsesWalkInput(input json.RawMessage) (responsesInputWalk, bool) {
	var w responsesInputWalk
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.UseNumber()
	var stack []*responsesWalkFrame
	first := true
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return w, true
		}
		if err != nil {
			return w, false
		}
		if first {
			first = false
			// The input is a string, or an array of items; nothing else is read.
			if _, isString := tok.(string); !isString && tok != json.Delim('[') {
				return w, false
			}
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				stack = append(stack, &responsesWalkFrame{object: true})
			case '[':
				stack = append(stack, &responsesWalkFrame{})
			case '}', ']':
				if len(stack) == 0 {
					return w, false
				}
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if v == '}' && top.object {
					if top.fileNamed {
						w.fileIDs++
					}
					switch {
					case top.itemRef:
						w.itemRefs++
					case top.reasoning && !top.encrypted:
						w.reasoningIDs = append(w.reasoningIDs, top.ids...)
					}
				}
				if n := len(stack); n > 0 && stack[n-1].object {
					stack[n-1].needValue = false
				}
			}
			if len(stack) > 200 {
				return w, false
			}
		case string:
			if len(stack) == 0 {
				continue // the input itself, a bare string
			}
			top := stack[len(stack)-1]
			if !top.object {
				continue // an array element
			}
			if !top.needValue {
				top.key, top.needValue = v, true
				continue
			}
			top.needValue = false
			switch {
			case strings.EqualFold(top.key, "type"):
				top.itemRef = top.itemRef || strings.EqualFold(v, "item_reference")
				top.reasoning = top.reasoning || strings.EqualFold(v, "reasoning")
			case strings.EqualFold(top.key, "id"):
				if v != "" {
					top.ids = append(top.ids, v)
				}
			case strings.EqualFold(top.key, "file_id"):
				top.fileNamed = top.fileNamed || v != ""
			case strings.EqualFold(top.key, "encrypted_content"):
				top.encrypted = top.encrypted || v != ""
			}
		default:
			// A number, a boolean or null: the value of the key being read.
			if n := len(stack); n > 0 && stack[n-1].object {
				stack[n-1].needValue = false
			}
		}
	}
}

// responsesIssuedItemIDs lists the ids of the reasoning items in a Responses
// body's output — what a later turn of the same client may send back by id.
func responsesIssuedItemIDs(body []byte) []string {
	var v struct {
		Output []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"output"`
	}
	if json.Unmarshal(body, &v) != nil {
		return nil
	}
	var ids []string
	for _, item := range v.Output {
		if item.Type == "reasoning" && item.ID != "" {
			ids = append(ids, item.ID)
		}
	}
	return ids
}

// apiKeyIDOf is the API key of the request (0 when none is in context): whose
// session, response or idempotency key a record belongs to. Read it on the
// request's goroutine — never inside a closure that outlives the request.
func apiKeyIDOf(c *gin.Context) int64 {
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		return key.ID
	}
	return 0
}

// noteIssuedResponse records an id the gateway is handing out — a response's,
// or a reasoning item's — for the checks in continuationOf.
func (h *ResponsesHandler) noteIssuedResponse(c *gin.Context, id, providerName string) {
	if id != "" && h.session.Enabled() {
		h.session.BindResponse(context.Background(), id, providerName, apiKeyIDOf(c))
	}
}

// continuationOf reports whether this request may continue the response id,
// and which upstream holds the stored state. It may only with the key the
// response was handed to: the state lives under the operator's credential,
// and an id is all it takes to read a conversation by. An id this gateway has
// no record of is refused as well — it was not handed to this key.
//
// Without a store there is nothing to check against, and a store that cannot
// answer is no evidence about the id: both let the request through as before.
func (h *ResponsesHandler) continuationOf(ctx context.Context, c *gin.Context, id string) (bool, string) {
	if !h.session.Enabled() {
		return true, ""
	}
	provider, owner, err := h.session.ResponseOf(ctx, id)
	if err != nil && !errors.Is(err, router.ErrResponseUnknown) {
		slog.Warn("responses: response ownership lookup failed", "error", err)
		return true, ""
	}
	return err == nil && owner == apiKeyIDOf(c), provider
}

// refuseContinuation answers what the upstream answers for an id it cannot
// find, so a client rebuilds its context as it would then, and files the
// attempt: it is a continuation of somebody else's conversation, or of one
// this gateway never handed out.
func (h *ResponsesHandler) refuseContinuation(c *gin.Context, model, id string) {
	slog.Warn("responses: continuation refused: the response was not issued to this key",
		"model", model, "key_id", apiKeyIDOf(c))
	logRequestStageError(h.usageSvc, c, "responses", model, http.StatusNotFound, "forbidden", "request",
		"previous_response_id was not issued to this key")
	responsesError(c, http.StatusNotFound, "previous_response_not_found",
		fmt.Sprintf("Item with id '%s' not found.", id), "previous_response_id")
}

// responsesRefused is the upstream's own rejection of a passthrough request
// as it wrote it. It travels as the attempt's error — so the engine neither
// holds it against the route nor passes the request on — and comes back to
// the handler, which relays the upstream's answer to the client.
type responsesRefused struct {
	err  *provider.ProviderError
	body []byte
}

func (r *responsesRefused) Error() string { return r.err.Error() }
func (r *responsesRefused) Unwrap() error { return r.err }

// responsesRefusalOf extracts the upstream's answer when err is one.
func responsesRefusalOf(err error) (*responsesRefused, bool) {
	var refused *responsesRefused
	if errors.As(err, &refused) {
		return refused, true
	}
	return nil, false
}

// refusalAsError is what the attempt returns for an upstream status: the
// upstream's answer when it rejects the request itself, a plain provider
// error when the route failed.
func refusalAsError(status int, body []byte, header http.Header) error {
	if responsesRelaysRefusal(status, body) {
		return &responsesRefused{err: provider.ErrorFromResponse(status, body, header), body: body}
	}
	return provider.ErrorFromResponse(status, body, header)
}
