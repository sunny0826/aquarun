package aquarun

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRunnerIsolatedPathHelpers(t *testing.T) {
	dir := "/Users/e2e/.local/share/aquarun/runners/demo"
	if got := RunnerIsolatedRootDir(dir); got != filepath.Join(dir, "_aquarun") {
		t.Fatalf("root=%q", got)
	}
	if got := RunnerIsolatedTmpDir(dir); got != filepath.Join(dir, "_aquarun", "tmp") {
		t.Fatalf("tmp=%q", got)
	}
	if got := RunnerIsolatedCacheDir(dir); got != filepath.Join(dir, "_aquarun", "cache") {
		t.Fatalf("cache=%q", got)
	}
}

func TestBuildRunnerIsolatedEnv(t *testing.T) {
	dir := "/runners/demo"
	userEnv := map[string]string{"FOO": "bar", "TMPDIR": "/custom/tmp", "RUNNER_TEMP": "", "XDG_CACHE_HOME": "/custom/cache"}
	got := BuildRunnerIsolatedEnv(dir, userEnv, false)
	if got["FOO"] != "bar" {
		t.Fatalf("user env not copied: %+v", got)
	}
	if got["TMPDIR"] != "/custom/tmp" || got["XDG_CACHE_HOME"] != "/custom/cache" {
		t.Fatalf("user non-empty values overwritten: %+v", got)
	}
	if got["RUNNER_TEMP"] != RunnerIsolatedTmpDir(dir) {
		t.Fatalf("empty RUNNER_TEMP not filled: %+v", got)
	}
	if _, mutated := userEnv["RUNNER_TEMP"]; !mutated || userEnv["RUNNER_TEMP"] != "" {
		t.Fatalf("input map mutated: %+v", userEnv)
	}

	filled := BuildRunnerIsolatedEnv(dir, nil, false)
	for key, want := range map[string]string{
		"TMPDIR":         RunnerIsolatedTmpDir(dir),
		"RUNNER_TEMP":    RunnerIsolatedTmpDir(dir),
		"XDG_CACHE_HOME": RunnerIsolatedCacheDir(dir),
	} {
		if filled[key] != want {
			t.Fatalf("%s=%q want %q", key, filled[key], want)
		}
	}

	disabled := BuildRunnerIsolatedEnv(dir, map[string]string{"FOO": "bar"}, true)
	if len(disabled) != 1 || disabled["FOO"] != "bar" {
		t.Fatalf("disabled env should only copy user env: %+v", disabled)
	}
	emptyDir := BuildRunnerIsolatedEnv("  ", nil, false)
	if len(emptyDir) != 0 {
		t.Fatalf("empty runnerDir should not add env: %+v", emptyDir)
	}
}

func TestEnsureRunnerIsolatedDirs(t *testing.T) {
	host := newFakeHost(RunnerModeHost, "e2e", 501, "/Users/e2e")
	dir := "/Users/e2e/runners/demo"
	if err := EnsureRunnerIsolatedDirs(host, dir); err != nil {
		t.Fatalf("ensure failed: %v", err)
	}
	for _, p := range []string{RunnerIsolatedTmpDir(dir), RunnerIsolatedCacheDir(dir)} {
		if !host.hasDir(p) {
			t.Fatalf("missing isolated dir %s", p)
		}
		if host.dirPerms[p] != 0o700 {
			t.Fatalf("dir %s perm=%o want 0700", p, host.dirPerms[p])
		}
	}
	if err := EnsureRunnerIsolatedDirs(host, " "); err == nil {
		t.Fatal("expected error for empty runner dir")
	}
}

func TestAdoptIsolatedEnvAdditions(t *testing.T) {
	dir := "/Users/xd/runner"
	existing := "EXISTING=keep\nTMPDIR=/custom/tmp\n# comment\n"
	got := AdoptIsolatedEnvAdditions(existing, map[string]string{"NEW_VAR": "1"}, dir, false)
	if got["EXISTING"] != "" || got["NEW_VAR"] != "1" {
		t.Fatalf("unexpected user additions: %+v", got)
	}
	if _, ok := got["TMPDIR"]; ok {
		t.Fatalf("existing non-empty TMPDIR must not be overridden: %+v", got)
	}
	if got["RUNNER_TEMP"] != RunnerIsolatedTmpDir(dir) || got["XDG_CACHE_HOME"] != RunnerIsolatedCacheDir(dir) {
		t.Fatalf("missing isolation additions: %+v", got)
	}
	if off := AdoptIsolatedEnvAdditions(existing, nil, dir, true); len(off) != 0 {
		t.Fatalf("disabled additions=%+v", off)
	}
}

func TestAddRunnerIsolationDefaultAndOptOut(t *testing.T) {
	home := "/Users/e2e"
	tarBytes := makeRunnerTarGz(t)
	srv, _ := newRunnerReleaseServer(t, tarBytes)
	gh := &GitHubClient{
		HTTPClient:            srv.Client(),
		RunnerReleasesAPIBase: srv.URL,
		GHTokenFn:             func(string) (string, error) { return "gh-token", nil },
	}
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	tokenOpts := TokenOptions{Token: "reg-token", Getenv: envLookupNone}

	rec, err := mgr.Add(AddOptions{URL: "https://github.com/acme/demo", ID: "iso", TokenOptions: tokenOpts})
	if err != nil || !rec.OK {
		t.Fatalf("add failed: err=%v rec=%+v", err, rec)
	}
	dir := RunnerInstallDir(home, "iso")
	sockTmp := RunnerSocketSafeTmpDir(home, dir)
	if !host.hasDir(RunnerIsolatedTmpDir(dir)) || !host.hasDir(RunnerIsolatedCacheDir(dir)) || !host.hasDir(sockTmp) {
		t.Fatal("add did not create isolated dirs")
	}
	if len(sockTmp) > MaxRunnerIsolatedTmpDirLen {
		t.Fatalf("socket-safe TMPDIR %q exceeds %d bytes", sockTmp, MaxRunnerIsolatedTmpDirLen)
	}
	record, err := ReadRunnerRecord(host, home, "iso")
	if err != nil || record.NoIsolateDirs {
		t.Fatalf("unexpected record: %+v err=%v", record, err)
	}
	if rec.Runner == nil || !rec.Runner.IsolatedDirs {
		t.Fatalf("expected IsolatedDirs view: %+v", rec.Runner)
	}
	envContent := string(host.files[filepath.Join(dir, ".env")])
	for _, want := range []string{"TMPDIR=" + sockTmp, "RUNNER_TEMP=" + RunnerIsolatedTmpDir(dir), "XDG_CACHE_HOME=" + RunnerIsolatedCacheDir(dir)} {
		if !strings.Contains(envContent, want) {
			t.Fatalf(".env missing %q: %q", want, envContent)
		}
	}
	if !strings.Contains(string(host.files[RunnerPlistPath(home, "iso")]), sockTmp) {
		t.Fatal("plist missing isolated socket-safe TMPDIR")
	}

	rec2, err := mgr.Add(AddOptions{URL: "https://github.com/acme/demo", ID: "plain", NoIsolateDirs: true, TokenOptions: tokenOpts})
	if err != nil || !rec2.OK {
		t.Fatalf("add opt-out failed: err=%v rec=%+v", err, rec2)
	}
	dir2 := RunnerInstallDir(home, "plain")
	if host.hasDir(RunnerIsolatedTmpDir(dir2)) || host.hasDir(RunnerIsolatedCacheDir(dir2)) {
		t.Fatal("opt-out add created isolated dirs")
	}
	record2, _ := ReadRunnerRecord(host, home, "plain")
	if !record2.NoIsolateDirs {
		t.Fatalf("expected NoIsolateDirs record: %+v", record2)
	}
	if rec2.Runner != nil && rec2.Runner.IsolatedDirs {
		t.Fatalf("expected IsolatedDirs=false view: %+v", rec2.Runner)
	}
	if content := string(host.files[filepath.Join(dir2, ".env")]); strings.Contains(content, "TMPDIR") || strings.Contains(content, "RUNNER_TEMP") || strings.Contains(content, "XDG_CACHE_HOME") {
		t.Fatalf("opt-out add must not write isolation env: %q", content)
	}
}

func TestParseRunnerUpNoIsolateDirsFlag(t *testing.T) {
	opts, _, err := parseRunnerUpArgs([]string{"acme/demo", "--no-isolate-dirs", "--wait-online", "0"}, "/tmp/nonexistent-config.json")
	if err != nil {
		t.Fatalf("parseRunnerUpArgs: %v", err)
	}
	if !opts.NoIsolateDirs {
		t.Fatalf("expected NoIsolateDirs=true, got %+v", opts)
	}
}

func TestAdoptRunnerIsolationPreservesExistingEnv(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	dir := "/Users/xd/adopt-iso"
	seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: dir, Label: "actions.runner.acme-demo.iso", AgentName: "iso", RunsvcInBin: true,
		Env: "EXISTING=keep\nTMPDIR=/custom/tmp\n",
	})
	rec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "adopt-iso", Env: map[string]string{"NEW_VAR": "1"}})
	if err != nil || !rec.OK {
		t.Fatalf("adopt failed: err=%v rec=%+v", err, rec)
	}
	if !host.hasDir(RunnerIsolatedTmpDir(dir)) || !host.hasDir(RunnerIsolatedCacheDir(dir)) {
		t.Fatal("adopt did not create isolated dirs")
	}
	envContent := string(host.files[filepath.Join(dir, ".env")])
	for _, want := range []string{"EXISTING=keep", "NEW_VAR=1", "TMPDIR=/custom/tmp", "RUNNER_TEMP=" + RunnerIsolatedTmpDir(dir), "XDG_CACHE_HOME=" + RunnerIsolatedCacheDir(dir)} {
		if !strings.Contains(envContent, want) {
			t.Fatalf(".env missing %q: %q", want, envContent)
		}
	}
	record, err := ReadRunnerRecord(host, home, "adopt-iso")
	if err != nil || record.NoIsolateDirs {
		t.Fatalf("unexpected record: %+v err=%v", record, err)
	}
}

func TestUpdateRebuildsIsolatedEnv(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	tarBytes := makeRunnerTarGz(t)
	gh, _ := newReleaseGitHubForOps(t, tarBytes)
	mgr, _ := newOpsManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	dir := RunnerInstallDir(home, "iso-up")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "iso-up", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true, configSH: true,
		dotRunner: opsDotRunner("1", "iso-up", "https://github.com/acme/demo"),
	})
	seedRunnerFile(host, RunnerVersionFilePath(dir), "2.323.0\n", 0o644)
	seedRunnerFile(host, filepath.Join(dir, "runsvc.sh"), "old\n", 0o755)

	rec, err := mgr.Update(UpdateOptions{ID: "iso-up"})
	if err != nil || !rec.OK {
		t.Fatalf("update failed: err=%v rec=%+v", err, rec)
	}
	if !host.hasDir(RunnerIsolatedTmpDir(dir)) || !host.hasDir(RunnerIsolatedCacheDir(dir)) {
		t.Fatal("update did not ensure isolated dirs")
	}
	plist := string(host.files[RunnerPlistPath(home, "iso-up")])
	if !strings.Contains(plist, RunnerSocketSafeTmpDir(home, dir)) || !strings.Contains(plist, RunnerIsolatedTmpDir(dir)) || !strings.Contains(plist, RunnerIsolatedCacheDir(dir)) {
		t.Fatalf("updated plist missing isolated env: %s", plist)
	}
}

func TestCleanWorkRemovesOnlyIsolatedTmp(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newOpsManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	dir := RunnerInstallDir(home, "iso-clean")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "iso-clean", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{createDir: true, createPlist: true})
	tmpDir := RunnerIsolatedTmpDir(dir)
	cacheDir := RunnerIsolatedCacheDir(dir)
	if err := host.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := host.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	host.dirSizes[filepath.Clean(tmpDir)] = 333
	host.dirSizes[filepath.Clean(cacheDir)] = 999

	dry, err := mgr.Clean(CleanOptions{ID: "iso-clean", Work: true, DryRun: true})
	if err != nil || !dry.OK || dry.ReleasedBytes != 333 {
		t.Fatalf("dry-run clean failed: err=%v rec=%+v", err, dry)
	}
	if !hasChange(dry.PlannedChanges, "isolated_tmp", "delete", tmpDir) {
		t.Fatalf("dry-run missing isolated tmp planned change: %+v", dry.PlannedChanges)
	}
	if !host.hasDir(tmpDir) || !host.hasDir(cacheDir) {
		t.Fatal("dry-run deleted isolated dirs")
	}

	rec, err := mgr.Clean(CleanOptions{ID: "iso-clean", Work: true})
	if err != nil || !rec.OK {
		t.Fatalf("clean failed: err=%v rec=%+v", err, rec)
	}
	if !host.hasDir(tmpDir) || host.dirPerms[tmpDir] != 0o700 {
		t.Fatalf("clean --work must recreate empty isolated tmp 0700: hasDir=%t perm=%o", host.hasDir(tmpDir), host.dirPerms[tmpDir])
	}
	for path := range host.files {
		if strings.HasPrefix(path, tmpDir+"/") {
			t.Fatalf("recreated isolated tmp must be empty, found %s", path)
		}
	}
	if !host.hasDir(cacheDir) {
		t.Fatal("clean --work must keep isolated cache")
	}
}

func TestStartAndRestartRebuildIsolatedEnv(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newOpsManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	dir := RunnerInstallDir(home, "iso-restart")
	seedFakeRunner(t, host, home, RunnerRecord{
		ID: "iso-restart", Dir: dir, Mode: RunnerModeHost,
		Env: map[string]string{"FOO": "bar"},
	}, seedRunnerOptions{createDir: true, createPlist: true})
	tmpDir, cacheDir := RunnerIsolatedTmpDir(dir), RunnerIsolatedCacheDir(dir)
	delete(host.dirs, tmpDir)
	delete(host.dirs, cacheDir)

	dry, err := mgr.Start("iso-restart", false, true)
	if err != nil || !dry.OK {
		t.Fatalf("dry-run start failed: err=%v rec=%+v", err, dry)
	}
	if host.hasDir(tmpDir) || host.hasDir(cacheDir) {
		t.Fatal("dry-run start must not create isolated dirs")
	}

	started, err := mgr.Start("iso-restart", false, false)
	if err != nil || !started.OK {
		t.Fatalf("start failed: err=%v rec=%+v", err, started)
	}
	if !host.hasDir(tmpDir) || !host.hasDir(cacheDir) {
		t.Fatal("start did not recreate missing isolated dirs")
	}

	delete(host.dirs, tmpDir)
	delete(host.dirs, cacheDir)
	restarted, err := mgr.Restart("iso-restart", false, 0, true, false)
	if err != nil || !restarted.OK {
		t.Fatalf("restart failed: err=%v rec=%+v", err, restarted)
	}
	if !host.hasDir(tmpDir) || !host.hasDir(cacheDir) {
		t.Fatal("restart did not recreate missing isolated dirs")
	}
	plist := string(host.files[RunnerPlistPath(home, "iso-restart")])
	for _, want := range []string{"FOO", "bar", RunnerSocketSafeTmpDir(home, dir), tmpDir, cacheDir} {
		if !strings.Contains(plist, want) {
			t.Fatalf("restart plist missing %q: %s", want, plist)
		}
	}
}
