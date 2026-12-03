package handler

import (
	"fmt"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// KV-cache account affinity (docs/design/coding-token-plan-pool.md §6).
//
// A provider's prompt cache is keyed per upstream credential: a conversation
// that hops between the accounts of a pool pays a full cache miss on every
// hop. Each request therefore carries one affinity key, and the resolver
// prefers the account that served the previous request with the same key.
//
// The key comes from the most specific stable signal the client sent:
//
//   - X-Session-ID, the gateway's own session header;
//   - prompt_cache_key, the client's cache namespace (admission envelope);
//   - the end-user id (Anthropic metadata.user_id, OpenAI user);
//   - (API key, model): short of anything else, the requests of one key on
//     one model stick together.
//
// router.AffinityKey hashes the value, so no session or user id reaches Redis
// and the key length is bounded whatever the client sent. The key is read
// only for plan pools; an ordinary single-key provider ignores it.

func affinityKeyOpenAI(c *gin.Context, req *domain.OpenAIRequest) string {
	if v := c.GetHeader("X-Session-ID"); v != "" {
		return router.AffinityKey("sid", v)
	}
	if v, ok := admission.ExtensionParam(req.Extensions, "dialect.prompt_cache_key"); ok {
		return router.AffinityKey("pck", v)
	}
	if req.User != "" {
		return router.AffinityKey("user", req.User)
	}
	return affinityKeyByCaller(c, req.Model)
}

func affinityKeyAnthropic(c *gin.Context, req *domain.AnthropicRequest) string {
	if v := c.GetHeader("X-Session-ID"); v != "" {
		return router.AffinityKey("sid", v)
	}
	if v, ok := admission.ExtensionParam(req.Extensions, "dialect.prompt_cache_key"); ok {
		return router.AffinityKey("pck", v)
	}
	if req.Metadata != nil && req.Metadata.UserID != "" {
		return router.AffinityKey("user", req.Metadata.UserID)
	}
	return affinityKeyByCaller(c, req.Model)
}

// affinityKeyByCaller is the signal of last resort: (API key, model). A
// request that reached the handler without an API key in context is keyed on
// the model alone.
func affinityKeyByCaller(c *gin.Context, model string) string {
	who := "root"
	if key := middleware.GetAPIKeyFromContext(c); key != nil {
		who = fmt.Sprintf("key:%d", key.ID)
	}
	return router.AffinityKey("caller", who+":m:"+model)
}

// withAffinityKey stores the request's affinity key in the request context.
// Must run before the first Resolve of the request.
func withAffinityKey(c *gin.Context, key string) {
	c.Request = c.Request.WithContext(router.ContextWithAffinity(c.Request.Context(), key))
}
