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

func TestGovernanceRFBScreenshotReadOnlyBoundary(t *testing.T) {
	root := repoRoot(t)
	forbiddenShotIdents := map[string]bool{
		"RFBClient":                true,
		"RFBClientOptions":         true,
		"DialHeadlessRFB":          true,
		"dialHeadlessRFBTransport": true,
		"UnlockIfLocked":           true,
		"sendEncryptedKey":         true,
		"sendEncryptedPointer":     true,
		"tapKey":                   true,
		"clearPasswordField":       true,
		"recKey":                   true,
	}
	var violations []string
	usesReadOnlyDial := false
	for _, rel := range []string{"internal/aquarun/rfb_screenshot.go", "internal/aquarun/screenshot.go"} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if forbiddenShotIdents[x.Name] {
					pos := fset.Position(x.Pos())
					violations = append(violations, rel+":"+pos.String()+" references forbidden interactive RFB symbol "+x.Name)
				}
			case *ast.CallExpr:
				if rel == "internal/aquarun/rfb_screenshot.go" {
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "dialHeadlessRFBReadOnly" {
						usesReadOnlyDial = true
					}
				}
			}
			return true
		})
	}
	if !usesReadOnlyDial {
		violations = append(violations, "internal/aquarun/rfb_screenshot.go must connect via dialHeadlessRFBReadOnly")
	}

	headlessPath := filepath.Join(root, "internal", "aquarun", "rfb_headless.go")
	headlessFset := token.NewFileSet()
	headlessFile, err := parser.ParseFile(headlessFset, headlessPath, nil, 0)
	if err != nil {
		t.Fatalf("parse rfb_headless.go: %v", err)
	}
	foundTransportType := false
	foundReadOnlyDial := false
	for _, decl := range headlessFile.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name.Name != "rfbTransport" {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				foundTransportType = true
				for _, field := range st.Fields.List {
					for _, name := range field.Names {
						if name.Name == "recKey" || name.Name == "lastInputAt" {
							pos := headlessFset.Position(name.Pos())
							violations = append(violations, "internal/aquarun/rfb_headless.go:"+pos.String()+" rfbTransport must not hold input-injection field "+name.Name)
						}
					}
				}
			}
		case *ast.FuncDecl:
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recvType := d.Recv.List[0].Type
				if star, ok := recvType.(*ast.StarExpr); ok {
					recvType = star.X
				}
				if id, ok := recvType.(*ast.Ident); ok && id.Name == "rfbTransport" {
					name := d.Name.Name
					if strings.HasPrefix(name, "sendEncrypted") || strings.HasPrefix(name, "tapKey") || strings.HasPrefix(name, "clearPassword") || strings.HasPrefix(name, "Unlock") {
						pos := headlessFset.Position(d.Pos())
						violations = append(violations, "internal/aquarun/rfb_headless.go:"+pos.String()+" rfbTransport must remain read-only without method "+name)
					}
				}
			}
			if d.Recv == nil && d.Name.Name == "dialHeadlessRFBReadOnly" && d.Body != nil {
				foundReadOnlyDial = true
				if d.Type.Results == nil || len(d.Type.Results.List) != 2 {
					violations = append(violations, "dialHeadlessRFBReadOnly must return (*rfbTransport, error)")
				} else if star, ok := d.Type.Results.List[0].Type.(*ast.StarExpr); !ok {
					violations = append(violations, "dialHeadlessRFBReadOnly must return *rfbTransport")
				} else if id, ok := star.X.(*ast.Ident); !ok || id.Name != "rfbTransport" {
					violations = append(violations, "dialHeadlessRFBReadOnly must return *rfbTransport")
				}
				callsTransportDial := false
				ast.Inspect(d.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "dialHeadlessRFBTransport" {
						callsTransportDial = true
						if len(call.Args) != 3 {
							violations = append(violations, "dialHeadlessRFBReadOnly must pass keepInputKey=false to dialHeadlessRFBTransport")
						} else if arg, ok := call.Args[2].(*ast.Ident); !ok || arg.Name != "false" {
							violations = append(violations, "dialHeadlessRFBReadOnly must pass keepInputKey=false to dialHeadlessRFBTransport")
						}
					}
					return true
				})
				if !callsTransportDial {
					violations = append(violations, "dialHeadlessRFBReadOnly must delegate to dialHeadlessRFBTransport with keepInputKey=false")
				}
			}
		}
	}
	if !foundTransportType {
		violations = append(violations, "internal/aquarun/rfb_headless.go must define read-only rfbTransport")
	}
	if !foundReadOnlyDial {
		violations = append(violations, "internal/aquarun/rfb_headless.go must define dialHeadlessRFBReadOnly")
	}
	if len(violations) > 0 {
		t.Fatalf("RFB screenshot read-only boundary violated:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestGovernanceRFBUnlockMustAcquireLock(t *testing.T) {
	root := repoRoot(t)
	dir := filepath.Join(root, "internal", "aquarun")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read internal/aquarun: %v", err)
	}
	var violations []string
	unlockCallers := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "rfb_headless.go" {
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
			firstUnlockPos := token.NoPos
			firstLockPos := token.NoPos
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					if fun.Name == "DialHeadlessRFB" {
						if firstUnlockPos == token.NoPos || call.Pos() < firstUnlockPos {
							firstUnlockPos = call.Pos()
						}
					}
					if fun.Name == "AcquireRFBUnlockLock" {
						if firstLockPos == token.NoPos || call.Pos() < firstLockPos {
							firstLockPos = call.Pos()
						}
					}
				case *ast.SelectorExpr:
					if fun.Sel.Name == "UnlockIfLocked" {
						if firstUnlockPos == token.NoPos || call.Pos() < firstUnlockPos {
							firstUnlockPos = call.Pos()
						}
					}
					if fun.Sel.Name == "acquireUnlockLock" {
						if firstLockPos == token.NoPos || call.Pos() < firstLockPos {
							firstLockPos = call.Pos()
						}
					}
				}
				return true
			})
			if firstUnlockPos == token.NoPos {
				continue
			}
			unlockCallers++
			if firstLockPos == token.NoPos || firstLockPos > firstUnlockPos {
				pos := fset.Position(firstUnlockPos)
				violations = append(violations, filepath.ToSlash(filepath.Join("internal/aquarun", name))+":"+pos.String()+" func "+fn.Name.Name+" invokes headless RFB unlock without first acquiring per-user RFBUnlockLock")
			}
		}
	}
	if unlockCallers < 2 {
		t.Fatalf("expected at least 2 headless RFB unlock callers guarded by RFBUnlockLock, found %d", unlockCallers)
	}
	if len(violations) > 0 {
		t.Fatalf("headless RFB unlock bypasses per-user unlock lock:\n  %s", strings.Join(violations, "\n  "))
	}
}
