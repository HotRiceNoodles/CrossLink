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

// UsageEntrySitesMissingPricingInputs lists "file:line function" for every
// function in the non-test Go files under dirs that gives a UsageEntry a cost
// computed by more than quantity times price — it sets CacheDiscount (cache
// pricing, a service tier) or PrecomputedCost (images by the piece, speech by
// the character, a video, a response-cache HIT) — without also giving it what
// the billing lines need to split that cost: PricingInputs, or Meters for a
// cost computed from other quantities. Without them the row's lines fall back
// to an unattributed remainder (see BuildBillingLines), which is the right
// failure but not the intent. exempt holds "file.go:Function" keys.
func UsageEntrySitesMissingPricingInputs(dirs []string, exempt map[string]bool) []string {
	var missing []string
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			missing = append(missing, unpricedSites(path, exempt)...)
			return nil
		})
	}
	return missing
}

func unpricedSites(path string, exempt map[string]bool) []string {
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
		var computed []token.Pos
		inputs := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CompositeLit:
				if isUsageEntryLiteral(node.Type) {
					for _, elt := range node.Elts {
						if kv, ok := elt.(*ast.KeyValueExpr); ok {
							switch name, _ := calledName(kv.Key); name {
							case "CacheDiscount", "PrecomputedCost":
								computed = append(computed, kv.Pos())
							case "PricingInputs", "Meters":
								inputs = true
							}
						}
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range node.Lhs {
					selector, ok := lhs.(*ast.SelectorExpr)
					if !ok {
						continue
					}
					// A field set after the literal counts only on the entry
					// itself — the variable is named entry wherever its
					// fields are filled in after the literal — and a computed
					// cost counts only when it is given a value: setting it to
					// nothing is not a cost there is anything to split.
					base, isEntry := selector.X.(*ast.Ident)
					if !isEntry || base.Name != "entry" {
						continue
					}
					switch selector.Sel.Name {
					case "PricingInputs", "Meters":
						inputs = true
					case "CacheDiscount", "PrecomputedCost":
						if i < len(node.Rhs) && !isNothing(node.Rhs[i]) {
							computed = append(computed, lhs.Pos())
						}
					}
				}
			}
			return true
		})
		if len(computed) == 0 || inputs || exempt[filepath.Base(path)+":"+fn.Name.Name] {
			continue
		}
		for _, pos := range computed {
			found = append(found, fmt.Sprintf("%s:%d %s", filepath.ToSlash(path), fset.Position(pos).Line, fn.Name.Name))
		}
	}
	return found
}

// isNothing reports whether expr is a field set to no value: nil, or a zero
// literal.
func isNothing(expr ast.Expr) bool {
	switch v := expr.(type) {
	case *ast.Ident:
		return v.Name == "nil"
	case *ast.BasicLit:
		return v.Value == "0" || v.Value == "0.0"
	}
	return false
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
