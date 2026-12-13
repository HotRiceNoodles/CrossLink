package handler

import (
	"strings"
	"testing"

	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/require"
)

// Every usage row built on a request carries the request's attribution. A
// protocol path that forgets it writes rows that are silently unattributed on
// every dimension, so the rule is pinned over the source: a function that
// builds a UsageEntry hands it the attribution, unless exempt. In the merged
// enterprise tree the overlay handlers sit in these directories too.
func TestUsageEntrySites_CarryAttribution(t *testing.T) {
	t.Parallel()
	missing := service.UsageEntrySitesMissingAttribution(
		[]string{".", "../admin", "../service", "../middleware"},
		map[string]bool{
			// The billing-integrity probe is zero-cost and belongs to nobody.
			"worker.go:ProbeUsageDurability": true,
		},
	)
	require.Empty(t, missing, "usage entries built without the request's attribution:\n%s", strings.Join(missing, "\n"))
}
