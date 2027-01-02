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
	ast.Inspect(upFile, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "UpOptions" {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return false
		}
		for _, field := range st.Fields.List {
			if len(field.Names) == 0 {
				if id, ok := field.Type.(*ast.Ident); ok {
					upFields[id.Name] = true
				}
				continue
			}
			for _, name := range field.Names {
				upFields[name.Name] = true
			}
		}
		return false
	})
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
	if targetFn.Type != nil && targetFn.Type.Params != nil {
		for _, param := range targetFn.Type.Params.List {
			if id, ok := param.Type.(*ast.Ident); ok && id.Name == "UpOptions" && len(param.Names) > 0 {
				optsParamName = param.Names[0].Name
				break
			}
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
	dir := filepath.Join(root, "internal", "aquarun")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read internal/aquarun: %v", err)
	}
	var violations []string
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "ghrunner_github") || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		rel := filepath.ToSlash(filepath.Join("internal/aquarun", name))
		path := filepath.Join(dir, name)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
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
	}
	if checked == 0 {
		t.Fatal("expected at least one ghrunner_github*.go production file")
	}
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
				if fun.Sel.Name == "syncWatchdogLaunchAgent" && name != "ghrunner_watchdog_lifecycle.go" {
					violations = append(violations, formatGatePos(rel, fset, call.Pos())+" func "+enclosing+" calls syncWatchdogLaunchAgent outside ghrunner_watchdog_lifecycle.go")
				}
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
				callsSync := false
				callsResolve := false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					switch fun := call.Fun.(type) {
					case *ast.Ident:
						if fun.Name == "BuildWatchdogLaunchAgentPlist" {
							callsPlist = true
						}
						if fun.Name == "resolveWatchdogBinary" {
							callsResolve = true
						}
					case *ast.SelectorExpr:
						if fun.Sel.Name == "syncWatchdogLaunchAgent" {
							callsSync = true
						}
					}
					return true
				})
				if callsPlist && !callsResolve && fn.Name.Name != "syncWatchdogLaunchAgent" {
					violations = append(violations, formatGatePos(rel, fset, fn.Pos())+" func "+fn.Name.Name+" calls BuildWatchdogLaunchAgentPlist without resolveWatchdogBinary")
				}
				if callsSync && !callsResolve {
					violations = append(violations, formatGatePos(rel, fset, fn.Pos())+" func "+fn.Name.Name+" calls syncWatchdogLaunchAgent without resolveWatchdogBinary")
				}
			}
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
