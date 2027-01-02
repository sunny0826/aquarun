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

func TestGovernanceRunnerPlistMustRouteThroughUnifiedSync(t *testing.T) {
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
		if name == "ghrunner_plist.go" || name == "ghrunner_sync.go" {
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
				ident, ok := call.Fun.(*ast.Ident)
				if !ok || ident.Name != "BuildRunnerLaunchAgentPlist" {
					return true
				}
				pos := fset.Position(call.Pos())
				violations = append(violations, filepath.ToSlash(filepath.Join("internal/aquarun", name))+":"+pos.String()+" func "+fn.Name.Name+" calls BuildRunnerLaunchAgentPlist directly; route through syncRunnerConfigArtifacts in ghrunner_sync.go so .env, .path, and LaunchAgent plist stay in sync")
				return true
			})
		}
	}
	if len(violations) > 0 {
		t.Fatalf("direct BuildRunnerLaunchAgentPlist calls bypass unified config sync:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestGovernanceUpReconcileCoversMutableConfigFields(t *testing.T) {
	root := repoRoot(t)
	path := filepath.Join(root, "internal", "aquarun", "ghrunner_up_support.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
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
	referenced := map[string]bool{}
	ast.Inspect(targetFn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == "opts" {
			referenced[sel.Sel.Name] = true
		}
		return true
	})
	requiredFields := []string{
		"QoS",
		"SessionType",
		"Env",
		"UnsetEnv",
		"ExtraPaths",
		"UnsetExtraPaths",
		"NoIsolateDirs",
		"NoJobHooks",
		"MinFreeDiskGB",
	}
	var missing []string
	for _, field := range requiredFields {
		if !referenced[field] {
			missing = append(missing, field)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("reconcileUpExistingConfig silently ignores UpOptions mutable config fields: %s", strings.Join(missing, ", "))
	}
}

func TestGovernanceGitHubClientUsesRetryHelper(t *testing.T) {
	root := repoRoot(t)
	path := filepath.Join(root, "internal", "aquarun", "ghrunner_github.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse ghrunner_github.go: %v", err)
	}
	var violations []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if fn.Name.Name == "doWithRetry" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Do" {
				return true
			}
			pos := fset.Position(call.Pos())
			violations = append(violations, "internal/aquarun/ghrunner_github.go:"+pos.String()+" func "+fn.Name.Name+" invokes HTTP Do directly without doWithRetry")
			return true
		})
	}
	if len(violations) > 0 {
		t.Fatalf("bare GitHub HTTP Do calls bypass transient retry guard:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestGovernanceRunnerHooksMustRouteThroughSafeSync(t *testing.T) {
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
		if name == "ghrunner_hooks.go" {
			continue
		}
		path := filepath.Join(dir, name)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		isRunnerFile := strings.HasPrefix(name, "ghrunner_")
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
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					if fun.Name == "EnsureRunnerHookScripts" || fun.Name == "resolveHookBinary" {
						pos := fset.Position(call.Pos())
						violations = append(violations, filepath.ToSlash(filepath.Join("internal/aquarun", name))+":"+pos.String()+" func "+fn.Name.Name+" calls "+fun.Name+" directly; route through syncRunnerHookScripts in ghrunner_hooks.go")
					}
				case *ast.SelectorExpr:
					if isRunnerFile {
						if pkg, ok := fun.X.(*ast.Ident); ok && pkg.Name == "os" && fun.Sel.Name == "Executable" {
							pos := fset.Position(call.Pos())
							violations = append(violations, filepath.ToSlash(filepath.Join("internal/aquarun", name))+":"+pos.String()+" func "+fn.Name.Name+" calls os.Executable directly; route through ephemeral-safe binary resolution in ghrunner_hooks.go")
						}
					}
				}
				return true
			})
		}
	}
	if len(violations) > 0 {
		t.Fatalf("runner hook or binary resolution bypasses ephemeral-safe sync:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestGovernanceRFBPreAuthNoCredentials(t *testing.T) {
	root := repoRoot(t)
	canaryPath := filepath.Join(root, "internal", "aquarun", "rfb_canary.go")
	canaryFset := token.NewFileSet()
	canaryFile, err := parser.ParseFile(canaryFset, canaryPath, nil, 0)
	if err != nil {
		t.Fatalf("parse rfb_canary.go: %v", err)
	}
	forbiddenCanaryIdents := map[string]bool{
		"rfbSealARDCredentials":         true,
		"ReadOffscreenKeychainPassword": true,
		"HasOffscreenKeychainPassword":  true,
		"keychainReadFn":                true,
		"keychainHasFn":                 true,
		"DialHeadlessRFB":               true,
		"RFBClient":                     true,
		"RFBClientOptions":              true,
		"sendEncryptedKey":              true,
		"sendEncryptedPointer":          true,
	}
	var violations []string
	ast.Inspect(canaryFile, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if forbiddenCanaryIdents[ident.Name] {
			pos := canaryFset.Position(ident.Pos())
			violations = append(violations, "internal/aquarun/rfb_canary.go:"+pos.String()+" references forbidden credential or interactive symbol "+ident.Name)
		}
		return true
	})

	headlessPath := filepath.Join(root, "internal", "aquarun", "rfb_headless.go")
	headlessFset := token.NewFileSet()
	headlessFile, err := parser.ParseFile(headlessFset, headlessPath, nil, 0)
	if err != nil {
		t.Fatalf("parse rfb_headless.go: %v", err)
	}
	callsUnifiedPreAuth := false
	ast.Inspect(headlessFile, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "dialAppleRFBDHChallenge" {
				callsUnifiedPreAuth = true
			}
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "DialContext" {
				pos := headlessFset.Position(x.Pos())
				violations = append(violations, "internal/aquarun/rfb_headless.go:"+pos.String()+" dials RFB directly; route pre-auth DH handshake through dialAppleRFBDHChallenge in rfb_canary.go")
			}
		case *ast.SelectorExpr:
			if pkg, ok := x.X.(*ast.Ident); ok && pkg.Name == "net" && x.Sel.Name == "Dialer" {
				pos := headlessFset.Position(x.Pos())
				violations = append(violations, "internal/aquarun/rfb_headless.go:"+pos.String()+" constructs net.Dialer directly; route pre-auth DH handshake through dialAppleRFBDHChallenge in rfb_canary.go")
			}
		}
		return true
	})
	if !callsUnifiedPreAuth {
		violations = append(violations, "internal/aquarun/rfb_headless.go must route its pre-auth DH handshake through dialAppleRFBDHChallenge")
	}
	if len(violations) > 0 {
		t.Fatalf("RFB pre-auth handshake boundary violated:\n  %s", strings.Join(violations, "\n  "))
	}
}
