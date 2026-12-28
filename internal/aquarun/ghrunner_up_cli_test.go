package aquarun

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunnerUpDryRunHasNoSideEffects(t *testing.T) {
	tarBytes := makeRunnerTarGz(t)
	gh, downloads := newReleaseGitHubForOps(t, tarBytes)
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	host.aquaReady = false
	host.aquaDetail = "user e2e has no active GUI session"
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	ensureCalls := 0
	mgr.EnsureAquaFn = func(mode, user string) error {
		ensureCalls++
		return nil
	}
	rec, err := mgr.Up(UpOptions{
		URL: upTestURL, DryRun: true,
		TokenOptions: TokenOptions{Token: "reg-token", Getenv: envLookupNone},
	})
	if err != nil || !rec.OK || !rec.DryRun || rec.Action != "up" {
		t.Fatalf("dry-run up failed: err=%v rec=%+v", err, rec)
	}
	if len(rec.PlannedChanges) == 0 || rec.RunnerID != "demo" {
		t.Fatalf("expected planned changes and default id: %+v", rec)
	}
	if ensureCalls != 0 || len(host.files) != 0 || len(host.dirs) != 0 || len(host.bootstrapped) != 0 || downloads.Load() != 0 {
		t.Fatalf("dry-run must have zero side effects: ensure=%d files=%d dirs=%d bootstraps=%d downloads=%d",
			ensureCalls, len(host.files), len(host.dirs), len(host.bootstrapped), downloads.Load())
	}
}

func TestRunnerUpAutoConnectsAquaAndStarts(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	host.aquaReady = false
	host.aquaDetail = "user e2e has no active GUI session"
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: RunnerInstallDir(home, "alpha"), Mode: RunnerModeHost, SessionType: RunnerSessionAqua}, seedRunnerOptions{
		createDir: true, createPlist: true,
		dotRunner: dotRunnerFixture("mac-alpha", upTestURL),
	})
	ensureCalls := 0
	mgr.EnsureAquaFn = func(mode, user string) error {
		ensureCalls++
		if mode != RunnerModeHost || user != "e2e" {
			return fmt.Errorf("unexpected ensure args mode=%q user=%q", mode, user)
		}
		host.aquaReady = true
		host.aquaDetail = "Aqua session active"
		return nil
	}
	rec, err := mgr.Up(UpOptions{URL: upTestURL})
	if err != nil || !rec.OK || rec.Action != "up" {
		t.Fatalf("auto-connect up failed: err=%v rec=%+v", err, rec)
	}
	if ensureCalls != 1 || rec.Status != RunnerStateRunningIdle || !rec.AquaReady || len(host.bootstrapped) != 1 {
		t.Fatalf("unexpected auto-connect result: ensure=%d rec=%+v bootstraps=%v", ensureCalls, rec, host.bootstrapped)
	}
}

func TestRunnerUpNoConnectSkipsAutoConnectAndReturnsPendingAqua(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	host.aquaReady = false
	host.aquaDetail = "user e2e has no active GUI session"
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: RunnerInstallDir(home, "alpha"), Mode: RunnerModeHost, SessionType: RunnerSessionAqua}, seedRunnerOptions{
		createDir: true, createPlist: true,
		dotRunner: dotRunnerFixture("mac-alpha", upTestURL),
	})
	ensureCalls := 0
	mgr.EnsureAquaFn = func(mode, user string) error {
		ensureCalls++
		host.aquaReady = true
		return nil
	}
	rec, err := mgr.Up(UpOptions{URL: upTestURL, NoConnect: true})
	if err == nil || rec.OK || rec.Action != "up" {
		t.Fatalf("expected pending_aqua failure: err=%v rec=%+v", err, rec)
	}
	if ensureCalls != 0 {
		t.Fatalf("--no-connect must skip EnsureAquaFn, got %d calls", ensureCalls)
	}
	if rec.Code != "pending_aqua" || rec.Status != RunnerStatePendingAqua || rec.ExitCode != 1 {
		t.Fatalf("unexpected pending_aqua receipt: %+v", rec)
	}
	if len(rec.NextActions) == 0 || !strings.Contains(rec.Error, "Aqua session not ready") {
		t.Fatalf("expected pending_aqua actions/error: %+v", rec)
	}
}

func TestRunnerUpAutoConnectFailureDegradesToPendingAqua(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	host.aquaReady = false
	host.aquaDetail = "user e2e has no active GUI session"
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: RunnerInstallDir(home, "alpha"), Mode: RunnerModeHost, SessionType: RunnerSessionAqua}, seedRunnerOptions{
		createDir: true, createPlist: true,
		dotRunner: dotRunnerFixture("mac-alpha", upTestURL),
	})
	mgr.EnsureAquaFn = func(mode, user string) error { return errors.New("connect boom") }
	rec, err := mgr.Up(UpOptions{URL: upTestURL})
	if err == nil || rec.OK || rec.Action != "up" || rec.Code != "pending_aqua" {
		t.Fatalf("expected degraded pending_aqua: err=%v rec=%+v", err, rec)
	}
	foundWarning := false
	for _, w := range rec.Warnings {
		if strings.Contains(w, "auto-connect Aqua session") && strings.Contains(w, "connect boom") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("expected auto-connect warning, got %v", rec.Warnings)
	}
}

func newUpRemoteServer(t *testing.T, respond func(call int, w http.ResponseWriter, r *http.Request)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer remote-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		respond(int(calls.Add(1)), w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func writeUpRemoteRunners(w http.ResponseWriter, status string, busy bool) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"total_count": 1,
		"runners": []map[string]any{{
			"id": 101, "name": "mac-alpha", "os": "macOS", "status": status, "busy": busy,
			"labels": []map[string]any{{"name": "self-hosted"}, {"name": "macOS"}},
		}},
	})
}

func seedUpRemoteRunner(t *testing.T, host *fakeRunnerHost, home, id, targetURL string) {
	t.Helper()
	seedFakeRunner(t, host, home, RunnerRecord{ID: id, Dir: RunnerInstallDir(home, id), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true,
		dotRunner: opsDotRunner("101", "mac-alpha", targetURL),
	})
}

func TestRunnerUpWaitOnlinePollsUntilOnline(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	srv, calls := newUpRemoteServer(t, func(call int, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/repos/acme/demo/actions/runners" {
			http.NotFound(w, r)
			return
		}
		if call == 1 {
			writeUpRemoteRunners(w, "offline", false)
			return
		}
		writeUpRemoteRunners(w, "online", true)
	})
	targetURL := srv.URL + "/acme/demo"
	gh := &GitHubClient{
		HTTPClient: srv.Client(),
		GHTokenFn:  func(string) (string, error) { return "remote-token", nil },
	}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	sleeps := 0
	mgr.Sleep = func(time.Duration) { sleeps++ }
	seedUpRemoteRunner(t, host, home, "alpha", targetURL)
	rec, err := mgr.Up(UpOptions{URL: targetURL, WaitOnlineSec: 3})
	if err != nil || !rec.OK || rec.Action != "up" || rec.Runner == nil {
		t.Fatalf("wait-online up failed: err=%v rec=%+v", err, rec)
	}
	if rec.Runner.RemoteStatus != "online" || rec.Runner.RemoteBusy == nil || !*rec.Runner.RemoteBusy ||
		strings.Join(rec.Runner.RemoteLabels, ",") != "self-hosted,macOS" {
		t.Fatalf("remote fields not populated: %+v", rec.Runner)
	}
	if calls.Load() != 2 || sleeps != 1 {
		t.Fatalf("expected 2 polls and 1 sleep, got calls=%d sleeps=%d", calls.Load(), sleeps)
	}
	for _, w := range rec.Warnings {
		if strings.Contains(w, "timed out") {
			t.Fatalf("unexpected timeout warning: %v", rec.Warnings)
		}
	}
}

func TestRunnerUpWaitOnlineTimeoutAndAPIErrorDegradeToWarning(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		home := "/Users/e2e"
		host := newFakeHost(RunnerModeHost, "e2e", 501, home)
		srv, calls := newUpRemoteServer(t, func(call int, w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v3/repos/acme/demo/actions/runners" {
				http.NotFound(w, r)
				return
			}
			writeUpRemoteRunners(w, "offline", false)
		})
		targetURL := srv.URL + "/acme/demo"
		gh := &GitHubClient{
			HTTPClient: srv.Client(),
			GHTokenFn:  func(string) (string, error) { return "remote-token", nil },
		}
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
		sleeps := 0
		mgr.Sleep = func(time.Duration) { sleeps++ }
		seedUpRemoteRunner(t, host, home, "alpha", targetURL)
		rec, err := mgr.Up(UpOptions{URL: targetURL, WaitOnlineSec: 2})
		if err != nil || !rec.OK || rec.ExitCode != 0 || rec.Action != "up" {
			t.Fatalf("timeout must not fail up: err=%v rec=%+v", err, rec)
		}
		if calls.Load() != 2 || sleeps != 1 {
			t.Fatalf("expected 2 polls and 1 sleep, got calls=%d sleeps=%d", calls.Load(), sleeps)
		}
		found := false
		for _, w := range rec.Warnings {
			if strings.Contains(w, "timed out") && strings.Contains(w, "online") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected timeout warning, got %v", rec.Warnings)
		}
		if rec.Runner == nil || rec.Runner.RemoteStatus != "offline" {
			t.Fatalf("expected offline remote status, got %+v", rec.Runner)
		}
	})

	t.Run("api error", func(t *testing.T) {
		home := "/Users/e2e"
		host := newFakeHost(RunnerModeHost, "e2e", 501, home)
		srv, calls := newUpRemoteServer(t, func(call int, w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
		targetURL := srv.URL + "/acme/demo"
		gh := &GitHubClient{
			HTTPClient: srv.Client(),
			GHTokenFn:  func(string) (string, error) { return "remote-token", nil },
		}
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
		mgr.Sleep = func(time.Duration) {}
		seedUpRemoteRunner(t, host, home, "alpha", targetURL)
		rec, err := mgr.Up(UpOptions{URL: targetURL, WaitOnlineSec: 2})
		if err != nil || !rec.OK || rec.ExitCode != 0 || rec.Action != "up" {
			t.Fatalf("API error must not fail up: err=%v rec=%+v", err, rec)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected API error to stop polling after 1 call, got %d", calls.Load())
		}
		found := false
		for _, w := range rec.Warnings {
			if strings.Contains(w, "remote status check failed") && strings.Contains(w, "HTTP 500") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected remote API warning, got %v", rec.Warnings)
		}
	})

	t.Run("auth not ready skips silently", func(t *testing.T) {
		home := "/Users/e2e"
		host := newFakeHost(RunnerModeHost, "e2e", 501, home)
		srv, calls := newUpRemoteServer(t, func(call int, w http.ResponseWriter, r *http.Request) {
			writeUpRemoteRunners(w, "online", false)
		})
		targetURL := srv.URL + "/acme/demo"
		gh := &GitHubClient{
			HTTPClient: srv.Client(),
			GHTokenFn:  func(string) (string, error) { return "", errors.New("no github token") },
		}
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
		seedUpRemoteRunner(t, host, home, "alpha", targetURL)
		rec, err := mgr.Up(UpOptions{URL: targetURL, WaitOnlineSec: 2})
		if err != nil || !rec.OK || calls.Load() != 0 {
			t.Fatalf("auth-not-ready wait must be skipped: err=%v rec=%+v calls=%d", err, rec, calls.Load())
		}
		if rec.Runner == nil || rec.Runner.RemoteStatus != "" {
			t.Fatalf("remote status must stay empty when auth is unavailable: %+v", rec.Runner)
		}
	})
}

func TestRunnerUpCLIParsing(t *testing.T) {
	cfgPath := "/tmp/aquarun-up-config.json"
	opts, common, err := parseRunnerUpArgs([]string{
		"acme/demo", "--dry-run", "--id", "custom", "--wait-online", "0",
		"--labels", "mac,ci", "--env", "FOO=bar", "--mode", "host",
	}, cfgPath)
	if err != nil {
		t.Fatalf("parseRunnerUpArgs failed: %v", err)
	}
	if opts.URL != "acme/demo" || !opts.DryRun || opts.ID != "custom" || opts.WaitOnlineSec != 0 {
		t.Fatalf("unexpected parsed options: %+v", opts)
	}
	if len(opts.Labels) != 1 || opts.Labels[0] != "mac,ci" || opts.Env["FOO"] != "bar" {
		t.Fatalf("unexpected labels/env: %+v", opts)
	}
	if common.mode == nil || *common.mode != "host" {
		t.Fatalf("expected --mode host, got %+v", common.mode)
	}

	opts, common, err = parseRunnerUpArgs([]string{
		"--no-adopt", "--no-connect", "--remote-name", "upstream", "owner/repo",
		"--wait-online=5", "--json",
	}, cfgPath)
	if err != nil {
		t.Fatalf("parseRunnerUpArgs flags-before-positional failed: %v", err)
	}
	if opts.URL != "owner/repo" || !opts.NoAdopt || !opts.NoConnect || opts.RemoteName != "upstream" || opts.WaitOnlineSec != 5 {
		t.Fatalf("unexpected parsed options: %+v", opts)
	}
	if common.json == nil || !*common.json {
		t.Fatal("expected --json")
	}

	opts, _, err = parseRunnerUpArgs([]string{"--url", "https://github.com/acme/demo", "acme/demo"}, cfgPath)
	if err != nil {
		t.Fatalf("equivalent --url and positional should be accepted: %v", err)
	}
	if opts.URL == "" {
		t.Fatal("expected resolved URL")
	}

	for _, argv := range [][]string{
		{"--url", "https://github.com/acme/demo", "acme/other"},
		{"acme/demo", "acme/other"},
		{"acme/demo", "--wait-online", "-1"},
		{"acme/demo", "--env", "NOEQUALS"},
		{"acme/demo", "--no-such-flag"},
	} {
		if _, _, err := parseRunnerUpArgs(argv, cfgPath); err == nil {
			t.Fatalf("expected parse error for %v", argv)
		}
	}
	if rc := runRunnerUp([]string{"acme/demo", "--wait-online", "-1"}); rc != 2 {
		t.Fatalf("runRunnerUp invalid args = %d, want 2", rc)
	}
}

type delayedStopHost struct {
	*fakeRunnerHost
	bootedOut    bool
	printsAfter  int
	delayPolls   int
}

func (h *delayedStopHost) LaunchctlBootout(label, plistPath string) error {
	h.bootedOut = true
	return nil
}

func (h *delayedStopHost) LaunchctlPrint(label string) (LaunchdStatus, error) {
	if h.bootedOut {
		h.printsAfter++
		if h.printsAfter <= h.delayPolls {
			return LaunchdStatus{Loaded: true, PID: 7777, State: "running"}, nil
		}
		return LaunchdStatus{}, nil
	}
	return h.fakeRunnerHost.LaunchctlPrint(label)
}

func TestRunnerStopWaitsForAsyncBootoutExit(t *testing.T) {
	home := "/Users/e2e"
	base := newFakeHost(RunnerModeHost, "e2e", 501, home)
	running := LaunchdStatus{Loaded: true, PID: 7777, State: "running"}
	seedFakeRunner(t, base, home, RunnerRecord{ID: "alpha", Dir: RunnerInstallDir(home, "alpha"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true, launchd: &running,
		dotRunner: dotRunnerFixture("mac-alpha", upTestURL),
	})
	host := &delayedStopHost{fakeRunnerHost: base, delayPolls: 2}
	mgr := &RunnerManager{
		ConfigPath:  filepath.Join(t.TempDir(), "missing.json"),
		Config:      DefaultConfig(),
		Actor:       "tester",
		EventsPath:  filepath.Join(t.TempDir(), "events.jsonl"),
		CacheDir:    filepath.Join(t.TempDir(), "cache"),
		HostFactory: func(mode string) (RunnerHost, error) { return host, nil },
	}
	sleeps := 0
	mgr.Sleep = func(time.Duration) { sleeps++ }

	rec, err := mgr.Stop("alpha", false, 0, false, false)
	if err != nil || !rec.OK || rec.Status != RunnerStateStopped {
		t.Fatalf("expected stop to wait for async bootout exit: err=%v rec=%+v", err, rec)
	}
	if sleeps != 2 || host.printsAfter != 4 {
		t.Fatalf("expected 2 sleeps and 4 post-bootout prints (3 polls + 1 inspect), got sleeps=%d prints=%d", sleeps, host.printsAfter)
	}
}
