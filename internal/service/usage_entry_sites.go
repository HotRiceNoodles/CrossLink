package service

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
)

// attributionHandoffs are the calls that put a request's attribution onto a
// UsageEntry. A function that builds a UsageEntry must make one of them.
var attributionHandoffs = map[string]bool{
	"submitAttributedUsage": true,
	"AttributeUsage":        true,
	"UsageAttribution":      true,
	"ApplyTo":               true,
}

// UsageEntrySitesMissingAttribution lists "file:line function" for every
// UsageEntry literal in the non-test Go files under dirs whose enclosing
// function never hands the entry its attribution. It is the check behind
// handler's usage_entry_sites_test.go: a row built without it is silently
// unattributed on every dimension. exempt holds "file.go:Function" keys.
func UsageEntrySitesMissingAttribution(dirs []string, exempt map[string]bool) []string {
	var missing []string
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			missing = append(missing, unattributedSites(path, exempt)...)
			return nil
		})
	}
	return missing
}

func unattributedSites(path string, exempt map[string]bool) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return []string{fmt.Sprintf("%s: unparseable: %v", path, err)}
	}
	var found []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		var sites []token.Pos
		handoff := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CompositeLit:
				if isUsageEntryLiteral(node.Type) {
					sites = append(sites, node.Pos())
				}
			case *ast.CallExpr:
				if name, ok := calledName(node.Fun); ok && attributionHandoffs[name] {
					handoff = true
				}
			}
			return true
		})
		if len(sites) == 0 || handoff {
			continue
		}
		if exempt[filepath.Base(path)+":"+fn.Name.Name] {
			continue
		}
		for _, pos := range sites {
			found = append(found, fmt.Sprintf("%s:%d %s", filepath.ToSlash(path), fset.Position(pos).Line, fn.Name.Name))
		}
	}
	return found
}

func isUsageEntryLiteral(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name == "UsageEntry"
	case *ast.SelectorExpr:
		return t.Sel.Name == "UsageEntry"
	}
	return false
}

func calledName(expr ast.Expr) (string, bool) {
	switch f := expr.(type) {
	case *ast.Ident:
		return f.Name, true
	case *ast.SelectorExpr:
		return f.Sel.Name, true
	}
	return "", false
}
