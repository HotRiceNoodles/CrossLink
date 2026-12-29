package service

// What the billing lines cost the ledger's write path, on the schema the
// migrations build: the same rows written with their lines, and without them
// as on a database that has not run migration 000152. A benchmark, so it runs
// when asked for:
//
//	go test ./internal/service/ -run NONE -bench UsageBillingLinesWrite -benchtime 30x
//
// Not parallel: dialecttest.PG moves the working directory.

import (
	"fmt"
	"testing"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/repository"
	"github.com/stretchr/testify/require"
)

// benchTokenEntry is a cache-priced chat request — five lines — with no key
// or org id: the real schema checks both against their tables.
func benchTokenEntry(i int) *UsageEntry {
	entry := &UsageEntry{
		EventID: fmt.Sprintf("bench-lines-%d", i), RouteType: "openai", ModelUsed: "m-used", StatusCode: 200,
		InputTokens: 10000, OutputTokens: 500, CacheReadTokens: 8000, CacheCreationTokens: 1000, CacheCreation1hTokens: 400,
		InputPrice: 2, OutputPrice: 10,
	}
	cache := AnthropicCachePricing
	cc := cache.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
	entry.PrecomputedCost, entry.CacheDiscount = cc.Cost, &cc.Discount
	entry.PricingInputs = TokenPricingInputs(cache, 1)
	return entry
}

func BenchmarkUsageBillingLinesWrite(b *testing.B) {
	const batch = 50
	next := 0
	// entries mints n fresh events: a replay would write nothing.
	entries := func(n int) []*UsageEntry {
		out := make([]*UsageEntry, n)
		for i := range out {
			next++
			out[i] = benchTokenEntry(next)
		}
		return out
	}
	shapes := []struct {
		name string
		// write sends one round of the shape through the ledger and returns
		// how many usage rows it held.
		write func(svc *UsageService) int
	}{
		{"batch-50", func(svc *UsageService) int {
			if err := svc.LogBatchChecked(b.Context(), entries(batch)); err != nil {
				b.Fatal(err)
			}
			return batch
		}},
		{"one-at-a-time", func(svc *UsageService) int {
			if err := svc.LogChecked(b.Context(), entries(1)[0]); err != nil {
				b.Fatal(err)
			}
			return 1
		}},
	}
	for _, shape := range shapes {
		shape := shape
		run := func(b *testing.B, svc *UsageService) {
			var rows int
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rows += shape.write(svc)
			}
			b.StopTimer()
			b.ReportMetric(float64(rows)/b.Elapsed().Seconds(), "rows/s")
		}
		b.Run(shape.name+"/with-lines", func(b *testing.B) {
			run(b, NewUsageService(repository.NewUsageLogRepo(dialecttest.PG(b).DB)))
		})
		b.Run(shape.name+"/without-lines", func(b *testing.B) {
			// A database that never ran migration 000152.
			db := dialecttest.PG(b).DB
			require.NoError(b, db.Exec("DROP TABLE usage_billing_lines").Error)
			run(b, NewUsageService(repository.NewUsageLogRepo(db)))
		})
	}
}
