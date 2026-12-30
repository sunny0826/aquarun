package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGovernanceNoBareBootoutBootstrap(t *testing.T) {
	root := repoRoot(t)
	dir := filepath.Join(root, "internal", "aquarun")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read internal/aquarun: %v", err)
	}
	var violations []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "ghrunner_launchd_retry.go" {
			continue
		}
		path := filepath.Join(dir, name)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "LaunchctlBootstrap" {
					return true
				}
				pos := fset.Position(call.Pos())
				violations = append(violations, filepath.ToSlash(filepath.Join("internal/aquarun", name))+":"+pos.String()+" func "+fn.Name.Name+" calls LaunchctlBootstrap directly; route through bootstrapLaunchAgentWithRetry or rebootstrapLaunchAgent in ghrunner_launchd_retry.go")
				return true
			})
		}
	}
	if len(violations) > 0 {
		t.Fatalf("bare LaunchctlBootstrap calls detected:\n  %s", strings.Join(violations, "\n  "))
	}
}
