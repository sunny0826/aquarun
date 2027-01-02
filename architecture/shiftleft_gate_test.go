package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func formatGatePos(rel string, fset *token.FileSet, pos token.Pos) string {
	return rel + ":" + strconv.Itoa(fset.Position(pos).Line)
}

func walkFileCalls(file *ast.File, fn func(enclosing string, call *ast.CallExpr)) {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body == nil {
				continue
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					fn(d.Name.Name, call)
				}
				return true
			})
		case *ast.GenDecl:
			ast.Inspect(d, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					fn("<package-init>", call)
				}
				return true
			})
		}
	}
}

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
		rel := filepath.ToSlash(filepath.Join("internal/aquarun", name))
		path := filepath.Join(dir, name)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		walkFileCalls(file, func(enclosing string, call *ast.CallExpr) {
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "LaunchctlBootstrap" && sel.Sel.Name != "LaunchctlBootout") {
				return
			}
			violations = append(violations, formatGatePos(rel, fset, call.Pos())+" func "+enclosing+" calls "+sel.Sel.Name+" directly; route through bootoutLaunchAgentAndWait, bootstrapLaunchAgentWithRetry, or rebootstrapLaunchAgent in ghrunner_launchd_retry.go")
		})
	}
	if len(violations) > 0 {
		t.Fatalf("bare LaunchctlBootout/LaunchctlBootstrap calls detected:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestGovernanceRunnerPlistMustRouteThroughUnifiedSync(t *testing.T) {
	root := repoRoot(t)
	dir := filepath.Join(root, "internal", "aquarun")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read internal/aquarun: %v", err)
	}
	guardedPrimitives := map[string]string{
		"BuildRunnerLaunchAgentPlist":   "ghrunner_plist.go",
		"MergeDotEnv":                   "ghrunner_plist.go",
		"RemoveDotEnvKeys":              "ghrunner_plist.go",
		"MergeRunnerDotPath":            "ghrunner_plist.go",
		"BuildRunnerIsolatedEnv":        "ghrunner_isolate.go",
		"BuildRunnerIsolatedEnvForHome": "ghrunner_isolate.go",
		"BuildRunnerHookEnv":            "ghrunner_hooks.go",
	}
	var violations []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "ghrunner_sync.go" {
			continue
		}
		rel := filepath.ToSlash(filepath.Join("internal/aquarun", name))
		path := filepath.Join(dir, name)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		walkFileCalls(file, func(enclosing string, call *ast.CallExpr) {
			ident, ok := call.Fun.(*ast.Ident)
			if !ok {
				return
			}
			ownerFile, guarded := guardedPrimitives[ident.Name]
			if !guarded || name == ownerFile {
				return
			}
			violations = append(violations, formatGatePos(rel, fset, call.Pos())+" func "+enclosing+" calls "+ident.Name+" directly; route through unified sync in ghrunner_sync.go so .env, .path, and LaunchAgent plist stay in sync")
		})
	}
	if len(violations) > 0 {
		t.Fatalf("direct runner config primitive calls bypass unified config sync:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestGovernanceUpReconcileCoversMutableConfigFields(t *testing.T) {
	root := repoRoot(t)
	upPath := filepath.Join(root, "internal", "aquarun", "ghrunner_up.go")
	upFset := token.NewFileSet()
	upFile, err := parser.ParseFile(upFset, upPath, nil, 0)
	if err != nil {
		t.Fatalf("parse ghrunner_up.go: %v", err)
	}
	upFields := map[string]bool{}
	for _, decl := range upFile.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "UpOptions" {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			for _, field := range st.Fields.List {
				for _, name := range field.Names {
					upFields[name.Name] = true
				}
			}
		}
	}
	if len(upFields) == 0 {
		t.Fatal("UpOptions struct not found in internal/aquarun/ghrunner_up.go")
	}

	nonReconcilableUpOptions := map[string]bool{
		"URL":           true,
		"RemoteName":    true,
		"ID":            true,
		"Name":          true,
		"RunnerGroup":   true,
		"WorkFolder":    true,
		"Dir":           true,
		"Labels":        true,
		"TokenOptions":  true,
		"Version":       true,
		"Replace":       true,
		"DisableUpdate": true,
		"Ephemeral":     true,
		"NoAdopt":       true,
		"NoConnect":     true,
		"WaitOnlineSec": true,
	}
	for field := range nonReconcilableUpOptions {
		if !upFields[field] {
			t.Fatalf("nonReconcilableUpOptions contains stale field %q not present on UpOptions", field)
		}
	}

	supportPath := filepath.Join(root, "internal", "aquarun", "ghrunner_up_support.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, supportPath, nil, 0)
	if err != nil {
		t.Fatalf("parse ghrunner_up_support.go: %v", err)
	}
	var targetFn *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "reconcileUpExistingConfig" {
			targetFn = fn
			break
		}
	}
	if targetFn == nil || targetFn.Body == nil {
		t.Fatal("reconcileUpExistingConfig not found in internal/aquarun/ghrunner_up_support.go")
	}
	optsParamName := ""
	for _, param := range targetFn.Type.Params.List {
		if id, ok := param.Type.(*ast.Ident); ok && id.Name == "UpOptions" && len(param.Names) > 0 {
			optsParamName = param.Names[0].Name
			break
		}
	}
	if optsParamName == "" {
		t.Fatal("reconcileUpExistingConfig missing UpOptions parameter")
	}
	referenced := map[string]bool{}
	ast.Inspect(targetFn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == optsParamName {
			referenced[sel.Sel.Name] = true
		}
		return true
	})
	var missing []string
	for field := range upFields {
		if nonReconcilableUpOptions[field] {
			continue
		}
		if !referenced[field] {
			missing = append(missing, field)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("reconcileUpExistingConfig silently ignores UpOptions fields: %s", strings.Join(missing, ", "))
	}
}

func TestGovernanceGitHubClientUsesRetryHelper(t *testing.T) {
	root := repoRoot(t)
	rel := "internal/aquarun/ghrunner_github.go"
	path := filepath.Join(root, "internal", "aquarun", "ghrunner_github.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse ghrunner_github.go: %v", err)
	}
	var violations []string
	walkFileCalls(file, func(enclosing string, call *ast.CallExpr) {
		if enclosing == "doWithRetry" {
			return
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return
		}
		switch sel.Sel.Name {
		case "Do", "Get", "Post", "Head", "PostForm":
			violations = append(violations, formatGatePos(rel, fset, call.Pos())+" func "+enclosing+" invokes HTTP "+sel.Sel.Name+" directly without doWithRetry")
		}
	})
	if len(violations) > 0 {
		t.Fatalf("bare GitHub HTTP calls bypass transient retry guard:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestGovernanceRunnerHooksMustRouteThroughSafeSync(t *testing.T) {
	root := repoRoot(t)
	dir := filepath.Join(root, "internal", "aquarun")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read internal/aquarun: %v", err)
	}
	guardedHookIdents := map[string]bool{
		"EnsureRunnerHookScripts":        true,
		"resolveHookBinary":              true,
		"resolveCandidateBinary":         true,
		"selfExecutableFn":               true,
		"RenderRunnerStartHookScript":    true,
		"RenderRunnerCompleteHookScript": true,
	}
	var violations []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "ghrunner_hooks.go" {
			continue
		}
		rel := filepath.ToSlash(filepath.Join("internal/aquarun", name))
		path := filepath.Join(dir, name)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		isRunnerFile := strings.HasPrefix(name, "ghrunner_")
		walkFileCalls(file, func(enclosing string, call *ast.CallExpr) {
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				if guardedHookIdents[fun.Name] {
					violations = append(violations, formatGatePos(rel, fset, call.Pos())+" func "+enclosing+" calls "+fun.Name+" directly; route through syncRunnerHookScripts in ghrunner_hooks.go")
				}
				if fun.Name == "BuildWatchdogLaunchAgentPlist" && name != "ghrunner_watchdog.go" && name != "ghrunner_watchdog_lifecycle.go" {
					violations = append(violations, formatGatePos(rel, fset, call.Pos())+" func "+enclosing+" calls BuildWatchdogLaunchAgentPlist outside ghrunner_watchdog_lifecycle.go")
				}
			case *ast.SelectorExpr:
				if isRunnerFile {
					if pkg, ok := fun.X.(*ast.Ident); ok && pkg.Name == "os" && fun.Sel.Name == "Executable" {
						violations = append(violations, formatGatePos(rel, fset, call.Pos())+" func "+enclosing+" calls os.Executable directly; route through ephemeral-safe binary resolution in ghrunner_hooks.go")
					}
				}
			}
		})
		if name == "ghrunner_watchdog_lifecycle.go" {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				callsPlist := false
				callsResolve := false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if id, ok := call.Fun.(*ast.Ident); ok {
						if id.Name == "BuildWatchdogLaunchAgentPlist" {
							callsPlist = true
						}
						if id.Name == "resolveWatchdogBinary" {
							callsResolve = true
						}
					}
					return true
				})
				if callsPlist && !callsResolve {
					violations = append(violations, formatGatePos(rel, fset, fn.Pos())+" func "+fn.Name.Name+" calls BuildWatchdogLaunchAgentPlist without resolveWatchdogBinary")
				}
			}
		}
	}
	if len(violations) > 0 {
		t.Fatalf("runner hook or binary resolution bypasses ephemeral-safe sync:\n  %s", strings.Join(violations, "\n  "))
	}
}
