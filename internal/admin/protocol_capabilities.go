package admin

import (
	"net/http"
	"sort"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// GatewayCapabilitiesHandler serves the read-only protocol-capability view:
// which dialect extension params and anthropic effort-supporting api_versions
// the RUNNING gateway has registered, and which params it refuses. The
// code-level tables are the source of truth — this endpoint only mirrors them,
// so the card never drifts from a separate config store. Beta tokens are not
// listed: the anthropic surface is an open list and every anthropic-beta token
// is forwarded. Unmodeled fields are not listed either — they are all
// forwarded; only the deny list is, because a 400 for one of its entries is
// the gateway's own decision and the operator should be able to see it here.
func GatewayCapabilitiesHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		params := make([]string, 0, len(router.DialectExtensionFields))
		for k := range router.DialectExtensionFields {
			params = append(params, k)
		}
		sort.Strings(params)
		c.JSON(http.StatusOK, gin.H{"data": gin.H{
			"dialect_params":            params,
			"anthropic_effort_versions": provider.AnthropicEffortVersions(),
			"denied_params":             admission.DeniedParams(),
		}})
	}
}
