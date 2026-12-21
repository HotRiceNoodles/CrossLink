package handler

import (
	"encoding/json"

	"github.com/gin-gonic/gin"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/router"
)

// /v1/responses toolset observation. The endpoint has two dispatch modes with
// different evidence sources: 3A (raw passthrough) sees only wire bytes, 3B
// (translated) has the parsed request plus the synthesized Responses response.

// rawResponsesTool parses one tools[] entry from raw wire bytes. The Responses
// wire shape is FLAT (name / description / parameters at the entry level); the
// chat/completions shape nests them under function. Both shapes accepted.
type rawResponsesTool struct {
	Type        string                `json:"type"`
	Name        string                `json:"name"`
	Description string                `json:"description"`
	Parameters  json.RawMessage       `json:"parameters"`
	Function    *rawResponsesToolFunc `json:"function"`
}

type rawResponsesToolFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// buildResponsesToolObservation assembles a /v1/responses observation.
// 3A paths pass rawReq (+ rawResp when the non-stream readback is in hand);
// 3B paths pass req (+ resp non-stream / invoked accumulated from deltas).
// Declared mirrors what the 3B translator forwards (the parsed model decodes
// the flat Responses shape).
func buildResponsesToolObservation(in toolsetInput, req *domain.ResponsesRequest, resp *domain.ResponsesResponse, rawReq, rawResp []byte, invoked []string) domain.ToolObservation {
	obs := domain.ToolObservation{
		APIKeyID: in.keyID,
		TeamID:   in.teamID,
		OrgID:    in.orgID,
		Source:   "proxy",
		Protocol: "openai",
		Model:    in.model,
	}
	switch {
	case rawReq != nil: // 3A
		obs.Declared = declaredToolsFromResponsesRaw(rawReq)
	case req != nil: // 3B
		for i, t := range req.Tools {
			if i >= maxDeclaredTools {
				break
			}
			if t.Name == "" || (t.Type != "function" && t.Type != "") {
				continue
			}
			obs.Declared = append(obs.Declared, domain.DeclaredTool{
				Name:        t.Name,
				Description: t.Description,
				SchemaRaw:   t.Parameters,
			})
		}
	}
	if in.cacheHit {
		return obs
	}
	switch {
	case rawResp != nil: // 3A non-stream readback
		obs.Invoked = invokedToolsFromResponsesRaw(rawResp)
	case resp != nil: // 3B non-stream
		for _, it := range resp.Output {
			if it.Type == "function_call" && it.Name != "" {
				obs.Invoked = append(obs.Invoked, it.Name)
			}
		}
	default: // streaming accumulation
		obs.Invoked = append(obs.Invoked, invoked...)
	}
	return obs
}

// declaredToolsFromResponsesRaw extracts tool definitions from a raw
// /v1/responses request body. Malformed JSON yields no declarations — the
// request already passed strict parsing before reaching the observer.
func declaredToolsFromResponsesRaw(body []byte) []domain.DeclaredTool {
	var v struct {
		Tools []rawResponsesTool `json:"tools"`
	}
	if json.Unmarshal(body, &v) != nil {
		return nil
	}
	var declared []domain.DeclaredTool
	for i, t := range v.Tools {
		if i >= maxDeclaredTools {
			break
		}
		name, desc, params := t.Name, t.Description, t.Parameters
		if name == "" && t.Function != nil {
			name, desc, params = t.Function.Name, t.Function.Description, t.Function.Parameters
		}
		if name == "" || (t.Type != "function" && t.Type != "") {
			continue
		}
		declared = append(declared, domain.DeclaredTool{
			Name:        name,
			Description: desc,
			SchemaRaw:   params,
		})
	}
	return declared
}

// invokedToolsFromResponsesRaw extracts tool names called by a raw non-stream
// /v1/responses response (output[] items of type function_call).
func invokedToolsFromResponsesRaw(body []byte) []string {
	var v struct {
		Output []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"output"`
	}
	if json.Unmarshal(body, &v) != nil {
		return nil
	}
	var invoked []string
	for _, it := range v.Output {
		if it.Type == "function_call" && it.Name != "" {
			invoked = append(invoked, it.Name)
		}
	}
	return invoked
}

// responsesToolsetInput snapshots key identity for observation. Returns false
// when the observer is nil or no key identity exists (Community, or an
// unauthenticated path) — callers then skip building entirely.
func (h *ResponsesHandler) responsesToolsetInput(c *gin.Context, model string) (toolsetInput, bool) {
	if h.toolObs == nil {
		return toolsetInput{}, false
	}
	in := toolsetInput{model: model}
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		in.keyID = key.ID
		if key.TeamID != nil {
			in.teamID = *key.TeamID
		}
	}
	in.orgID = c.GetInt64("org_id")
	return in, in.keyID > 0
}

// observeResponsesRawTools feeds a 3A observation (raw request bytes; raw
// response bytes when the non-stream readback is available, nil on streams).
func (h *ResponsesHandler) observeResponsesRawTools(c *gin.Context, route *router.RouteResult, rawReq, rawResp []byte) {
	in, ok := h.responsesToolsetInput(c, route.ProviderModel)
	if !ok {
		return
	}
	observeTools(h.toolObs, buildResponsesToolObservation(in, nil, nil, rawReq, rawResp, nil))
}

// observeResponsesTranslatedTools feeds a 3B non-stream observation (declared
// from the parsed request, invoked from the synthesized response).
func (h *ResponsesHandler) observeResponsesTranslatedTools(c *gin.Context, route *router.RouteResult, req *domain.ResponsesRequest, resp *domain.ResponsesResponse) {
	in, ok := h.responsesToolsetInput(c, route.ProviderModel)
	if !ok {
		return
	}
	observeTools(h.toolObs, buildResponsesToolObservation(in, req, resp, nil, nil, nil))
}

// observeResponsesStreamTools feeds a 3B stream observation: declared from the
// parsed request, invoked from names accumulated off the OpenAI deltas.
func (h *ResponsesHandler) observeResponsesStreamTools(c *gin.Context, route *router.RouteResult, req *domain.ResponsesRequest, invoked []string) {
	in, ok := h.responsesToolsetInput(c, route.ProviderModel)
	if !ok {
		return
	}
	observeTools(h.toolObs, buildResponsesToolObservation(in, req, nil, nil, nil, invoked))
}
