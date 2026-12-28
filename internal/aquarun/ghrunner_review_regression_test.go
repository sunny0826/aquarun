package aquarun

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGitHubClientDoesNotLeakDotComTokenToEnterpriseHost(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_dotcom_secret_token")
	t.Setenv("GH_TOKEN", "ghp_dotcom_secret_token_2")
	t.Setenv("GH_ENTERPRISE_TOKEN", "")
	t.Setenv("GITHUB_ENTERPRISE_TOKEN", "")
	t.Setenv("PATH", t.TempDir())

	gh := &GitHubClient{
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if auth := r.Header.Get("Authorization"); strings.Contains(auth, "dotcom_secret") {
					t.Errorf("github.com token leaked to %s: %s", r.URL.Host, auth)
				}
				return nil, errors.New("no network")
			}),
		},
	}
	target, err := ParseGitHubRunnerURL("https://ghe.example.org/acme/demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gh.ListRemoteRunners(target, TokenOptions{}); err == nil {
		t.Fatal("expected error without enterprise credentials")
	}
	if _, _, err := gh.ResolveRunnerToken(target, "registration", TokenOptions{}); err == nil {
		t.Fatal("expected error without enterprise credentials")
	}
	if probe := gh.ProbeAuthReadiness(target); probe.Ready {
		t.Fatalf("enterprise probe must not report ready using github.com GITHUB_TOKEN: %+v", probe)
	}

	// Enterprise-scoped env var works for enterprise hosts; github.com keeps GITHUB_TOKEN.
	t.Setenv("GH_ENTERPRISE_TOKEN", "ghe_enterprise_only")
	if probe := gh.ProbeAuthReadiness(target); !probe.Ready || probe.Source != "env:GH_ENTERPRISE_TOKEN" {
		t.Fatalf("expected enterprise token source, got %+v", probe)
	}
	dotCom, _ := ParseGitHubRunnerURL("https://github.com/acme/demo")
	if probe := gh.ProbeAuthReadiness(dotCom); !probe.Ready || probe.Source != "env:GITHUB_TOKEN" {
		t.Fatalf("expected github.com token source, got %+v", probe)
	}
}

func TestExplicitModeNeverFallsBackToOtherHost(t *testing.T) {
	hostHome := "/Users/alice"
	host := newFakeHost(RunnerModeHost, "alice", 501, hostHome)
	dir := RunnerInstallDir(hostHome, "shared-id")
	seedFakeRunner(t, host, hostHome, RunnerRecord{ID: "shared-id", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true,
	})
	workFile := filepath.Join(dir, "_work", "keep.txt")
	host.files[workFile] = []byte("important")
	host.dirs[filepath.Join(dir, "_work")] = true

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.HostFactory = func(mode string) (RunnerHost, error) {
		if mode == RunnerModeOffscreen {
			return nil, errors.New("offscreen user unreachable")
		}
		return host, nil
	}

	if rec, err := mgr.Clean(CleanOptions{ID: "shared-id", Work: true}); err == nil || rec.OK {
		t.Fatalf("explicit offscreen clean must fail when offscreen host is unreachable: rec=%+v err=%v", rec, err)
	}
	if !host.hasFile(workFile) {
		t.Fatal("host _work directory was deleted despite explicit --mode offscreen")
	}
	if rec, err := mgr.Remove("shared-id", RemoveOptions{Force: true}); err == nil || rec.OK {
		t.Fatalf("explicit offscreen remove must fail when offscreen host is unreachable: rec=%+v err=%v", rec, err)
	}
	if !host.hasFile(RunnerDescriptorPath(hostHome, "shared-id")) {
		t.Fatal("host runner descriptor was deleted despite explicit --mode offscreen")
	}
}

func TestMergeRunnerDotPathPreservesExistingAndSystemDirs(t *testing.T) {
	got := MergeRunnerDotPath("/custom/existing/bin:/usr/bin:/bin\n", "/Users/e2e", []string{"~/flutter/bin", "/opt/tools"})
	parts := filepath.SplitList(got)
	wantOrder := []string{"/Users/e2e/flutter/bin", "/opt/tools", "/custom/existing/bin", "/usr/bin", "/bin"}
	lastIdx := -1
	for _, w := range wantOrder {
		idx := -1
		for i, p := range parts {
			if p == w {
				idx = i
				break
			}
		}
		if idx == -1 {
			t.Fatalf("expected %q in merged .path %q", w, got)
		}
		if idx < lastIdx {
			t.Fatalf("expected %q after index %d in %v", w, lastIdx, parts)
		}
		lastIdx = idx
	}
}

func TestAdoptManagesLegacyServiceMarkerAndRestoresOnDetachAndRollback(t *testing.T) {
	home := "/Users/alice"
	host := newFakeHost(RunnerModeHost, "alice", 501, home)
	dir := filepath.Join(home, "legacy-svc")
	legacyLabel := "actions.runner.acme-demo.svc"
	legacyPlist := filepath.Join(home, "Library", "LaunchAgents", legacyLabel+".plist")
	seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir:       dir,
		Label:     legacyLabel,
		TopRunsvc: true,
		Service:   legacyPlist + "\n",
		Launchd:   &LaunchdStatus{Loaded: true, PID: 200, State: "running"},
	})
	host.files[filepath.Join(dir, ".path")] = []byte("/custom/bin:/usr/bin:/bin\n")

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)

	// 1. Failed adopt after bootout must restore both legacy plist/.service AND re-bootstrap the running service.
	host.writeErrs[RunnerPlistPath(home, "svc-app")] = io.ErrShortWrite
	if _, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "svc-app", ExtraPaths: []string{"/opt/tools"}}); err == nil {
		t.Fatal("expected adopt failure when writing new plist fails")
	}
	if !host.hasFile(legacyPlist) || !host.hasFile(filepath.Join(dir, ".service")) {
		t.Fatal("rollback must restore legacy plist and .service marker")
	}
	if !host.launchd[legacyLabel].Running() {
		t.Fatalf("rollback must re-bootstrap previously running legacy LaunchAgent, got %+v", host.launchd[legacyLabel])
	}

	// 2. Stopped (unloaded OR loaded-but-not-running) legacy service must NOT be started on rollback.
	for _, stoppedState := range []LaunchdStatus{{}, {Loaded: true, State: "not running"}} {
		if stoppedState.Loaded {
			host.launchd[legacyLabel] = stoppedState
		} else {
			delete(host.launchd, legacyLabel)
		}
		host.bootstrapped = nil
		if _, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "svc-app"}); err == nil {
			t.Fatal("expected adopt failure again")
		}
		if len(host.bootstrapped) != 0 {
			t.Fatalf("rollback must not bootstrap originally stopped legacy service (state=%+v), got %v", stoppedState, host.bootstrapped)
		}
	}

	// 3. Successful adopt backs up & removes .service, preserves .path, and detach --restore-legacy restores .service.
	delete(host.writeErrs, RunnerPlistPath(home, "svc-app"))
	host.launchd[legacyLabel] = LaunchdStatus{Loaded: true, PID: 201, State: "running"}
	adoptRec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "svc-app", ExtraPaths: []string{"/opt/tools"}})
	if err != nil || !adoptRec.OK {
		t.Fatalf("adopt failed: err=%v rec=%+v", err, adoptRec)
	}
	if host.hasFile(filepath.Join(dir, ".service")) {
		t.Fatal(".service marker must be removed after adopt so config.sh remove works")
	}
	dotPath := string(host.files[filepath.Join(dir, ".path")])
	if !strings.Contains(dotPath, "/opt/tools") || !strings.Contains(dotPath, "/custom/bin") || !strings.Contains(dotPath, "/usr/bin") {
		t.Fatalf("adopt .path lost entries: %q", dotPath)
	}
	detRec, err := mgr.Detach("svc-app", DetachOptions{RestoreLegacy: true})
	if err != nil || !detRec.OK {
		t.Fatalf("detach --restore-legacy failed: err=%v rec=%+v", err, detRec)
	}
	if !host.hasFile(filepath.Join(dir, ".service")) || !host.hasFile(legacyPlist) {
		t.Fatal("detach --restore-legacy must restore both .service and legacy plist")
	}
}

func TestUpdateAndRemoveRecheckBusyAfterNetworkCall(t *testing.T) {
	home := "/Users/alice"
	host := newFakeHost(RunnerModeHost, "alice", 501, home)
	dir := RunnerInstallDir(home, "race-app")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "race-app", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("11", "race-agent", "https://github.com/acme/demo"),
		launchd:     &LaunchdStatus{Loaded: true, PID: 300, State: "running"},
	})
	host.files[filepath.Join(dir, "config.sh")] = []byte("#!/bin/sh\n")
	gh, _ := newReleaseGitHubForOps(t, makeRunnerTarGz(t))
	baseRT := gh.HTTPClient.Transport
	gh.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Accept") == "application/octet-stream" {
			host.busy[dir] = 999 // job starts while downloading archive
		}
		return baseRT.RoundTrip(r)
	})
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	rec, err := mgr.Update(UpdateOptions{ID: "race-app"})
	if !errors.Is(err, ErrRunnerBusy) || rec.ExitCode != 3 || len(host.bootouts) != 0 {
		t.Fatalf("update must abort with busy rc=3 before bootout: err=%v rc=%d bootouts=%v", err, rec.ExitCode, host.bootouts)
	}

	// Now test Remove re-checking busy right after minting remove token.
	delete(host.busy, dir)
	ghRemove := &GitHubClient{
		GHTokenFn: func(string) (string, error) { return "gh_test", nil },
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				host.busy[dir] = 1001 // job starts while minting remove token
				return &http.Response{
					StatusCode: http.StatusCreated,
					Body:       io.NopCloser(strings.NewReader(`{"token":"rm-tok-race"}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	mgr.GitHub = ghRemove
	rmRec, rmErr := mgr.Remove("race-app", RemoveOptions{})
	if !errors.Is(rmErr, ErrRunnerBusy) || rmRec.ExitCode != 3 || len(host.bootouts) != 0 {
		t.Fatalf("remove must abort with busy rc=3 before bootout: err=%v rc=%d bootouts=%v", rmErr, rmRec.ExitCode, host.bootouts)
	}
}
