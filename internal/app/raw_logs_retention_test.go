package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
)

// FullSetup builds the raw usage-log retention and runs it. Without that one
// call the setting is accepted and nothing is ever dropped: the retention
// would be off in every edition without a word — it used to ride on the
// DataLens aggregator's loop, which is the commercial overlay's now.
func TestFullSetup_RunsTheRawLogsRetention(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "app.go", nil, 0)
	if err != nil {
		t.Fatalf("parse app.go: %v", err)
	}
	built := map[string]bool{} // the variables the retention is assigned to
	timesBuilt, timesRun := 0, 0
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range n.Rhs {
				call, ok := rhs.(*ast.CallExpr)
				if !ok {
					continue
				}
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "newRawLogsRetention" {
					timesBuilt++
					if v, ok := n.Lhs[i].(*ast.Ident); ok {
						built[v.Name] = true
					}
				}
			}
		case *ast.GoStmt:
			sel, ok := n.Call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if v, ok := sel.X.(*ast.Ident); ok && built[v.Name] && sel.Sel.Name == "Run" {
				timesRun++
			}
		}
		return true
	})
	if timesBuilt != 1 || timesRun != 1 {
		t.Fatalf("FullSetup builds the raw usage-log retention %d times and runs it %d times, want once each", timesBuilt, timesRun)
	}
}

// The retention is built only where it can act: under its switch, and on a
// dialect that partitions usage_logs by month. Elsewhere there is nothing it
// could drop.
func TestNewRawLogsRetention_OnlyWhereItCanAct(t *testing.T) {
	t.Parallel()
	postgres := dialect.NewPostgresDialect(dialect.DBConfig{})
	on := &config.Config{}
	on.DataLens.Enabled = true

	if got := newRawLogsRetention(nil, dialecttest.SQLite(), nil, on, nil); got != nil {
		t.Fatal("built on a dialect that does not partition usage_logs by month")
	}
	off := *on
	off.DataLens.Enabled = false
	if got := newRawLogsRetention(nil, postgres, nil, &off, nil); got != nil {
		t.Fatal("built with datalens.enabled off")
	}
	if got := newRawLogsRetention(nil, postgres, nil, on, nil); got == nil {
		t.Fatal("not built under its switch on a dialect that partitions usage_logs")
	}
}
