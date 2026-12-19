package model

import "testing"

// 只读汇总、不读明细的角色：持有汇总类动作位而没有 usage:list。汇总与明细都有的按读明细算。
func TestReadsAggregatesOnly(t *testing.T) {
	t.Parallel()
	of := func(actions ...string) func(string) bool {
		held := make(map[string]bool, len(actions))
		for _, a := range actions {
			held[a] = true
		}
		return func(a string) bool { return held[a] }
	}
	for _, tc := range []struct {
		name    string
		actions []string
		want    bool
	}{
		{"aggregates only", []string{"usage:stats"}, true},
		{"routing statistics only", []string{"routing:stats"}, true},
		{"aggregates beside something unrelated", []string{"usage:stats", "key:list", "system:password"}, true},
		{"aggregates and rows", []string{"usage:stats", "usage:list"}, false},
		{"rows only", []string{"usage:list"}, false},
		{"nothing", nil, false},
	} {
		if got := ReadsAggregatesOnly(of(tc.actions...)); got != tc.want {
			t.Errorf("%s: ReadsAggregatesOnly = %v, want %v", tc.name, got, tc.want)
		}
	}

	// 汇总类动作位都是真实动作位；写错一个名字，这条线就悄悄少认一类接口。
	for action := range AggregateActions {
		if !ValidActions[action] {
			t.Errorf("AggregateActions lists %q, which is not a valid action", action)
		}
	}
}
