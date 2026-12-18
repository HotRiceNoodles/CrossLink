package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// RuleActivity is the cheap gate the traits middleware asks before it does
// any work; *router.RuleEngine implements it.
type RuleActivity interface {
	Active(orgID int64) bool
}

// RoutingTraits puts what the routing rules see of a request on its context
// (router.RequestTraits), right after OrgResolve: org_id is known here, and
// the guardrail reroute that follows pins its zone on the same state holder.
//
// The idle path must stay free: without an engine, off /v1/, or with no
// active rule for the org, the context is untouched and no body is read —
// a deployment without rules runs exactly as before (design §3.1). The
// playground under /admin/api never gets traits by design: rules would
// defeat the point of picking a channel by hand; that is what the simulate
// API is for.
func RoutingTraits(engine RuleActivity) gin.HandlerFunc {
	return func(c *gin.Context) {
		if engine == nil {
			c.Next()
			return
		}
		if c.Request.Method != http.MethodPost || !strings.HasPrefix(c.Request.URL.Path, "/v1/") {
			c.Next()
			return
		}
		orgID := c.GetInt64("org_id")
		if !engine.Active(orgID) {
			c.Next()
			return
		}

		traits := router.RequestTraits{
			Headers: c.Request.Header,
			// The person behind the call is the one the usage rows are charged
			// to: the signed-in caller, or the key's holder for a key call —
			// a user condition must match key traffic too, not only logins.
			UserID: UsageAttribution(c).UserID,
			Scope:  router.CallerScopeFrom(c.Request.Context()),
		}
		// A multipart body carries binary media, not a prompt; the body-derived
		// traits simply cannot match and are left out (headers/scope still apply).
		if !strings.HasPrefix(c.Request.Header.Get("Content-Type"), "multipart/form-data") {
			routingReadBodyTraits(c, &traits)
		}
		// The engine hands the request's classification to the sink as it
		// classifies — on this goroutine, before any usage row is logged —
		// and AttributeUsage copies it onto every row (000144). A request
		// that is never classified writes nothing.
		ctx := router.ContextWithRequestTraits(c.Request.Context(), traits)
		c.Request = c.Request.WithContext(router.ContextWithLabelSink(ctx, func(t router.LabelTrace) {
			c.Set(ClassifierDetailKey, t)
			c.Set(ClassifierIDKey, t.ClassifierID)
		}))
		c.Next()
	}
}

// routingReadBodyTraits fills the body-derived traits (model, prompt, tool
// count) from the buffered body. Reading traits must never fail a request:
// a body that cannot be read or parsed leaves the traits at what the
// headers and the caller identity already carry.
func routingReadBodyTraits(c *gin.Context, traits *router.RequestTraits) {
	body := GetBodyBytes(c)
	if body == nil {
		// ReadBodyWithBudget buffers every JSON gateway body before this runs;
		// the read-back here only serves a route mounted without it, exactly
		// like guardrail.go's fallback.
		var err error
		body, err = io.ReadAll(io.LimitReader(c.Request.Body, int64(maxGuardrailBodySize)))
		if err != nil {
			slog.Debug("routing traits: request body unread; prompt traits skipped", "error", err)
			return
		}
		_ = c.Request.Body.Close()
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
	}
	var probe struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &probe) == nil {
		traits.Model = probe.Model
	}
	if ex := guardrail.ExtractContent(body, c.Request.URL.Path); ex != nil && ex.Text != "" {
		// The protocol-aware view knows where each wire format keeps its text.
		traits.Prompt = ex.Text
	} else {
		traits.Prompt = routingFallbackPrompt(body)
	}
	traits.ToolCount = routingToolCount(body)
}

// routingFallbackPrompt collects the text parts a tolerant walk finds: the
// chat-style messages' content as a string or as block arrays, then the
// Responses-style top-level input. Bodies it cannot shape read as no prompt.
func routingFallbackPrompt(body []byte) string {
	var doc struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return ""
	}
	var b strings.Builder
	for _, m := range doc.Messages {
		appendRoutingTextPart(&b, m.Content)
	}
	if b.Len() == 0 && len(doc.Input) > 0 {
		appendRoutingTextPart(&b, doc.Input)
	}
	return b.String()
}

// appendRoutingTextPart adds one content value's text: a JSON string, or an
// array of blocks each contributing its "text" field. Parts join on newlines
// so a keyword cannot form across a part boundary.
func appendRoutingTextPart(b *strings.Builder, raw json.RawMessage) {
	var s string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(s)
		return
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if len(raw) > 0 && raw[0] == '[' && json.Unmarshal(raw, &blocks) == nil {
		for _, blk := range blocks {
			if blk.Text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(blk.Text)
		}
	}
}

// routingToolCount counts the body's tools array; 0 when absent or not an
// array (a wrong-typed tools must not turn into a match on a tool_count rule).
func routingToolCount(body []byte) int {
	var probe struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return 0
	}
	return len(probe.Tools)
}
