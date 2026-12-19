package repository

import "testing"

// The catalog is what a client reads to build a tool query — the enterprise
// console's query page offers these metrics, and no others, next to the tool
// dimension — so it has to stay the registry, whole and in order.
func TestToolMetricCatalog_MatchesTheRegistry(t *testing.T) {
	if len(toolMetricOrder) != len(toolMetricDefs) {
		t.Fatalf("toolMetricOrder names %d metrics, the registry answers to %d", len(toolMetricOrder), len(toolMetricDefs))
	}

	got := ToolMetricCatalog()
	if len(got) != len(toolMetricDefs) {
		t.Fatalf("catalog lists %d metrics, the registry answers to %d", len(got), len(toolMetricDefs))
	}
	for i, info := range got {
		if info.Key != toolMetricOrder[i] {
			t.Errorf("catalog[%d] = %q, want %q", i, info.Key, toolMetricOrder[i])
		}
		d, ok := toolMetricDefs[info.Key]
		if !ok {
			t.Errorf("catalog lists %q, which the registry does not answer to", info.Key)
			continue
		}
		if info.Label != d.Label || info.Format != d.Format {
			t.Errorf("catalog %q = (%q, %q), registry = (%q, %q)", info.Key, info.Label, info.Format, d.Label, d.Format)
		}
		if info.Label == "" || (info.Format != "number" && info.Format != "ms") {
			t.Errorf("catalog %q carries label %q and format %q", info.Key, info.Label, info.Format)
		}
	}
	if got[0].Key != "mcp_calls" {
		t.Errorf("the catalog leads with the call counter, got %q", got[0].Key)
	}
}
