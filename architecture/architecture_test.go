package architecture

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller path")
	}
	root := filepath.Dir(filepath.Dir(file))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root %q missing go.mod: %v", root, err)
	}
	return root
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func mustLoadTopology(t *testing.T, root string) *TopologySpec {
	t.Helper()
	spec, err := LoadTopology(filepath.Join(root, "architecture", "topology.json"))
	if err != nil {
		t.Fatalf("load topology: %v", err)
	}
	return spec
}

func mustLoadDeployment(t *testing.T, root string) *DeploymentSpec {
	t.Helper()
	spec, err := LoadDeployment(filepath.Join(root, "architecture", "deployment.json"))
	if err != nil {
		t.Fatalf("load deployment: %v", err)
	}
	return spec
}

func mustLoadGovernance(t *testing.T, root string) *GovernanceSpec {
	t.Helper()
	spec, err := LoadGovernance(filepath.Join(root, "architecture", "governance.json"))
	if err != nil {
		t.Fatalf("load governance: %v", err)
	}
	return spec
}

func walkRepo(t *testing.T, root string, fn func(rel, path string, info os.FileInfo)) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Name() == ".git" {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			if info.Name() == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fn(filepath.ToSlash(rel), path, info)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}

func mustContainFile(t *testing.T, root, rel string, needles ...string) {
	t.Helper()
	text := mustRead(t, filepath.Join(root, filepath.FromSlash(rel)))
	for _, needle := range needles {
		if !strings.Contains(text, needle) {
			t.Fatalf("%s must contain %q", rel, needle)
		}
	}
}

func TestGovernanceZeroCommentsInCode(t *testing.T) {
	root := repoRoot(t)
	gov := mustLoadGovernance(t, root)
	if err := ValidateGovernance(gov); err != nil {
		t.Fatalf("governance validation failed: %v", err)
	}
	walkRepo(t, root, func(rel, path string, info os.FileInfo) {
		switch {
		case strings.HasSuffix(path, ".go"):
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if err != nil {
				t.Fatalf("%s: parse: %v", rel, err)
			}
			for _, group := range file.Comments {
				for _, comment := range group.List {
					if strings.HasPrefix(comment.Text, "/*") {
						t.Fatalf("%s:%d: block comment forbidden", rel, fset.Position(comment.Slash).Line)
					}
					allowed := false
					for _, prefix := range gov.AllowedGoDirectives {
						if strings.HasPrefix(comment.Text, prefix) {
							allowed = true
							break
						}
					}
					if !allowed {
						t.Fatalf("%s:%d: comment forbidden: %q", rel, fset.Position(comment.Slash).Line, comment.Text)
					}
				}
			}
		case strings.HasSuffix(path, ".sh"):
			lines := strings.Split(mustRead(t, path), "\n")
			for i, line := range lines {
				trimmed := strings.TrimSpace(line)
				if !strings.HasPrefix(trimmed, "#") {
					continue
				}
				if i == 0 && strings.HasPrefix(trimmed, gov.AllowedShebangPrefix) {
					continue
				}
				t.Fatalf("%s:%d: shell comment forbidden: %q", rel, i+1, line)
			}
		case strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".yaml"):
			lines := strings.Split(mustRead(t, path), "\n")
			for i, line := range lines {
				if strings.HasPrefix(strings.TrimSpace(line), "#") {
					t.Fatalf("%s:%d: yaml comment forbidden: %q", rel, i+1, line)
				}
			}
		case strings.HasSuffix(path, ".html"):
			text := mustRead(t, path)
			if idx := strings.Index(text, "<!--"); idx >= 0 {
				t.Fatalf("%s: html comment forbidden", rel)
			}
			if idx := strings.Index(text, "/*"); idx >= 0 {
				t.Fatalf("%s: css/js block comment forbidden", rel)
			}
			for i := 0; i+1 < len(text); i++ {
				if text[i] != '/' || text[i+1] != '/' {
					continue
				}
				if i > 0 && (text[i-1] == ':' || text[i-1] == '\\') {
					continue
				}
				t.Fatalf("%s: js line comment forbidden", rel)
			}
		}
	})
}

func exportedSymbols(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "internal", "aquarun"))
	if err != nil {
		t.Fatalf("read internal/aquarun: %v", err)
	}
	seen := map[string]bool{}
	add := func(name string) {
		if len(name) < 6 {
			return
		}
		for i := 1; i < len(name); i++ {
			if name[i] >= 'A' && name[i] <= 'Z' && name[i-1] >= 'a' && name[i-1] <= 'z' {
				seen[name] = true
				return
			}
		}
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		path := filepath.Join(root, "internal", "aquarun", entry.Name())
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.IsExported() {
					add(d.Name.Name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							add(s.Name.Name)
						}
					case *ast.ValueSpec:
						for _, name := range s.Names {
							if name.IsExported() {
								add(name.Name)
							}
						}
					}
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func TestGovernanceZeroDocCodeIntersection(t *testing.T) {
	root := repoRoot(t)
	dep := mustLoadDeployment(t, root)
	if err := ValidateDeployment(dep); err != nil {
		t.Fatalf("deployment validation failed: %v", err)
	}
	topo := mustLoadTopology(t, root)
	if err := ValidateTopology(topo); err != nil {
		t.Fatalf("topology validation failed: %v", err)
	}
	gov := mustLoadGovernance(t, root)
	if err := ValidateGovernance(gov); err != nil {
		t.Fatalf("governance validation failed: %v", err)
	}
	embedded := map[string]bool{}
	for _, p := range dep.RepositoryClassification.EmbeddedAssets {
		embedded[filepath.ToSlash(p)] = true
	}
	docSet := map[string]bool{}
	for _, p := range dep.RepositoryClassification.ProseDocs {
		docSet[filepath.ToSlash(p)] = true
	}
	walkRepo(t, root, func(rel, path string, info os.FileInfo) {
		if strings.HasSuffix(path, ".md") && !embedded[rel] {
			docSet[rel] = true
		}
	})
	docs := make([]string, 0, len(docSet))
	for p := range docSet {
		docs = append(docs, p)
	}
	sort.Strings(docs)
	if len(docs) == 0 {
		t.Fatal("no prose documents found")
	}
	patterns := []struct {
		name    string
		pattern string
	}{
		{"cli flag", `(^|[^a-zA-Z0-9-])--[a-z][a-z0-9-]+`},
		{"env var", `\b(AQUARUN_[A-Z0-9_]+|GITHUB_OUTPUT|GITHUB_PATH|GITHUB_TOKEN|GH_TOKEN|SUDO_USER|RUNNER_TEMP|XDG_CACHE_HOME|TMPDIR)\b`},
		{"permission octal", `\b0[0-7]{3}\b`},
		{"semver tag", `\bv[0-9]+\.[0-9]+\.[0-9]+\b`},
	}
	compiled := make([]*regexp.Regexp, len(patterns))
	for i, p := range patterns {
		compiled[i] = regexp.MustCompile(p.pattern)
	}
	networkLiterals := []string{
		"127.0.0.1", "::1", "localhost", "vnc://", ":5900", ":5901", ":22",
	}
	networkLiterals = append(networkLiterals, topo.AllowedExternalHosts...)
	filesystemLiterals := []string{
		"/Users/Shared/aquarun", ".config/aquarun", "Library/LaunchAgents", "authorized_keys",
		"runners.d", "_aquarun", "runner-events.jsonl", "id_e2e_local", "actions.runner.", "local.aquarun.",
	}
	backtickedLiterals := []string{"`e2e`"}
	for codeStr := range gov.ExitCodeContracts {
		if code, err := strconv.Atoi(codeStr); err == nil && code >= 10 {
			backtickedLiterals = append(backtickedLiterals, "`"+codeStr+"`")
		}
	}
	sort.Strings(backtickedLiterals)
	symbols := exportedSymbols(t, root)
	symbolREs := make(map[string]*regexp.Regexp, len(symbols))
	for _, sym := range symbols {
		symbolREs[sym] = regexp.MustCompile(`\b` + regexp.QuoteMeta(sym) + `\b`)
	}
	inputREs := map[string]*regexp.Regexp{}
	for _, input := range dep.CompositeActionContract.Inputs {
		if strings.Contains(input, "-") {
			inputREs[input] = regexp.MustCompile(`\b` + regexp.QuoteMeta(input) + `\b`)
		}
	}
	cliREs := make(map[string]*regexp.Regexp, len(gov.CLISubcommands))
	for _, sub := range gov.CLISubcommands {
		cliREs[sub] = regexp.MustCompile(`\baquarun\s+` + regexp.QuoteMeta(sub) + `\b`)
	}
	for _, rel := range docs {
		text := mustRead(t, filepath.Join(root, filepath.FromSlash(rel)))
		for i, p := range patterns {
			if match := compiled[i].FindString(text); match != "" {
				t.Fatalf("%s contains forbidden %s literal %q", rel, p.name, match)
			}
		}
		for _, lit := range networkLiterals {
			if strings.Contains(text, lit) {
				t.Fatalf("%s contains forbidden network literal %q", rel, lit)
			}
		}
		for _, lit := range filesystemLiterals {
			if strings.Contains(text, lit) {
				t.Fatalf("%s contains forbidden filesystem literal %q", rel, lit)
			}
		}
		for _, lit := range backtickedLiterals {
			if strings.Contains(text, lit) {
				t.Fatalf("%s contains forbidden concrete literal %q", rel, lit)
			}
		}
		for _, sym := range symbols {
			if symbolREs[sym].MatchString(text) {
				t.Fatalf("%s contains forbidden exported Go symbol %q", rel, sym)
			}
		}
		for input, re := range inputREs {
			if re.MatchString(text) {
				t.Fatalf("%s contains forbidden action input key %q", rel, input)
			}
		}
		for sub, re := range cliREs {
			if re.MatchString(text) {
				t.Fatalf("%s contains forbidden CLI invocation for %q", rel, sub)
			}
		}
	}
}

func TestGovernanceZeroExternalDependencies(t *testing.T) {
	root := repoRoot(t)
	dep := mustLoadDeployment(t, root)
	text := mustRead(t, filepath.Join(root, "go.mod"))
	module := ""
	goVersion := ""
	requires := 0
	replaces := 0
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		switch fields[0] {
		case "module":
			if len(fields) != 2 {
				t.Fatalf("invalid module directive: %q", raw)
			}
			module = fields[1]
		case "go":
			if len(fields) != 2 {
				t.Fatalf("invalid go directive: %q", raw)
			}
			goVersion = fields[1]
		case "require":
			requires++
		case "replace":
			replaces++
		default:
			t.Fatalf("unexpected go.mod directive %q", fields[0])
		}
	}
	if module != dep.Module {
		t.Fatalf("go.mod module=%q want %q", module, dep.Module)
	}
	if goVersion != dep.GoVersion {
		t.Fatalf("go.mod go=%q want %q", goVersion, dep.GoVersion)
	}
	if requires != 0 {
		t.Fatalf("go.mod must have zero require directives, found %d", requires)
	}
	if replaces != 0 {
		t.Fatalf("go.mod must have zero replace directives, found %d", replaces)
	}
	if _, err := os.Stat(filepath.Join(root, "go.sum")); err == nil {
		t.Fatal("go.sum must not exist")
	}
}

func TestGovernanceRepositoryFileClassification(t *testing.T) {
	root := repoRoot(t)
	dep := mustLoadDeployment(t, root)
	cls := dep.RepositoryClassification
	declared := map[string]bool{}
	declare := func(kind string, paths []string) {
		for _, p := range paths {
			rel := filepath.ToSlash(p)
			info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatalf("%s file %q missing: %v", kind, rel, err)
			}
			if info.IsDir() {
				t.Fatalf("%s file %q must be a regular file", kind, rel)
			}
			declared[rel] = true
		}
	}
	declare("prose", cls.ProseDocs)
	declare("legal", cls.LegalFiles)
	declare("embedded", cls.EmbeddedAssets)
	declare("architecture", cls.ArchitectureSpecs)
	declare("code", cls.CodeFiles)
	codeDirs := make([]string, 0, len(cls.CodeDirs))
	for _, d := range cls.CodeDirs {
		rel := strings.Trim(filepath.ToSlash(d), "/")
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil || !info.IsDir() {
			t.Fatalf("code dir %q missing: %v", rel, err)
		}
		codeDirs = append(codeDirs, rel)
	}
	embedded := map[string]bool{}
	for _, p := range cls.EmbeddedAssets {
		embedded[filepath.ToSlash(p)] = true
	}
	walkRepo(t, root, func(rel, path string, info os.FileInfo) {
		if info.Name() == ".DS_Store" {
			return
		}
		if declared[rel] {
			return
		}
		for _, dir := range codeDirs {
			if rel == dir || strings.HasPrefix(rel, dir+"/") {
				return
			}
		}
		t.Fatalf("unclassified repository file: %s", rel)
	})
	embeddedSeen := map[string]bool{}
	walkRepo(t, root, func(rel, path string, info os.FileInfo) {
		if !strings.HasSuffix(path, ".go") {
			return
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		for _, group := range file.Comments {
			for _, comment := range group.List {
				if !strings.HasPrefix(comment.Text, "//go:embed ") {
					continue
				}
				spec := strings.TrimSpace(strings.TrimPrefix(comment.Text, "//go:embed "))
				for _, field := range strings.Fields(spec) {
					pattern := field
					if unquoted, err := strconv.Unquote(field); err == nil {
						pattern = unquoted
					}
					if strings.ContainsAny(pattern, "*?[") {
						t.Fatalf("%s uses non-literal embed pattern %q", rel, pattern)
					}
					resolved := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(rel), pattern)))
					if !embedded[resolved] {
						t.Fatalf("%s embeds %q which is not declared in embedded_assets", rel, resolved)
					}
					info, err := os.Stat(filepath.Join(root, filepath.FromSlash(resolved)))
					if err != nil || info.IsDir() {
						t.Fatalf("%s embeds missing asset %q: %v", rel, resolved, err)
					}
					embeddedSeen[resolved] = true
				}
			}
		}
	})
	for rel := range embedded {
		if !embeddedSeen[rel] {
			t.Fatalf("declared embedded asset %q is not embedded by any //go:embed directive", rel)
		}
	}
}

func mustFuncContainLiteral(t *testing.T, root, rel, funcName string, literals ...string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	var target *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == funcName && fn.Body != nil {
			target = fn
			break
		}
	}
	if target == nil {
		t.Fatalf("%s missing func %s", rel, funcName)
	}
	found := map[string]bool{}
	ast.Inspect(target.Body, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok {
			found[lit.Value] = true
		}
		return true
	})
	for _, want := range literals {
		if !found[want] {
			t.Fatalf("%s func %s must contain literal %s", rel, funcName, want)
		}
	}
}

func TestGovernanceRuleRegistryCompleteness(t *testing.T) {
	root := repoRoot(t)
	gov := mustLoadGovernance(t, root)
	if err := ValidateGovernance(gov); err != nil {
		t.Fatalf("governance validation failed: %v", err)
	}
	tests := map[string]bool{}
	governedTests := map[string]bool{}
	walkRepo(t, root, func(rel, path string, info os.FileInfo) {
		if !strings.HasSuffix(path, "_test.go") {
			return
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			name := fn.Name.Name
			if strings.HasPrefix(name, "Test") {
				tests[name] = true
			}
			if strings.HasPrefix(name, "TestGovernance") || strings.HasPrefix(name, "TestContract") || strings.HasPrefix(name, "TestShiftLeft") {
				governedTests[name] = true
			}
		}
	})
	if len(gov.Rules) == 0 {
		t.Fatal("governance rule registry is empty")
	}
	registered := map[string]bool{}
	for _, rule := range gov.Rules {
		if !tests[rule.EnforcedBy] {
			t.Fatalf("rule %s (%s) references missing test %q", rule.ID, rule.Name, rule.EnforcedBy)
		}
		registered[rule.EnforcedBy] = true
	}
	var unregistered []string
	for name := range governedTests {
		if !registered[name] {
			unregistered = append(unregistered, name)
		}
	}
	sort.Strings(unregistered)
	if len(unregistered) > 0 {
		t.Fatalf("governance/contract/shift-left tests missing from architecture/governance.json: %s", strings.Join(unregistered, ", "))
	}
}

func TestGovernanceInternalSkillsBoundary(t *testing.T) {
	root := repoRoot(t)
	dep := mustLoadDeployment(t, root)
	if err := ValidateDeployment(dep); err != nil {
		t.Fatalf("deployment validation failed: %v", err)
	}
	prose := map[string]bool{}
	for _, p := range dep.RepositoryClassification.ProseDocs {
		prose[filepath.ToSlash(p)] = true
	}
	embedded := map[string]bool{}
	for _, p := range dep.RepositoryClassification.EmbeddedAssets {
		rel := filepath.ToSlash(p)
		if strings.HasPrefix(rel, ".agents/") {
			t.Fatalf("repository-internal asset %q must never be listed in embedded_assets", rel)
		}
		embedded[rel] = true
	}
	agentsMD := mustRead(t, filepath.Join(root, "AGENTS.md"))
	found := 0
	walkRepo(t, root, func(rel, path string, info os.FileInfo) {
		if !strings.HasPrefix(rel, ".agents/skills/") || filepath.Base(rel) != "SKILL.md" {
			return
		}
		found++
		if embedded[rel] {
			t.Fatalf("%s must not be an embedded runtime asset", rel)
		}
		if !prose[rel] {
			t.Fatalf("%s must be classified under prose_docs so zero doc/code intersection applies", rel)
		}
		skillDir := filepath.Base(filepath.Dir(rel))
		text := mustRead(t, path)
		if !strings.HasPrefix(text, "---\n") {
			t.Fatalf("%s missing YAML frontmatter opening delimiter", rel)
		}
		rest := strings.TrimPrefix(text, "---\n")
		endIdx := strings.Index(rest, "\n---\n")
		if endIdx < 0 {
			t.Fatalf("%s missing YAML frontmatter closing delimiter", rel)
		}
		frontmatter := rest[:endIdx]
		hasName := false
		hasDescription := false
		for _, line := range strings.Split(frontmatter, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "name: "+skillDir {
				hasName = true
			}
			if strings.HasPrefix(trimmed, "description:") && strings.TrimSpace(strings.TrimPrefix(trimmed, "description:")) != "" {
				hasDescription = true
			}
		}
		if !hasName {
			t.Fatalf("%s frontmatter must declare name: %s", rel, skillDir)
		}
		if !hasDescription {
			t.Fatalf("%s frontmatter must declare a non-empty description", rel)
		}
		if !strings.Contains(agentsMD, rel) {
			t.Fatalf("AGENTS.md must reference repository-internal skill %s", rel)
		}
	})
	if found == 0 {
		t.Fatal("expected at least one repository-internal skill under .agents/skills/*/SKILL.md")
	}
}

func indexTopology(t *testing.T, topo *TopologySpec) (map[string]TopologyNode, map[string]TopologyLink, map[string]StorageContract) {
	t.Helper()
	nodes := map[string]TopologyNode{}
	for _, node := range topo.Nodes {
		nodes[node.ID] = node
	}
	links := map[string]TopologyLink{}
	for _, link := range topo.Links {
		links[link.ID] = link
	}
	storage := map[string]StorageContract{}
	for _, contract := range topo.StorageContracts {
		storage[contract.ID] = contract
	}
	return nodes, links, storage
}

func parseGoFile(t *testing.T, path string) (*token.FileSet, *ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return fset, file
}

func astHasDecl(t *testing.T, root, rel string, names ...string) {
	t.Helper()
	_, file := parseGoFile(t, filepath.Join(root, filepath.FromSlash(rel)))
	decls := map[string]bool{}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			decls[d.Name.Name] = true
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					decls[s.Name.Name] = true
				case *ast.ValueSpec:
					for _, id := range s.Names {
						decls[id.Name] = true
					}
				}
			}
		}
	}
	for _, name := range names {
		if !decls[name] {
			t.Fatalf("%s must declare symbol %q", rel, name)
		}
	}
}

func astFileHasCall(t *testing.T, root, rel, pkgOrRecv string, fnNames ...string) {
	t.Helper()
	_, file := parseGoFile(t, filepath.Join(root, filepath.FromSlash(rel)))
	want := map[string]bool{}
	for _, name := range fnNames {
		want[name] = true
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if pkgOrRecv == "" {
			if id, ok := call.Fun.(*ast.Ident); ok && want[id.Name] {
				found = true
				return false
			}
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !want[sel.Sel.Name] {
			return true
		}
		if pkgOrRecv == "*" {
			found = true
			return false
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == pkgOrRecv {
			found = true
			return false
		}
		return true
	})
	if !found {
		if pkgOrRecv == "" {
			t.Fatalf("%s must call one of %v", rel, fnNames)
		}
		t.Fatalf("%s must call %s.<one of %v>", rel, pkgOrRecv, fnNames)
	}
}

func astFileHasSelector(t *testing.T, root, rel, pkgName, identName string) {
	t.Helper()
	_, file := parseGoFile(t, filepath.Join(root, filepath.FromSlash(rel)))
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != identName {
			return true
		}
		if pkgName == "" {
			found = true
			return false
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == pkgName {
			found = true
			return false
		}
		return true
	})
	if !found {
		t.Fatalf("%s must reference %s.%s", rel, pkgName, identName)
	}
}

func astFileHasStringLiteral(t *testing.T, root, rel string, needles ...string) {
	t.Helper()
	_, file := parseGoFile(t, filepath.Join(root, filepath.FromSlash(rel)))
	var literals []string
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		if val, err := strconv.Unquote(lit.Value); err == nil {
			literals = append(literals, val)
		}
		return true
	})
	for _, needle := range needles {
		matched := false
		for _, lit := range literals {
			if strings.Contains(lit, needle) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("%s must contain string literal matching %q", rel, needle)
		}
	}
}

func astForbidTmpDir(t *testing.T, root, rel string) {
	t.Helper()
	fset, file := parseGoFile(t, filepath.Join(root, filepath.FromSlash(rel)))
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "os" {
			return true
		}
		pos := fset.Position(call.Pos())
		switch sel.Sel.Name {
		case "TempDir":
			t.Fatalf("%s:%d must not call os.TempDir", rel, pos.Line)
		case "CreateTemp":
			if len(call.Args) > 0 {
				if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING && lit.Value == `""` {
					t.Fatalf("%s:%d must not call os.CreateTemp with empty dir (uses TMPDIR)", rel, pos.Line)
				}
			}
		case "Getenv", "LookupEnv":
			if len(call.Args) > 0 {
				if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if val, err := strconv.Unquote(lit.Value); err == nil && val == "TMPDIR" {
						t.Fatalf("%s:%d must not read TMPDIR env var", rel, pos.Line)
					}
				}
			}
		}
		return true
	})
}

func astForbidInsecureTLS(t *testing.T, root string) {
	t.Helper()
	weakVersions := map[string]bool{
		"VersionSSL30": true,
		"VersionTLS10": true,
		"VersionTLS11": true,
	}
	walkRepo(t, root, func(rel, path string, info os.FileInfo) {
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasPrefix(rel, "architecture/") {
			return
		}
		fset, file := parseGoFile(t, path)
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.KeyValueExpr:
				key, ok := x.Key.(*ast.Ident)
				if !ok {
					return true
				}
				if key.Name == "InsecureSkipVerify" {
					if id, ok := x.Value.(*ast.Ident); ok && id.Name == "true" {
						t.Fatalf("%s:%d must not set InsecureSkipVerify: true", rel, fset.Position(x.Pos()).Line)
					}
				}
				if key.Name == "MinVersion" {
					if sel, ok := x.Value.(*ast.SelectorExpr); ok && weakVersions[sel.Sel.Name] {
						t.Fatalf("%s:%d must not downgrade TLS MinVersion to %s", rel, fset.Position(x.Pos()).Line, sel.Sel.Name)
					}
					if lit, ok := x.Value.(*ast.BasicLit); ok && lit.Kind == token.INT {
						if v, err := strconv.ParseInt(lit.Value, 0, 64); err == nil && v < 0x0303 {
							t.Fatalf("%s:%d must not downgrade TLS MinVersion below TLS 1.2 (%s)", rel, fset.Position(x.Pos()).Line, lit.Value)
						}
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || i >= len(x.Rhs) {
						continue
					}
					if sel.Sel.Name == "InsecureSkipVerify" {
						if id, ok := x.Rhs[i].(*ast.Ident); ok && id.Name == "true" {
							t.Fatalf("%s:%d must not assign InsecureSkipVerify = true", rel, fset.Position(x.Pos()).Line)
						}
					}
					if sel.Sel.Name == "MinVersion" {
						if rhsSel, ok := x.Rhs[i].(*ast.SelectorExpr); ok && weakVersions[rhsSel.Sel.Name] {
							t.Fatalf("%s:%d must not assign TLS MinVersion = %s", rel, fset.Position(x.Pos()).Line, rhsSel.Sel.Name)
						}
					}
				}
			}
			return true
		})
	})
}

func requireGovernanceRules(t *testing.T, rules map[string]bool, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if !rules[id] {
			t.Fatalf("governance.json missing required enforcement rule %q referenced by topology verification", id)
		}
	}
}

func TestTopologyBidirectionalVerification(t *testing.T) {
	root := repoRoot(t)
	topo := mustLoadTopology(t, root)
	if err := ValidateTopology(topo); err != nil {
		t.Fatalf("topology validation failed: %v", err)
	}
	gov := mustLoadGovernance(t, root)
	if err := ValidateGovernance(gov); err != nil {
		t.Fatalf("governance validation failed: %v", err)
	}
	govRules := map[string]bool{}
	for _, rule := range gov.Rules {
		govRules[rule.ID] = true
	}
	nodes, links, storage := indexTopology(t, topo)
	for _, node := range topo.Nodes {
		if strings.TrimSpace(node.Source) == "" {
			t.Fatalf("node %q has empty source", node.ID)
		}
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(node.Source)))
		if err != nil || info.IsDir() {
			t.Fatalf("node %q source %q missing: %v", node.ID, node.Source, err)
		}
	}
	for _, link := range topo.Links {
		if strings.TrimSpace(link.Protocol) == "" {
			t.Fatalf("link %q has empty protocol", link.ID)
		}
	}
	for _, contract := range topo.StorageContracts {
		if strings.TrimSpace(contract.Path) == "" {
			t.Fatalf("storage contract %q has empty path", contract.ID)
		}
	}

	astFileHasCall(t, root, "cmd/aquarun/main.go", "aquarun", "Main")
	astForbidInsecureTLS(t, root)

	sshNode := nodes["macos_sshd"]
	if sshNode.AuthorizedKeyRestriction != `from="127.0.0.1,::1"` {
		t.Fatalf("unexpected macos_sshd authorized_key_restriction %q", sshNode.AuthorizedKeyRestriction)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/setup_privileged.go", sshNode.AuthorizedKeyRestriction)
	astFileHasStringLiteral(t, root, "internal/aquarun/config.go", "@127.0.0.1", "BatchMode=yes", "StrictHostKeyChecking=accept-new")
	astFileHasStringLiteral(t, root, "internal/aquarun/sync.go", "BatchMode=yes", "StrictHostKeyChecking=accept-new", "@127.0.0.1")
	requireGovernanceRules(t, govRules, "CTR-003", "CTR-018")

	syncBackLink := links["loopback_rsync_sync_back"]
	if syncBackLink.BindScope != "loopback" || syncBackLink.Host != "127.0.0.1" || syncBackLink.Port != 22 || syncBackLink.Protocol != "rsync+ssh" {
		t.Fatalf("unexpected loopback_rsync_sync_back link: %+v", syncBackLink)
	}
	syncBackRequired := map[string]bool{
		"BatchMode=yes":                    false,
		"StrictHostKeyChecking=accept-new": false,
		"sync-back-no-links-specials":      false,
		"sync-back-strip-suid-sgid":        false,
		"sync-back-reject-traversal":       false,
	}
	for _, control := range syncBackLink.SecurityControls {
		if _, ok := syncBackRequired[control]; !ok {
			t.Fatalf("unmapped loopback_rsync_sync_back control %q", control)
		}
		syncBackRequired[control] = true
		switch control {
		case "BatchMode=yes", "StrictHostKeyChecking=accept-new":
			astFileHasStringLiteral(t, root, "internal/aquarun/sync.go", control)
		case "sync-back-no-links-specials":
			astFileHasStringLiteral(t, root, "internal/aquarun/sync.go", "--no-links", "--no-devices", "--no-specials")
		case "sync-back-strip-suid-sgid":
			astFileHasSelector(t, root, "internal/aquarun/sync.go", "os", "ModeSetuid")
			astFileHasSelector(t, root, "internal/aquarun/sync.go", "os", "ModeSetgid")
		case "sync-back-reject-traversal":
			astHasDecl(t, root, "internal/aquarun/sync.go", "BuildSyncBackArgs", "SyncBackWorkspacePaths")
			requireGovernanceRules(t, govRules, "CTR-018")
		}
	}
	for req, seen := range syncBackRequired {
		if !seen {
			t.Fatalf("loopback_rsync_sync_back missing required security control %q", req)
		}
	}
	for _, control := range links["loopback_ssh_control"].SecurityControls {
		switch control {
		case "BatchMode=yes", "StrictHostKeyChecking=accept-new":
			astFileHasStringLiteral(t, root, "internal/aquarun/config.go", control)
		case `from="127.0.0.1,::1"`:
			astFileHasStringLiteral(t, root, "internal/aquarun/setup_privileged.go", control)
		case "ControlMaster=auto", "ControlPersist=60":
			astFileHasStringLiteral(t, root, "internal/aquarun/runner.go", control)
		default:
			t.Fatalf("unmapped loopback_ssh_control control %q", control)
		}
	}
	sshIPC := links["ssh_control_socket_ipc"]
	if sshIPC.BindScope != "local_ipc" || sshIPC.Protocol != "ssh-control-unix-socket" {
		t.Fatalf("unexpected ssh_control_socket_ipc link: %+v", sshIPC)
	}
	for _, control := range sshIPC.SecurityControls {
		switch control {
		case "ControlMaster=auto", "ControlPersist=60":
			astFileHasStringLiteral(t, root, "internal/aquarun/runner.go", control)
		case "ControlPath=~/.cache/aquarun/ssh/cm-<hash>.sock":
			astFileHasStringLiteral(t, root, "internal/aquarun/runner.go", "ControlPath=", ".cache", "aquarun", "ssh", "cm-", ".sock")
		case "dir_perm=0700", "path_len<96":
			astHasDecl(t, root, "internal/aquarun/ssh_retry_test.go", "TestSSHControlArgsSecurityAndBounds")
		case "user+ssh_key-sha256-isolation":
			astFileHasCall(t, root, "internal/aquarun/runner.go", "sha256", "Sum256")
		default:
			t.Fatalf("unmapped ssh_control_socket_ipc control %q", control)
		}
	}

	screens := nodes["macos_screensharing"]
	if screens.Port != 5900 || screens.TunnelPort != 5901 {
		t.Fatalf("unexpected macos_screensharing ports: %+v", screens)
	}
	if tunnelPort, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "setup.go"), "defaultVNCTunnelPort"); tunnelPort != strconv.Itoa(screens.TunnelPort) {
		t.Fatalf("setup.go defaultVNCTunnelPort=%s want %d", tunnelPort, screens.TunnelPort)
	}
	if defaultRFBAddr, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "rfb_headless.go"), "DefaultHeadlessRFBAddr"); defaultRFBAddr != fmt.Sprintf("%s:%d", screens.BindHost, screens.Port) {
		t.Fatalf("rfb_headless.go DefaultHeadlessRFBAddr=%q want %s:%d", defaultRFBAddr, screens.BindHost, screens.Port)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/setup.go", "127.0.0.1:%d:127.0.0.1:5900", "vnc://127.0.0.1:%d")
	vncLink := links["loopback_vnc_tunnel"]
	if vncLink.LocalForwardPort != screens.TunnelPort || vncLink.Port != screens.Port {
		t.Fatalf("vnc link ports drift from node: link=%+v node=%+v", vncLink, screens)
	}
	for _, control := range vncLink.SecurityControls {
		astFileHasStringLiteral(t, root, "internal/aquarun/setup.go", control)
	}
	rfbLink := links["loopback_rfb_headless"]
	if rfbLink.BindScope != "loopback" || rfbLink.Host != "127.0.0.1" || rfbLink.Port != screens.Port || rfbLink.Protocol != "rfb-003.889-dh-aes" {
		t.Fatalf("unexpected loopback_rfb_headless link: %+v", rfbLink)
	}
	rfbRequired := map[string]bool{
		"loopback-only-dial":           false,
		"rfb-type30-dh":                false,
		"aes128-cbc-record-layer":      false,
		"macos-keychain-only":          false,
		"auth-failure-circuit-breaker": false,
		"jittered-backoff":             false,
		"per-user-rfb-unlock-flock":    false,
	}
	for _, control := range rfbLink.SecurityControls {
		if _, ok := rfbRequired[control]; !ok {
			t.Fatalf("unmapped loopback_rfb_headless control %q", control)
		}
		rfbRequired[control] = true
		switch control {
		case "loopback-only-dial":
			astHasDecl(t, root, "internal/aquarun/rfb_headless.go", "ValidateLoopbackRFBAddr", "DefaultHeadlessRFBAddr")
		case "rfb-type30-dh":
			astHasDecl(t, root, "internal/aquarun/rfb_headless.go", "DialHeadlessRFB")
			requireGovernanceRules(t, govRules, "CTR-017")
		case "aes128-cbc-record-layer":
			astFileHasCall(t, root, "internal/aquarun/rfb_headless.go", "cipher", "NewCBCEncrypter")
		case "macos-keychain-only":
			astFileHasStringLiteral(t, root, "internal/aquarun/keychain.go", "/usr/bin/security")
			if svc, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "keychain.go"), "OffscreenVNCKeychainService"); svc != "aquarun.offscreen.vnc" {
				t.Fatalf("unexpected OffscreenVNCKeychainService %q", svc)
			}
		case "auth-failure-circuit-breaker":
			astHasDecl(t, root, "internal/aquarun/rfb_headless.go", "ErrRFBAuthFailed")
			requireGovernanceRules(t, govRules, "CTR-017")
		case "jittered-backoff":
			requireGovernanceRules(t, govRules, "CTR-018")
		case "per-user-rfb-unlock-flock":
			astHasDecl(t, root, "internal/aquarun/rfb_lock.go", "AcquireRFBUnlockLock")
			astFileHasSelector(t, root, "internal/aquarun/rfb_lock.go", "syscall", "LOCK_EX")
			requireGovernanceRules(t, govRules, "GOV-014")
			TestGovernanceRFBUnlockMustAcquireLock(t)
		}
	}
	for req, seen := range rfbRequired {
		if !seen {
			t.Fatalf("loopback_rfb_headless missing required security control %q", req)
		}
	}
	rfbCanary := links["loopback_rfb_canary"]
	if rfbCanary.From != "aquarun_cli" || rfbCanary.To != "macos_screensharing" || rfbCanary.BindScope != "loopback" || rfbCanary.Host != "127.0.0.1" || rfbCanary.Port != screens.Port || rfbCanary.Protocol != "rfb-003.889-dh-canary" {
		t.Fatalf("unexpected loopback_rfb_canary link: %+v", rfbCanary)
	}
	canaryRequired := map[string]bool{
		"loopback-only-dial":  false,
		"rfb-type30-dh":       false,
		"no-credentials-sent": false,
	}
	for _, control := range rfbCanary.SecurityControls {
		if _, ok := canaryRequired[control]; !ok {
			t.Fatalf("unmapped loopback_rfb_canary control %q", control)
		}
		canaryRequired[control] = true
		switch control {
		case "loopback-only-dial":
			astFileHasCall(t, root, "internal/aquarun/rfb_canary.go", "", "ValidateLoopbackRFBAddr")
		case "rfb-type30-dh":
			astHasDecl(t, root, "internal/aquarun/rfb_canary.go", "ProbeRFBProtocolCanary", "CheckRFBProtocolCanary")
			requireGovernanceRules(t, govRules, "CTR-018")
		case "no-credentials-sent":
			requireGovernanceRules(t, govRules, "GOV-012")
			TestGovernanceRFBPreAuthNoCredentials(t)
		}
	}
	for req, seen := range canaryRequired {
		if !seen {
			t.Fatalf("loopback_rfb_canary missing required security control %q", req)
		}
	}
	astFileHasCall(t, root, "internal/aquarun/doctor.go", "", "CheckMemoryPressureDoctor")
	astHasDecl(t, root, "internal/aquarun/admission.go", "ErrMemoryPressureAdmission", "CheckMemoryAdmission")
	astFileHasStringLiteral(t, root, "internal/aquarun/admission.go", "kern.memorystatus_vm_pressure_level")

	rfbPreflight := links["loopback_rfb_preflight"]
	if rfbPreflight.From != "aquarun_cli" || rfbPreflight.To != "macos_screensharing" || rfbPreflight.BindScope != "loopback" || rfbPreflight.Host != "127.0.0.1" || rfbPreflight.Port != screens.Port || rfbPreflight.Protocol != "rfb-003.889-dh-aes" {
		t.Fatalf("unexpected loopback_rfb_preflight link: %+v", rfbPreflight)
	}
	preflightRequired := map[string]bool{
		"loopback-only-dial":        false,
		"rfb-type30-dh":             false,
		"aes128-cbc-record-layer":   false,
		"macos-keychain-only":       false,
		"per-user-rfb-unlock-flock": false,
	}
	for _, control := range rfbPreflight.SecurityControls {
		if _, ok := preflightRequired[control]; !ok {
			t.Fatalf("unmapped loopback_rfb_preflight control %q", control)
		}
		preflightRequired[control] = true
	}
	for req, seen := range preflightRequired {
		if !seen {
			t.Fatalf("loopback_rfb_preflight missing required security control %q", req)
		}
	}
	astFileHasCall(t, root, "internal/aquarun/preflight.go", "", "DialHeadlessRFB")
	astFileHasCall(t, root, "internal/aquarun/preflight.go", "", "AcquireRFBUnlockLock")

	rfbScreenshot := links["loopback_rfb_screenshot"]
	if rfbScreenshot.From != "aquarun_cli" || rfbScreenshot.To != "macos_screensharing" || rfbScreenshot.BindScope != "loopback" || rfbScreenshot.Host != "127.0.0.1" || rfbScreenshot.Port != screens.Port || rfbScreenshot.Protocol != "rfb-003.889-dh-aes" {
		t.Fatalf("unexpected loopback_rfb_screenshot link: %+v", rfbScreenshot)
	}
	screenshotRequired := map[string]bool{
		"loopback-only-dial":           false,
		"rfb-type30-dh":                false,
		"aes128-cbc-record-layer":      false,
		"macos-keychain-only":          false,
		"read-only-no-input-injection": false,
	}
	for _, control := range rfbScreenshot.SecurityControls {
		if _, ok := screenshotRequired[control]; !ok {
			t.Fatalf("unmapped loopback_rfb_screenshot control %q", control)
		}
		screenshotRequired[control] = true
	}
	for req, seen := range screenshotRequired {
		if !seen {
			t.Fatalf("loopback_rfb_screenshot missing required security control %q", req)
		}
	}
	astHasDecl(t, root, "internal/aquarun/rfb_screenshot.go", "CaptureHeadlessRFBScreenshot")
	requireGovernanceRules(t, govRules, "GOV-013", "CTR-019")
	TestGovernanceRFBScreenshotReadOnlyBoundary(t)
	if kc, ok := storage["offscreen_vnc_keychain"]; !ok || kc.Path != "keychain:aquarun.offscreen.vnc" {
		t.Fatalf("unexpected offscreen_vnc_keychain storage contract: %+v", kc)
	}

	uiLink := links["runner_ui_loopback_http"]
	uiExpectedControls := map[string]bool{
		"Host==listener.Addr":    false,
		"Origin==server.URL":     false,
		"X-Aquarun-Token":        false,
		"aquarun_ui_session":     false,
		"X-Aquarun-CSRF":         false,
		"frame-ancestors 'none'": false,
	}
	for _, control := range uiLink.SecurityControls {
		if _, ok := uiExpectedControls[control]; !ok {
			t.Fatalf("unmapped UI security control %q", control)
		}
		uiExpectedControls[control] = true
	}
	for req, seen := range uiExpectedControls {
		if !seen {
			t.Fatalf("runner_ui_loopback_http missing required security control %q", req)
		}
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_ui.go", "127.0.0.1:%d", "X-Aquarun-Token", "aquarun_ui_session", "X-Aquarun-CSRF", "frame-ancestors 'none'")
	requireGovernanceRules(t, govRules, "CTR-003")

	execNode := nodes["aquarun_exec_worker"]
	astFileHasStringLiteral(t, root, "internal/aquarun/runner.go", execNode.LabelPrefix, "launchctl bootstrap gui/%d")
	astFileHasStringLiteral(t, root, "internal/aquarun/plist.go", "LimitLoadToSessionType", "<string>Aqua</string>")
	for _, control := range links["aqua_launchd_bootstrap"].SecurityControls {
		switch control {
		case "LimitLoadToSessionType=Aqua":
			astFileHasStringLiteral(t, root, "internal/aquarun/plist.go", "LimitLoadToSessionType", "<string>Aqua</string>")
		case "per-user-flock":
			astFileHasCall(t, root, "internal/aquarun/guilock.go", "syscall", "Flock")
			requireGovernanceRules(t, govRules, "CTR-002")
		default:
			t.Fatalf("unmapped aqua launchd control %q", control)
		}
	}

	hostNode := nodes["github_runner_host"]
	offNode := nodes["github_runner_offscreen"]
	if hostNode.LabelPrefix == "" || hostNode.LabelPrefix != offNode.LabelPrefix {
		t.Fatalf("runner label prefixes must match and be non-empty: %q vs %q", hostNode.LabelPrefix, offNode.LabelPrefix)
	}
	if labelPrefix, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "ghrunner_store.go"), "RunnerLabelPrefix"); labelPrefix != hostNode.LabelPrefix {
		t.Fatalf("ghrunner_store.go RunnerLabelPrefix=%q want %q", labelPrefix, hostNode.LabelPrefix)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_host.go", "launchctl bootstrap gui/%d", "launchctl print gui/%d")
	hostRequired := map[string]bool{
		"ProcessType=Interactive": false,
		"SuccessfulExit=false":    false,
		"unified-config-sync":     false,
		"persistent-hook-binary":  false,
	}
	for _, control := range links["runner_host_launchd"].SecurityControls {
		hostRequired[control] = true
		switch control {
		case "ProcessType=Interactive", "SuccessfulExit=false":
			requireGovernanceRules(t, govRules, "CTR-007")
		case "unified-config-sync":
			astHasDecl(t, root, "internal/aquarun/ghrunner_sync.go", "reconcileRunnerManagedState", "syncRunnerConfigArtifacts", "InspectRunnerConfigDrift")
			requireGovernanceRules(t, govRules, "GOV-007", "GOV-008", "CTR-020")
		case "persistent-hook-binary":
			astHasDecl(t, root, "internal/aquarun/ghrunner_hooks.go", "IsEphemeralBinaryPath", "InspectRunnerHookIssues")
			requireGovernanceRules(t, govRules, "GOV-010", "CTR-021")
		default:
			t.Fatalf("unmapped host launchd control %q", control)
		}
	}
	for control, seen := range hostRequired {
		if !seen {
			t.Fatalf("runner_host_launchd missing required security control %q", control)
		}
	}
	offRequired := map[string]bool{
		"ProcessType=Interactive": false,
		"SuccessfulExit=false":    false,
		"isolated-_aquarun-dirs":  false,
		"tmpdir_len<=48":          false,
		"unified-config-sync":     false,
		"persistent-hook-binary":  false,
	}
	for _, control := range links["runner_offscreen_launchd"].SecurityControls {
		offRequired[control] = true
		switch control {
		case "ProcessType=Interactive", "SuccessfulExit=false":
			requireGovernanceRules(t, govRules, "CTR-007")
		case "isolated-_aquarun-dirs":
			astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_isolate.go", "_aquarun")
		case "tmpdir_len<=48":
			if maxLen, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "ghrunner_isolate.go"), "MaxRunnerIsolatedTmpDirLen"); maxLen != "48" {
				t.Fatalf("MaxRunnerIsolatedTmpDirLen=%s want 48", maxLen)
			}
			astHasDecl(t, root, "internal/aquarun/ghrunner_isolate.go", "RunnerSocketSafeTmpDir")
			requireGovernanceRules(t, govRules, "CTR-020")
		case "unified-config-sync":
			astHasDecl(t, root, "internal/aquarun/ghrunner_sync.go", "reconcileRunnerManagedState", "syncRunnerConfigArtifacts", "InspectRunnerConfigDrift")
			requireGovernanceRules(t, govRules, "GOV-007", "GOV-008", "CTR-020")
		case "persistent-hook-binary":
			astHasDecl(t, root, "internal/aquarun/ghrunner_hooks.go", "IsEphemeralBinaryPath", "InspectRunnerHookIssues")
			requireGovernanceRules(t, govRules, "GOV-010", "CTR-021")
		default:
			t.Fatalf("unmapped offscreen launchd control %q", control)
		}
	}
	for control, seen := range offRequired {
		if !seen {
			t.Fatalf("runner_offscreen_launchd missing required security control %q", control)
		}
	}

	watchdogNode := nodes["runner_watchdog"]
	if watchdogNode.LabelPrefix != "local.aquarun.watchdog" || watchdogNode.SessionType != "Aqua" {
		t.Fatalf("unexpected runner_watchdog node: %+v", watchdogNode)
	}
	if wdLabel, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "ghrunner_watchdog.go"), "WatchdogLabel"); wdLabel != watchdogNode.LabelPrefix {
		t.Fatalf("ghrunner_watchdog.go WatchdogLabel=%q want %q", wdLabel, watchdogNode.LabelPrefix)
	}
	wdRequired := map[string]bool{
		"LimitLoadToSessionType=Aqua": false,
		"caffeinate-idle-only":        false,
		"persistent-watchdog-binary":  false,
	}
	for _, control := range links["watchdog_host_launchd"].SecurityControls {
		wdRequired[control] = true
		switch control {
		case "LimitLoadToSessionType=Aqua":
			astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_watchdog.go", "LimitLoadToSessionType", "<string>Aqua</string>")
		case "caffeinate-idle-only":
			astHasDecl(t, root, "internal/aquarun/ghrunner_watchdog.go", "BuildCaffeinateArgs")
			requireGovernanceRules(t, govRules, "CTR-009")
		case "persistent-watchdog-binary":
			astHasDecl(t, root, "internal/aquarun/ghrunner_hooks.go", "InspectWatchdogBinaryHealth")
			requireGovernanceRules(t, govRules, "GOV-010", "CTR-021")
		default:
			t.Fatalf("unmapped watchdog host control %q", control)
		}
	}
	for control, seen := range wdRequired {
		if !seen {
			t.Fatalf("watchdog_host_launchd missing required security control %q", control)
		}
	}
	wakeLink := links["watchdog_wake_signal_ipc"]
	if wakeLink.From != "aquarun_cli" || wakeLink.To != "runner_watchdog" || wakeLink.BindScope != "local_ipc" || wakeLink.Protocol != "posix-signal-sigusr1" {
		t.Fatalf("unexpected watchdog_wake_signal_ipc link: %+v", wakeLink)
	}
	wakeRequired := map[string]bool{
		"sigusr1-version-and-pid-match": false,
		"same-uid-only":                 false,
		"reset-backoff-and-rescan":      false,
	}
	for _, control := range wakeLink.SecurityControls {
		if _, ok := wakeRequired[control]; !ok {
			t.Fatalf("unmapped watchdog wake signal control %q", control)
		}
		wakeRequired[control] = true
		switch control {
		case "sigusr1-version-and-pid-match":
			astFileHasSelector(t, root, "internal/aquarun/setup.go", "syscall", "SIGUSR1")
			requireGovernanceRules(t, govRules, "CTR-017")
		case "same-uid-only":
			astFileHasCall(t, root, "internal/aquarun/setup.go", "syscall", "Kill")
		case "reset-backoff-and-rescan":
			astFileHasSelector(t, root, "internal/aquarun/ghrunner_watchdog_engine.go", "syscall", "SIGUSR1")
			astFileHasCall(t, root, "internal/aquarun/ghrunner_watchdog_engine.go", "*", "ResetBackoff")
		}
	}
	for req, seen := range wakeRequired {
		if !seen {
			t.Fatalf("watchdog_wake_signal_ipc missing required security control %q", req)
		}
	}
	softWakeLink := links["watchdog_soft_wake_signal_ipc"]
	if softWakeLink.From != "aquarun_cli" || softWakeLink.To != "runner_watchdog" || softWakeLink.BindScope != "local_ipc" || softWakeLink.Protocol != "posix-signal-sigusr2" {
		t.Fatalf("unexpected watchdog_soft_wake_signal_ipc link: %+v", softWakeLink)
	}
	softWakeRequired := map[string]bool{
		"sigusr2-version-and-pid-match": false,
		"same-uid-only":                 false,
		"preserve-auth-circuit-breaker": false,
	}
	for _, control := range softWakeLink.SecurityControls {
		if _, ok := softWakeRequired[control]; !ok {
			t.Fatalf("unmapped watchdog soft wake signal control %q", control)
		}
		softWakeRequired[control] = true
		switch control {
		case "sigusr2-version-and-pid-match":
			astFileHasSelector(t, root, "internal/aquarun/setup.go", "syscall", "SIGUSR2")
			requireGovernanceRules(t, govRules, "CTR-017")
		case "same-uid-only":
			astFileHasCall(t, root, "internal/aquarun/setup.go", "syscall", "Kill")
		case "preserve-auth-circuit-breaker":
			astFileHasSelector(t, root, "internal/aquarun/ghrunner_watchdog_engine.go", "syscall", "SIGUSR2")
			astFileHasCall(t, root, "internal/aquarun/ghrunner_watchdog_engine.go", "*", "ResetTransientBackoff")
			astHasDecl(t, root, "internal/aquarun/rfb_keepalive.go", "ResetTransientBackoff")
		}
	}
	for req, seen := range softWakeRequired {
		if !seen {
			t.Fatalf("watchdog_soft_wake_signal_ipc missing required security control %q", req)
		}
	}
	for _, control := range links["watchdog_offscreen_control"].SecurityControls {
		switch control {
		case "ioreg-screen-lock-probe", "drain-before-stop":
			requireGovernanceRules(t, govRules, "CTR-009", "CTR-012")
		default:
			t.Fatalf("unmapped watchdog offscreen control %q", control)
		}
	}

	apiNode := nodes["github_api"]
	relNode := nodes["github_releases"]
	if apiNode.Host != "api.github.com" || relNode.Host != "github.com" {
		t.Fatalf("unexpected external github hosts: api=%q releases=%q", apiNode.Host, relNode.Host)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_github.go", "https://api.github.com", "github.com")
	astFileHasStringLiteral(t, root, "internal/aquarun/manage.go", "https://api.github.com/", "https://github.com/", "checksums.txt")
	for _, control := range links["github_api_https"].SecurityControls {
		switch control {
		case "tls>=1.2":
			mustContainFile(t, root, "install.sh", "--tlsv1.2")
		case "sha256-required":
			astFileHasCall(t, root, "internal/aquarun/ghrunner_github.go", "sha256", "Sum256", "New")
		case "transient-retry":
			requireGovernanceRules(t, govRules, "GOV-009", "CTR-020")
		default:
			t.Fatalf("unmapped github api control %q", control)
		}
	}
	for _, control := range links["github_releases_https"].SecurityControls {
		switch control {
		case "tls>=1.2":
			mustContainFile(t, root, "install.sh", "--tlsv1.2")
		case "sha256-verified-checksums":
			astFileHasStringLiteral(t, root, "internal/aquarun/manage.go", "checksums.txt")
			astFileHasCall(t, root, "internal/aquarun/manage.go", "sha256", "Sum256", "New")
		default:
			t.Fatalf("unmapped github releases control %q", control)
		}
	}
	mustContainFile(t, root, "skills/aquarun/SKILL.md", nodes["github_raw_install"].Host)

	userCfg := storage["user_config"]
	if userCfg.Perm != "0600" {
		t.Fatalf("unexpected user_config perm %q", userCfg.Perm)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/config.go", ".config", "aquarun", "config.json")
	sharedRoot := storage["shared_root"]
	if gotRoot, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "config.go"), "DefaultSharedRoot"); gotRoot != sharedRoot.Path {
		t.Fatalf("config.go DefaultSharedRoot=%q want %q", gotRoot, sharedRoot.Path)
	}
	guiLock := storage["gui_lock"]
	if !guiLock.ForbidTmpdir {
		t.Fatal("gui_lock must forbid TMPDIR")
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/guilock.go", "gui-%d.lock", "aquarun-gui-%d.lock", "/tmp")
	astForbidTmpDir(t, root, "internal/aquarun/guilock.go")
	requireGovernanceRules(t, govRules, "CTR-002")

	rfbLock := storage["rfb_unlock_lock"]
	if rfbLock.Zone != "host_desktop" || rfbLock.Perm != "0600" || rfbLock.DirPerm != "0700" || !rfbLock.ForbidTmpdir {
		t.Fatalf("unexpected rfb_unlock_lock contract: %+v", rfbLock)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/rfb_lock.go", "rfb-unlock-%s.lock")
	astForbidTmpDir(t, root, "internal/aquarun/rfb_lock.go")

	authKeys := storage["ssh_authorized_keys"]
	if authKeys.Perm != "0600" || authKeys.DirPerm != "0700" || !authKeys.NoFollowSymlink {
		t.Fatalf("unexpected ssh_authorized_keys contract: %+v", authKeys)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/setup_privileged.go", ".ssh", "authorized_keys")
	astFileHasSelector(t, root, "internal/aquarun/setup_privileged.go", "syscall", "O_NOFOLLOW")
	requireGovernanceRules(t, govRules, "CTR-003")

	sshSock := storage["ssh_control_socket"]
	if sshSock.Zone != "host_desktop" || sshSock.DirPerm != "0700" || sshSock.Format != "unix_socket" {
		t.Fatalf("unexpected ssh_control_socket contract: %+v", sshSock)
	}
	descriptors := storage["runner_descriptors"]
	if descriptors.Perm != "0600" {
		t.Fatalf("unexpected runner_descriptors perm %q", descriptors.Perm)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_store.go", "runners.d")
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_store.go", "WriteRunnerRecord", "0o700", "0o600")
	audit := storage["runner_audit_events"]
	if audit.RingLimit != 200 || !audit.RedactsSecrets || audit.Perm != "0600" {
		t.Fatalf("unexpected runner_audit_events contract: %+v", audit)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_store.go", "runner-events.jsonl", "[REDACTED]")
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_store.go", "AppendRunnerEvent", "0o700", "0o600")
	if gotLimit, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "ghrunner_store.go"), "RunnerEventLimit"); gotLimit != strconv.Itoa(audit.RingLimit) {
		t.Fatalf("RunnerEventLimit=%s want %d", gotLimit, audit.RingLimit)
	}
	requireGovernanceRules(t, govRules, "CTR-005")

	isolated := storage["runner_isolated_dirs"]
	if isolated.Perm != "0700" || isolated.FallbackPath == "" {
		t.Fatalf("unexpected runner_isolated_dirs contract: %+v", isolated)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_isolate.go", "_aquarun", ".aq")
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_isolate.go", "EnsureRunnerIsolatedDirsForHome", "0o700")
	for _, key := range isolated.EnvKeys {
		astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_isolate.go", key)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_store.go", ".cache", "actions-runner")

	wdState := storage["runner_watchdog_state"]
	if wdState.Perm != "0600" {
		t.Fatalf("unexpected runner_watchdog_state perm %q", wdState.Perm)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_watchdog.go", "watchdog-state.json")
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_watchdog.go", "WriteWatchdogState", "0o700", "0o600")
	jobHooks := storage["runner_job_hooks"]
	if jobHooks.Perm != "0700" {
		t.Fatalf("unexpected runner_job_hooks perm %q", jobHooks.Perm)
	}
	astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_hooks.go", "hooks")
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_hooks.go", "syncRunnerHookScripts", "0o700", "0o755")
	for _, key := range jobHooks.EnvKeys {
		astFileHasStringLiteral(t, root, "internal/aquarun/ghrunner_hooks.go", key)
	}
	runnerStaged := storage["runner_staged_binary"]
	if runnerStaged.Perm != "0755" || runnerStaged.DirPerm != "0700" || runnerStaged.Format != "binary" {
		t.Fatalf("unexpected runner_staged_binary contract: %+v", runnerStaged)
	}
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_hooks.go", "RunnerStagedBinaryPath", `"bin"`, `"aquarun"`)
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_hooks.go", "stageBinaryToHost", "0o700", "0o755")
	wdStaged := storage["watchdog_staged_binary"]
	if wdStaged.Perm != "0755" || wdStaged.DirPerm != "0700" || wdStaged.Format != "binary" {
		t.Fatalf("unexpected watchdog_staged_binary contract: %+v", wdStaged)
	}
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_hooks.go", "WatchdogStagedBinaryPath", `".local"`, `"share"`, `"aquarun"`, `"bin"`, `"aquarun"`)
	backupPlists := storage["runner_backup_plists"]
	if backupPlists.Perm != "0600" || backupPlists.DirPerm != "0700" || backupPlists.Format != "plist" {
		t.Fatalf("unexpected runner_backup_plists contract: %+v", backupPlists)
	}
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_store.go", "RunnerBackupPlistsDir", `".local"`, `"share"`, `"aquarun"`, `"backup-plists"`)
	mustFuncContainLiteral(t, root, "internal/aquarun/ghrunner_adopt.go", "adoptOne", "0o700", "0o600")
	requireGovernanceRules(t, govRules, "CTR-010", "CTR-021")

	mustContainFile(t, root, "install.sh", "--proto '=https' --tlsv1.2", "shasum -a 256")
	astFileHasStringLiteral(t, root, "internal/aquarun/auto.go", "GITHUB_OUTPUT", "mode=%s", "unavailable-exit", "fallback-foreground", "preserve-path", "sync-back", "extra-path", "stage-asset", "timeout")
}

func urlHostname(raw string) string {
	idx := strings.Index(raw, "://")
	if idx < 0 {
		return ""
	}
	rest := raw[idx+3:]
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	if strings.HasPrefix(rest, "[") {
		if end := strings.Index(rest, "]"); end > 0 {
			return strings.ToLower(rest[1:end])
		}
		return ""
	}
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '/', '?', '#', ':', ')', ',', '"', '\'', ' ', '\t', '\n', '\r', '\\':
			return strings.ToLower(rest[:i])
		}
	}
	return strings.ToLower(rest)
}

func lineAt(text string, offset int) string {
	start := strings.LastIndexByte(text[:offset], '\n') + 1
	end := strings.IndexByte(text[offset:], '\n')
	if end < 0 {
		return text[start:]
	}
	return text[start : offset+end]
}

func TestTopologyNoUndeclaredNetworkEndpoints(t *testing.T) {
	root := repoRoot(t)
	topo := mustLoadTopology(t, root)
	if err := ValidateTopology(topo); err != nil {
		t.Fatalf("topology validation failed: %v", err)
	}
	external := map[string]bool{}
	for _, host := range topo.AllowedExternalHosts {
		external[strings.ToLower(strings.TrimSpace(host))] = true
	}
	dtdHosts := map[string]bool{}
	for _, host := range topo.AllowedXMLDTDHosts {
		dtdHosts[strings.ToLower(strings.TrimSpace(host))] = true
	}
	urlRE := regexp.MustCompile("(?:https?|vnc)://[^\\s\"'<>`)]*")
	ipv4RE := regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	checkText := func(rel, text string) {
		for _, loc := range urlRE.FindAllStringIndex(text, -1) {
			raw := text[loc[0]:loc[1]]
			host := urlHostname(raw)
			if host == "" {
				continue
			}
			if host == "127.0.0.1" || host == "::1" || host == "localhost" {
				continue
			}
			if external[host] {
				continue
			}
			if dtdHosts[host] && strings.Contains(lineAt(text, loc[0]), "DOCTYPE") {
				continue
			}
			t.Fatalf("%s contains undeclared URL %q (host %q)", rel, raw, host)
		}
		for _, ip := range ipv4RE.FindAllString(text, -1) {
			if ip != "127.0.0.1" {
				t.Fatalf("%s contains non-loopback IPv4 literal %q", rel, ip)
			}
		}
	}
	resolveStringExpr := func(expr ast.Expr, constStrings map[string]string) (string, bool) {
		switch e := expr.(type) {
		case *ast.BasicLit:
			if e.Kind == token.STRING {
				val, err := strconv.Unquote(e.Value)
				return val, err == nil
			}
		case *ast.Ident:
			val, ok := constStrings[e.Name]
			return val, ok
		case *ast.CallExpr:
			if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "fmt" && sel.Sel.Name == "Sprintf" && len(e.Args) >= 1 {
					if lit, ok := e.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						val, err := strconv.Unquote(lit.Value)
						return val, err == nil
					}
				}
			}
		}
		return "", false
	}
	validateLoopbackAddr := func(rel string, pos token.Position, expr ast.Expr, constStrings map[string]string) {
		addrVal, ok := resolveStringExpr(expr, constStrings)
		if !ok {
			t.Fatalf("%s:%d listener address must be a statically verifiable 127.0.0.1 literal or fmt.Sprintf", rel, pos.Line)
		}
		if !strings.HasPrefix(addrVal, "127.0.0.1:") {
			t.Fatalf("%s:%d listener address %q must bind strictly to 127.0.0.1", rel, pos.Line, addrVal)
		}
		if strings.Contains(addrVal, "0.0.0.0") || strings.Contains(addrVal, "[::]") {
			t.Fatalf("%s:%d listener address %q must not bind wildcard interfaces", rel, pos.Line, addrVal)
		}
	}
	walkRepo(t, root, func(rel, path string, info os.FileInfo) {
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasPrefix(rel, "architecture/") {
			return
		}
		fset, file := parseGoFile(t, path)
		constStrings := map[string]string{}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if val, err := strconv.Unquote(lit.Value); err == nil {
							constStrings[name.Name] = val
						}
					}
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				if x.Kind != token.STRING {
					return true
				}
				value, err := strconv.Unquote(x.Value)
				if err != nil {
					t.Fatalf("%s: unquote %s: %v", rel, x.Value, err)
				}
				checkText(rel, value)
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pos := fset.Position(x.Pos())
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "net" && sel.Sel.Name == "Listen" {
					if len(x.Args) != 2 {
						t.Fatalf("%s:%d net.Listen must receive network and address", rel, pos.Line)
					}
					netVal, ok := resolveStringExpr(x.Args[0], constStrings)
					if !ok || (netVal != "tcp" && netVal != "tcp4") {
						t.Fatalf("%s:%d net.Listen network %q is not tcp", rel, pos.Line, netVal)
					}
					validateLoopbackAddr(rel, pos, x.Args[1], constStrings)
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "http" && (sel.Sel.Name == "ListenAndServe" || sel.Sel.Name == "ListenAndServeTLS") && len(x.Args) >= 1 {
					validateLoopbackAddr(rel, pos, x.Args[0], constStrings)
				}
				if sel.Sel.Name == "Listen" && len(x.Args) == 3 {
					netVal, ok := resolveStringExpr(x.Args[1], constStrings)
					if !ok || (netVal != "tcp" && netVal != "tcp4") {
						t.Fatalf("%s:%d ListenConfig.Listen network %q is not tcp", rel, pos.Line, netVal)
					}
					validateLoopbackAddr(rel, pos, x.Args[2], constStrings)
				}
			}
			return true
		})
	})
	textFiles := []string{"install.sh", "action.yml"}
	workflows, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatalf("glob workflows: %v", err)
	}
	for _, path := range workflows {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatalf("rel workflow path: %v", err)
		}
		textFiles = append(textFiles, filepath.ToSlash(rel))
	}
	for _, rel := range textFiles {
		checkText(rel, mustRead(t, filepath.Join(root, filepath.FromSlash(rel))))
	}
}

func actionSectionKeys(t *testing.T, actionYML, section string) []string {
	t.Helper()
	lines := strings.Split(actionYML, "\n")
	inSection := false
	var keys []string
	for _, line := range lines {
		if line != "" && !strings.HasPrefix(line, " ") {
			inSection = strings.TrimSpace(line) == section+":"
			continue
		}
		if !inSection || !strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "    ") {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, ":") {
			keys = append(keys, strings.TrimSuffix(trimmed, ":"))
		}
	}
	return keys
}

func actionInputDefault(t *testing.T, actionYML, input string) string {
	t.Helper()
	lines := strings.Split(actionYML, "\n")
	for i, line := range lines {
		if line != "  "+input+":" {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			if !strings.HasPrefix(lines[j], "    ") {
				break
			}
			trimmed := strings.TrimSpace(lines[j])
			if strings.HasPrefix(trimmed, "default:") {
				return strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "default:")), `"`)
			}
		}
	}
	return ""
}

func TestDeploymentAndCIPipelineContract(t *testing.T) {
	root := repoRoot(t)
	dep := mustLoadDeployment(t, root)
	if err := ValidateDeployment(dep); err != nil {
		t.Fatalf("deployment validation failed: %v", err)
	}
	ci := mustRead(t, filepath.Join(root, filepath.FromSlash(dep.CIContract.Workflow)))
	for _, needle := range []string{
		`go-version: "` + dep.GoVersion + `"`,
		"github.event.pull_request.head.repo.full_name == github.repository",
		"fromJSON",
	} {
		if !strings.Contains(ci, needle) {
			t.Fatalf("ci workflow must contain %q", needle)
		}
	}
	for _, osName := range dep.CIContract.MatrixOS {
		if !strings.Contains(ci, osName) {
			t.Fatalf("ci workflow matrix missing %q", osName)
		}
	}
	for _, label := range dep.CIContract.SelfHostedLabels {
		if !strings.Contains(ci, `"`+label+`"`) {
			t.Fatalf("ci workflow self-hosted labels missing %q", label)
		}
	}
	for _, command := range dep.CIContract.RequiredCommands {
		if !strings.Contains(ci, command) {
			t.Fatalf("ci workflow missing required command %q", command)
		}
	}
	rel := mustRead(t, filepath.Join(root, filepath.FromSlash(dep.ReleaseContract.Workflow)))
	for _, needle := range []string{
		`"` + dep.ReleaseContract.TagPattern + `"`,
		"go vet ./...",
		"go test -race -count=1",
		"CGO_ENABLED=0",
		"sha256sum",
		dep.ReleaseContract.ChecksumFile,
		"aquarun_${VER}_darwin_${ARCH}.tar.gz",
	} {
		if !strings.Contains(rel, needle) {
			t.Fatalf("release workflow must contain %q", needle)
		}
	}
	for _, member := range dep.ReleaseContract.ArchiveMembers {
		if !strings.Contains(rel, member) {
			t.Fatalf("release workflow archive members missing %q", member)
		}
	}
	for _, target := range dep.BuildTargets {
		ciBuild := fmt.Sprintf("CGO_ENABLED=0 GOOS=%s GOARCH=%s", target.Goos, target.Goarch)
		if !strings.Contains(ci, ciBuild) {
			t.Fatalf("ci workflow missing static build %q", ciBuild)
		}
		if !strings.Contains(rel, target.Goarch) {
			t.Fatalf("release workflow missing architecture %q", target.Goarch)
		}
		if !strings.Contains(ci, target.Entrypoint) || !strings.Contains(rel, target.Entrypoint) {
			t.Fatalf("workflows missing build entrypoint %q", target.Entrypoint)
		}
	}
	if !strings.Contains(rel, "arm64") || !strings.Contains(rel, "amd64") {
		t.Fatal("release workflow must build both arm64 and amd64")
	}

	action := mustRead(t, filepath.Join(root, filepath.FromSlash(dep.CompositeActionContract.File)))
	if !strings.Contains(action, "using: "+dep.CompositeActionContract.Using) {
		t.Fatalf("action must declare using: %s", dep.CompositeActionContract.Using)
	}
	inputKeys := map[string]bool{}
	for _, key := range actionSectionKeys(t, action, "inputs") {
		inputKeys[key] = true
	}
	for _, input := range dep.CompositeActionContract.Inputs {
		if !inputKeys[input] {
			t.Fatalf("action.yml missing input %q", input)
		}
	}
	outputKeys := map[string]bool{}
	for _, key := range actionSectionKeys(t, action, "outputs") {
		outputKeys[key] = true
	}
	for _, output := range dep.CompositeActionContract.Outputs {
		if !outputKeys[output] {
			t.Fatalf("action.yml missing output %q", output)
		}
	}
	if got := actionInputDefault(t, action, "unavailable-exit-code"); got != strconv.Itoa(dep.CompositeActionContract.DefaultUnavailableExitCode) {
		t.Fatalf("action unavailable-exit-code default=%q want %d", got, dep.CompositeActionContract.DefaultUnavailableExitCode)
	}
	unsetLine := "unset " + dep.CompositeActionContract.MustUnsetTokenAfterInstall
	unsetIdx := strings.Index(action, unsetLine)
	if unsetIdx < 0 {
		t.Fatalf("action.yml must contain %q", unsetLine)
	}
	if autoIdx := strings.Index(action, "args=(auto"); autoIdx >= 0 && unsetIdx > autoIdx {
		t.Fatal("action.yml must unset install token before invoking aquarun")
	}

	installer := mustRead(t, filepath.Join(root, filepath.FromSlash(dep.ReleaseContract.InstallerScript)))
	if !strings.Contains(installer, "--proto '=https' --tlsv1.2") {
		t.Fatal("install.sh must enforce --proto '=https' --tlsv1.2")
	}
	if !strings.Contains(installer, "shasum -a 256") || !strings.Contains(installer, "SHA-256 mismatch") {
		t.Fatal("install.sh must verify SHA-256 checksums")
	}
	for i, line := range strings.Split(installer, "\n") {
		if strings.Contains(line, "curl ") && !strings.Contains(line, "--proto '=https' --tlsv1.2") {
			t.Fatalf("install.sh:%d curl invocation lacks TLS enforcement: %s", i+1, line)
		}
	}
}

func astConstValue(t *testing.T, path, constName string) (string, token.Token) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name != constName || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					t.Fatalf("%s: const %s is not a basic literal (%T)", path, constName, vs.Values[i])
				}
				if lit.Kind == token.STRING {
					val, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("%s: unquote %s: %v", path, constName, err)
					}
					return val, lit.Kind
				}
				return lit.Value, lit.Kind
			}
		}
	}
	t.Fatalf("%s: const %s not found", path, constName)
	return "", token.ILLEGAL
}

func primarySwitchCaseStrings(t *testing.T, path, funcName string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	out := map[string]bool{}
	foundFn := false
	foundSwitch := false
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != funcName {
			return true
		}
		foundFn = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok || sw.Body == nil {
				return true
			}
			foundSwitch = true
			for _, stmt := range sw.Body.List {
				clause, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				for _, expr := range clause.List {
					lit, ok := expr.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					if value, err := strconv.Unquote(lit.Value); err == nil {
						out[value] = true
					}
				}
			}
			return false
		})
		return false
	})
	if !foundFn || !foundSwitch {
		t.Fatalf("dispatch switch in function %s not found in %s", funcName, path)
	}
	return out
}

func astAssignedIntField(t *testing.T, path, funcName, fieldName string) string {
	t.Helper()
	_, file := parseGoFile(t, path)
	var found string
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != funcName || fn.Body == nil {
			return true
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			assign, ok := node.(*ast.AssignStmt)
			if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
				return true
			}
			sel, ok := assign.Lhs[0].(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != fieldName {
				return true
			}
			lit, ok := assign.Rhs[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.INT {
				return true
			}
			found = lit.Value
			return false
		})
		return false
	})
	if found == "" {
		t.Fatalf("int assignment to %s.%s not found in %s", funcName, fieldName, path)
	}
	return found
}

func TestEmbeddedRuntimeAssetsMatchCLIContract(t *testing.T) {
	root := repoRoot(t)
	gov := mustLoadGovernance(t, root)
	if err := ValidateGovernance(gov); err != nil {
		t.Fatalf("governance validation failed: %v", err)
	}
	dep := mustLoadDeployment(t, root)
	if err := ValidateDeployment(dep); err != nil {
		t.Fatalf("deployment validation failed: %v", err)
	}
	unavailVal, _ := astConstValue(t, filepath.Join(root, "internal", "aquarun", "auto.go"), "DefaultUnavailableExitCode")
	if unavailVal != strconv.Itoa(dep.CompositeActionContract.DefaultUnavailableExitCode) {
		t.Fatalf("auto.go DefaultUnavailableExitCode=%s want %d", unavailVal, dep.CompositeActionContract.DefaultUnavailableExitCode)
	}
	busyExitVal := astAssignedIntField(t, filepath.Join(root, "internal", "aquarun", "ghrunner_lifecycle.go"), "busyFailure", "ExitCode")
	expectedExitCodes := map[string]bool{
		"0":         true,
		"1":         true,
		"2":         true,
		busyExitVal: true,
		unavailVal:  true,
		"124":       true,
		"130":       true,
	}
	for code := range expectedExitCodes {
		if strings.TrimSpace(gov.ExitCodeContracts[code]) == "" {
			t.Fatalf("governance.json exit_code_contracts missing code %s", code)
		}
	}
	for code := range gov.ExitCodeContracts {
		if !expectedExitCodes[code] {
			t.Fatalf("governance.json exit_code_contracts declares unimplemented exit code %q", code)
		}
	}

	cliCases := primarySwitchCaseStrings(t, filepath.Join(root, "internal", "aquarun", "cli.go"), "Main")
	runnerCases := primarySwitchCaseStrings(t, filepath.Join(root, "internal", "aquarun", "ghrunner_cli.go"), "RunGHRunner")
	cliDeclared := map[string]bool{}
	for _, sub := range gov.CLISubcommands {
		cliDeclared[sub] = true
		if !cliCases[sub] {
			t.Fatalf("cli subcommand %q is not implemented in cli.go Main switch", sub)
		}
	}
	for sub := range cliCases {
		if strings.HasPrefix(sub, "-") {
			continue
		}
		if !cliDeclared[sub] {
			t.Fatalf("cli.go Main switch implements undeclared subcommand %q (register in governance.json cli_subcommands)", sub)
		}
	}
	runnerAliases := map[string]bool{"ls": true, "rm": true, "help": true}
	runnerDeclared := map[string]bool{}
	for _, sub := range gov.RunnerSubcommands {
		runnerDeclared[sub] = true
		if !runnerCases[sub] {
			t.Fatalf("runner subcommand %q is not implemented in ghrunner_cli.go RunGHRunner switch", sub)
		}
	}
	for sub := range runnerCases {
		if strings.HasPrefix(sub, "-") || runnerAliases[sub] {
			continue
		}
		if !runnerDeclared[sub] {
			t.Fatalf("ghrunner_cli.go RunGHRunner switch implements undeclared subcommand %q (register in governance.json runner_subcommands)", sub)
		}
	}
	cmdRE := regexp.MustCompile(`\baquarun\s+([a-z][a-z0-9-]*)`)
	runnerSubRE := regexp.MustCompile(`^\s+([a-z][a-z0-9-]*)`)
	for _, rel := range []string{"skills/aquarun/SKILL.md", "rules/aquarun.md"} {
		text := mustRead(t, filepath.Join(root, filepath.FromSlash(rel)))
		checkSnippet := func(snippet string) {
			for _, loc := range cmdRE.FindAllStringSubmatchIndex(snippet, -1) {
				token := snippet[loc[2]:loc[3]]
				if token == "runner" {
					rest := snippet[loc[1]:]
					subMatch := runnerSubRE.FindStringSubmatch(rest)
					if len(subMatch) < 2 {
						continue
					}
					sub := subMatch[1]
					if !runnerCases[sub] {
						t.Fatalf("%s references undeclared runner subcommand %q", rel, sub)
					}
					continue
				}
				if !cliCases[token] {
					t.Fatalf("%s references undeclared CLI subcommand %q", rel, token)
				}
			}
		}
		inFence := false
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "```") {
				inFence = !inFence
				continue
			}
			if inFence {
				checkSnippet(line)
				continue
			}
			parts := strings.Split(line, "`")
			for i := 1; i < len(parts); i += 2 {
				checkSnippet(parts[i])
			}
		}
	}
}

func TestArchitectureValidatorsRejectInvalidSpecs(t *testing.T) {
	tmp := t.TempDir()
	unknownPath := filepath.Join(tmp, "unknown.json")
	if err := os.WriteFile(unknownPath, []byte(`{"schema_version":"1.0.0","unexpected":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTopology(unknownPath); err == nil {
		t.Fatal("LoadTopology must reject unknown JSON fields")
	}
	trailingPath := filepath.Join(tmp, "trailing.json")
	if err := os.WriteFile(trailingPath, []byte(`{"schema_version":"1.0.0"}{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGovernance(trailingPath); err == nil {
		t.Fatal("LoadGovernance must reject trailing JSON data")
	}

	if err := ValidateTopology(&TopologySpec{
		SchemaVersion: "1.0.0",
		TrustZones:    []TrustZone{{ID: "loopback"}},
		Nodes:         []TopologyNode{{ID: "bad", Zone: "loopback", BindHost: "0.0.0.0"}},
	}); err == nil {
		t.Fatal("ValidateTopology must reject non-loopback bind_host in loopback zone")
	}
	if err := ValidateTopology(&TopologySpec{
		SchemaVersion: "1.0.0",
		TrustZones:    []TrustZone{{ID: "host"}},
		Nodes:         []TopologyNode{{ID: "n1", Zone: "host"}},
		Links:         []TopologyLink{{ID: "l1", From: "n1", To: "missing"}},
	}); err == nil {
		t.Fatal("ValidateTopology must reject dangling link target node")
	}
	if err := ValidateTopology(&TopologySpec{
		SchemaVersion:        "1.0.0",
		TrustZones:           []TrustZone{{ID: "external_github"}},
		AllowedExternalHosts: []string{"github.com"},
		Nodes:                []TopologyNode{{ID: "gh", Zone: "external_github", Host: "github.com", Scheme: "http", Port: 80}},
	}); err == nil {
		t.Fatal("ValidateTopology must reject non-HTTPS external_github node")
	}

	if err := ValidateDeployment(&DeploymentSpec{
		SchemaVersion:           "1.0.0",
		Module:                  "example.com/x",
		GoVersion:               "1.24",
		MaxExternalDependencies: 1,
		ForbidReplaceDirectives: true,
		BuildTargets:            []BuildTarget{{Goos: "darwin", Goarch: "arm64", Entrypoint: "./cmd/aquarun"}},
	}); err == nil {
		t.Fatal("ValidateDeployment must reject non-zero max_external_dependencies")
	}
	if err := ValidateDeployment(&DeploymentSpec{
		SchemaVersion:           "1.0.0",
		Module:                  "example.com/x",
		GoVersion:               "1.24",
		MaxExternalDependencies: 0,
		ForbidReplaceDirectives: true,
		BuildTargets:            []BuildTarget{{Goos: "darwin", Goarch: "arm64", CGOEnabled: true, Entrypoint: "./cmd/aquarun"}},
	}); err == nil {
		t.Fatal("ValidateDeployment must reject cgo_enabled true")
	}

	if err := ValidateGovernance(&GovernanceSpec{
		SchemaVersion: "1.0.0",
		HorizonYears:  50,
	}); err == nil {
		t.Fatal("ValidateGovernance must reject horizon_years below 100")
	}
	if err := ValidateGovernance(&GovernanceSpec{
		SchemaVersion: "1.0.0",
		HorizonYears:  100,
		Rules: []GovernanceRule{
			{ID: "R1", Name: "a", EnforcedBy: "TestA"},
			{ID: "R1", Name: "b", EnforcedBy: "TestB"},
		},
	}); err == nil {
		t.Fatal("ValidateGovernance must reject duplicate rule IDs")
	}
}
