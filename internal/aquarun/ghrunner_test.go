package aquarun

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var (
	_ RunnerHost = (*fakeRunnerHost)(nil)
	_ RunnerHost = (*localRunnerHost)(nil)
	_ RunnerHost = (*sshRunnerHost)(nil)
)

type fakeRunCall struct {
	Cmd   string
	Stdin []byte
}

type fakeExtractCall struct {
	Dest string
	Size int
}

type fakeRunnerHost struct {
	mode       string
	user       string
	uid        int
	home       string
	aquaReady  bool
	aquaDetail string

	files     map[string][]byte
	perms     map[string]os.FileMode
	execBins  map[string]bool
	writeErrs map[string]error
	dirs      map[string]bool
	dirPerms  map[string]os.FileMode
	launchd   map[string]LaunchdStatus
	launchdEr map[string]error
	busy      map[string]int
	dirSizes  map[string]int64

	runs             []fakeRunCall
	runFn            func(cmd string, stdin []byte) ([]byte, error)
	readFileFn       func(path string) ([]byte, error)
	launchctlPrintFn func(label string) (LaunchdStatus, error)
	bootstrapFn      func(plistPath string) error
	bootoutFn        func(label, plistPath string) error
	kickstartFn      func(label string) error
	rpcCalls         int
	rpcLog           []string
	extracts         []fakeExtractCall
	extractErr       error
	bootstrapped     []string
	bootouts         []string
	kickstarts       []string
	bootstrapErr     error
	bootoutErr       error
	kickstartErr     error
	globErr          error
	removedAll       []string
}

func newFakeHost(mode, user string, uid int, home string) *fakeRunnerHost {
	return &fakeRunnerHost{
		mode:       mode,
		user:       user,
		uid:        uid,
		home:       home,
		aquaReady:  true,
		aquaDetail: "Aqua session active",
		files:      map[string][]byte{},
		perms:      map[string]os.FileMode{},
		execBins:   map[string]bool{"/usr/local/bin/aquarun": true},
		writeErrs:  map[string]error{},
		dirs:       map[string]bool{},
		dirPerms:   map[string]os.FileMode{},
		launchd:    map[string]LaunchdStatus{},
		launchdEr:  map[string]error{},
		busy:       map[string]int{},
		dirSizes:   map[string]int64{},
	}
}

func (h *fakeRunnerHost) Mode() string { return h.mode }
func (h *fakeRunnerHost) User() string { return h.user }
func (h *fakeRunnerHost) UID() int     { return h.uid }
func (h *fakeRunnerHost) HomeDir() (string, error) {
	if h.home == "" {
		return "", errors.New("no home")
	}
	return h.home, nil
}
func (h *fakeRunnerHost) recordRPC(op string) {
	h.rpcCalls++
	h.rpcLog = append(h.rpcLog, op)
}

func (h *fakeRunnerHost) resetRPC() {
	h.rpcCalls = 0
	h.rpcLog = nil
}

func (h *fakeRunnerHost) AquaSessionReady() (bool, string) {
	h.recordRPC("AquaSessionReady")
	return h.aquaReady, h.aquaDetail
}

func (h *fakeRunnerHost) defaultReadFile(path string) ([]byte, error) {
	raw, ok := h.files[path]
	if !ok {
		return nil, fmt.Errorf("open %s: no such file or directory", path)
	}
	return append([]byte(nil), raw...), nil
}

func (h *fakeRunnerHost) ReadFile(path string) ([]byte, error) {
	h.recordRPC("ReadFile:" + filepath.Base(path))
	if h.readFileFn != nil {
		return h.readFileFn(path)
	}
	return h.defaultReadFile(path)
}

func (h *fakeRunnerHost) WriteFile(path string, data []byte, perm os.FileMode) error {
	h.recordRPC("WriteFile:" + filepath.Base(path))
	if err, ok := h.writeErrs[path]; ok && err != nil {
		return err
	}
	h.files[path] = append([]byte(nil), data...)
	h.perms[path] = perm
	for dir := filepath.Dir(path); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		h.dirs[dir] = true
	}
	return nil
}

func (h *fakeRunnerHost) Remove(path string) error {
	h.recordRPC("Remove:" + filepath.Base(path))
	delete(h.files, path)
	delete(h.perms, path)
	delete(h.execBins, path)
	delete(h.dirs, path)
	return nil
}

func (h *fakeRunnerHost) RemoveAll(path string) error {
	h.recordRPC("RemoveAll:" + filepath.Base(path))
	h.removedAll = append(h.removedAll, path)
	for p := range h.files {
		if p == path || strings.HasPrefix(p, path+"/") {
			delete(h.files, p)
			delete(h.perms, p)
		}
	}
	for p := range h.execBins {
		if p == path || strings.HasPrefix(p, path+"/") {
			delete(h.execBins, p)
		}
	}
	for d := range h.dirs {
		if d == path || strings.HasPrefix(d, path+"/") {
			delete(h.dirs, d)
			delete(h.dirPerms, d)
		}
	}
	return nil
}

func (h *fakeRunnerHost) MkdirAll(path string, perm os.FileMode) error {
	h.recordRPC("MkdirAll:" + filepath.Base(path))
	for dir := path; dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		if !h.dirs[dir] {
			h.dirs[dir] = true
			h.dirPerms[dir] = perm
		}
	}
	h.dirPerms[path] = perm
	return nil
}

func (h *fakeRunnerHost) PathExists(path string) (bool, bool, error) {
	h.recordRPC("PathExists:" + filepath.Base(path))
	if _, ok := h.files[path]; ok {
		return true, false, nil
	}
	if h.execBins[path] {
		return true, false, nil
	}
	if h.dirs[path] {
		return true, true, nil
	}
	return false, false, nil
}

func (h *fakeRunnerHost) Glob(pattern string) ([]string, error) {
	h.recordRPC("Glob:" + filepath.Base(pattern))
	if h.globErr != nil {
		return nil, h.globErr
	}
	var matches []string
	for path := range h.files {
		if ok, err := filepath.Match(pattern, path); err == nil && ok {
			matches = append(matches, path)
		}
	}
	sort.Strings(matches)
	return matches, nil
}

func (h *fakeRunnerHost) Run(shellCmd string, stdin []byte) ([]byte, error) {
	h.recordRPC("Run")
	h.runs = append(h.runs, fakeRunCall{Cmd: shellCmd, Stdin: append([]byte(nil), stdin...)})
	if h.runFn != nil {
		return h.runFn(shellCmd, stdin)
	}
	return []byte("ok"), nil
}

func (h *fakeRunnerHost) ExtractTarGz(tarBytes []byte, destDir string) error {
	h.recordRPC("ExtractTarGz")
	h.extracts = append(h.extracts, fakeExtractCall{Dest: destDir, Size: len(tarBytes)})
	if h.extractErr != nil {
		return h.extractErr
	}
	h.files[filepath.Join(destDir, "bin", "runsvc.sh")] = []byte("#!/bin/bash\n")
	h.files[filepath.Join(destDir, "config.sh")] = []byte("#!/bin/bash\n")
	return nil
}

func (h *fakeRunnerHost) defaultLaunchctlPrint(label string) (LaunchdStatus, error) {
	if err, ok := h.launchdEr[label]; ok {
		return LaunchdStatus{}, err
	}
	return h.launchd[label], nil
}

func (h *fakeRunnerHost) LaunchctlPrint(label string) (LaunchdStatus, error) {
	h.recordRPC("LaunchctlPrint:" + label)
	if h.launchctlPrintFn != nil {
		return h.launchctlPrintFn(label)
	}
	return h.defaultLaunchctlPrint(label)
}

func (h *fakeRunnerHost) defaultLaunchctlBootstrap(plistPath string) error {
	h.bootstrapped = append(h.bootstrapped, plistPath)
	if h.bootstrapErr != nil {
		return h.bootstrapErr
	}
	label := "local.aquarun.runner.unknown"
	if raw, ok := h.files[plistPath]; ok {
		if parsed, err := parsePlistXML(raw); err == nil {
			if dict, ok := parsed.(map[string]any); ok {
				if l, ok := dict["Label"].(string); ok && l != "" {
					label = l
				}
			}
		}
	}
	h.launchd[label] = LaunchdStatus{Loaded: true, PID: 4242, State: "running"}
	return nil
}

func (h *fakeRunnerHost) LaunchctlBootstrap(plistPath string) error {
	h.recordRPC("LaunchctlBootstrap:" + filepath.Base(plistPath))
	if h.bootstrapFn != nil {
		return h.bootstrapFn(plistPath)
	}
	return h.defaultLaunchctlBootstrap(plistPath)
}

func (h *fakeRunnerHost) defaultLaunchctlBootout(label, plistPath string) error {
	h.bootouts = append(h.bootouts, label)
	if h.bootoutErr != nil {
		return h.bootoutErr
	}
	if status, ok := h.launchd[label]; ok {
		status.Loaded = false
		status.PID = 0
		status.State = "not running"
		h.launchd[label] = status
	}
	id := strings.TrimPrefix(label, RunnerLabelPrefix)
	for dir := range h.busy {
		if filepath.Base(dir) == id {
			delete(h.busy, dir)
		}
	}
	return nil
}

func (h *fakeRunnerHost) LaunchctlBootout(label, plistPath string) error {
	h.recordRPC("LaunchctlBootout:" + label)
	if h.bootoutFn != nil {
		return h.bootoutFn(label, plistPath)
	}
	return h.defaultLaunchctlBootout(label, plistPath)
}

func (h *fakeRunnerHost) LaunchctlKickstart(label string) error {
	h.recordRPC("LaunchctlKickstart:" + label)
	if h.kickstartFn != nil {
		return h.kickstartFn(label)
	}
	h.kickstarts = append(h.kickstarts, label)
	if h.kickstartErr != nil {
		return h.kickstartErr
	}
	h.launchd[label] = LaunchdStatus{Loaded: true, PID: 4242, State: "running"}
	return nil
}

func (h *fakeRunnerHost) DetectBusyWorker(runnerDir string) (int, bool) {
	h.recordRPC("DetectBusyWorker")
	if pid := h.busy[filepath.Clean(runnerDir)]; pid > 0 {
		return pid, true
	}
	return 0, false
}

func (h *fakeRunnerHost) DirSizeBytes(path string) int64 {
	return h.dirSizes[filepath.Clean(path)]
}

func (h *fakeRunnerHost) FileSizeBytes(path string) int64 {
	if raw, ok := h.files[path]; ok {
		return int64(len(raw))
	}
	return h.dirSizes[filepath.Clean(path)]
}

func (h *fakeRunnerHost) FilePerm(path string) (os.FileMode, bool) {
	if perm, ok := h.perms[path]; ok {
		return perm, true
	}
	if h.execBins[path] {
		return 0o755, true
	}
	return 0, false
}

func (h *fakeRunnerHost) hasFile(path string) bool {
	_, ok := h.files[path]
	return ok
}

func (h *fakeRunnerHost) hasDir(path string) bool {
	return h.dirs[path]
}

func newFakeManager(t *testing.T, hosts map[string]*fakeRunnerHost, gh *GitHubClient) (*RunnerManager, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "missing-config.json")
	if gh == nil {
		gh = &GitHubClient{GHTokenFn: func(string) (string, error) {
			return "", errors.New("no github token")
		}}
	}
	mgr := &RunnerManager{
		ConfigPath: cfgPath,
		Config:     DefaultConfig(),
		Actor:      "tester",
		AquarunBin: "/usr/local/bin/aquarun",
		GitHub:     gh,
		EventsPath: filepath.Join(t.TempDir(), "runner-events.jsonl"),
		CacheDir:   t.TempDir(),
		GOARCH:     "arm64",
		GOOS:       "darwin",
		PMSetFn: func() (string, error) {
			return "AC Power:\n sleep 0\nBattery Power:\n sleep 10\n", nil
		},
		DiskFreeFn: func(string) (uint64, error) { return 200 << 30, nil },
		Now:        func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
		HostFactory: func(mode string) (RunnerHost, error) {
			h, ok := hosts[mode]
			if !ok || h == nil {
				return nil, fmt.Errorf("%s host unavailable", mode)
			}
			return h, nil
		},
	}
	return mgr, cfgPath
}

func clearPassthroughEnv(t *testing.T) {
	t.Helper()
	for _, key := range passthroughEnvKeys {
		t.Setenv(key, "")
	}
}

func envLookupNone(string) string { return "" }

func makeRunnerTarGz(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := []struct {
		name    string
		content string
	}{
		{"bin/runsvc.sh", "#!/bin/bash\n"},
		{"config.sh", "#!/bin/bash\n"},
	}
	for _, f := range files {
		hdr := &tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.content))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newRunnerReleaseServer(t *testing.T, tarBytes []byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	sha := sha256Hex(tarBytes)
	var downloads atomic.Int32
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/repos/actions/runner/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		assetName := "actions-runner-osx-arm64-2.999.0.tar.gz"
		payload := map[string]any{
			"tag_name": "v2.999.0",
			"body":     "see checksums below",
			"assets": []map[string]any{{
				"name":                 assetName,
				"browser_download_url": srv.URL + "/download/" + assetName,
				"digest":               "sha256:" + sha,
				"size":                 len(tarBytes),
			}},
		}
		raw, _ := json.Marshal(payload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("/repos/actions/runner/releases/tags/v2.999.0", func(w http.ResponseWriter, r *http.Request) {
		assetName := "actions-runner-osx-arm64-2.999.0.tar.gz"
		body := fmt.Sprintf("macOS checksums:\n%s  %s\n", sha, assetName)
		payload := map[string]any{
			"tag_name": "v2.999.0",
			"body":     body,
			"assets": []map[string]any{{
				"name":                 assetName,
				"browser_download_url": srv.URL + "/download/" + assetName,
				"digest":               "",
				"size":                 len(tarBytes),
			}},
		}
		raw, _ := json.Marshal(payload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("/download/", func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		_, _ = w.Write(tarBytes)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &downloads
}

func TestResolveDefaultRunnerMode(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "missing.json")
	existing := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(existing, []byte(`{"user":"e2e"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		cfgPath  string
		envUser  string
		flagUser string
		flagMode string
		want     string
		wantErr  bool
	}{
		{"unconfigured defaults host", missing, "", "", "", RunnerModeHost, false},
		{"config file selects offscreen", existing, "", "", "", RunnerModeOffscreen, false},
		{"env user selects offscreen", missing, "e2e", "", "", RunnerModeOffscreen, false},
		{"flag user selects offscreen", missing, "", "e2e", "", RunnerModeOffscreen, false},
		{"explicit host override", existing, "e2e", "", RunnerModeHost, RunnerModeHost, false},
		{"explicit offscreen override", missing, "", "", RunnerModeOffscreen, RunnerModeOffscreen, false},
		{"invalid explicit mode", missing, "", "", "hybrid", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveDefaultRunnerMode(tc.cfgPath, tc.envUser, tc.flagUser, tc.flagMode)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got mode=%q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("mode=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidateRunnerIDAndSanitize(t *testing.T) {
	valid := []string{"a", "my-runner", "a.b_c-1", strings.Repeat("a", 49)}
	for _, id := range valid {
		if err := ValidateRunnerID(id); err != nil {
			t.Fatalf("expected %q valid, got %v", id, err)
		}
	}
	invalid := []string{"", "-abc", "ABC", "a/b", "a b", "a..b", "..", ".", strings.Repeat("a", 50), "a\tb"}
	for _, id := range invalid {
		if err := ValidateRunnerID(id); err == nil {
			t.Fatalf("expected %q invalid", id)
		}
	}
	sanitizeCases := map[string]string{
		"My Repo!!":    "my-repo",
		"  Foo/Bar  ":  "foo-bar",
		"":             "runner",
		"...":          "runner",
		"a..b":         "a.b",
		"---abc---":    "abc",
		"Owner_1.test": "owner_1.test",
	}
	for raw, want := range sanitizeCases {
		got := SanitizeRunnerID(raw)
		if got != want {
			t.Fatalf("SanitizeRunnerID(%q)=%q, want %q", raw, got, want)
		}
		if err := ValidateRunnerID(got); err != nil {
			t.Fatalf("sanitized id %q invalid: %v", got, err)
		}
	}
	long := SanitizeRunnerID(strings.Repeat("A", 120))
	if len(long) > 49 || ValidateRunnerID(long) != nil {
		t.Fatalf("long sanitized id invalid: %q", long)
	}
}

func TestValidateRunnerDir(t *testing.T) {
	home := "/Users/e2e"
	allowed := []string{
		"/Users/e2e/.local/share/aquarun/runners/demo",
		"/opt/aquarun/runners/demo",
		"/Users/e2e/runner",
	}
	for _, dir := range allowed {
		if err := ValidateRunnerDir(dir, home); err != nil {
			t.Fatalf("expected %q allowed, got %v", dir, err)
		}
	}
	rejected := []string{
		"", "relative/path", "/", "/Users", "/System", "/Applications", "/Library", "/tmp", "/var",
		home, "/Users/other", "/Users/e2e/../other", "/opt", "/private/tmp", "/private/var",
	}
	for _, dir := range rejected {
		if err := ValidateRunnerDir(dir, home); err == nil {
			t.Fatalf("expected %q rejected", dir)
		}
	}
}

func TestParseDotRunnerConfigStripsBOM(t *testing.T) {
	raw := append([]byte{0xef, 0xbb, 0xbf}, []byte(`{
	  "agentId": 123,
	  "agentName": "mac-mini-1",
	  "poolId": 7,
	  "poolName": "Default",
	  "serverUrl": "https://pipelines.actions.githubusercontent.com/abc",
	  "gitHubUrl": "https://github.com/acme/repo",
	  "workFolder": "_work"
	}`)...)
	dot, err := ParseDotRunnerConfig(raw)
	if err != nil {
		t.Fatalf("parse .runner with BOM: %v", err)
	}
	if dot.AgentID != "123" || dot.AgentName != "mac-mini-1" || dot.PoolID != "7" || dot.PoolName != "Default" {
		t.Fatalf("unexpected ids/names: %+v", dot)
	}
	if dot.ServerURL != "https://pipelines.actions.githubusercontent.com/abc" || dot.GitHubURL != "https://github.com/acme/repo" || dot.WorkFolder != "_work" {
		t.Fatalf("unexpected urls/workFolder: %+v", dot)
	}
	if _, err := ParseDotRunnerConfig([]byte("not json")); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
	if _, err := ParseDotRunnerConfig([]byte{0xef, 0xbb, 0xbf}); err == nil {
		t.Fatal("expected error for empty .runner")
	}
}

func TestRunnerEventsRingCapAndRedaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit", "runner-events.jsonl")
	for i := 1; i <= 205; i++ {
		ev := RunnerEvent{
			Time:     "2026-01-02T03:04:05Z",
			Actor:    "tester",
			Action:   "add",
			RunnerID: fmt.Sprintf("r%d", i),
			Status:   "running_idle",
		}
		if err := AppendRunnerEvent(path, ev); err != nil {
			t.Fatalf("append event %d: %v", i, err)
		}
	}
	events, err := ReadRunnerEvents(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != RunnerEventLimit {
		t.Fatalf("expected %d retained events, got %d", RunnerEventLimit, len(events))
	}
	if events[0].RunnerID != "r6" || events[len(events)-1].RunnerID != "r205" {
		t.Fatalf("unexpected ring window: first=%q last=%q", events[0].RunnerID, events[len(events)-1].RunnerID)
	}
	tail, err := ReadRunnerEvents(path, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail) != 5 || tail[0].RunnerID != "r201" || tail[4].RunnerID != "r205" {
		t.Fatalf("unexpected limited window: %+v", tail)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 event log, got %o", perm)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(raw), "\n"); lines != RunnerEventLimit {
		t.Fatalf("expected %d JSONL lines, got %d", RunnerEventLimit, lines)
	}

	secretMsg := "failed token=ghp_1234567890abcdef1234567890abcdef1234 AQUARUN_RUNNER_TOKEN=supersecret GITHUB_TOKEN=abc123"
	if err := AppendRunnerEvent(path, RunnerEvent{Action: "add", RunnerID: "secret", Message: secretMsg}); err != nil {
		t.Fatal(err)
	}
	all, err := ReadRunnerEvents(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("expected one event, got %d", len(all))
	}
	msg := all[0].Message
	for _, forbidden := range []string{"ghp_123", "supersecret", "abc123"} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("event message leaked secret %q: %s", forbidden, msg)
		}
	}
	if !strings.Contains(msg, "[REDACTED]") {
		t.Fatalf("expected redaction marker in %q", msg)
	}
	none, err := ReadRunnerEvents(filepath.Join(t.TempDir(), "missing.jsonl"), 10)
	if err != nil || len(none) != 0 {
		t.Fatalf("expected empty events for missing file, got %v err=%v", none, err)
	}
}

func TestParseGitHubRunnerURLVariants(t *testing.T) {
	repo, err := ParseGitHubRunnerURL("https://github.com/Owner/Repo")
	if err != nil {
		t.Fatal(err)
	}
	if repo.Kind != "repo" || repo.Host != "github.com" || repo.Owner != "Owner" || repo.Repo != "Repo" {
		t.Fatalf("unexpected repo target: %+v", repo)
	}
	if repo.URL != "https://github.com/Owner/Repo" || repo.WebBase != "https://github.com" || repo.APIBase != "https://api.github.com" {
		t.Fatalf("unexpected repo urls: %+v", repo)
	}
	if repo.DefaultID != "repo" {
		t.Fatalf("unexpected default id %q", repo.DefaultID)
	}
	if repo.RegistrationTokenEndpoint() != "https://api.github.com/repos/Owner/Repo/actions/runners/registration-token" {
		t.Fatalf("unexpected registration endpoint: %s", repo.RegistrationTokenEndpoint())
	}
	if repo.RemoveTokenEndpoint() != "https://api.github.com/repos/Owner/Repo/actions/runners/remove-token" {
		t.Fatalf("unexpected remove endpoint: %s", repo.RemoveTokenEndpoint())
	}
	if repo.NewRunnerWebURL() != "https://github.com/Owner/Repo/settings/actions/runners/new" {
		t.Fatalf("unexpected new runner url: %s", repo.NewRunnerWebURL())
	}

	gitRepo, err := ParseGitHubRunnerURL("https://github.com/owner/repo.git/")
	if err != nil {
		t.Fatal(err)
	}
	if gitRepo.Repo != "repo" || gitRepo.URL != "https://github.com/owner/repo" {
		t.Fatalf("expected .git and trailing slash normalized: %+v", gitRepo)
	}

	org, err := ParseGitHubRunnerURL("https://github.com/MyOrg")
	if err != nil {
		t.Fatal(err)
	}
	if org.Kind != "org" || org.Owner != "MyOrg" || org.DefaultID != "myorg" {
		t.Fatalf("unexpected org target: %+v", org)
	}
	if org.RegistrationTokenEndpoint() != "https://api.github.com/orgs/MyOrg/actions/runners/registration-token" {
		t.Fatalf("unexpected org registration endpoint: %s", org.RegistrationTokenEndpoint())
	}
	if org.NewRunnerWebURL() != "https://github.com/MyOrg/settings/actions/runners/new" {
		t.Fatalf("unexpected org new runner url: %s", org.NewRunnerWebURL())
	}

	ent, err := ParseGitHubRunnerURL("https://github.com/enterprises/acme")
	if err != nil {
		t.Fatal(err)
	}
	if ent.Kind != "enterprise" || ent.Enterprise != "acme" || ent.DefaultID != "acme" {
		t.Fatalf("unexpected enterprise target: %+v", ent)
	}
	if ent.RegistrationTokenEndpoint() != "https://api.github.com/enterprises/acme/actions/runners/registration-token" {
		t.Fatalf("unexpected enterprise registration endpoint: %s", ent.RegistrationTokenEndpoint())
	}
	if ent.RemoveTokenEndpoint() != "https://api.github.com/enterprises/acme/actions/runners/remove-token" {
		t.Fatalf("unexpected enterprise remove endpoint: %s", ent.RemoveTokenEndpoint())
	}
	if ent.NewRunnerWebURL() != "https://github.com/enterprises/acme/settings/actions/runners/new" {
		t.Fatalf("unexpected enterprise new runner url: %s", ent.NewRunnerWebURL())
	}

	ghes, err := ParseGitHubRunnerURL("https://ghe.example.com/acme/demo")
	if err != nil {
		t.Fatal(err)
	}
	if ghes.APIBase != "https://ghe.example.com/api/v3" || ghes.URL != "https://ghe.example.com/acme/demo" {
		t.Fatalf("unexpected GHES target: %+v", ghes)
	}
	if ghes.RegistrationTokenEndpoint() != "https://ghe.example.com/api/v3/repos/acme/demo/actions/runners/registration-token" {
		t.Fatalf("unexpected GHES endpoint: %s", ghes.RegistrationTokenEndpoint())
	}
	if ghes.NewRunnerWebURL() != "https://ghe.example.com/acme/demo/settings/actions/runners/new" {
		t.Fatalf("unexpected GHES web url: %s", ghes.NewRunnerWebURL())
	}

	invalid := []string{
		"",
		"github.com/a/b",
		"ftp://github.com/a/b",
		"http://github.com/a/b",
		"https://github.com",
		"https://github.com/a/b/c",
		"https://github.com/a/b?x=1",
		"https://github.com/a/..",
		"https://github.com/a//b",
		"https://user@github.com/a/b",
		"https://github.com/enterprises",
		"https://github.com/a/re po",
	}
	for _, raw := range invalid {
		if got, err := ParseGitHubRunnerURL(raw); err == nil {
			t.Fatalf("expected error for %q, got %+v", raw, got)
		}
	}
}

func TestResolveRunnerReleaseDigestAndBodyFallback(t *testing.T) {
	tarBytes := makeRunnerTarGz(t)
	shaARM := sha256Hex(tarBytes)
	shaX64 := sha256Hex([]byte("x64-fixture"))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON := func(payload any) {
			w.Header().Set("Content-Type", "application/json")
			raw, _ := json.Marshal(payload)
			_, _ = w.Write(raw)
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if got := r.Header.Get("Authorization"); got != "Bearer fixture-gh-token" {
				t.Errorf("unexpected release Authorization header: %q", got)
			}
		}
		switch r.URL.Path {
		case "/api/repos/actions/runner/releases/latest", "/api/repos/actions/runner/releases/tags/v2.999.0":
			writeJSON(map[string]any{
				"tag_name": "v2.999.0",
				"body":     fmt.Sprintf("checksums:\n%s  actions-runner-osx-x64-2.999.0.tar.gz\n", shaX64),
				"assets": []map[string]any{
					{"name": "actions-runner-osx-arm64-2.999.0.tar.gz", "browser_download_url": srv.URL + "/arm", "digest": "sha256:" + shaARM},
					{"name": "actions-runner-osx-x64-2.999.0.tar.gz", "browser_download_url": srv.URL + "/x64", "digest": ""},
				},
			})
		case "/no-checksum/repos/actions/runner/releases/latest":
			writeJSON(map[string]any{
				"tag_name": "v2.999.0",
				"body":     "no checksum here",
				"assets":   []map[string]any{{"name": "actions-runner-osx-arm64-2.999.0.tar.gz", "browser_download_url": "https://example.invalid/a", "digest": ""}},
			})
		case "/wrong-arch/repos/actions/runner/releases/latest":
			writeJSON(map[string]any{
				"tag_name": "v2.999.0",
				"assets":   []map[string]any{{"name": "actions-runner-linux-x64-2.999.0.tar.gz", "browser_download_url": "https://example.invalid/a", "digest": "sha256:" + shaARM}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ghTokenFn := func(host string) (string, error) {
		if host != "github.com" {
			return "", fmt.Errorf("unexpected token host %s", host)
		}
		return "fixture-gh-token", nil
	}
	client := &GitHubClient{HTTPClient: srv.Client(), RunnerReleasesAPIBase: srv.URL + "/api", GHTokenFn: ghTokenFn}
	arm, err := client.ResolveRunnerRelease("", "arm64")
	if err != nil {
		t.Fatalf("resolve latest arm64: %v", err)
	}
	if arm.Name != "actions-runner-osx-arm64-2.999.0.tar.gz" || arm.SHA256 != shaARM || arm.Version != "v2.999.0" || arm.GOArch != "arm64" {
		t.Fatalf("unexpected arm64 asset: %+v", arm)
	}
	if arm.URL != srv.URL+"/arm" {
		t.Fatalf("unexpected arm64 url: %+v", arm)
	}
	tagAsset, err := client.ResolveRunnerRelease("2.999.0", "arm64")
	if err != nil {
		t.Fatalf("resolve tag arm64: %v", err)
	}
	if tagAsset.SHA256 != shaARM || tagAsset.URL != srv.URL+"/arm" {
		t.Fatalf("unexpected tag asset: %+v", tagAsset)
	}
	x64, err := client.ResolveRunnerRelease("2.999.0", "amd64")
	if err != nil {
		t.Fatalf("resolve body-fallback amd64: %v", err)
	}
	if x64.Name != "actions-runner-osx-x64-2.999.0.tar.gz" || x64.SHA256 != shaX64 || x64.GOArch != "amd64" {
		t.Fatalf("unexpected amd64 asset: %+v", x64)
	}
	if _, err := client.ResolveRunnerRelease("", "riscv64"); err == nil {
		t.Fatal("expected unsupported architecture error")
	}
	noChecksumClient := &GitHubClient{HTTPClient: srv.Client(), RunnerReleasesAPIBase: srv.URL + "/no-checksum", GHTokenFn: ghTokenFn}
	if _, err := noChecksumClient.ResolveRunnerRelease("", "arm64"); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("expected missing checksum error, got %v", err)
	}
	wrongArchClient := &GitHubClient{HTTPClient: srv.Client(), RunnerReleasesAPIBase: srv.URL + "/wrong-arch", GHTokenFn: ghTokenFn}
	if _, err := wrongArchClient.ResolveRunnerRelease("", "arm64"); err == nil || !strings.Contains(err.Error(), "no asset") {
		t.Fatalf("expected missing asset error, got %v", err)
	}
}

func TestDownloadAndVerifyRunnerCacheAndCorruption(t *testing.T) {
	tarBytes := makeRunnerTarGz(t)
	sha := sha256Hex(tarBytes)
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download/actions-runner-osx-arm64-2.999.0.tar.gz":
			downloads.Add(1)
			_, _ = w.Write(tarBytes)
		case "/download/missing.tar.gz":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := &GitHubClient{HTTPClient: srv.Client()}
	asset := RunnerReleaseAsset{
		Version: "v2.999.0",
		Name:    "actions-runner-osx-arm64-2.999.0.tar.gz",
		URL:     srv.URL + "/download/actions-runner-osx-arm64-2.999.0.tar.gz",
		SHA256:  sha,
		GOArch:  "arm64",
	}
	cacheDir := filepath.Join(t.TempDir(), "cache")
	cachePath, data, err := client.DownloadAndVerifyRunner(cacheDir, asset)
	if err != nil {
		t.Fatalf("first download: %v", err)
	}
	if cachePath != filepath.Join(cacheDir, asset.Name) || !bytes.Equal(data, tarBytes) {
		t.Fatalf("unexpected cache path/data: %s", cachePath)
	}
	if downloads.Load() != 1 {
		t.Fatalf("expected 1 download, got %d", downloads.Load())
	}
	if _, data2, err := client.DownloadAndVerifyRunner(cacheDir, asset); err != nil || !bytes.Equal(data2, tarBytes) {
		t.Fatalf("cache hit failed: %v", err)
	}
	if downloads.Load() != 1 {
		t.Fatalf("expected cache hit without new download, got %d", downloads.Load())
	}
	if err := os.WriteFile(cachePath, []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, data3, err := client.DownloadAndVerifyRunner(cacheDir, asset); err != nil || !bytes.Equal(data3, tarBytes) {
		t.Fatalf("corrupt cache redownload failed: %v", err)
	}
	if downloads.Load() != 2 {
		t.Fatalf("expected redownload after corruption, got %d", downloads.Load())
	}
	onDisk, err := os.ReadFile(cachePath)
	if err != nil || !bytes.Equal(onDisk, tarBytes) {
		t.Fatalf("cache file not repaired: err=%v", err)
	}

	badAsset := asset
	badAsset.SHA256 = strings.Repeat("0", 64)
	badCacheDir := filepath.Join(t.TempDir(), "bad-cache")
	if _, _, err := client.DownloadAndVerifyRunner(badCacheDir, badAsset); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA mismatch error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(badCacheDir, asset.Name)); !os.IsNotExist(statErr) {
		t.Fatalf("mismatched download must not be cached, stat err=%v", statErr)
	}
	traversal := asset
	traversal.Name = "../evil.tar.gz"
	if _, _, err := client.DownloadAndVerifyRunner(t.TempDir(), traversal); err == nil {
		t.Fatal("expected traversal filename rejection")
	}
	notFound := RunnerReleaseAsset{
		Version: "v2.999.0",
		Name:    "actions-runner-osx-arm64-2.998.0.tar.gz",
		URL:     srv.URL + "/download/missing.tar.gz",
		SHA256:  sha,
	}
	if _, _, err := client.DownloadAndVerifyRunner(t.TempDir(), notFound); err == nil {
		t.Fatal("expected HTTP 404 error")
	}
}

func TestResolveRunnerTokenPriorityAndAutoMint(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer gh-api-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"bad credentials"}`))
			t.Errorf("unexpected Authorization header: %q", got)
			return
		}
		switch r.URL.Path {
		case "/api/v3/repos/owner/repo/actions/runners/registration-token":
			_, _ = w.Write([]byte(`{"token":"minted-registration-token"}`))
		case "/api/v3/repos/owner/repo/actions/runners/remove-token":
			_, _ = w.Write([]byte(`{"token":"minted-remove-token"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	target, err := ParseGitHubRunnerURL(srv.URL + "/owner/repo")
	if err != nil {
		t.Fatalf("parse loopback target: %v", err)
	}
	if target.APIBase != srv.URL+"/api/v3" {
		t.Fatalf("unexpected API base %q", target.APIBase)
	}
	client := &GitHubClient{
		HTTPClient: srv.Client(),
		GHTokenFn: func(host string) (string, error) {
			if host != target.Host {
				return "", fmt.Errorf("unexpected host %s", host)
			}
			return "gh-api-token", nil
		},
	}

	tok, src, err := client.ResolveRunnerToken(target, "registration", TokenOptions{
		FromStdin: true,
		Stdin:     strings.NewReader("stdin-token-value\n"),
		Token:     "flag-token-value",
		Getenv:    func(string) string { return "env-token-value" },
	})
	if err != nil || tok != "stdin-token-value" || src != "stdin" {
		t.Fatalf("stdin priority failed: tok=%q src=%q err=%v", tok, src, err)
	}
	tok, src, err = client.ResolveRunnerToken(target, "registration", TokenOptions{
		Token:  "flag-token-value",
		Getenv: func(string) string { return "env-token-value" },
	})
	if err != nil || tok != "env-token-value" || src != "env:AQUARUN_RUNNER_TOKEN" {
		t.Fatalf("env priority failed: tok=%q src=%q err=%v", tok, src, err)
	}
	tok, src, err = client.ResolveRunnerToken(target, "registration", TokenOptions{
		Token:  "flag-token-value",
		Getenv: envLookupNone,
	})
	if err != nil || tok != "flag-token-value" || src != "flag:--token" {
		t.Fatalf("flag priority failed: tok=%q src=%q err=%v", tok, src, err)
	}
	tok, src, err = client.ResolveRunnerToken(target, "registration", TokenOptions{Getenv: envLookupNone})
	if err != nil || tok != "minted-registration-token" || src != "github_api" {
		t.Fatalf("auto registration mint failed: tok=%q src=%q err=%v", tok, src, err)
	}
	tok, src, err = client.ResolveRunnerToken(target, "remove", TokenOptions{Getenv: envLookupNone})
	if err != nil || tok != "minted-remove-token" || src != "github_api" {
		t.Fatalf("auto remove mint failed: tok=%q src=%q err=%v", tok, src, err)
	}
	if _, _, err := client.ResolveRunnerToken(target, "bogus", TokenOptions{Getenv: envLookupNone}); err == nil {
		t.Fatal("expected error for unknown token kind")
	}

	badClient := &GitHubClient{
		HTTPClient: srv.Client(),
		GHTokenFn: func(string) (string, error) {
			return "", errors.New("no gh credentials")
		},
	}
	if _, _, err := badClient.ResolveRunnerToken(target, "registration", TokenOptions{Getenv: envLookupNone}); err == nil {
		t.Fatal("expected auto-token error without gh credentials")
	}

	probe := client.ProbeAuthReadiness(target)
	if !probe.Ready || probe.Host != target.Host || probe.Source != "token_provider" {
		t.Fatalf("unexpected auth probe: %+v", probe)
	}
	probeJSON, _ := json.Marshal(probe)
	if strings.Contains(string(probeJSON), "gh-api-token") {
		t.Fatalf("auth probe leaked credential: %s", probeJSON)
	}
	failedProbe := badClient.ProbeAuthReadiness(target)
	if failedProbe.Ready || failedProbe.Detail == "" {
		t.Fatalf("expected unready probe with detail, got %+v", failedProbe)
	}
}

func TestBuildRunnerPlistRoundTrip(t *testing.T) {
	clearPassthroughEnv(t)
	t.Setenv("HTTP_PROXY", "http://proxy.local:8080")
	home := t.TempDir()
	runnerDir := filepath.Join(home, ".local", "share", "aquarun", "runners", "demo")
	spec := RunnerPlistSpec{
		ID:          "demo",
		RunnerDir:   runnerDir,
		HomeDir:     home,
		SessionType: "Aqua",
		ExtraPaths:  []string{"/opt/custom/bin", "~/tools/bin"},
		Env: map[string]string{
			"FOO": "bar",
			"AAA": "first",
			"XML": "<x&y>",
		},
	}
	plist := BuildRunnerLaunchAgentPlist(spec)
	if !bytes.Equal(plist, BuildRunnerLaunchAgentPlist(spec)) {
		t.Fatal("plist output is not deterministic")
	}
	parsed, err := parsePlistXML(plist)
	if err != nil {
		t.Fatalf("parse generated plist: %v\n%s", err, plist)
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		t.Fatalf("expected plist dict, got %T", parsed)
	}
	if dict["Label"] != "local.aquarun.runner.demo" {
		t.Fatalf("unexpected Label: %v", dict["Label"])
	}
	if dict["LimitLoadToSessionType"] != "Aqua" {
		t.Fatalf("unexpected session type: %v", dict["LimitLoadToSessionType"])
	}
	if dict["ProcessType"] != "Interactive" {
		t.Fatalf("unexpected ProcessType: %v", dict["ProcessType"])
	}
	if dict["WorkingDirectory"] != runnerDir {
		t.Fatalf("unexpected WorkingDirectory: %v", dict["WorkingDirectory"])
	}
	prog, ok := dict["ProgramArguments"].([]any)
	if !ok || len(prog) != 1 || prog[0] != filepath.Join(runnerDir, "runsvc.sh") {
		t.Fatalf("unexpected ProgramArguments: %v", dict["ProgramArguments"])
	}
	if dict["RunAtLoad"] != true {
		t.Fatalf("expected RunAtLoad true, got %v", dict["RunAtLoad"])
	}
	keepAlive, ok := dict["KeepAlive"].(map[string]any)
	if !ok || keepAlive["SuccessfulExit"] != false {
		t.Fatalf("unexpected KeepAlive: %v", dict["KeepAlive"])
	}
	if dict["ThrottleInterval"] != int64(10) {
		t.Fatalf("unexpected ThrottleInterval: %v", dict["ThrottleInterval"])
	}
	if dict["ExitTimeOut"] != int64(120) {
		t.Fatalf("unexpected ExitTimeOut: %v", dict["ExitTimeOut"])
	}
	envMap, ok := dict["EnvironmentVariables"].(map[string]any)
	if !ok {
		t.Fatalf("missing EnvironmentVariables: %v", dict["EnvironmentVariables"])
	}
	pathEnv, _ := envMap["PATH"].(string)
	for _, want := range []string{"/opt/custom/bin", filepath.Join(home, "tools/bin"), "/opt/homebrew/bin", "/usr/bin"} {
		if !strings.Contains(pathEnv, want) {
			t.Fatalf("PATH %q missing %q", pathEnv, want)
		}
	}
	if envMap["HOME"] != home || envMap["LANG"] != "en_US.UTF-8" || envMap["LC_ALL"] != "en_US.UTF-8" {
		t.Fatalf("unexpected base env: %v", envMap)
	}
	if envMap["HTTP_PROXY"] != "http://proxy.local:8080" {
		t.Fatalf("expected HTTP_PROXY passthrough, got %v", envMap["HTTP_PROXY"])
	}
	if envMap["FOO"] != "bar" || envMap["AAA"] != "first" || envMap["XML"] != "<x&y>" {
		t.Fatalf("unexpected custom env: %v", envMap)
	}
	outLog := filepath.Join(runnerDir, "_diag", "aquarun-launchd.log")
	if dict["StandardOutPath"] != outLog || dict["StandardErrorPath"] != outLog {
		t.Fatalf("unexpected log paths: %v / %v", dict["StandardOutPath"], dict["StandardErrorPath"])
	}
	rawXML := string(plist)
	idxAAA := strings.Index(rawXML, "<key>AAA</key>")
	idxFOO := strings.Index(rawXML, "<key>FOO</key>")
	idxHOME := strings.Index(rawXML, "<key>HOME</key>")
	if idxAAA < 0 || idxFOO < 0 || idxHOME < 0 || !(idxAAA < idxFOO && idxFOO < idxHOME) {
		t.Fatalf("environment keys are not sorted: AAA=%d FOO=%d HOME=%d", idxAAA, idxFOO, idxHOME)
	}
	background := BuildRunnerLaunchAgentPlist(RunnerPlistSpec{
		ID:          "demo",
		RunnerDir:   runnerDir,
		HomeDir:     home,
		SessionType: "Background",
	})
	bgParsed, err := parsePlistXML(background)
	if err != nil {
		t.Fatalf("parse background plist: %v", err)
	}
	if bgParsed.(map[string]any)["LimitLoadToSessionType"] != "Background" {
		t.Fatalf("expected Background session type, got %v", bgParsed.(map[string]any)["LimitLoadToSessionType"])
	}
}

func TestParseLaunchctlPrint(t *testing.T) {
	running := `gui/501/local.aquarun.runner.demo = {
	active count = 1
	path = /Users/e2e/Library/LaunchAgents/local.aquarun.runner.demo.plist
	state = running
	program = /Users/e2e/.local/share/aquarun/runners/demo/runsvc.sh
	pid = 4321
	last exit code = 0
}`
	st := ParseLaunchctlPrint(running)
	if !st.Loaded || st.PID != 4321 || st.State != "running" || !st.HasLastExit || st.LastExitCode != 0 || !st.Running() {
		t.Fatalf("unexpected running status: %+v", st)
	}
	exited := `gui/501/x = {
	state = exited
	last exit code = (never exited)
}`
	st = ParseLaunchctlPrint(exited)
	if !st.Loaded || st.PID != 0 || st.State != "exited" || st.HasLastExit || st.Running() {
		t.Fatalf("unexpected exited status: %+v", st)
	}
	failed := `gui/501/x = {
	state = exited
	last exit code = 7
}`
	st = ParseLaunchctlPrint(failed)
	if !st.Loaded || !st.HasLastExit || st.LastExitCode != 7 || st.Running() {
		t.Fatalf("unexpected failed status: %+v", st)
	}
	missing := `Could not find service "local.aquarun.runner.demo" in domain for port`
	st = ParseLaunchctlPrint(missing)
	if st.Loaded || st.Running() {
		t.Fatalf("expected not-loaded status, got %+v", st)
	}
}

func TestMergeDotEnv(t *testing.T) {
	existing := "# comment\nFOO=old\nBAR=keep\nFOO=dup\n"
	additions := map[string]string{
		"FOO":     "new",
		"AAA":     "hello world",
		"ZZZ":     "x#y",
		"BAD KEY": "ignored",
	}
	got := MergeDotEnv(existing, additions)
	want := "# comment\nFOO=new\nBAR=keep\nAAA=hello world\nZZZ=x#y\n"
	if got != want {
		t.Fatalf("MergeDotEnv mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if again := MergeDotEnv(got, additions); again != got {
		t.Fatalf("MergeDotEnv not idempotent:\nfirst:  %q\nsecond: %q", got, again)
	}
	if blank := MergeDotEnv("", nil); blank != "" {
		t.Fatalf("expected empty result, got %q", blank)
	}
	if sorted := MergeDotEnv("", map[string]string{"B": "2", "A": "1"}); sorted != "A=1\nB=2\n" {
		t.Fatalf("unexpected sorted additions: %q", sorted)
	}
	if quoted := MergeDotEnv("", map[string]string{"Q": "it's"}); quoted != "Q=it's\n" {
		t.Fatalf("unexpected literal value: %q", quoted)
	}
	if parsed := ParseDotEnv("LOCK_DIR=/Users/Shared/Build Locks\nQUOTED='literal'\n"); parsed["LOCK_DIR"] != "/Users/Shared/Build Locks" || parsed["QUOTED"] != "'literal'" {
		t.Fatalf("ParseDotEnv must preserve Runner.Listener literal values: %+v", parsed)
	}
	if crlf := MergeDotEnv("A=1\r\nB=2\r\n", map[string]string{"A": "9"}); crlf != "A=9\nB=2\n" {
		t.Fatalf("unexpected CRLF merge: %q", crlf)
	}
}

func TestRunnerManagerPlan(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)

	rec, err := mgr.Plan(PlanOptions{})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("plan without url failed: err=%v rec=%+v", err, rec)
	}
	if rec.Mode != RunnerModeHost || rec.User != "e2e" || rec.UID != 501 || !rec.AquaReady || rec.HomeDir != home {
		t.Fatalf("unexpected plan environment: %+v", rec)
	}
	if len(rec.Runners) != 0 || len(rec.PlannedChanges) != 0 {
		t.Fatalf("expected empty plan state: %+v", rec)
	}

	rec, err = mgr.Plan(PlanOptions{URL: "https://github.com/acme/demo", Labels: []string{"macos", "ci"}})
	if err != nil || !rec.OK {
		t.Fatalf("plan with url failed: err=%v rec=%+v", err, rec)
	}
	if rec.RunnerID != "demo" || rec.Target == nil || rec.Target.URL != "https://github.com/acme/demo" {
		t.Fatalf("unexpected plan target: %+v", rec)
	}
	if rec.Auth == nil || rec.Auth.Ready {
		t.Fatalf("expected auth probe not ready, got %+v", rec.Auth)
	}
	if len(rec.PlannedChanges) == 0 {
		t.Fatal("expected planned changes")
	}
	hasCodeDefer, hasStart := false, false
	var plannedKinds []string
	for _, c := range rec.PlannedChanges {
		plannedKinds = append(plannedKinds, c.Kind)
		if c.Kind == "launchd" && c.Action == "defer" {
			hasCodeDefer = true
		}
		if c.Kind == "launchd" && c.Action == "start" {
			hasStart = true
		}
	}
	if hasCodeDefer || !hasStart {
		t.Fatalf("expected immediate launchd start when Aqua ready, got %v", plannedKinds)
	}
	for _, want := range []string{"dir", "runner_package", "github_registration", "plist", "descriptor"} {
		found := false
		for _, k := range plannedKinds {
			if k == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("planned changes missing kind %q: %v", want, plannedKinds)
		}
	}
	authIdx, addIdx := -1, -1
	for i, a := range rec.NextActions {
		if a.ID == "github_auth" {
			authIdx = i
			if a.Kind != "user_auth" {
				t.Fatalf("expected user_auth kind, got %+v", a)
			}
		}
		if a.ID == "runner_add" {
			addIdx = i
			if a.Kind != "agent_auto" {
				t.Fatalf("expected agent_auto kind, got %+v", a)
			}
			if !strings.Contains(a.Command, "--url https://github.com/acme/demo") || !strings.Contains(a.Command, "--id demo") || !strings.Contains(a.Command, "macos,ci") {
				t.Fatalf("unexpected add command: %s", a.Command)
			}
		}
	}
	if authIdx < 0 || addIdx < 0 || authIdx > addIdx {
		t.Fatalf("expected auth action before runner_add, got %+v", rec.NextActions)
	}

	if err := WriteRunnerRecord(host, home, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(home, "demo"), Mode: RunnerModeHost, User: "e2e", SessionType: RunnerSessionAqua, Label: RunnerLabelForID("demo")}); err != nil {
		t.Fatal(err)
	}
	conflict, err := mgr.Plan(PlanOptions{URL: "https://github.com/acme/demo"})
	if err == nil || conflict.OK || conflict.ExitCode != 1 {
		t.Fatalf("expected conflict failure, got rec=%+v err=%v", conflict, err)
	}
	if !strings.Contains(conflict.Error, "already registered") {
		t.Fatalf("unexpected conflict message: %s", conflict.Error)
	}

	hostOff := newFakeHost(RunnerModeOffscreen, "e2e", 502, "/Users/e2e")
	hostOff.aquaReady = false
	hostOff.aquaDetail = "user e2e has no active GUI session"
	hostLocal := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	offMgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: hostLocal, RunnerModeOffscreen: hostOff}, nil)
	offMgr.FlagMode = RunnerModeOffscreen
	rec, err = offMgr.Plan(PlanOptions{URL: "https://github.com/acme/demo2"})
	if err != nil || !rec.OK || rec.Mode != RunnerModeOffscreen || rec.AquaReady {
		t.Fatalf("offscreen plan failed: err=%v rec=%+v", err, rec)
	}
	var connectAction *RunnerAction
	deferSeen := false
	for i := range rec.NextActions {
		if rec.NextActions[i].ID == "connect_aqua" {
			connectAction = &rec.NextActions[i]
		}
	}
	if connectAction == nil || connectAction.Kind != "user_gui" || !strings.Contains(connectAction.Command, "aquarun connect") || !strings.Contains(connectAction.Command, "--wait 0") {
		t.Fatalf("expected connect_aqua next action with --wait 0, got %+v", rec.NextActions)
	}
	for _, c := range rec.PlannedChanges {
		if c.Kind == "launchd" && c.Action == "defer" {
			deferSeen = true
		}
	}
	if !deferSeen {
		t.Fatalf("expected deferred launchd change, got %+v", rec.PlannedChanges)
	}
}

func TestRunnerManagerAddDryRunAndSuccess(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	tarBytes := makeRunnerTarGz(t)
	srv, downloads := newRunnerReleaseServer(t, tarBytes)
	gh := &GitHubClient{
		HTTPClient:            srv.Client(),
		RunnerReleasesAPIBase: srv.URL,
		GHTokenFn: func(host string) (string, error) {
			if host != "github.com" {
				return "", fmt.Errorf("unexpected host %s", host)
			}
			return "gh-token-fixture", nil
		},
	}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	tokenOpts := TokenOptions{Token: "reg-token-xyz", Getenv: envLookupNone}

	dry, err := mgr.Add(AddOptions{
		URL:          "https://github.com/acme/demo",
		ID:           "demo",
		Labels:       []string{"macos", "ci"},
		DryRun:       true,
		TokenOptions: tokenOpts,
	})
	if err != nil || !dry.OK || !dry.DryRun || dry.ExitCode != 0 {
		t.Fatalf("dry-run add failed: err=%v rec=%+v", err, dry)
	}
	if len(dry.PlannedChanges) == 0 || len(host.runs) != 0 || len(host.extracts) != 0 {
		t.Fatalf("dry-run must not mutate host: planned=%d runs=%d extracts=%d", len(dry.PlannedChanges), len(host.runs), len(host.extracts))
	}
	if downloads.Load() != 0 {
		t.Fatalf("dry-run must not download runner, downloads=%d", downloads.Load())
	}
	if host.hasFile(RunnerDescriptorPath(home, "demo")) || host.hasFile(RunnerPlistPath(home, "demo")) || host.hasDir(RunnerInstallDir(home, "demo")) {
		t.Fatal("dry-run created host files")
	}
	if _, statErr := os.Stat(mgr.EventsPath); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run should not write audit events: %v", statErr)
	}
	if dry.Auth == nil {
		t.Fatal("expected auth probe result in dry-run receipt")
	}
	foundAuth := false
	for _, a := range dry.NextActions {
		if a.ID == "github_auth" && a.Kind == "user_auth" {
			foundAuth = true
		}
	}
	if !dry.Auth.Ready && !foundAuth {
		t.Fatalf("expected github_auth next action when auth is not ready, got %+v", dry.NextActions)
	}

	host.runFn = func(cmd string, stdin []byte) ([]byte, error) {
		if strings.Contains(cmd, "./config.sh") {
			for _, id := range []string{"demo", "demo-stdin"} {
				dir := RunnerInstallDir(home, id)
				host.files[filepath.Join(dir, ".runner")] = append([]byte{0xef, 0xbb, 0xbf}, []byte(fmt.Sprintf(
					`{"agentId":1,"agentName":"%s","poolId":1,"poolName":"Default","gitHubUrl":"https://github.com/acme/demo","workFolder":"_work"}`, id,
				))...)
			}
		}
		return []byte("ok"), nil
	}
	rec, err := mgr.Add(AddOptions{
		URL:           "https://github.com/acme/demo",
		ID:            "demo",
		Name:          "demo-runner",
		Labels:        []string{"macos", "ci"},
		Replace:       true,
		DisableUpdate: true,
		ExtraPaths:    []string{"/opt/custom/bin"},
		Env:           map[string]string{"FOO": "bar"},
		TokenOptions:  tokenOpts,
	})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("add failed: err=%v rec=%+v", err, rec)
	}
	if rec.Status != RunnerStateRunningIdle || rec.Runner == nil || rec.Runner.State != RunnerStateRunningIdle {
		t.Fatalf("unexpected add status: %+v runner=%+v", rec, rec.Runner)
	}
	if rec.Runner.AgentName != "demo" || rec.Runner.GitHubURL != "https://github.com/acme/demo" {
		t.Fatalf("unexpected runner view metadata: %+v", rec.Runner)
	}
	if rec.TokenSource != "flag:--token" {
		t.Fatalf("unexpected token source %q", rec.TokenSource)
	}
	if !strings.Contains(rec.RollbackCommand, "aquarun runner remove --id demo") {
		t.Fatalf("unexpected rollback command %q", rec.RollbackCommand)
	}
	if downloads.Load() != 1 {
		t.Fatalf("expected one verified download, got %d", downloads.Load())
	}
	if len(host.extracts) != 1 || host.extracts[0].Dest != RunnerInstallDir(home, "demo") {
		t.Fatalf("unexpected extract calls: %+v", host.extracts)
	}
	var configCall *fakeRunCall
	var copyCall *fakeRunCall
	for i := range host.runs {
		if strings.Contains(host.runs[i].Cmd, "./config.sh") {
			configCall = &host.runs[i]
		}
		if strings.Contains(host.runs[i].Cmd, "runsvc.sh") && strings.Contains(host.runs[i].Cmd, "cp ") {
			copyCall = &host.runs[i]
		}
	}
	if copyCall == nil {
		t.Fatalf("missing runsvc.sh copy call: %+v", host.runs)
	}
	if configCall == nil {
		t.Fatalf("missing config.sh call: %+v", host.runs)
	}
	cmd := configCall.Cmd
	for _, want := range []string{
		"--unattended",
		"--url https://github.com/acme/demo",
		"--name demo-runner",
		"--labels",
		"macos,ci",
		"--work _work",
		"--replace",
		"--disableupdate",
		"ACTIONS_RUNNER_INPUT_TOKEN",
		"./config.sh",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("config.sh command missing %q: %s", want, cmd)
		}
	}
	if !strings.Contains(cmd, "IFS= read -r ACTIONS_RUNNER_INPUT_TOKEN") || strings.Contains(cmd, "--token") {
		t.Fatalf("config.sh command must pass token via ACTIONS_RUNNER_INPUT_TOKEN env: %s", cmd)
	}
	if strings.Contains(cmd, "reg-token-xyz") {
		t.Fatalf("token leaked into outer shell command: %s", cmd)
	}
	if string(configCall.Stdin) != "reg-token-xyz\n" {
		t.Fatalf("unexpected config.sh stdin %q", string(configCall.Stdin))
	}
	if strings.Contains(cmd, "--ephemeral") {
		t.Fatalf("unexpected --ephemeral flag: %s", cmd)
	}

	dir := RunnerInstallDir(home, "demo")
	descriptorPath := RunnerDescriptorPath(home, "demo")
	plistPath := RunnerPlistPath(home, "demo")
	descRaw, ok := host.files[descriptorPath]
	if !ok {
		t.Fatal("descriptor not written")
	}
	if host.perms[descriptorPath] != 0o600 {
		t.Fatalf("descriptor perm=%o, want 0600", host.perms[descriptorPath])
	}
	if host.dirPerms[dir] != 0o700 {
		t.Fatalf("runner dir perm=%o, want 0700", host.dirPerms[dir])
	}
	if strings.Contains(string(descRaw), "reg-token-xyz") || strings.Contains(string(descRaw), "agentId") {
		t.Fatalf("descriptor must be thin and secret-free: %s", descRaw)
	}
	var record RunnerRecord
	if err := json.Unmarshal(descRaw, &record); err != nil {
		t.Fatalf("parse descriptor: %v", err)
	}
	if record.ID != "demo" || record.Dir != dir || record.Mode != RunnerModeHost || record.User != "e2e" ||
		record.SessionType != RunnerSessionAqua || record.Label != "local.aquarun.runner.demo" {
		t.Fatalf("unexpected record: %+v", record)
	}
	if len(record.ExtraPaths) != 1 || record.ExtraPaths[0] != "/opt/custom/bin" || record.Env["FOO"] != "bar" {
		t.Fatalf("record missing extra paths/env: %+v", record)
	}
	if record.CreatedAt != "2026-01-02T03:04:05Z" {
		t.Fatalf("unexpected CreatedAt %q", record.CreatedAt)
	}
	dotPath := string(host.files[filepath.Join(dir, ".path")])
	for _, want := range []string{"/opt/custom/bin", "/usr/bin", "/bin"} {
		if !strings.Contains(dotPath, want) {
			t.Fatalf("unexpected .path content %q: missing %q", dotPath, want)
		}
	}
	envContent := string(host.files[filepath.Join(dir, ".env")])
	for _, want := range []string{"FOO=bar", "TMPDIR=" + RunnerSocketSafeTmpDir(home, dir), "RUNNER_TEMP=" + RunnerIsolatedTmpDir(dir), "XDG_CACHE_HOME=" + RunnerIsolatedCacheDir(dir)} {
		if !strings.Contains(envContent, want) {
			t.Fatalf("unexpected .env content %q: missing %q", envContent, want)
		}
	}
	if host.perms[filepath.Join(dir, ".env")] != 0o600 {
		t.Fatalf(".env perm=%o, want 0600", host.perms[filepath.Join(dir, ".env")])
	}
	plistRaw, ok := host.files[plistPath]
	if !ok {
		t.Fatal("plist not written")
	}
	if host.perms[plistPath] != 0o644 {
		t.Fatalf("plist perm=%o, want 0644", host.perms[plistPath])
	}
	plistStr := string(plistRaw)
	for _, want := range []string{"local.aquarun.runner.demo", "/opt/custom/bin", "FOO", "bar", "Interactive", "ExitTimeOut"} {
		if !strings.Contains(plistStr, want) {
			t.Fatalf("plist missing %q:\n%s", want, plistStr)
		}
	}
	if len(host.bootstrapped) != 1 || host.bootstrapped[0] != plistPath {
		t.Fatalf("unexpected bootstrap calls: %+v", host.bootstrapped)
	}
	if !host.launchd["local.aquarun.runner.demo"].Loaded {
		t.Fatal("expected fake launchd to be loaded")
	}
	for path, raw := range host.files {
		if strings.Contains(string(raw), "reg-token-xyz") {
			t.Fatalf("token leaked into host file %s", path)
		}
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Action != "add" || events[0].RunnerID != "demo" || events[0].Status != RunnerStateRunningIdle {
		t.Fatalf("unexpected add events: %+v", events)
	}
	if strings.Contains(events[0].Message, "reg-token") {
		t.Fatalf("token leaked into audit event: %+v", events[0])
	}

	dup, err := mgr.Add(AddOptions{URL: "https://github.com/acme/demo", ID: "demo", TokenOptions: tokenOpts})
	if err == nil || dup.OK {
		t.Fatalf("expected duplicate id failure, got rec=%+v err=%v", dup, err)
	}

	rec2, err := mgr.Add(AddOptions{
		URL:          "https://github.com/acme/demo",
		ID:           "demo-stdin",
		TokenOptions: TokenOptions{FromStdin: true, Stdin: strings.NewReader("stdin-reg-token\n"), Getenv: envLookupNone},
	})
	if err != nil || !rec2.OK {
		t.Fatalf("stdin-token add failed: err=%v rec=%+v", err, rec2)
	}
	if rec2.TokenSource != "stdin" {
		t.Fatalf("unexpected token source %q", rec2.TokenSource)
	}
	if downloads.Load() != 1 {
		t.Fatalf("expected cache reuse for second runner, downloads=%d", downloads.Load())
	}
	var stdinCall *fakeRunCall
	for i := range host.runs {
		if strings.Contains(host.runs[i].Cmd, "./config.sh") && strings.Contains(host.runs[i].Cmd, "demo-stdin") {
			stdinCall = &host.runs[i]
		}
	}
	if stdinCall == nil {
		t.Fatalf("missing config.sh call for demo-stdin: %+v", host.runs)
	}
	if string(stdinCall.Stdin) != "stdin-reg-token\n" || strings.Contains(stdinCall.Cmd, "stdin-reg-token") {
		t.Fatalf("unexpected stdin token handling: stdin=%q cmd=%s", stdinCall.Stdin, stdinCall.Cmd)
	}
}

func TestRunnerManagerAddPendingAquaOffscreen(t *testing.T) {
	home := "/Users/e2e"
	hostOff := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	hostOff.aquaReady = false
	hostOff.aquaDetail = "user e2e has no active GUI session"
	hostLocal := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	tarBytes := makeRunnerTarGz(t)
	srv, _ := newRunnerReleaseServer(t, tarBytes)
	gh := &GitHubClient{
		HTTPClient:            srv.Client(),
		RunnerReleasesAPIBase: srv.URL,
		GHTokenFn:             func(string) (string, error) { return "", errors.New("no gh token") },
	}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: hostLocal, RunnerModeOffscreen: hostOff}, gh)
	mgr.FlagMode = RunnerModeOffscreen

	rec, err := mgr.Add(AddOptions{
		URL:          "https://github.com/acme/demo-off",
		ID:           "demo-off",
		TokenOptions: TokenOptions{Token: "off-token", Getenv: envLookupNone},
	})
	if err != nil || !rec.OK || rec.Status != RunnerStatePendingAqua || rec.Runner == nil || rec.Runner.State != RunnerStatePendingAqua {
		t.Fatalf("expected pending_aqua add: err=%v rec=%+v", err, rec)
	}
	if len(hostOff.bootstrapped) != 0 {
		t.Fatalf("must not bootstrap while Aqua is offline: %+v", hostOff.bootstrapped)
	}
	dir := RunnerInstallDir(home, "demo-off")
	if !hostOff.hasDir(dir) || !hostOff.hasFile(RunnerDescriptorPath(home, "demo-off")) || !hostOff.hasFile(RunnerPlistPath(home, "demo-off")) {
		t.Fatal("pending_aqua add must retain fully configured files")
	}
	var connectAction *RunnerAction
	startAction := false
	for i := range rec.NextActions {
		switch rec.NextActions[i].ID {
		case "connect_aqua":
			connectAction = &rec.NextActions[i]
		case "start_runner":
			startAction = true
		}
	}
	if connectAction == nil || connectAction.Kind != "user_gui" || !strings.Contains(connectAction.Command, "aquarun connect") || !strings.Contains(connectAction.Command, "--wait 0") {
		t.Fatalf("expected connect_aqua action, got %+v", rec.NextActions)
	}
	if !startAction {
		t.Fatalf("expected start_runner follow-up action, got %+v", rec.NextActions)
	}

	hostOff.aquaReady = true
	startRec, err := mgr.Start("demo-off", false, false)
	if err != nil || !startRec.OK || startRec.Status != RunnerStateRunningIdle {
		t.Fatalf("start after Aqua ready failed: err=%v rec=%+v", err, startRec)
	}
	if len(hostOff.bootstrapped) != 1 {
		t.Fatalf("expected bootstrap after Aqua ready, got %+v", hostOff.bootstrapped)
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Status != RunnerStatePendingAqua || events[1].Action != "start" || events[1].Status != RunnerStateRunningIdle {
		t.Fatalf("unexpected pending/start events: %+v", events)
	}
}

func TestRunnerManagerAddConfigFailureRollsBack(t *testing.T) {
	home := "/Users/e2e"
	tarBytes := makeRunnerTarGz(t)
	srv, _ := newRunnerReleaseServer(t, tarBytes)
	gh := &GitHubClient{
		HTTPClient:            srv.Client(),
		RunnerReleasesAPIBase: srv.URL,
		GHTokenFn:             func(string) (string, error) { return "", errors.New("no gh token") },
	}
	t.Run("config.sh failure", func(t *testing.T) {
		host := newFakeHost(RunnerModeHost, "e2e", 501, home)
		host.runFn = func(cmd string, stdin []byte) ([]byte, error) {
			if strings.Contains(cmd, "./config.sh") {
				return []byte("failed to configure runner token=reg-token-secret"), errors.New("exit status 1")
			}
			return []byte("ok"), nil
		}
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
		rec, err := mgr.Add(AddOptions{
			URL:          "https://github.com/acme/demo",
			ID:           "rollback",
			TokenOptions: TokenOptions{Token: "reg-token-secret", Getenv: envLookupNone},
		})
		if err == nil || rec.OK || rec.ExitCode != 1 {
			t.Fatalf("expected config.sh failure, got err=%v rec=%+v", err, rec)
		}
		if strings.Contains(rec.Error, "reg-token-secret") {
			t.Fatalf("token leaked into error: %s", rec.Error)
		}
		if !strings.Contains(rec.Error, "rolled back") || !strings.Contains(rec.Error, "[REDACTED]") {
			t.Fatalf("unexpected failure message: %s", rec.Error)
		}
		if host.hasDir(RunnerInstallDir(home, "rollback")) || host.hasFile(RunnerDescriptorPath(home, "rollback")) || host.hasFile(RunnerPlistPath(home, "rollback")) {
			t.Fatal("rollback left partial host state behind")
		}
		if len(host.bootstrapped) != 0 {
			t.Fatalf("must not bootstrap after config.sh failure: %+v", host.bootstrapped)
		}
		events, err := ReadRunnerEvents(mgr.EventsPath, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Status != "failed" || strings.Contains(events[0].Message, "reg-token-secret") {
			t.Fatalf("unexpected failure audit event: %+v", events)
		}
	})
	t.Run("extract failure", func(t *testing.T) {
		host := newFakeHost(RunnerModeHost, "e2e", 501, home)
		host.extractErr = errors.New("tar boom")
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
		rec, err := mgr.Add(AddOptions{
			URL:          "https://github.com/acme/demo",
			ID:           "extract-fail",
			TokenOptions: TokenOptions{Token: "reg-token-secret", Getenv: envLookupNone},
		})
		if err == nil || rec.OK || !strings.Contains(rec.Error, "rolled back") {
			t.Fatalf("expected extract failure rollback, got err=%v rec=%+v", err, rec)
		}
		if host.hasDir(RunnerInstallDir(home, "extract-fail")) {
			t.Fatal("extract failure left runner directory behind")
		}
	})
}

type seedRunnerOptions struct {
	createDir   bool
	createPlist bool
	launchd     *LaunchdStatus
	busyPID     int
	dotRunner   []byte
	workSize    int64
	configSH    bool
}

func seedFakeRunner(t *testing.T, host *fakeRunnerHost, home string, rec RunnerRecord, opts seedRunnerOptions) {
	t.Helper()
	if rec.Label == "" {
		rec.Label = RunnerLabelForID(rec.ID)
	}
	if rec.SessionType == "" {
		rec.SessionType = RunnerSessionAqua
	}
	if rec.Mode == "" {
		rec.Mode = host.mode
	}
	if rec.User == "" {
		rec.User = host.user
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = "2026-01-02T03:04:05Z"
	}
	if opts.createDir {
		if err := host.MkdirAll(rec.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if opts.dotRunner != nil {
			host.files[filepath.Join(rec.Dir, ".runner")] = append([]byte(nil), opts.dotRunner...)
		}
		if opts.configSH {
			host.files[filepath.Join(rec.Dir, "config.sh")] = []byte("#!/bin/sh\n")
		}
		if _, ok := host.files[filepath.Join(rec.Dir, "runsvc.sh")]; !ok {
			host.files[filepath.Join(rec.Dir, "runsvc.sh")] = []byte("#!/bin/bash\n")
			host.perms[filepath.Join(rec.Dir, "runsvc.sh")] = 0o755
		}
	}
	if opts.createPlist {
		if err := host.MkdirAll(filepath.Dir(RunnerPlistPath(home, rec.ID)), 0o755); err != nil {
			t.Fatal(err)
		}
		plistPath := RunnerPlistPath(home, rec.ID)
		host.files[plistPath] = BuildRunnerLaunchAgentPlist(RunnerPlistSpec{
			ID:          rec.ID,
			Label:       rec.Label,
			RunnerDir:   rec.Dir,
			HomeDir:     home,
			SessionType: rec.SessionType,
			ExtraPaths:  rec.ExtraPaths,
			Env:         rec.Env,
		})
	}
	if opts.launchd != nil {
		host.launchd[rec.Label] = *opts.launchd
	}
	if opts.busyPID > 0 {
		host.busy[filepath.Clean(rec.Dir)] = opts.busyPID
	}
	if opts.workSize > 0 {
		host.dirSizes[filepath.Clean(filepath.Join(rec.Dir, "_work"))] = opts.workSize
	}
	if err := WriteRunnerRecord(host, home, rec); err != nil {
		t.Fatal(err)
	}
}

func dotRunnerFixture(agentName, githubURL string) []byte {
	return opsDotRunner("1", agentName, githubURL)
}

func TestRunnerManagerListAndStatus(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	off := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	off.aquaReady = false
	off.aquaDetail = "user e2e has no active GUI session"

	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	alphaDir := RunnerInstallDir(home, "alpha")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: alphaDir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &running,
		busyPID:     200,
		dotRunner:   dotRunnerFixture("mac-alpha", "https://github.com/acme/demo"),
		workSize:    4096,
	})
	seedFakeRunner(t, host, home, RunnerRecord{ID: "beta", Dir: RunnerInstallDir(home, "beta"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
	})
	gammaDir := RunnerInstallDir(home, "gamma")
	seedFakeRunner(t, off, home, RunnerRecord{ID: "gamma", Dir: gammaDir, Mode: RunnerModeOffscreen}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
	})
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"user":"e2e"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host, RunnerModeOffscreen: off}, nil)
	mgr.ConfigPath = cfgPath

	rec, err := mgr.List(ListOptions{})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("list failed: err=%v rec=%+v", err, rec)
	}
	if len(rec.Runners) != 3 {
		t.Fatalf("expected 3 runners, got %+v", rec.Runners)
	}
	byID := map[string]RunnerView{}
	for _, v := range rec.Runners {
		byID[v.ID] = v
	}
	if byID["alpha"].State != RunnerStateRunningBusy || byID["alpha"].WorkerPID != 200 || byID["alpha"].PID != 100 {
		t.Fatalf("unexpected alpha view: %+v", byID["alpha"])
	}
	if byID["alpha"].AgentName != "mac-alpha" || byID["alpha"].GitHubURL != "https://github.com/acme/demo" || byID["alpha"].WorkFolder != "_work" {
		t.Fatalf("unexpected alpha metadata: %+v", byID["alpha"])
	}
	if byID["beta"].State != RunnerStateStopped {
		t.Fatalf("unexpected beta view: %+v", byID["beta"])
	}
	if byID["gamma"].State != RunnerStatePendingAqua || byID["gamma"].Mode != RunnerModeOffscreen {
		t.Fatalf("unexpected gamma view: %+v", byID["gamma"])
	}
	if rec.Runners[0].ID != "alpha" || rec.Runners[1].ID != "beta" || rec.Runners[2].ID != "gamma" {
		t.Fatalf("runners not sorted by id: %+v", rec.Runners)
	}

	status, err := mgr.Status("alpha")
	if err != nil || !status.OK || status.Runner == nil {
		t.Fatalf("status alpha failed: err=%v rec=%+v", err, status)
	}
	if status.Runner.State != RunnerStateRunningBusy || status.Runner.WorkerPID != 200 || status.Runner.DiskBytes != 4096 {
		t.Fatalf("unexpected alpha status: %+v", status.Runner)
	}
	if status.Runner.AgentName != "mac-alpha" || !status.Runner.DirExists || !status.Runner.PlistExists || !status.Runner.Managed {
		t.Fatalf("unexpected alpha status flags: %+v", status.Runner)
	}
	if _, err := mgr.Status("missing"); err == nil {
		t.Fatal("expected error for missing runner status")
	}

	brokenMgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	brokenMgr.ConfigPath = cfgPath
	broken, err := brokenMgr.List()
	if err != nil || !broken.OK || len(broken.Runners) != 2 {
		t.Fatalf("expected degraded list from host only: err=%v rec=%+v", err, broken)
	}
	foundWarn := false
	for _, w := range broken.Warnings {
		if strings.Contains(w, "offscreen mode unavailable") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected offscreen warning, got %+v", broken.Warnings)
	}
}

func TestRunnerManagerStopRestartStartBusyAndForce(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	alphaDir := RunnerInstallDir(home, "alpha")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: alphaDir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &running,
		busyPID:     200,
	})

	busyRec, err := mgr.Stop("alpha", false, 0, false, false)
	if err == nil || !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("expected ErrRunnerBusy, got err=%v rec=%+v", err, busyRec)
	}
	if busyRec.OK || busyRec.Code != "runner_busy" || busyRec.ExitCode != 3 || busyRec.WorkerPID != 200 {
		t.Fatalf("unexpected busy receipt: %+v", busyRec)
	}
	if len(host.bootouts) != 0 {
		t.Fatalf("busy stop must not bootout: %+v", host.bootouts)
	}

	host.busy[filepath.Clean(alphaDir)] = 200
	sleepCalls := 0
	mgr.Sleep = func(time.Duration) {
		sleepCalls++
		delete(host.busy, filepath.Clean(alphaDir))
	}
	waited, err := mgr.Stop("alpha", false, 3, false, false)
	if err != nil || !waited.OK || waited.Status != RunnerStateStopped {
		t.Fatalf("wait stop failed: err=%v rec=%+v", err, waited)
	}
	if sleepCalls == 0 {
		t.Fatal("expected --wait to poll with sleep")
	}
	if len(host.bootouts) != 1 {
		t.Fatalf("expected one bootout, got %+v", host.bootouts)
	}
	if host.launchd[RunnerLabelForID("alpha")].Loaded {
		t.Fatal("expected alpha to be unloaded after stop")
	}

	before := len(host.bootouts)
	again, err := mgr.Stop("alpha", false, 0, false, false)
	if err != nil || !again.OK || again.Status != RunnerStateStopped || !strings.Contains(again.Summary, "already stopped") {
		t.Fatalf("unexpected already-stopped stop: err=%v rec=%+v", err, again)
	}
	if len(host.bootouts) != before {
		t.Fatal("already-stopped stop must not call bootout")
	}

	host.launchd[RunnerLabelForID("alpha")] = running
	dryRun, err := mgr.Stop("alpha", false, 0, false, true)
	if err != nil || !dryRun.OK || !dryRun.DryRun || len(dryRun.PlannedChanges) == 0 {
		t.Fatalf("dry-run stop failed: err=%v rec=%+v", err, dryRun)
	}
	if len(host.bootouts) != before {
		t.Fatal("dry-run stop must not bootout")
	}

	forceDir := RunnerInstallDir(home, "force-run")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "force-run", Dir: forceDir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &running,
		busyPID:     300,
	})
	forced, err := mgr.Stop("force-run", false, 0, true, false)
	if err != nil || !forced.OK || forced.Status != RunnerStateStopped {
		t.Fatalf("force stop failed: err=%v rec=%+v", err, forced)
	}
	if len(forced.Warnings) == 0 || !strings.Contains(strings.Join(forced.Warnings, " "), "forcing stop") {
		t.Fatalf("expected force warning, got %+v", forced.Warnings)
	}

	restartRecord := RunnerRecord{
		ID:         "restart-run",
		Dir:        RunnerInstallDir(home, "restart-run"),
		Mode:       RunnerModeHost,
		ExtraPaths: []string{"/opt/new/bin"},
		Env:        map[string]string{"NEW_VAR": "fresh"},
	}
	seedFakeRunner(t, host, home, restartRecord, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &running,
		busyPID:     400,
	})
	restartBusy, err := mgr.Restart("restart-run", false, 0, false, false)
	if err == nil || !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("expected busy restart error, got err=%v rec=%+v", err, restartBusy)
	}
	if restartBusy.Code != "runner_busy" || restartBusy.ExitCode != 3 {
		t.Fatalf("unexpected busy restart receipt: %+v", restartBusy)
	}

	restartRec, err := mgr.Restart("restart-run", false, 0, true, false)
	if err != nil || !restartRec.OK || restartRec.Status != RunnerStateRunningIdle {
		t.Fatalf("force restart failed: err=%v rec=%+v", err, restartRec)
	}
	plistPath := RunnerPlistPath(home, "restart-run")
	plistRaw, ok := host.files[plistPath]
	if !ok {
		t.Fatal("restart did not rewrite plist")
	}
	if !strings.Contains(string(plistRaw), "/opt/new/bin") || !strings.Contains(string(plistRaw), "NEW_VAR") {
		t.Fatalf("restart plist missing refreshed env: %s", plistRaw)
	}
	if len(host.bootstrapped) == 0 || host.bootstrapped[len(host.bootstrapped)-1] != plistPath {
		t.Fatalf("expected bootstrap of %s after restart, got %+v", plistPath, host.bootstrapped)
	}

	startDir := RunnerInstallDir(home, "start-run")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "start-run", Dir: startDir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
	})
	started, err := mgr.Start("start-run", false, false)
	if err != nil || !started.OK || started.Status != RunnerStateRunningIdle {
		t.Fatalf("start failed: err=%v rec=%+v", err, started)
	}
	if len(host.bootstrapped) == 0 || host.bootstrapped[len(host.bootstrapped)-1] != RunnerPlistPath(home, "start-run") {
		t.Fatalf("expected bootstrap on start, got %+v", host.bootstrapped)
	}
	bootBefore := len(host.bootstrapped)
	already, err := mgr.Start("start-run", false, false)
	if err != nil || !already.OK || !strings.Contains(already.Summary, "already running") {
		t.Fatalf("unexpected already-running start: err=%v rec=%+v", err, already)
	}
	if len(host.bootstrapped) != bootBefore {
		t.Fatal("already-running start must not bootstrap again")
	}

	host.aquaReady = false
	host.aquaDetail = "no active GUI session"
	seedFakeRunner(t, host, home, RunnerRecord{ID: "pending-run", Dir: RunnerInstallDir(home, "pending-run"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
	})
	pending, err := mgr.Start("pending-run", false, false)
	if err == nil || pending.OK || pending.Code != "pending_aqua" || pending.ExitCode != 1 {
		t.Fatalf("expected pending_aqua start, got err=%v rec=%+v", err, pending)
	}
	if len(pending.NextActions) < 2 || pending.NextActions[1].ID != "start_runner" {
		t.Fatalf("unexpected pending_aqua actions: %+v", pending.NextActions)
	}
}

func TestRunnerManagerRemove(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	host.runFn = func(cmd string, stdin []byte) ([]byte, error) {
		if strings.Contains(cmd, "config.sh remove") {
			return []byte("removed ok"), nil
		}
		return []byte("ok"), nil
	}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}

	seedRemoveRunner := func(id string, launchd *LaunchdStatus, busyPID int) string {
		dir := RunnerInstallDir(home, id)
		seedFakeRunner(t, host, home, RunnerRecord{ID: id, Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			launchd:     launchd,
			busyPID:     busyPID,
			dotRunner:   dotRunnerFixture("agent-"+id, "https://github.com/acme/demo"),
			configSH:    true,
		})
		return dir
	}

	dir := seedRemoveRunner("rm-run", &running, 500)
	busy, err := mgr.Remove("rm-run", RemoveOptions{TokenOptions: TokenOptions{Token: "remove-tok-123", Getenv: envLookupNone}})
	if err == nil || !errors.Is(err, ErrRunnerBusy) || busy.Code != "runner_busy" || busy.ExitCode != 3 {
		t.Fatalf("expected busy remove protection, got err=%v rec=%+v", err, busy)
	}
	delete(host.busy, filepath.Clean(dir))

	noToken, err := mgr.Remove("rm-run", RemoveOptions{TokenOptions: TokenOptions{Getenv: envLookupNone}})
	if err == nil || noToken.OK || noToken.ExitCode != 1 {
		t.Fatalf("expected token failure, got err=%v rec=%+v", err, noToken)
	}
	if len(noToken.NextActions) != 2 || noToken.NextActions[0].ID != "provide_remove_token" || noToken.NextActions[1].ID != "force_remove" {
		t.Fatalf("unexpected token failure next actions: %+v", noToken.NextActions)
	}
	if host.hasDir(dir) == false || !host.hasFile(RunnerDescriptorPath(home, "rm-run")) {
		t.Fatal("failed remove without --force must leave files intact")
	}
	if len(host.bootouts) != 0 {
		t.Fatalf("token failure must happen before bootout: %+v", host.bootouts)
	}

	beforeRuns := len(host.runs)
	rec, err := mgr.Remove("rm-run", RemoveOptions{
		KeepDir:      true,
		TokenOptions: TokenOptions{Token: "remove-tok-123", Getenv: envLookupNone},
	})
	if err != nil || !rec.OK || rec.Status != "removed" || rec.TokenSource != "flag:--token" {
		t.Fatalf("remove failed: err=%v rec=%+v", err, rec)
	}
	if len(rec.Changes) == 0 || len(host.bootouts) != 1 {
		t.Fatalf("expected bootout and changes: changes=%+v bootouts=%+v", rec.Changes, host.bootouts)
	}
	var removeCall *fakeRunCall
	for i := beforeRuns; i < len(host.runs); i++ {
		if strings.Contains(host.runs[i].Cmd, "./config.sh remove") {
			removeCall = &host.runs[i]
		}
	}
	if removeCall == nil {
		t.Fatalf("missing config.sh remove call: %+v", host.runs[beforeRuns:])
	}
	if strings.Contains(removeCall.Cmd, "remove-tok-123") {
		t.Fatalf("remove token leaked into shell command: %s", removeCall.Cmd)
	}
	if !strings.Contains(removeCall.Cmd, "ACTIONS_RUNNER_INPUT_TOKEN") || !strings.Contains(removeCall.Cmd, "./config.sh remove") || strings.Contains(removeCall.Cmd, "--token") {
		t.Fatalf("remove command must pass token via ACTIONS_RUNNER_INPUT_TOKEN env: %s", removeCall.Cmd)
	}
	if string(removeCall.Stdin) != "remove-tok-123\n" {
		t.Fatalf("unexpected remove stdin %q", string(removeCall.Stdin))
	}
	if host.hasFile(RunnerPlistPath(home, "rm-run")) || host.hasFile(RunnerDescriptorPath(home, "rm-run")) {
		t.Fatal("plist/descriptor still present after remove")
	}
	if !host.hasDir(dir) || !host.hasFile(filepath.Join(dir, ".runner")) {
		t.Fatal("--keep-dir should preserve runner directory")
	}
	if !strings.Contains(rec.RollbackCommand, "aquarun runner add --url https://github.com/acme/demo --id rm-run") {
		t.Fatalf("unexpected rollback command %q", rec.RollbackCommand)
	}

	forceDir := seedRemoveRunner("rm-force", nil, 0)
	beforeRuns = len(host.runs)
	forced, err := mgr.Remove("rm-force", RemoveOptions{
		Force:        true,
		TokenOptions: TokenOptions{Getenv: envLookupNone},
	})
	if err != nil || !forced.OK || forced.Status != "removed" {
		t.Fatalf("force remove failed: err=%v rec=%+v", err, forced)
	}
	foundSkip := false
	for _, w := range forced.Warnings {
		if strings.Contains(w, "skipped GitHub deregistration") {
			foundSkip = true
		}
	}
	if !foundSkip {
		t.Fatalf("expected skipped deregistration warning, got %+v", forced.Warnings)
	}
	for i := beforeRuns; i < len(host.runs); i++ {
		if strings.Contains(host.runs[i].Cmd, "config.sh remove") {
			t.Fatalf("force remove without token must not call config.sh remove: %s", host.runs[i].Cmd)
		}
	}
	if host.hasDir(forceDir) || host.hasFile(RunnerDescriptorPath(home, "rm-force")) || host.hasFile(RunnerPlistPath(home, "rm-force")) {
		t.Fatal("force remove left local files behind")
	}

	dryDir := seedRemoveRunner("rm-dry", &running, 0)
	beforeBootouts := len(host.bootouts)
	dry, err := mgr.Remove("rm-dry", RemoveOptions{DryRun: true, TokenOptions: TokenOptions{Token: "remove-tok-dry", Getenv: envLookupNone}})
	if err != nil || !dry.OK || !dry.DryRun || len(dry.PlannedChanges) == 0 {
		t.Fatalf("dry-run remove failed: err=%v rec=%+v", err, dry)
	}
	if len(host.bootouts) != beforeBootouts || !host.hasDir(dryDir) || !host.hasFile(RunnerDescriptorPath(home, "rm-dry")) {
		t.Fatal("dry-run remove mutated host state")
	}
	if len(host.runs) != beforeRuns {
		t.Fatal("dry-run remove must not run config.sh")
	}
}

func TestRunnerManagerHistoryAndLogs(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)

	emptyHist, err := mgr.History(5)
	if err != nil || !emptyHist.OK || len(emptyHist.Events) != 0 {
		t.Fatalf("unexpected empty history: err=%v rec=%+v", err, emptyHist)
	}
	for i := 1; i <= 3; i++ {
		if err := AppendRunnerEvent(mgr.EventsPath, RunnerEvent{
			Time:     fmt.Sprintf("2026-01-02T03:04:0%dZ", i),
			Actor:    "tester",
			Action:   "add",
			RunnerID: fmt.Sprintf("r%d", i),
			Status:   RunnerStateRunningIdle,
			Message:  fmt.Sprintf("event %d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	hist, err := mgr.History(2)
	if err != nil || !hist.OK || len(hist.Events) != 2 {
		t.Fatalf("history limit failed: err=%v rec=%+v", err, hist)
	}
	if hist.Events[0].RunnerID != "r2" || hist.Events[1].RunnerID != "r3" {
		t.Fatalf("unexpected history window: %+v", hist.Events)
	}

	logDir := filepath.Join(RunnerInstallDir(home, "log-run"), "_diag")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "log-run", Dir: RunnerInstallDir(home, "log-run"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
	})
	host.files[filepath.Join(logDir, "aquarun-launchd.log")] = []byte("launchd line1\nlaunchd line2\n")
	host.files[filepath.Join(logDir, "Runner_20260101-000000-utc.log")] = []byte("old1\nold2\n")
	host.files[filepath.Join(logDir, "Runner_20260102-000000-utc.log")] = []byte("new1\nnew2\n")

	rec, err := mgr.Logs("log-run", 1, false, false)
	if err != nil || !rec.OK {
		t.Fatalf("logs failed: err=%v rec=%+v", err, rec)
	}
	if !strings.HasSuffix(rec.LogPath, "aquarun-launchd.log") || len(rec.LogLines) != 1 || rec.LogLines[0] != "launchd line2" {
		t.Fatalf("expected launchd log tail, got path=%s lines=%+v", rec.LogPath, rec.LogLines)
	}
	diagRec, err := mgr.Logs("log-run", 2, false, true)
	if err != nil || !diagRec.OK {
		t.Fatalf("diag logs failed: err=%v rec=%+v", err, diagRec)
	}
	if !strings.HasSuffix(diagRec.LogPath, "Runner_20260102-000000-utc.log") {
		t.Fatalf("expected latest Runner diag log, got %s", diagRec.LogPath)
	}
	if len(diagRec.LogLines) != 2 || diagRec.LogLines[0] != "new1" || diagRec.LogLines[1] != "new2" {
		t.Fatalf("unexpected diag log tail: %+v", diagRec.LogLines)
	}

	seedFakeRunner(t, host, home, RunnerRecord{ID: "no-log", Dir: RunnerInstallDir(home, "no-log"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
	})
	if _, err := mgr.Logs("no-log", 10, false, false); err == nil {
		t.Fatal("expected error when no log file exists")
	}
}

func TestLocalRunnerHostFilesystemAndRun(t *testing.T) {
	host := NewLocalRunnerHost()
	if host.Mode() != RunnerModeHost {
		t.Fatalf("unexpected mode %q", host.Mode())
	}
	if _, err := NewSSHRunnerHost("", ""); err == nil {
		t.Fatal("expected empty offscreen username to be rejected without SSH")
	}
	if _, err := NewSSHRunnerHost("Bad User", ""); err == nil {
		t.Fatal("expected invalid offscreen username to be rejected without SSH")
	}

	tmp := t.TempDir()
	target := filepath.Join(tmp, "a", "b.txt")
	if err := host.WriteFile(target, []byte("hello"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600, got %o", info.Mode().Perm())
	}
	raw, err := host.ReadFile(target)
	if err != nil || string(raw) != "hello" {
		t.Fatalf("ReadFile: %q err=%v", raw, err)
	}
	exists, isDir, err := host.PathExists(target)
	if err != nil || !exists || isDir {
		t.Fatalf("PathExists(file)=%v,%v,%v", exists, isDir, err)
	}
	exists, isDir, err = host.PathExists(filepath.Join(tmp, "a"))
	if err != nil || !exists || !isDir {
		t.Fatalf("PathExists(dir)=%v,%v,%v", exists, isDir, err)
	}
	exists, isDir, err = host.PathExists(filepath.Join(tmp, "missing"))
	if err != nil || exists || isDir {
		t.Fatalf("PathExists(missing)=%v,%v,%v", exists, isDir, err)
	}
	matches, err := host.Glob(filepath.Join(tmp, "a", "*.txt"))
	if err != nil || len(matches) != 1 || matches[0] != target {
		t.Fatalf("Glob=%v err=%v", matches, err)
	}
	out, err := host.Run("printf ok", nil)
	if err != nil || string(out) != "ok" {
		t.Fatalf("Run printf: %q err=%v", out, err)
	}
	out, err = host.Run("cat", []byte("stdin-data"))
	if err != nil || string(out) != "stdin-data" {
		t.Fatalf("Run cat: %q err=%v", out, err)
	}
	nested := filepath.Join(tmp, "c", "d")
	if err := host.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	nestedInfo, err := os.Stat(nested)
	if err != nil || nestedInfo.Mode().Perm() != 0o700 {
		t.Fatalf("MkdirAll perm: %v err=%v", nestedInfo, err)
	}
	if size := host.DirSizeBytes(tmp); size <= 0 {
		t.Fatalf("expected positive DirSizeBytes, got %d", size)
	}
	if err := host.Remove(target); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := host.Remove(target); err != nil {
		t.Fatalf("Remove missing should be nil: %v", err)
	}
	if err := host.RemoveAll(filepath.Join(tmp, "a")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if exists, _, _ := host.PathExists(filepath.Join(tmp, "a")); exists {
		t.Fatal("RemoveAll left directory behind")
	}
}
