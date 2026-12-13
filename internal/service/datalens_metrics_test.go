package service

import (
	"strings"
	"testing"

	"github.com/crosslink/internal/repository"
)

func TestLatencyBucket(t *testing.T) {
	tests := []struct{ ms, want int }{
		{0, 0}, {49, 0}, {50, 1}, {99, 1}, {100, 2},
		{199, 2}, {200, 3}, {499, 3}, {500, 4}, {999, 4},
		{1000, 5}, {1999, 5}, {2000, 6}, {4999, 6}, {5000, 7}, {10000, 7},
	}
	for _, tt := range tests {
		if got := LatencyBucket(tt.ms); got != tt.want {
			t.Errorf("LatencyBucket(%d) = %d, want %d", tt.ms, got, tt.want)
		}
	}
}

func TestApproxPercentile(t *testing.T) {
	buckets := []int{100, 80, 60, 40, 20, 10, 5, 1} // 316 total

	p50 := ApproxPercentile(buckets, 50)
	if p50 <= 0 || p50 > 100 {
		t.Errorf("P50 = %d, expected between 1-100", p50)
	}

	p99 := ApproxPercentile(buckets, 99)
	if p99 <= 1000 {
		t.Errorf("P99 = %d, expected > 1000", p99)
	}

	// Edge cases
	empty := []int{}
	if got := ApproxPercentile(empty, 50); got != 0 {
		t.Errorf("Empty buckets should return 0, got %d", got)
	}
	allZero := []int{0, 0, 0, 0, 0, 0, 0, 0}
	if got := ApproxPercentile(allZero, 50); got != 0 {
		t.Errorf("All-zero buckets should return 0, got %d", got)
	}
}

func TestStatusGroup(t *testing.T) {
	tests := []struct {
		code int
		want int
	}{
		{200, 200}, {201, 200}, {299, 200},
		{400, 400}, {401, 400}, {499, 400},
		{429, 429},
		{500, 500}, {502, 500}, {599, 500},
		{100, 0},
	}
	for _, tt := range tests {
		if got := StatusGroup(tt.code); got != tt.want {
			t.Errorf("StatusGroup(%d) = %d, want %d", tt.code, got, tt.want)
		}
	}
}

func TestDefaultLevels(t *testing.T) {
	levels := DefaultLevels()
	if len(levels) != 10 {
		t.Fatalf("Expected 10 levels, got %d", len(levels))
	}
	if levels[0].Name != "global" {
		t.Errorf("First level should be 'global', got %s", levels[0].Name)
	}
	if len(levels[0].Dimensions) != 0 {
		t.Errorf("Global level should have no dimensions")
	}
	if levels[1].Name != "by_model" {
		t.Errorf("Second level should be 'by_model', got %s", levels[1].Name)
	}
}

// The level table and the query side are two hand-written lists: the
// aggregator writes rows per level, repository.AggLevelFor picks the level a
// query reads. A level missing or misspelled on either side raises nothing at
// runtime — the query just reads no rows — so the two are pinned together.
func TestDefaultLevels_QuerySideReadsEveryLevel(t *testing.T) {
	// A level's dimensions are usage_logs columns; a query names the same
	// dimensions without the suffix.
	queryName := map[string]string{
		"model_requested": "model", "team_id": "team", "api_key_id": "key", "provider_id": "provider",
		"user_id": "user", "project_id": "project", "cost_center_id": "cost_center",
	}
	written := map[string]bool{}
	for _, level := range DefaultLevels() {
		written[level.Name] = true
		dims := make([]string, 0, len(level.Dimensions))
		for _, d := range level.Dimensions {
			name, ok := queryName[d]
			if !ok {
				t.Fatalf("level %s: no query-side name for usage_logs column %q — add it here and to the dimension lists in the repository", level.Name, d)
			}
			dims = append(dims, name)
		}
		if got := repository.AggLevelFor(dims); got != level.Name {
			t.Errorf("a query grouped by %v reads level %q, but the rows for those dimensions are written at level %q", dims, got, level.Name)
		}
	}

	// The API accepts up to three dimensions. Whatever is asked for, the
	// level read must be one the aggregator writes; a combination no level
	// carries resolves to none and is aggregated from usage_logs instead of
	// read from a level that lacks one of the columns.
	names := make([]string, 0, len(queryName))
	for _, name := range queryName {
		names = append(names, name)
	}
	for _, combo := range subsets(names, 3) {
		if got := repository.AggLevelFor(combo); got != "" && !written[got] {
			t.Errorf("dimensions %v resolve to level %q, which no aggregator writes", combo, got)
		}
	}
	// The two-dimension combinations a level does carry are read from it.
	for dims, want := range map[string]string{"team,model": "team_model", "key,model": "key_model"} {
		if got := repository.AggLevelFor(strings.Split(dims, ",")); got != want {
			t.Errorf("dimensions %v read level %q, want %q", dims, got, want)
		}
	}
}

// A query dimension is spelled three times: as the DataLens name a query
// groups by (repository), as the usage_logs column it is aggregated from and
// as the pre-agg column it is stored under and read back as
// (repository.DimensionColumn). The stored column must be what the query
// reads: OnTheFly groups by one column and hands the result back under the
// other. A dimension a query may name must also have a usage_logs column —
// an on-the-fly query for it would otherwise fail.
func TestQueryDimensions_AgreeWithRepository(t *testing.T) {
	for dim, col := range queryDimColumns {
		info, ok := dimMapping[col]
		if !ok {
			t.Fatalf("dimension %q is aggregated from %q, which dimMapping does not describe", dim, col)
		}
		stored, queryable := repository.DimensionColumn(dim)
		if !queryable {
			t.Errorf("dimension %q is aggregated from %q but a query cannot read it back", dim, col)
			continue
		}
		if stored != info.insertCol {
			t.Errorf("dimension %q: aggregated into %q, read back as %q", dim, info.insertCol, stored)
		}
	}
	for _, dim := range repository.QueryableDimensions() {
		if _, ok := queryDimColumns[dim]; !ok && dim != "status" && dim != "tool" {
			// status_group sits in every level; the tool dimension reads its own rollup.
			t.Errorf("dimension %q is queryable but has no usage_logs column in queryDimColumns", dim)
		}
	}
}

// subsets returns every non-empty subset of items with at most max elements,
// in the order of items.
func subsets(items []string, max int) [][]string {
	var out [][]string
	var walk func(start int, cur []string)
	walk = func(start int, cur []string) {
		if len(cur) > 0 {
			out = append(out, append([]string(nil), cur...))
		}
		if len(cur) == max {
			return
		}
		for i := start; i < len(items); i++ {
			walk(i+1, append(cur, items[i]))
		}
	}
	walk(0, nil)
	return out
}
