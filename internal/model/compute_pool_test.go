package model

import (
	"testing"

	"gorm.io/datatypes"
)

func TestComputeManagedProvider(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		extra    string
		sourceID int64
		endpoint string
		managed  bool
	}{
		{name: "empty"},
		{name: "blank object", extra: `{}`},
		{name: "hand-typed", extra: `{"api_version":"v2"}`},
		{name: "not json", extra: "nope"},
		{name: "registered", extra: `{"compute_source_id": 3, "compute_endpoint": "qwen.ns"}`, sourceID: 3, endpoint: "qwen.ns", managed: true},
		{name: "id as text", extra: `{"compute_source_id": "12", "compute_endpoint": "a"}`, sourceID: 12, endpoint: "a", managed: true},
		{name: "id zero", extra: `{"compute_source_id": 0}`},
		{name: "id negative", extra: `{"compute_source_id": -1}`},
		{name: "id fractional", extra: `{"compute_source_id": 1.5}`},
		{name: "id not a number", extra: `{"compute_source_id": "abc"}`},
		{name: "id of another type", extra: `{"compute_source_id": true}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sourceID, endpoint, managed := ComputeManagedProvider(datatypes.JSON(tc.extra))
			if managed != tc.managed || sourceID != tc.sourceID || endpoint != tc.endpoint {
				t.Errorf("ComputeManagedProvider(%s) = (%d, %q, %v), want (%d, %q, %v)", tc.extra, sourceID, endpoint, managed, tc.sourceID, tc.endpoint, tc.managed)
			}
		})
	}

	for extra, want := range map[string]int{
		`{}`:                       0,
		`{"compute_source_id": 3}`: 0,
		`{"compute_source_id": 3, "compute_misses": 1}`:   1,
		`{"compute_source_id": 3, "compute_misses": 2}`:   2,
		`{"compute_source_id": 3, "compute_misses": "2"}`: 0,
	} {
		if got := ComputeManagedMisses(datatypes.JSON(extra)); got != want {
			t.Errorf("ComputeManagedMisses(%s) = %d, want %d", extra, got, want)
		}
	}
}
