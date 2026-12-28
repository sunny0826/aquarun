package aquarun

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestConfigOffscreenUsersLoadSaveAndClean(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	payload := `{"user":"e2e1","offscreen_users":[{"user":" e2e2 ","ssh_key":"~/.ssh/id_e2e2"},{"user":""},{"user":"e2e2","ssh_key":"/ignored"},{"user":"e2e3"}]}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(path)
	if len(cfg.OffscreenUsers) != 2 || cfg.OffscreenUsers[0].User != "e2e2" || cfg.OffscreenUsers[1].User != "e2e3" {
		t.Fatalf("unexpected cleaned offscreen_users: %+v", cfg.OffscreenUsers)
	}
	if !strings.HasSuffix(cfg.OffscreenUsers[0].SSHKey, "/.ssh/id_e2e2") || strings.HasPrefix(cfg.OffscreenUsers[0].SSHKey, "~") {
		t.Fatalf("ssh_key not expanded: %+v", cfg.OffscreenUsers[0])
	}

	savePath := filepath.Join(dir, "saved.json")
	if err := SaveConfig(savePath, cfg); err != nil {
		t.Fatal(err)
	}
	roundTrip := LoadConfig(savePath)
	if !slices.Equal(roundTrip.OffscreenUsers, cfg.OffscreenUsers) {
		t.Fatalf("round-trip mismatch: %+v vs %+v", roundTrip.OffscreenUsers, cfg.OffscreenUsers)
	}
}

func TestConfigAllOffscreenUsersAndKeyResolution(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	defaultKey := filepath.Join(home, ".ssh", "id_e2e4_local")
	if err := os.WriteFile(defaultKey, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		User:   "e2e1",
		SSHKey: "/keys/primary",
		OffscreenUsers: []OffscreenUserConfig{
			{User: "e2e2", SSHKey: "/keys/e2e2"},
			{User: "e2e1", SSHKey: "/keys/dup"},
			{User: "e2e3"},
		},
	}
	all := cfg.AllOffscreenUsers()
	var users []string
	for _, u := range all {
		users = append(users, u.User)
	}
	if !slices.Equal(users, []string{"e2e1", "e2e2", "e2e3"}) {
		t.Fatalf("unexpected merged users: %v", users)
	}

	if got := cfg.ResolveOffscreenSSHKey("e2e2", "/explicit"); got != "/explicit" {
		t.Fatalf("fallbackKey should win, got %q", got)
	}
	if got := cfg.ResolveOffscreenSSHKey("e2e2", ""); got != "/keys/e2e2" {
		t.Fatalf("offscreen_users key not used: %q", got)
	}
	if got := cfg.ResolveOffscreenSSHKey("e2e1", ""); got != "/keys/dup" {
		t.Fatalf("matching offscreen_users key should beat primary key: %q", got)
	}
	primaryCfg := Config{User: "e2e1", SSHKey: "/keys/primary"}
	if got := primaryCfg.ResolveOffscreenSSHKey("e2e1", ""); got != "/keys/primary" {
		t.Fatalf("primary key not used: %q", got)
	}
	if got := cfg.ResolveOffscreenSSHKey("e2e4", ""); got != defaultKey {
		t.Fatalf("default ~/.ssh/id_<user>_local not used: %q", got)
	}
	if got := cfg.ResolveOffscreenSSHKey("e2e3", ""); got != "/keys/primary" {
		t.Fatalf("final fallback should be c.SSHKey: %q", got)
	}
}

func TestAddAndRemoveOffscreenUser(t *testing.T) {
	cfg := Config{User: "e2e1"}
	updated, changed := AddOffscreenUser(cfg, "e2e2", "~/.ssh/id_e2e2")
	if !changed || len(updated.OffscreenUsers) != 1 || updated.OffscreenUsers[0].User != "e2e2" {
		t.Fatalf("add failed: changed=%t cfg=%+v", changed, updated)
	}
	if _, changed := AddOffscreenUser(updated, "e2e2", "~/.ssh/id_e2e2"); changed {
		t.Fatal("duplicate add should report unchanged")
	}
	updated, changed = AddOffscreenUser(updated, "e2e2", "/keys/new")
	if !changed || updated.OffscreenUsers[0].SSHKey != "/keys/new" {
		t.Fatalf("key update failed: changed=%t cfg=%+v", changed, updated)
	}
	if _, changed := AddOffscreenUser(updated, "  ", "/k"); changed {
		t.Fatal("empty user must be rejected")
	}
	updated, changed = RemoveOffscreenUser(updated, "e2e2")
	if !changed || len(updated.OffscreenUsers) != 0 {
		t.Fatalf("remove failed: changed=%t cfg=%+v", changed, updated)
	}
	if _, changed := RemoveOffscreenUser(updated, "e2e2"); changed {
		t.Fatal("removing missing user should report unchanged")
	}
}

func TestRunConfigAddAndRemoveUser(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if rc := RunConfig([]string{"--config", cfgPath, "add-user", "e2e2", "--ssh-key", "~/.ssh/id_e2e2"}); rc != 0 {
		t.Fatalf("add-user rc=%d", rc)
	}
	if rc := RunConfig([]string{"--config", cfgPath, "--ssh-key", "/keys/e2e3", "add-user", "e2e3"}); rc != 0 {
		t.Fatalf("add-user flags-before-positional rc=%d", rc)
	}
	cfg := LoadConfig(cfgPath)
	if len(cfg.OffscreenUsers) != 2 || cfg.OffscreenUsers[1].User != "e2e3" || cfg.OffscreenUsers[1].SSHKey != "/keys/e2e3" {
		t.Fatalf("unexpected config after add-user: %+v", cfg.OffscreenUsers)
	}
	if rc := RunConfig([]string{"--config", cfgPath, "remove-user", "e2e2"}); rc != 0 {
		t.Fatalf("remove-user rc=%d", rc)
	}
	cfg = LoadConfig(cfgPath)
	if len(cfg.OffscreenUsers) != 1 || cfg.OffscreenUsers[0].User != "e2e3" {
		t.Fatalf("unexpected config after remove-user: %+v", cfg.OffscreenUsers)
	}
	if rc := RunConfig([]string{"--config", cfgPath, "add-user"}); rc != 2 {
		t.Fatalf("missing username rc=%d want 2", rc)
	}
}

func TestCollectHostsMultiOffscreenUsers(t *testing.T) {
	hostLocal := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	hostA := newFakeHost(RunnerModeOffscreen, "e2e1", 502, "/Users/e2e1")
	hostB := newFakeHost(RunnerModeOffscreen, "e2e2", 503, "/Users/e2e2")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"user":"e2e1","offscreen_users":[{"user":"e2e2"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(cfgPath)
	mgr := &RunnerManager{
		ConfigPath: cfgPath,
		Config:     cfg,
		HostFactoryForUser: func(mode, user string) (RunnerHost, error) {
			if mode == RunnerModeHost {
				return hostLocal, nil
			}
			switch user {
			case "e2e1":
				return hostA, nil
			case "e2e2":
				return hostB, nil
			}
			return nil, os.ErrNotExist
		},
	}
	entries, _, err := mgr.collectHosts()
	if err != nil {
		t.Fatalf("collectHosts: %v", err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.mode+":"+e.host.User())
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"host:xd", "offscreen:e2e1", "offscreen:e2e2"}) {
		t.Fatalf("unexpected host entries: %v", got)
	}

	mgr.FlagUser = "e2e2"
	entries, _, err = mgr.collectHosts()
	if err != nil {
		t.Fatalf("collectHosts with --user: %v", err)
	}
	got = nil
	for _, e := range entries {
		got = append(got, e.mode+":"+e.host.User())
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"host:xd", "offscreen:e2e2"}) {
		t.Fatalf("explicit --user must restrict offscreen host: %v", got)
	}
}

func TestSortRunnerViewsUsesUserTiebreaker(t *testing.T) {
	views := []RunnerView{
		{ID: "demo", Mode: RunnerModeOffscreen, User: "e2e2"},
		{ID: "demo", Mode: RunnerModeOffscreen, User: "e2e1"},
		{ID: "demo", Mode: RunnerModeHost, User: "xd"},
	}
	sortRunnerViews(views)
	if views[0].Mode != RunnerModeHost || views[1].User != "e2e1" || views[2].User != "e2e2" {
		t.Fatalf("unexpected sort order: %+v", views)
	}
}

func TestRememberOffscreenUser(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := SaveConfig(cfgPath, Config{User: "e2e1", SharedRoot: DefaultSharedRoot, Timeout: DefaultTimeout}); err != nil {
		t.Fatal(err)
	}
	mgr := &RunnerManager{ConfigPath: cfgPath, Config: LoadConfig(cfgPath)}
	var rec RunnerReceipt
	mgr.rememberOffscreenUser(&rec, RunnerModeOffscreen, "e2e2")
	cfg := LoadConfig(cfgPath)
	if len(cfg.OffscreenUsers) != 1 || cfg.OffscreenUsers[0].User != "e2e2" {
		t.Fatalf("user not remembered: %+v", cfg.OffscreenUsers)
	}
	mgr.rememberOffscreenUser(&rec, RunnerModeOffscreen, "e2e2")
	raw, _ := os.ReadFile(cfgPath)
	var parsed Config
	_ = json.Unmarshal(raw, &parsed)
	if len(parsed.OffscreenUsers) != 1 {
		t.Fatalf("duplicate remember: %+v", parsed.OffscreenUsers)
	}
	mgr.rememberOffscreenUser(&rec, RunnerModeOffscreen, "e2e1")
	if len(LoadConfig(cfgPath).OffscreenUsers) != 1 {
		t.Fatal("primary user must not be added to offscreen_users")
	}
	if len(rec.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", rec.Warnings)
	}
}

func TestRunnerUpExplicitUserFiltersAndShiftsID(t *testing.T) {
	tarBytes := makeRunnerTarGz(t)
	srv, _ := newRunnerReleaseServer(t, tarBytes)
	gh := &GitHubClient{
		HTTPClient:            srv.Client(),
		RunnerReleasesAPIBase: srv.URL,
		GHTokenFn:             func(string) (string, error) { return "gh-token", nil },
	}
	homeA, homeB := "/Users/e2e1", "/Users/e2e2"
	hostLocal := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	hostA := newFakeHost(RunnerModeOffscreen, "e2e1", 502, homeA)
	hostB := newFakeHost(RunnerModeOffscreen, "e2e2", 503, homeB)
	seedFakeRunner(t, hostA, homeA, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(homeA, "demo"), Mode: RunnerModeOffscreen, User: "e2e1"}, seedRunnerOptions{
		createDir: true, createPlist: true,
		dotRunner: dotRunnerFixture("demo", upTestURL),
	})
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"user":"e2e1","ssh_key":"/keys/e2e1","offscreen_users":[{"user":"e2e2","ssh_key":"/keys/e2e2"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := &RunnerManager{
		ConfigPath: cfgPath,
		Config:     LoadConfig(cfgPath),
		FlagUser:   "e2e2",
		Actor:      "tester",
		GitHub:     gh,
		EventsPath: filepath.Join(t.TempDir(), "events.jsonl"),
		CacheDir:   t.TempDir(),
		GOARCH:     "arm64",
		GOOS:       "darwin",
		HostFactoryForUser: func(mode, user string) (RunnerHost, error) {
			if mode == RunnerModeHost {
				return hostLocal, nil
			}
			switch user {
			case "e2e1":
				return hostA, nil
			case "e2e2":
				return hostB, nil
			}
			return nil, os.ErrNotExist
		},
	}
	rec, err := mgr.Up(UpOptions{
		URL: upTestURL, WaitOnlineSec: 0,
		TokenOptions: TokenOptions{Token: "reg-token", Getenv: envLookupNone},
	})
	if err != nil || !rec.OK {
		t.Fatalf("multi-user up failed: err=%v rec=%+v", err, rec)
	}
	if rec.User != "e2e2" || rec.RunnerID != "demo-2" {
		t.Fatalf("expected e2e2 demo-2, got user=%q id=%q", rec.User, rec.RunnerID)
	}
	if !hostB.hasFile(RunnerDescriptorPath(homeB, "demo-2")) {
		t.Fatal("expected demo-2 descriptor on e2e2")
	}
	if hostB.hasFile(RunnerDescriptorPath(homeB, "demo")) {
		t.Fatal("must not reuse e2e1 runner id on e2e2")
	}
	if !hostA.hasFile(RunnerDescriptorPath(homeA, "demo")) {
		t.Fatal("e2e1 runner must remain untouched")
	}
	if !strings.Contains(rec.Warnings[0], "already in use") && !containsWarning(rec.Warnings, "already in use") {
		t.Fatalf("expected id shift warning, got %+v", rec.Warnings)
	}
}

func containsWarning(warnings []string, sub string) bool {
	for _, w := range warnings {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

func newTwoOffscreenManager(t *testing.T) (*RunnerManager, *fakeRunnerHost, *fakeRunnerHost) {
	t.Helper()
	a := newFakeHost(RunnerModeOffscreen, "alpha", 501, "/Users/alpha")
	b := newFakeHost(RunnerModeOffscreen, "beta", 502, "/Users/beta")
	m, p := newFakeManager(t, nil, nil)
	m.FlagMode = RunnerModeOffscreen
	m.Config = Config{User: a.user, OffscreenUsers: []OffscreenUserConfig{{User: b.user}}}
	if err := SaveConfig(p, m.Config); err != nil {
		t.Fatal(err)
	}
	m.HostFactoryForUser = func(mode, user string) (RunnerHost, error) {
		if user == a.user {
			return a, nil
		}
		if user == b.user {
			return b, nil
		}
		return nil, os.ErrNotExist
	}
	return m, a, b
}

func TestRunnerUpMatchesAndStartsExactOffscreenUser(t *testing.T) {
	m, a, b := newTwoOffscreenManager(t)
	seedFakeRunner(t, a, a.home, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(a.home, "demo")}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("demo", "https://github.com/other/demo"),
	})
	seedFakeRunner(t, b, b.home, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(b.home, "demo")}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("demo", upTestURL),
	})
	rec, err := m.Up(UpOptions{URL: upTestURL, WaitOnlineSec: 0})
	if err != nil || !rec.OK || rec.User != b.user || rec.Mode != RunnerModeOffscreen {
		t.Fatalf("up failed: err=%v user=%q mode=%q rec=%+v", err, rec.User, rec.Mode, rec)
	}
	if len(a.bootstrapped) != 0 || len(b.bootstrapped) != 1 {
		t.Fatalf("must start only beta's runner: alpha=%v beta=%v", a.bootstrapped, b.bootstrapped)
	}
}

func TestCollectHostsEnvUserPriority(t *testing.T) {
	m, a, b := newTwoOffscreenManager(t)
	seedFakeRunner(t, a, a.home, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(a.home, "demo")}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("demo", "https://github.com/other/demo"),
	})
	seedFakeRunner(t, b, b.home, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(b.home, "demo")}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("demo", upTestURL),
	})
	m.EnvUser = b.user
	entries, _, err := m.collectHosts()
	if err != nil || len(entries) == 0 || entries[0].host.User() != b.user {
		t.Fatalf("AQUARUN_USER must scan first: entries=%+v err=%v", entries, err)
	}
	rec, err := m.Status("demo")
	if err != nil || rec.User != b.user {
		t.Fatalf("status must resolve AQUARUN_USER first: user=%q err=%v", rec.User, err)
	}
	m.FlagUser = a.user
	entries, _, err = m.collectHosts()
	if err != nil || len(entries) == 0 || entries[0].host.User() != a.user {
		t.Fatalf("--user must keep highest priority: entries=%+v err=%v", entries, err)
	}
}

func TestAdoptSelectsDirOwnerAcrossOffscreenUsers(t *testing.T) {
	m, a, b := newTwoOffscreenManager(t)
	dir := b.home + "/legacy/demo"
	seedLegacyRunner(t, b, b.home, legacySeedOptions{
		Dir: dir, Label: "actions.runner.acme-demo.demo", AgentName: "demo", GitHubURL: upTestURL, RunsvcInBin: true,
	})
	rec, err := m.Adopt(AdoptOptions{Dir: dir, ID: "demo", NoStart: true})
	if err != nil || !rec.OK || rec.User != b.user {
		t.Fatalf("adopt must resolve dir owner beta: user=%q err=%v rec=%+v", rec.User, err, rec)
	}
	if !b.hasFile(RunnerDescriptorPath(b.home, "demo")) || a.hasFile(RunnerDescriptorPath(a.home, "demo")) {
		t.Fatal("adopted descriptor must live on beta only")
	}
}

func TestStartAndCleanAllTargetEachOffscreenUser(t *testing.T) {
	m, a, b := newTwoOffscreenManager(t)
	logs := map[*fakeRunnerHost]string{}
	for _, h := range []*fakeRunnerHost{a, b} {
		dir := RunnerInstallDir(h.home, "demo")
		seedFakeRunner(t, h, h.home, RunnerRecord{ID: "demo", Dir: dir}, seedRunnerOptions{createDir: true, createPlist: true})
		log := filepath.Join(dir, "_diag", "Runner_20260101.log")
		seedRunnerFile(h, log, "log", 0o644)
		logs[h] = log
	}
	started, err := m.Start("", true, false)
	if err != nil || !started.OK || len(started.Runners) != 2 {
		t.Fatalf("start --all failed: err=%v rec=%+v", err, started)
	}
	if len(a.bootstrapped) != 1 || len(b.bootstrapped) != 1 {
		t.Fatalf("start --all must start both users' runners: alpha=%v beta=%v", a.bootstrapped, b.bootstrapped)
	}
	cleaned, err := m.Clean(CleanOptions{All: true})
	if err != nil || !cleaned.OK || cleaned.ReleasedBytes != 6 {
		t.Fatalf("clean --all failed: err=%v rec=%+v", err, cleaned)
	}
	for h, log := range logs {
		if h.hasFile(log) {
			t.Fatalf("clean --all missed %s runner log %s", h.user, log)
		}
	}
}

func TestRunnerUpPrefersEnvUserAmongSameTargetRunners(t *testing.T) {
	m, a, b := newTwoOffscreenManager(t)
	seedFakeRunner(t, a, a.home, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(a.home, "demo")}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("demo", upTestURL),
	})
	seedFakeRunner(t, b, b.home, RunnerRecord{ID: "demo-2", Dir: RunnerInstallDir(b.home, "demo-2")}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("demo-2", upTestURL),
	})
	m.EnvUser = b.user
	rec, err := m.Up(UpOptions{URL: upTestURL})
	if err != nil || !rec.OK {
		t.Fatalf("up with EnvUser failed: err=%v rec=%+v", err, rec)
	}
	if rec.User != b.user || len(a.bootstrapped) != 0 || len(b.bootstrapped) != 1 {
		t.Fatalf("expected EnvUser %s selected, got user=%s alpha=%v beta=%v", b.user, rec.User, a.bootstrapped, b.bootstrapped)
	}
}
