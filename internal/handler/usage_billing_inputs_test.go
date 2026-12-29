package handler

import (
	"strings"
	"testing"

	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/require"
)

// Every UsageEntry whose cost is more than quantity times price carries what
// the billing lines need to split it: the cache pricing and the service tier
// (PricingInputs), or the quantities the cost was computed from (Meters). A
// path that computes a cache discount and forgets them writes a row whose
// lines are one unattributed remainder. In the merged enterprise tree the
// overlay handlers sit in these directories too.
func TestUsageEntrySites_CarryBillingInputs(t *testing.T) {
	t.Parallel()
	missing := service.UsageEntrySitesMissingPricingInputs(
		[]string{".", "../admin", "../service", "../middleware"},
		map[string]bool{
			// A response-cache HIT bills the cached token counts at the price
			// snapshot times the mapping's HIT multiplier; the lines take the
			// multiplier from the entry's cost and discount (BuildBillingLines).
			"cache_bill.go:NewCacheHitBiller": true,
		})
	require.Empty(t, missing, "usage entries given a cache discount but no billing inputs:\n%s", strings.Join(missing, "\n"))
}
