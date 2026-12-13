package handler

import (
	"net/http"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// capabilityHeader names the capability alias a response was served through.
const capabilityHeader = "x-crosslink-capability"

// capabilityMismatchMessage is the whole client-facing text of a modality
// mismatch: the caller already knows which alias it asked for.
const capabilityMismatchMessage = "capability modality mismatch"

// guardCapabilityModality is the capability-alias modality rule shared by
// every endpoint family that can expand an alias: an alias is served only by
// the endpoints of its own modality (want). A mismatch is answered here, in
// the endpoint's own error envelope (reject), and leaves a 400 usage row like
// the other pre-routing rejections; the return value is whether the caller may
// proceed. A matching alias gets the capability response header.
func guardCapabilityModality(c *gin.Context, resolver *router.Resolver, usageSvc *service.UsageService, routeType, model string, want domain.CapabilityModality, reject func(c *gin.Context, msg string)) bool {
	if resolver == nil {
		return true
	}
	m, ok := resolver.AliasMetaLookup(c.Request.Context(), model, c.GetInt64("org_id"))
	if !ok {
		return true
	}
	if m.Modality != string(want) {
		logRequestStageError(usageSvc, c, routeType, model, http.StatusBadRequest, "invalid_request_error", "request", capabilityMismatchMessage+": "+m.Modality)
		reject(c, capabilityMismatchMessage)
		return false
	}
	c.Header(capabilityHeader, m.Name)
	return true
}

// The two wire envelopes the guarded endpoints answer in: the OpenAI shape
// (chat, responses, images, embeddings, audio) and the Anthropic shape
// (messages).

func rejectModalityOpenAI(c *gin.Context, msg string) {
	c.JSON(http.StatusBadRequest, gin.H{"error": map[string]string{"message": msg}})
}

func rejectModalityAnthropic(c *gin.Context, msg string) {
	c.JSON(http.StatusBadRequest, gin.H{"type": "error", "error": gin.H{"type": "invalid_request_error", "message": msg}})
}
