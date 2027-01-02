package aquarun

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (h *fakeRunnerHost) DirOwnerUID(path string) (int, bool) {
	clean := filepath.Clean(path)
	if _, ok := h.files[clean]; ok {
		return h.uid, true
	}
	if h.dirs[clean] {
		return h.uid, true
	}
	return 0, false
}

type legacySeedOptions struct {
	Dir             string
	Label           string
	AgentName       string
	GitHubURL       string
	ProgramArgsOnly bool
	ProgramArg      string
	RunsvcInBin     bool
	TopRunsvc       bool
	Env             string
	NoCredentials   bool
	Service         string
	Launchd         *LaunchdStatus
	BusyPID         int
}

func legacyPlistFixture(label, dir string, programArgsOnly bool, programArg string) []byte {
	arg := strings.TrimSpace(programArg)
	if arg == "" {
		arg = filepath.Join(dir, "runsvc.sh")
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", escapeXML(label))
	if !programArgsOnly {
		fmt.Fprintf(&b, "  <key>WorkingDirectory</key>\n  <string>%s</string>\n", escapeXML(dir))
	}
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", escapeXML(arg))
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

func seedLegacyRunner(t *testing.T, host *fakeRunnerHost, home string, opts legacySeedOptions) (string, []byte) {
	t.Helper()
	dir := filepath.Clean(opts.Dir)
	if err := host.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	agent := opts.AgentName
	if agent == "" {
		agent = "legacy-agent"
	}
	githubURL := opts.GitHubURL
	if githubURL == "" {
		githubURL = "https://github.com/acme/demo"
	}
	host.files[filepath.Join(dir, ".runner")] = dotRunnerFixture(agent, githubURL)
	if !opts.NoCredentials {
		host.files[filepath.Join(dir, ".credentials")] = []byte(`{"scheme":"OAuth"}`)
	}
	if opts.RunsvcInBin {
		binDir := filepath.Join(dir, "bin")
		if err := host.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		host.files[filepath.Join(binDir, "runsvc.sh")] = []byte("#!/bin/bash\necho runsvc\n")
		host.perms[filepath.Join(binDir, "runsvc.sh")] = 0o755
	}
	if opts.TopRunsvc {
		host.files[filepath.Join(dir, "runsvc.sh")] = []byte("#!/bin/bash\necho top\n")
		host.perms[filepath.Join(dir, "runsvc.sh")] = 0o755
	}
	if opts.Env != "" {
		host.files[filepath.Join(dir, ".env")] = []byte(opts.Env)
		host.perms[filepath.Join(dir, ".env")] = 0o600
	}
	if opts.Service != "" {
		host.files[filepath.Join(dir, ".service")] = []byte(opts.Service)
	}
	label := opts.Label
	if label == "" {
		label = "actions.runner.acme-demo." + SanitizeRunnerID(agent)
	}
	programArg := opts.ProgramArg
	if programArg == "" && opts.ProgramArgsOnly {
		programArg = filepath.Join(dir, "bin", "runsvc.sh")
	}
	raw := legacyPlistFixture(label, dir, opts.ProgramArgsOnly, programArg)
	plistPath := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	if err := host.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := host.WriteFile(plistPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if opts.Launchd != nil {
		host.launchd[label] = *opts.Launchd
	}
	if opts.BusyPID > 0 {
		host.busy[dir] = opts.BusyPID
	}
	return plistPath, raw
}

func hasChange(changes []RunnerChange, kind, action, target string) bool {
	for _, c := range changes {
		if c.Kind == kind && c.Action == action && (target == "" || c.Target == target) {
			return true
		}
	}
	return false
}

func findAction(actions []RunnerAction, idContains string) *RunnerAction {
	for i := range actions {
		if strings.Contains(actions[i].ID, idContains) {
			return &actions[i]
		}
	}
	return nil
}

func TestParseBusyWorkerPSPathBoundary(t *testing.T) {
	cases := []struct {
		name     string
		ps       string
		dir      string
		wantPID  int
		wantBusy bool
	}{
		{"sibling prefix ignored", "123 /Users/xd/runner-2/bin/Runner.Worker run\n", "/Users/xd/runner", 0, false},
		{"sibling suffix ignored", "124 /Users/xd/runner2/bin/Runner.Worker run\n", "/Users/xd/runner", 0, false},
		{"sibling dot ignored", "125 /Users/xd/runner.bak/bin/Runner.Worker run\n", "/Users/xd/runner", 0, false},
		{"parent prefix ignored", "126 /opt/Users/xd/runner/bin/Runner.Worker run\n", "/Users/xd/runner", 0, false},
		{"nested path matches", "234 /Users/xd/runner/bin/Runner.Worker run\n", "/Users/xd/runner", 234, true},
		{"trailing slash matches", "235 /Users/xd/runner/bin/Runner.Worker\n", "/Users/xd/runner/", 235, true},
		{"quoted path matches", `236 "/Users/xd/runner/bin/Runner.Worker" run`, "/Users/xd/runner", 236, true},
		{"non-worker line ignored", "237 /Users/xd/runner/bin/Runner.Listener run\n", "/Users/xd/runner", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pid, busy := parseBusyWorkerPS(tc.ps, tc.dir)
			if pid != tc.wantPID || busy != tc.wantBusy {
				t.Fatalf("parseBusyWorkerPS()=(%d,%t), want (%d,%t)", pid, busy, tc.wantPID, tc.wantBusy)
			}
		})
	}
	if !commandReferencesRunnerDir("/bin/foo /Users/xd/runner --x", "/Users/xd/runner") {
		t.Fatal("expected exact argument boundary to match")
	}
	if commandReferencesRunnerDir("/bin/foo /Users/xd/runner-2 --x", "/Users/xd/runner") {
		t.Fatal("sibling prefix must not match")
	}
}

func TestRunnerEventPersistsSanitizedChangesAndRollback(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)

	rec := RunnerReceipt{
		Action:   "adopt",
		RunnerID: "r1",
		Changes: []RunnerChange{{
			Kind:    "plist",
			Action:  "write",
			Target:  "/tmp/ghp_1234567890abcdef1234567890abcdef1234/secret",
			Summary: "wrote token=supersecret value",
		}},
		RollbackCommand: "aquarun runner detach --id r1 --token=abcdef123",
	}
	mgr.appendEvent(&rec, RunnerEvent{
		Action:   "adopt",
		RunnerID: "r1",
		Status:   "running_idle",
		Message:  "adopted with GITHUB_TOKEN=shhh",
	})
	events, err := ReadRunnerEvents(mgr.EventsPath, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one event, err=%v events=%+v", err, events)
	}
	ev := events[0]
	if len(ev.Changes) != 1 {
		t.Fatalf("expected auto-filled changes, got %+v", ev.Changes)
	}
	if ev.RollbackCommand == "" {
		t.Fatal("expected auto-filled rollback command")
	}
	combined := ev.Message + " " + ev.Changes[0].Target + " " + ev.Changes[0].Summary + " " + ev.RollbackCommand
	for _, leak := range []string{"ghp_123", "supersecret", "shhh", "abcdef123"} {
		if strings.Contains(combined, leak) {
			t.Fatalf("audit event leaked %q: %+v", leak, ev)
		}
	}
	if !strings.Contains(ev.Changes[0].Summary, "[REDACTED]") || !strings.Contains(ev.RollbackCommand, "[REDACTED]") {
		t.Fatalf("expected redaction markers, got changes=%+v rollback=%q", ev.Changes, ev.RollbackCommand)
	}
}

func TestDiscoverLegacyRunnersScan(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	offHome := "/Users/e2e"
	off := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host, RunnerModeOffscreen: off}, nil)
	mgr.FlagUser = "e2e"

	if err := WriteRunnerRecord(host, home, RunnerRecord{ID: "mac-mini", Dir: "/Users/xd/other-managed", Mode: RunnerModeHost, User: "xd"}); err != nil {
		t.Fatal(err)
	}
	managedDir := "/Users/xd/actions-runner-managed"
	if err := WriteRunnerRecord(host, home, RunnerRecord{ID: "existing", Dir: managedDir, Mode: RunnerModeHost, User: "xd"}); err != nil {
		t.Fatal(err)
	}
	seedLegacyRunner(t, host, home, legacySeedOptions{Dir: managedDir, Label: "actions.runner.acme-demo.managed", AgentName: "managed", RunsvcInBin: true})

	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	dir1 := "/Users/xd/actions-runner"
	seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: dir1, Label: "actions.runner.acme-demo.mac-mini", AgentName: "mac-mini",
		RunsvcInBin: true, Launchd: &running, BusyPID: 777,
	})
	dir2 := "/Users/xd/actions-runner-args"
	seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: dir2, Label: "actions.runner.acme-demo.mac-mini2", AgentName: "mac-mini",
		ProgramArgsOnly: true, ProgramArg: filepath.Join(dir2, "bin", "runsvc.sh"),
	})
	offDir := "/Users/e2e/actions-runner"
	seedLegacyRunner(t, off, offHome, legacySeedOptions{Dir: offDir, Label: "actions.runner.acme-demo.off", AgentName: "off-run"})

	discovered, warnings, err := mgr.DiscoverLegacyRunners()
	if err != nil {
		t.Fatalf("discover failed: %v warnings=%v", err, warnings)
	}
	byDir := map[string]DiscoveredRunner{}
	for _, item := range discovered {
		byDir[item.Dir] = item
	}
	if len(discovered) != 4 || len(byDir) != 4 {
		t.Fatalf("expected 4 discovered legacy runners, got %+v (warnings=%v)", discovered, warnings)
	}

	item1 := byDir[dir1]
	if item1.AlreadyManaged || item1.SuggestedID != "mac-mini-2" || !item1.Running || item1.PID != 100 || !item1.Busy || item1.WorkerPID != 777 {
		t.Fatalf("unexpected item1: %+v", item1)
	}
	wantCmd1 := "aquarun runner adopt --id mac-mini-2 " + ShellQuote(dir1)
	if item1.SuggestedAdoptCommand != wantCmd1 {
		t.Fatalf("unexpected adopt command:\ngot:  %q\nwant: %q", item1.SuggestedAdoptCommand, wantCmd1)
	}
	item2 := byDir[dir2]
	if item2.AlreadyManaged || item2.SuggestedID != "mac-mini-3" {
		t.Fatalf("expected ProgramArguments fallback dir and unique id, got %+v", item2)
	}
	managed := byDir[managedDir]
	if !managed.AlreadyManaged || managed.ManagedID != "existing" || managed.SuggestedID != "" || managed.SuggestedAdoptCommand != "" {
		t.Fatalf("managed legacy runner must be marked and not suggested: %+v", managed)
	}
	offItem := byDir[offDir]
	if offItem.Mode != RunnerModeOffscreen || offItem.User != "e2e" || offItem.SuggestedID != "off-run" {
		t.Fatalf("unexpected offscreen item: %+v", offItem)
	}
	wantOffCmd := "aquarun runner adopt --id off-run --mode offscreen --user e2e " + ShellQuote(offDir)
	if offItem.SuggestedAdoptCommand != wantOffCmd {
		t.Fatalf("offscreen adopt command mismatch:\ngot:  %q\nwant: %q", offItem.SuggestedAdoptCommand, wantOffCmd)
	}

	scan, err := mgr.ScanLegacyRunners()
	if err != nil || !scan.OK || scan.Action != "adopt" {
		t.Fatalf("scan receipt failed: err=%v rec=%+v", err, scan)
	}
	if len(scan.Discovered) != 4 {
		t.Fatalf("expected scan to include discovered entries, got %+v", scan.Discovered)
	}
	confirmCount := 0
	for _, action := range scan.NextActions {
		if action.Kind == "confirm_user" && strings.Contains(action.Command, "aquarun runner adopt") {
			confirmCount++
		}
	}
	if confirmCount != 3 {
		t.Fatalf("expected 3 unmanaged confirm_user adopt actions, got %+v", scan.NextActions)
	}
}

func TestAdoptFullInPlaceMigration(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	dir := "/Users/xd/actions-runner"
	legacyLabel := "actions.runner.acme-demo.mac-mini"
	legacyPath, legacyRaw := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: dir, Label: legacyLabel, AgentName: "my-app",
		RunsvcInBin: true, Env: "EXISTING=keep\n", Launchd: &running,
	})

	rec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "my-app", Env: map[string]string{"NEW_VAR": "1"}})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("adopt failed: err=%v rec=%+v", err, rec)
	}
	if rec.Runner == nil || !rec.Runner.Adopted || rec.Runner.State != RunnerStateRunningIdle || rec.Status != RunnerStateRunningIdle {
		t.Fatalf("unexpected adopted view: %+v", rec.Runner)
	}
	if len(host.bootouts) != 1 || host.bootouts[0] != legacyLabel {
		t.Fatalf("expected bootout of legacy label %q, got %+v", legacyLabel, host.bootouts)
	}
	if host.hasFile(legacyPath) {
		t.Fatal("legacy plist must be removed from LaunchAgents after adopt")
	}
	record, err := ReadRunnerRecord(host, home, "my-app")
	if err != nil {
		t.Fatal(err)
	}
	if !record.Adopted || record.LegacyPlistBackup == "" || record.LegacyPlistOrigPath != legacyPath || record.Dir != dir || record.Label != RunnerLabelForID("my-app") {
		t.Fatalf("unexpected adopted descriptor: %+v", record)
	}
	backupRaw, ok := host.files[record.LegacyPlistBackup]
	if !ok || string(backupRaw) != string(legacyRaw) {
		t.Fatalf("legacy plist backup missing or corrupted: %+v", record.LegacyPlistBackup)
	}
	if host.perms[record.LegacyPlistBackup] != 0o600 {
		t.Fatalf("expected backup 0600, got %o", host.perms[record.LegacyPlistBackup])
	}
	if host.dirPerms[RunnerBackupPlistsDir(home)] != 0o700 {
		t.Fatalf("expected backup dir 0700, got %o", host.dirPerms[RunnerBackupPlistsDir(home)])
	}
	runsvcDst := filepath.Join(dir, "runsvc.sh")
	if !host.hasFile(runsvcDst) || host.perms[runsvcDst] != 0o755 {
		t.Fatalf("runsvc.sh was not copied with 0755: perms=%o", host.perms[runsvcDst])
	}
	if string(host.files[runsvcDst]) != string(host.files[filepath.Join(dir, "bin", "runsvc.sh")]) {
		t.Fatal("runsvc.sh content does not match bin/runsvc.sh")
	}
	envContent := string(host.files[filepath.Join(dir, ".env")])
	if !strings.Contains(envContent, "EXISTING=keep") || !strings.Contains(envContent, "NEW_VAR=1") {
		t.Fatalf("existing .env was not preserved/merged: %q", envContent)
	}
	if !host.hasFile(filepath.Join(dir, ".path")) {
		t.Fatal("expected .path to be written")
	}
	newPlistPath := RunnerPlistPath(home, "my-app")
	if !host.hasFile(newPlistPath) || !host.hasFile(RunnerDescriptorPath(home, "my-app")) {
		t.Fatal("new plist/descriptor missing")
	}
	if !strings.Contains(string(host.files[newPlistPath]), "NEW_VAR") {
		t.Fatal("new plist missing merged env")
	}
	if len(host.bootstrapped) != 1 || host.bootstrapped[0] != newPlistPath {
		t.Fatalf("expected bootstrap of new plist, got %+v", host.bootstrapped)
	}
	if rec.RollbackCommand != "aquarun runner detach --id my-app --restore-legacy" {
		t.Fatalf("unexpected rollback command: %q", rec.RollbackCommand)
	}
	if !hasChange(rec.Changes, "plist", "write", newPlistPath) || !hasChange(rec.Changes, "descriptor", "write", RunnerDescriptorPath(home, "my-app")) || !hasChange(rec.Changes, "launchd", "start", RunnerLabelForID("my-app")) {
		t.Fatalf("missing expected changes: %+v", rec.Changes)
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 1)
	if err != nil || len(events) != 1 {
		t.Fatalf("expected audit event, err=%v events=%+v", err, events)
	}
	if events[0].Action != "adopt" || events[0].RunnerID != "my-app" || len(events[0].Changes) == 0 || events[0].RollbackCommand != rec.RollbackCommand {
		t.Fatalf("unexpected audit event: %+v", events[0])
	}
	if !host.hasFile(filepath.Join(dir, ".runner")) || !host.hasFile(filepath.Join(dir, ".credentials")) {
		t.Fatal("adopt must retain .runner and .credentials")
	}
}

func TestAdoptBareDirectoryWithoutLegacyPlist(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	dir := "/Users/xd/bare-runner"
	if err := host.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	host.files[filepath.Join(dir, ".runner")] = dotRunnerFixture("bare", "https://github.com/acme/demo")
	host.files[filepath.Join(dir, ".credentials")] = []byte(`{}`)
	if err := host.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	host.files[filepath.Join(dir, "bin", "runsvc.sh")] = []byte("#!/bin/bash\n")

	rec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "bare"})
	if err != nil || !rec.OK {
		t.Fatalf("bare adopt failed: err=%v rec=%+v", err, rec)
	}
	record, err := ReadRunnerRecord(host, home, "bare")
	if err != nil {
		t.Fatal(err)
	}
	if !record.Adopted || record.LegacyPlistBackup != "" || record.LegacyPlistOrigPath != "" {
		t.Fatalf("unexpected bare descriptor: %+v", record)
	}
	if rec.RollbackCommand != "aquarun runner detach --id bare" {
		t.Fatalf("unexpected rollback command: %q", rec.RollbackCommand)
	}
	if len(host.bootouts) != 0 {
		t.Fatalf("bare adopt must not bootout anything: %+v", host.bootouts)
	}
	if !host.hasFile(RunnerPlistPath(home, "bare")) || len(host.bootstrapped) != 1 {
		t.Fatal("bare adopt should write and bootstrap the new LaunchAgent")
	}
	if !host.hasFile(filepath.Join(dir, "runsvc.sh")) {
		t.Fatal("bare adopt should copy bin/runsvc.sh")
	}
}

func TestAdoptDryRunZeroSideEffects(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	dir := "/Users/xd/actions-runner"
	legacyLabel := "actions.runner.acme-demo.dry"
	legacyPath, _ := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: dir, Label: legacyLabel, AgentName: "dry", RunsvcInBin: true, Launchd: &running,
	})

	rec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "dry", Env: map[string]string{"X": "1"}, DryRun: true})
	if err != nil || !rec.OK || !rec.DryRun || rec.ExitCode != 0 {
		t.Fatalf("dry-run adopt failed: err=%v rec=%+v", err, rec)
	}
	if rec.Status != "running" {
		t.Fatalf("expected dry-run expected state running, got %q", rec.Status)
	}
	newPlistPath := RunnerPlistPath(home, "dry")
	descriptorPath := RunnerDescriptorPath(home, "dry")
	if !hasChange(rec.PlannedChanges, "launchd", "stop", legacyLabel) ||
		!hasChange(rec.PlannedChanges, "plist", "backup", "") ||
		!hasChange(rec.PlannedChanges, "plist", "delete", legacyPath) ||
		!hasChange(rec.PlannedChanges, "file", "copy", filepath.Join(dir, "runsvc.sh")) ||
		!hasChange(rec.PlannedChanges, "plist", "write", newPlistPath) ||
		!hasChange(rec.PlannedChanges, "descriptor", "write", descriptorPath) ||
		!hasChange(rec.PlannedChanges, "launchd", "start", RunnerLabelForID("dry")) {
		t.Fatalf("dry-run planned changes incomplete: %+v", rec.PlannedChanges)
	}
	if rec.RollbackCommand != "aquarun runner detach --id dry --restore-legacy" {
		t.Fatalf("unexpected dry-run rollback command: %q", rec.RollbackCommand)
	}
	if len(host.bootouts) != 0 || len(host.bootstrapped) != 0 {
		t.Fatalf("dry-run mutated launchd: bootouts=%+v bootstrapped=%+v", host.bootouts, host.bootstrapped)
	}
	if !host.hasFile(legacyPath) || host.hasFile(newPlistPath) || host.hasFile(descriptorPath) ||
		host.hasFile(filepath.Join(dir, "runsvc.sh")) || host.hasFile(filepath.Join(dir, ".path")) || host.hasFile(filepath.Join(dir, ".env")) {
		t.Fatal("dry-run left filesystem side effects")
	}
	if _, statErr := filepath.Glob(mgr.EventsPath); statErr != nil {
		t.Fatal(statErr)
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 10)
	if err != nil || len(events) != 0 {
		t.Fatalf("dry-run must not write audit events: %+v err=%v", events, err)
	}
}

func TestAdoptBusyProtectionWaitAndForce(t *testing.T) {
	home := "/Users/xd"
	setup := func(t *testing.T, id string) (*fakeRunnerHost, *RunnerManager, string) {
		t.Helper()
		host := newFakeHost(RunnerModeHost, "xd", 501, home)
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
		dir := "/Users/xd/" + id
		seedLegacyRunner(t, host, home, legacySeedOptions{
			Dir: dir, Label: "actions.runner.acme-demo." + id, AgentName: id, RunsvcInBin: true, BusyPID: 777,
		})
		return host, mgr, dir
	}

	host, mgr, dir := setup(t, "busy-now")
	rec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "busy-now"})
	if !errors.Is(err, ErrRunnerBusy) || rec.OK || rec.Code != "runner_busy" || rec.ExitCode != 3 || rec.WorkerPID != 777 {
		t.Fatalf("expected busy adopt protection, err=%v rec=%+v", err, rec)
	}
	if len(host.bootouts) != 0 || host.hasFile(RunnerDescriptorPath(home, "busy-now")) || host.hasFile(RunnerPlistPath(home, "busy-now")) {
		t.Fatal("busy adopt must fail before any mutation")
	}

	hostWait, mgrWait, dirWait := setup(t, "busy-wait")
	sleeps := 0
	mgrWait.Sleep = func(_ time.Duration) {
		sleeps++
		delete(hostWait.busy, dirWait)
	}
	recWait, err := mgrWait.Adopt(AdoptOptions{Dir: dirWait, ID: "busy-wait", WaitSec: 3})
	if err != nil || !recWait.OK {
		t.Fatalf("wait drain adopt failed: err=%v rec=%+v", err, recWait)
	}
	if sleeps == 0 || len(hostWait.bootouts) != 1 || !hostWait.hasFile(RunnerDescriptorPath(home, "busy-wait")) {
		t.Fatalf("expected wait then adopt, sleeps=%d bootouts=%+v", sleeps, hostWait.bootouts)
	}

	hostForce, mgrForce, dirForce := setup(t, "busy-force")
	recForce, err := mgrForce.Adopt(AdoptOptions{Dir: dirForce, ID: "busy-force", Force: true})
	if err != nil || !recForce.OK {
		t.Fatalf("force adopt failed: err=%v rec=%+v", err, recForce)
	}
	foundWarning := false
	for _, warning := range recForce.Warnings {
		if strings.Contains(warning, "forcing adopt while Runner.Worker pid=777 is active") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("expected force warning, got %+v", recForce.Warnings)
	}
	if !hostForce.hasFile(RunnerDescriptorPath(home, "busy-force")) {
		t.Fatal("force adopt did not write descriptor")
	}
}

func TestAdoptOffscreenPendingAqua(t *testing.T) {
	local := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	offHome := "/Users/e2e"
	off := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	off.aquaReady = false
	off.aquaDetail = "user e2e has no active GUI session"
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: local, RunnerModeOffscreen: off}, nil)
	dir := "/Users/e2e/actions-runner"
	legacyPath, _ := seedLegacyRunner(t, off, offHome, legacySeedOptions{
		Dir: dir, Label: "actions.runner.acme-demo.off-run", AgentName: "off-run", RunsvcInBin: true,
	})

	rec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "off-run"})
	if err != nil || !rec.OK {
		t.Fatalf("offscreen pending adopt failed: err=%v rec=%+v", err, rec)
	}
	if rec.Mode != RunnerModeOffscreen || rec.User != "e2e" || rec.Status != RunnerStatePendingAqua || rec.Runner == nil || rec.Runner.State != RunnerStatePendingAqua {
		t.Fatalf("expected pending_aqua offscreen receipt, got %+v runner=%+v", rec, rec.Runner)
	}
	if rec.Code != RunnerStatePendingAqua {
		t.Fatalf("expected pending_aqua code, got %q", rec.Code)
	}
	if len(off.bootstrapped) != 0 {
		t.Fatalf("must not bootstrap while Aqua is offline: %+v", off.bootstrapped)
	}
	if !off.hasFile(RunnerPlistPath(offHome, "off-run")) || !off.hasFile(RunnerDescriptorPath(offHome, "off-run")) {
		t.Fatal("pending_aqua adopt must retain fully configured files")
	}
	if off.hasFile(legacyPath) {
		t.Fatal("legacy plist should have been backed up and removed even when pending_aqua")
	}
	connect := findAction(rec.NextActions, "connect_aqua")
	if connect == nil || connect.Kind != "user_gui" || !strings.Contains(connect.Command, "aquarun connect") || !strings.Contains(connect.Command, "--wait 0") {
		t.Fatalf("expected offscreen connect_aqua action with --wait 0, got %+v", rec.NextActions)
	}
	if findAction(rec.NextActions, "start_runner") == nil {
		t.Fatalf("expected start_runner follow-up action, got %+v", rec.NextActions)
	}
	if rec.RollbackCommand != "aquarun runner detach --id off-run --restore-legacy" {
		t.Fatalf("unexpected rollback command: %q", rec.RollbackCommand)
	}
	if len(local.files) != 0 {
		t.Fatalf("local host must be untouched by offscreen adopt: %+v", local.files)
	}
}

func TestAdoptCrossUserModeConflictRefused(t *testing.T) {
	home := "/Users/xd"
	local := newFakeHost(RunnerModeHost, "xd", 501, home)
	offHome := "/Users/e2e"
	off := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: local, RunnerModeOffscreen: off}, nil)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.FlagUser = "e2e"
	dir := "/Users/xd/actions-runner"
	legacyPath, _ := seedLegacyRunner(t, local, home, legacySeedOptions{Dir: dir, Label: "actions.runner.acme-demo.conflict", AgentName: "conflict", RunsvcInBin: true})

	rec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "conflict"})
	if err == nil || rec.OK || rec.ExitCode != 2 || rec.Code != "mode_ownership_conflict" {
		t.Fatalf("expected mode conflict refusal, err=%v rec=%+v", err, rec)
	}
	if !strings.Contains(rec.Error, "chown") || !strings.Contains(rec.Error, "belongs to host") {
		t.Fatalf("unexpected conflict error: %s", rec.Error)
	}
	var addAction, cleanupAction *RunnerAction
	for i := range rec.NextActions {
		switch rec.NextActions[i].ID {
		case "register_target_user_runner":
			addAction = &rec.NextActions[i]
		case "detach_or_remove_old_runner":
			cleanupAction = &rec.NextActions[i]
		}
	}
	if addAction == nil || !strings.Contains(addAction.Command, "aquarun runner add --mode offscreen") || !strings.Contains(addAction.Command, "--replace") || !strings.Contains(addAction.Command, "https://github.com/acme/demo") || !strings.Contains(addAction.Command, "conflict") {
		t.Fatalf("unexpected migration add action: %+v", rec.NextActions)
	}
	if cleanupAction == nil || !strings.Contains(cleanupAction.Summary, "detach/remove") {
		t.Fatalf("expected cleanup guidance action: %+v", rec.NextActions)
	}
	if len(local.bootouts) != 0 || len(off.bootouts) != 0 || !local.hasFile(legacyPath) || local.hasFile(RunnerDescriptorPath(home, "conflict")) || len(off.files) != 0 {
		t.Fatal("mode conflict must not mutate either host")
	}

	local2 := newFakeHost(RunnerModeHost, "xd", 501, home)
	off2 := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	mgr2, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: local2, RunnerModeOffscreen: off2}, nil)
	mgr2.FlagMode = RunnerModeHost
	offDir := "/Users/e2e/actions-runner"
	seedLegacyRunner(t, off2, offHome, legacySeedOptions{Dir: offDir, Label: "actions.runner.acme-demo.off2", AgentName: "off2", RunsvcInBin: true})
	rec2, err := mgr2.Adopt(AdoptOptions{Dir: offDir, ID: "off2"})
	if err == nil || rec2.OK || rec2.ExitCode != 2 || rec2.Code != "mode_ownership_conflict" {
		t.Fatalf("expected reverse ownership conflict, err=%v rec=%+v", err, rec2)
	}
	if !strings.Contains(rec2.Error, "belongs to offscreen") {
		t.Fatalf("unexpected reverse conflict error: %s", rec2.Error)
	}
	add2 := findAction(rec2.NextActions, "register_target_user_runner")
	if add2 == nil || !strings.Contains(add2.Command, "aquarun runner add --mode host") || !strings.Contains(add2.Command, "--replace") {
		t.Fatalf("expected host migration command, got %+v", rec2.NextActions)
	}
	if len(local2.bootouts) != 0 || len(off2.bootouts) != 0 || len(local2.files) != 0 {
		t.Fatal("reverse conflict must not mutate hosts")
	}
}

func TestAdoptRollbackRestoresLegacyPlistOnWriteFailure(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	mgr.AquarunBin = "/usr/local/bin/aquarun"
	dir := "/Users/xd/actions-runner"
	legacyPath, legacyRaw := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: dir, Label: "actions.runner.acme-demo.rollback", AgentName: "rollback", RunsvcInBin: true, Env: "KEEP=1\n",
	})
	host.files[filepath.Join(dir, ".path")] = []byte("/custom/bin:/usr/bin\n")
	newPlistPath := RunnerPlistPath(home, "rollback")
	host.writeErrs[newPlistPath] = errors.New("disk full")

	rec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "rollback", ExtraPaths: []string{"/opt/new"}})
	if err == nil || rec.OK || rec.ExitCode != 1 {
		t.Fatalf("expected write failure, err=%v rec=%+v", err, rec)
	}
	if !strings.Contains(rec.Error, "disk full") || !strings.Contains(rec.Error, "rolled back") {
		t.Fatalf("unexpected rollback error: %s", rec.Error)
	}
	if !host.hasFile(legacyPath) || string(host.files[legacyPath]) != string(legacyRaw) {
		t.Fatal("legacy plist was not restored to its original location/content")
	}
	if host.hasFile(newPlistPath) || host.hasFile(RunnerDescriptorPath(home, "rollback")) {
		t.Fatal("failed adopt left half-written new plist or descriptor behind")
	}
	if string(host.files[filepath.Join(dir, ".env")]) != "KEEP=1\n" {
		t.Fatalf("failed adopt left mutated .env behind: %q", string(host.files[filepath.Join(dir, ".env")]))
	}
	if string(host.files[filepath.Join(dir, ".path")]) != "/custom/bin:/usr/bin\n" {
		t.Fatalf("failed adopt left mutated .path behind: %q", string(host.files[filepath.Join(dir, ".path")]))
	}
	if host.hasFile(filepath.Join(dir, "runsvc.sh")) {
		t.Fatal("failed adopt left copied runsvc.sh behind")
	}
	if host.hasFile(RunnerStartHookScriptPath(dir)) || host.hasFile(RunnerCompleteHookScriptPath(dir)) {
		t.Fatal("failed adopt left newly written hook scripts behind")
	}
	if len(host.bootouts) != 1 || host.bootouts[0] != "actions.runner.acme-demo.rollback" {
		t.Fatalf("expected legacy bootout before failure, got %+v", host.bootouts)
	}
	if !host.hasFile(filepath.Join(dir, ".runner")) || !host.hasFile(filepath.Join(dir, ".credentials")) {
		t.Fatal("rollback must not delete runner registration files")
	}
}

type slowDrainAdoptHost struct {
	*fakeRunnerHost
	drainingLabel      string
	remainingPolls     int
	bootstrappedActive bool
}

func (h *slowDrainAdoptHost) LaunchctlBootout(label, plistPath string) error {
	h.bootouts = append(h.bootouts, label)
	h.drainingLabel = label
	h.remainingPolls = 2
	return nil
}

func (h *slowDrainAdoptHost) LaunchctlPrint(label string) (LaunchdStatus, error) {
	if h.drainingLabel != "" && label == h.drainingLabel {
		if h.remainingPolls > 0 {
			h.remainingPolls--
			return LaunchdStatus{Loaded: true, PID: 888, State: "running"}, nil
		}
		delete(h.launchd, label)
		h.drainingLabel = ""
		return LaunchdStatus{}, nil
	}
	return h.fakeRunnerHost.LaunchctlPrint(label)
}

func (h *slowDrainAdoptHost) LaunchctlBootstrap(plistPath string) error {
	if h.drainingLabel != "" {
		h.bootstrappedActive = true
		return errors.New("previous LaunchAgent still draining")
	}
	return h.fakeRunnerHost.LaunchctlBootstrap(plistPath)
}

func TestAdoptAndDetachRestoreWaitForBootoutDrain(t *testing.T) {
	home := "/Users/xd"
	base := newFakeHost(RunnerModeHost, "xd", 501, home)
	host := &slowDrainAdoptHost{fakeRunnerHost: base}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: base}, nil)
	mgr.HostFactory = func(mode string) (RunnerHost, error) {
		if mode != RunnerModeHost {
			return nil, errors.New("unavailable")
		}
		return host, nil
	}
	mgr.AquarunBin = "/usr/local/bin/aquarun"
	mgr.Sleep = func(time.Duration) {}

	dir := "/Users/xd/slow-drain-runner"
	legacyLabel := "actions.runner.acme-demo.drain"
	seedLegacyRunner(t, base, home, legacySeedOptions{
		Dir:       dir,
		Label:     legacyLabel,
		AgentName: "drain",
		TopRunsvc: true,
		Launchd:   &LaunchdStatus{Loaded: true, PID: 888, State: "running"},
	})

	adoptRec, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "drain-app"})
	if err != nil || !adoptRec.OK {
		t.Fatalf("Adopt must wait for legacy bootout drain before bootstrapping: err=%v rec=%+v", err, adoptRec)
	}
	if host.bootstrappedActive {
		t.Fatal("Adopt bootstrapped new LaunchAgent before legacy LaunchAgent finished draining")
	}

	base.launchd[RunnerLabelForID("drain-app")] = LaunchdStatus{Loaded: true, PID: 999, State: "running"}
	detachRec, err := mgr.Detach("drain-app", DetachOptions{RestoreLegacy: true})
	if err != nil || !detachRec.OK {
		t.Fatalf("Detach --restore-legacy must wait for aquarun bootout drain before restoring legacy LaunchAgent: err=%v rec=%+v", err, detachRec)
	}
	if host.bootstrappedActive {
		t.Fatal("Detach --restore-legacy bootstrapped legacy LaunchAgent before aquarun LaunchAgent finished draining")
	}

	stuckBase := newFakeHost(RunnerModeHost, "xd", 501, home)
	stuckBootout := &stuckDrainHost{fakeRunnerHost: stuckBase}
	stuckMgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: stuckBase}, nil)
	stuckMgr.HostFactory = func(mode string) (RunnerHost, error) {
		if mode != RunnerModeHost {
			return nil, errors.New("unavailable")
		}
		return stuckBootout, nil
	}
	stuckMgr.AquarunBin = "/usr/local/bin/aquarun"
	stuckMgr.Sleep = func(time.Duration) {}

	stuckDir := "/Users/xd/stuck-drain-runner"
	stuckLabel := "actions.runner.acme-demo.stuck"
	stuckPlist, _ := seedLegacyRunner(t, stuckBase, home, legacySeedOptions{
		Dir:       stuckDir,
		Label:     stuckLabel,
		AgentName: "stuck",
		TopRunsvc: true,
		Launchd:   &LaunchdStatus{Loaded: true, PID: 889, State: "running"},
	})
	stuckRec, stuckErr := stuckMgr.Adopt(AdoptOptions{Dir: stuckDir, ID: "stuck-app"})
	if stuckErr == nil || stuckRec.OK {
		t.Fatalf("Adopt must fail closed when legacy LaunchAgent never finishes draining: err=%v rec=%+v", stuckErr, stuckRec)
	}
	if !stuckBase.hasFile(stuckPlist) || len(stuckBase.bootstrapped) != 0 {
		t.Fatalf("Adopt must preserve legacy plist and refuse bootstrapping replacement when drain times out: hasLegacy=%t bootstraps=%v", stuckBase.hasFile(stuckPlist), stuckBase.bootstrapped)
	}
}

type stuckDrainHost struct {
	*fakeRunnerHost
}

func (h *stuckDrainHost) LaunchctlBootout(label, plistPath string) error {
	h.bootouts = append(h.bootouts, label)
	return nil
}

func (h *stuckDrainHost) LaunchctlPrint(label string) (LaunchdStatus, error) {
	return LaunchdStatus{Loaded: true, PID: 889, State: "running"}, nil
}

func TestAdoptAllDiscovered(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)

	managedDir := "/Users/xd/managed-runner"
	if err := WriteRunnerRecord(host, home, RunnerRecord{ID: "already", Dir: managedDir, Mode: RunnerModeHost, User: "xd"}); err != nil {
		t.Fatal(err)
	}
	managedPlist, _ := seedLegacyRunner(t, host, home, legacySeedOptions{Dir: managedDir, Label: "actions.runner.acme-demo.already", AgentName: "already", RunsvcInBin: true})
	dirA := "/Users/xd/runner-a"
	seedLegacyRunner(t, host, home, legacySeedOptions{Dir: dirA, Label: "actions.runner.acme-demo.alpha", AgentName: "alpha", RunsvcInBin: true, Env: "A=1\n"})
	dirB := "/Users/xd/runner-b"
	seedLegacyRunner(t, host, home, legacySeedOptions{Dir: dirB, Label: "actions.runner.acme-demo.beta", AgentName: "beta", RunsvcInBin: true})

	dry, err := mgr.Adopt(AdoptOptions{AllDiscovered: true, DryRun: true})
	if err != nil || !dry.OK || !dry.DryRun {
		t.Fatalf("bulk dry-run failed: err=%v rec=%+v", err, dry)
	}
	if len(dry.Runners) != 0 || len(dry.PlannedChanges) == 0 {
		t.Fatalf("dry-run must only return planned changes: %+v", dry)
	}
	if len(host.bootouts) != 0 || len(host.bootstrapped) != 0 || host.hasFile(RunnerDescriptorPath(home, "alpha")) || host.hasFile(RunnerDescriptorPath(home, "beta")) {
		t.Fatal("bulk dry-run mutated host")
	}

	rec, err := mgr.Adopt(AdoptOptions{AllDiscovered: true})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("bulk adopt failed: err=%v rec=%+v", err, rec)
	}
	if len(rec.Runners) != 2 || len(rec.Changes) == 0 {
		t.Fatalf("expected 2 adopted runners and changes, got runners=%+v changes=%d", rec.Runners, len(rec.Changes))
	}
	for _, id := range []string{"alpha", "beta"} {
		record, err := ReadRunnerRecord(host, home, id)
		if err != nil {
			t.Fatalf("read descriptor %s: %v", id, err)
		}
		if !record.Adopted || record.LegacyPlistBackup == "" || !host.hasFile(RunnerPlistPath(home, id)) {
			t.Fatalf("runner %s not fully adopted: %+v", id, record)
		}
	}
	if !host.hasFile(managedPlist) {
		t.Fatal("already managed legacy plist must not be touched by --all-discovered")
	}
	if len(host.bootouts) != 2 || len(host.bootstrapped) != 2 {
		t.Fatalf("expected two legacy bootouts and two bootstraps, got bootouts=%+v bootstrapped=%+v", host.bootouts, host.bootstrapped)
	}

	home2 := "/Users/xd"
	host2 := newFakeHost(RunnerModeHost, "xd", 501, home2)
	mgr2, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host2}, nil)
	goodDir := "/Users/xd/runner-good"
	badDir := "/Users/xd/runner-bad"
	seedLegacyRunner(t, host2, home2, legacySeedOptions{Dir: goodDir, Label: "actions.runner.acme-demo.good", AgentName: "good", RunsvcInBin: true})
	seedLegacyRunner(t, host2, home2, legacySeedOptions{Dir: badDir, Label: "actions.runner.acme-demo.bad", AgentName: "bad", RunsvcInBin: true, NoCredentials: true})
	partial, err := mgr2.Adopt(AdoptOptions{AllDiscovered: true})
	if err == nil || partial.OK || partial.ExitCode == 0 {
		t.Fatalf("expected partial bulk failure, err=%v rec=%+v", err, partial)
	}
	if len(partial.Runners) != 1 || !host2.hasFile(RunnerDescriptorPath(home2, "good")) || host2.hasFile(RunnerDescriptorPath(home2, "bad")) {
		t.Fatalf("expected good adopted and bad skipped: runners=%+v", partial.Runners)
	}
	if !strings.Contains(partial.Error, badDir) || len(partial.Changes) == 0 {
		t.Fatalf("expected aggregated failure details and changes: error=%q changes=%d", partial.Error, len(partial.Changes))
	}
}

func TestDetachRetainsRegistrationAndDirectory(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}

	seedDetached := func(id string, busyPID int) string {
		dir := "/Users/xd/" + id
		seedFakeRunner(t, host, home, RunnerRecord{ID: id, Dir: dir, Mode: RunnerModeHost, User: "xd", Adopted: true}, seedRunnerOptions{
			createDir: true, createPlist: true, launchd: &running, busyPID: busyPID, dotRunner: dotRunnerFixture(id, "https://github.com/acme/demo"),
		})
		host.files[filepath.Join(dir, ".credentials")] = []byte(`{}`)
		host.files[filepath.Join(dir, "_work", "keep.txt")] = []byte("precious")
		return dir
	}

	dir := seedDetached("det-run", 0)
	rec, err := mgr.Detach("det-run", DetachOptions{})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("detach failed: err=%v rec=%+v", err, rec)
	}
	if len(host.bootouts) != 1 || host.bootouts[0] != RunnerLabelForID("det-run") {
		t.Fatalf("expected bootout of aquarun label, got %+v", host.bootouts)
	}
	if host.hasFile(RunnerPlistPath(home, "det-run")) || host.hasFile(RunnerDescriptorPath(home, "det-run")) {
		t.Fatal("detach must remove aquarun plist and descriptor")
	}
	if !host.hasDir(dir) || !host.hasFile(filepath.Join(dir, ".runner")) || !host.hasFile(filepath.Join(dir, ".credentials")) || !host.hasFile(filepath.Join(dir, "_work", "keep.txt")) {
		t.Fatal("detach must retain runner dir, .runner, .credentials and _work")
	}
	if len(host.removedAll) != 0 {
		t.Fatalf("detach must never RemoveAll anything: %+v", host.removedAll)
	}
	for _, call := range host.runs {
		if strings.Contains(call.Cmd, "config.sh") {
			t.Fatalf("detach must never run config.sh: %s", call.Cmd)
		}
	}
	if !strings.Contains(rec.RollbackCommand, "aquarun runner adopt") || !strings.Contains(rec.RollbackCommand, dir) || !strings.Contains(rec.RollbackCommand, "det-run") {
		t.Fatalf("unexpected detach rollback command: %q", rec.RollbackCommand)
	}
	if !hasChange(rec.Changes, "descriptor", "delete", RunnerDescriptorPath(home, "det-run")) || !hasChange(rec.Changes, "plist", "delete", RunnerPlistPath(home, "det-run")) {
		t.Fatalf("unexpected detach changes: %+v", rec.Changes)
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 1)
	if err != nil || len(events) != 1 || events[0].Action != "detach" || events[0].RunnerID != "det-run" || events[0].RollbackCommand != rec.RollbackCommand || len(events[0].Changes) == 0 {
		t.Fatalf("unexpected detach event: events=%+v err=%v", events, err)
	}

	busyDir := seedDetached("det-busy", 999)
	bootBefore := len(host.bootouts)
	busyRec, err := mgr.Detach("det-busy", DetachOptions{})
	if !errors.Is(err, ErrRunnerBusy) || busyRec.OK || busyRec.Code != "runner_busy" || busyRec.ExitCode != 3 {
		t.Fatalf("expected busy detach protection, err=%v rec=%+v", err, busyRec)
	}
	if len(host.bootouts) != bootBefore || !host.hasDir(busyDir) || !host.hasFile(RunnerDescriptorPath(home, "det-busy")) || !host.hasFile(RunnerPlistPath(home, "det-busy")) {
		t.Fatal("busy detach must not mutate")
	}
	forceRec, err := mgr.Detach("det-busy", DetachOptions{Force: true})
	if err != nil || !forceRec.OK {
		t.Fatalf("force detach failed: err=%v rec=%+v", err, forceRec)
	}
	if !host.hasDir(busyDir) || host.hasFile(RunnerDescriptorPath(home, "det-busy")) {
		t.Fatal("force detach should retain dir and drop descriptor")
	}

	dryDir := seedDetached("det-dry", 0)
	bootBefore = len(host.bootouts)
	dry, err := mgr.Detach("det-dry", DetachOptions{DryRun: true})
	if err != nil || !dry.OK || !dry.DryRun || len(dry.PlannedChanges) == 0 {
		t.Fatalf("dry-run detach failed: err=%v rec=%+v", err, dry)
	}
	if len(host.bootouts) != bootBefore || !host.hasDir(dryDir) || !host.hasFile(RunnerDescriptorPath(home, "det-dry")) || !host.hasFile(RunnerPlistPath(home, "det-dry")) {
		t.Fatal("dry-run detach mutated host")
	}
}

func TestDetachRestoreLegacy(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	dir := "/Users/xd/actions-runner"
	legacyLabel := "actions.runner.acme-demo.restore"
	legacyPath, legacyRaw := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: dir, Label: legacyLabel, AgentName: "restore", RunsvcInBin: true, Launchd: &running,
	})

	adopted, err := mgr.Adopt(AdoptOptions{Dir: dir, ID: "restore"})
	if err != nil || !adopted.OK || adopted.RollbackCommand != "aquarun runner detach --id restore --restore-legacy" {
		t.Fatalf("setup adopt failed: err=%v rec=%+v", err, adopted)
	}
	rec, err := mgr.Detach("restore", DetachOptions{RestoreLegacy: true})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("detach restore failed: err=%v rec=%+v", err, rec)
	}
	if host.hasFile(RunnerPlistPath(home, "restore")) || host.hasFile(RunnerDescriptorPath(home, "restore")) {
		t.Fatal("aquarun plist/descriptor must be removed")
	}
	if !host.hasFile(legacyPath) || string(host.files[legacyPath]) != string(legacyRaw) {
		t.Fatal("legacy plist was not restored with original content")
	}
	if len(host.bootstrapped) == 0 || host.bootstrapped[len(host.bootstrapped)-1] != legacyPath {
		t.Fatalf("expected bootstrap of restored legacy plist, got %+v", host.bootstrapped)
	}
	if !hasChange(rec.Changes, "plist", "restore", legacyPath) || !hasChange(rec.Changes, "launchd", "start", legacyLabel) {
		t.Fatalf("missing restore changes: %+v", rec.Changes)
	}
	if rec.Status != "detached" || !strings.Contains(rec.Summary, "restored") {
		t.Fatalf("unexpected restore receipt: status=%q summary=%q", rec.Status, rec.Summary)
	}
	if !host.hasFile(filepath.Join(dir, ".runner")) || !host.hasFile(filepath.Join(dir, ".credentials")) {
		t.Fatal("detach --restore-legacy must retain runner registration files")
	}
	if !strings.Contains(rec.RollbackCommand, "aquarun runner adopt") || !strings.Contains(rec.RollbackCommand, "restore") {
		t.Fatalf("unexpected rollback command: %q", rec.RollbackCommand)
	}
}

func TestListDiscoverAndPlanSurfaceLegacyRunners(t *testing.T) {
	home := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)

	managedDir := RunnerInstallDir(home, "managed-one")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "managed-one", Dir: managedDir, Mode: RunnerModeHost, User: "xd"}, seedRunnerOptions{
		createDir: true, createPlist: true, dotRunner: dotRunnerFixture("managed-one", "https://github.com/acme/demo"),
	})
	legacyDir := "/Users/xd/actions-runner"
	legacyLabel := "actions.runner.acme-demo.legacy-app"
	seedLegacyRunner(t, host, home, legacySeedOptions{Dir: legacyDir, Label: legacyLabel, AgentName: "legacy-app", RunsvcInBin: true})

	plain, err := mgr.List()
	if err != nil || !plain.OK || len(plain.Discovered) != 0 {
		t.Fatalf("plain list should not discover legacy runners: err=%v rec=%+v", err, plain)
	}

	listed, err := mgr.List(ListOptions{Discover: true})
	if err != nil || !listed.OK {
		t.Fatalf("list --discover failed: err=%v rec=%+v", err, listed)
	}
	if len(listed.Runners) != 1 || len(listed.Discovered) != 1 {
		t.Fatalf("unexpected list --discover result: runners=%+v discovered=%+v", listed.Runners, listed.Discovered)
	}
	item := listed.Discovered[0]
	if item.Dir != legacyDir || item.LegacyLabel != legacyLabel || item.AlreadyManaged || item.SuggestedID != "legacy-app" {
		t.Fatalf("unexpected discovered item: %+v", item)
	}
	wantLegacyCmd := "aquarun runner adopt --id legacy-app " + ShellQuote(legacyDir)
	if item.SuggestedAdoptCommand != wantLegacyCmd {
		t.Fatalf("unexpected suggested adopt command:\ngot:  %q\nwant: %q", item.SuggestedAdoptCommand, wantLegacyCmd)
	}
	rawJSON, err := json.Marshal(listed)
	if err != nil || !strings.Contains(string(rawJSON), `"discovered"`) {
		t.Fatalf("list --discover JSON must include discovered field: err=%v json=%s", err, rawJSON)
	}

	plan, err := mgr.Plan(PlanOptions{})
	if err != nil || !plan.OK {
		t.Fatalf("plan failed: err=%v rec=%+v", err, plan)
	}
	if len(plan.Discovered) != 1 || plan.Discovered[0].Dir != legacyDir {
		t.Fatalf("plan must surface unmanaged legacy runner: %+v", plan.Discovered)
	}
	var confirm *RunnerAction
	for i := range plan.NextActions {
		if plan.NextActions[i].Kind == "confirm_user" && strings.Contains(plan.NextActions[i].Command, "aquarun runner adopt") {
			confirm = &plan.NextActions[i]
			break
		}
	}
	if confirm == nil || confirm.Command != item.SuggestedAdoptCommand || !strings.Contains(strings.ToLower(confirm.Summary), "adopt") {
		t.Fatalf("plan must append confirm_user adoption suggestion, got %+v", plan.NextActions)
	}

	managedLegacyPath, _ := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: managedDir, Label: "actions.runner.acme-demo.managed-legacy", AgentName: "managed-legacy", RunsvcInBin: true,
	})
	plan2, err := mgr.Plan(PlanOptions{})
	if err != nil || !plan2.OK {
		t.Fatalf("plan2 failed: err=%v rec=%+v", err, plan2)
	}
	for _, d := range plan2.Discovered {
		if d.Dir == managedDir {
			t.Fatalf("plan must not suggest adopting already managed dir %s (plist %s)", managedDir, managedLegacyPath)
		}
	}
}

func TestBuildRunnerAdoptCommandPlacesFlagsBeforeDir(t *testing.T) {
	hostCmd := buildRunnerAdoptCommand("/Users/xd/actions-runner-inferyard", "inferyard-64g-arm64", RunnerModeHost, "xd")
	wantHost := "aquarun runner adopt --id inferyard-64g-arm64 '/Users/xd/actions-runner-inferyard'"
	if hostCmd != wantHost {
		t.Fatalf("host adopt cmd mismatch:\ngot:  %q\nwant: %q", hostCmd, wantHost)
	}

	offCmd := buildRunnerAdoptCommand("/Users/e2e/actions-runner", "off-1", RunnerModeOffscreen, "e2e")
	wantOff := "aquarun runner adopt --id off-1 --mode offscreen --user e2e '/Users/e2e/actions-runner'"
	if offCmd != wantOff {
		t.Fatalf("offscreen adopt cmd mismatch:\ngot:  %q\nwant: %q", offCmd, wantOff)
	}

	bareCmd := buildRunnerAdoptCommand("/Users/xd/runner", "", RunnerModeHost, "xd")
	wantBare := "aquarun runner adopt '/Users/xd/runner'"
	if bareCmd != wantBare {
		t.Fatalf("bare adopt cmd mismatch:\ngot:  %q\nwant: %q", bareCmd, wantBare)
	}
}

func TestParseRunnerFlagsInterspersedAndEdgeCases(t *testing.T) {
	newAdoptFS := func() (*flag.FlagSet, *string, *string, *bool, *bool, *stringList) {
		fs := flag.NewFlagSet("test-adopt", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		id := fs.String("id", "", "")
		mode := fs.String("mode", "", "")
		dryRun := fs.Bool("dry-run", false, "")
		asJSON := fs.Bool("json", false, "")
		var envs stringList
		fs.Var(&envs, "env", "")
		return fs, id, mode, dryRun, asJSON, &envs
	}

	t.Run("flags after positional dir", func(t *testing.T) {
		fs, id, mode, dryRun, asJSON, envs := newAdoptFS()
		pos, err := parseRunnerFlags(fs, []string{
			"/Users/xd/actions-runner-inferyard",
			"--id", "inferyard-64g-arm64",
			"--mode=host",
			"--env", "A=1",
			"--env=B=2",
			"--dry-run",
			"--json",
		})
		if err != nil {
			t.Fatalf("parseRunnerFlags failed: %v", err)
		}
		if len(pos) != 1 || pos[0] != "/Users/xd/actions-runner-inferyard" {
			t.Fatalf("unexpected positional args: %v", pos)
		}
		if *id != "inferyard-64g-arm64" || *mode != "host" || !*dryRun || !*asJSON {
			t.Fatalf("unexpected flags: id=%q mode=%q dryRun=%t json=%t", *id, *mode, *dryRun, *asJSON)
		}
		if len(*envs) != 2 || (*envs)[0] != "A=1" || (*envs)[1] != "B=2" {
			t.Fatalf("unexpected envs: %v", *envs)
		}
	})

	t.Run("interspersed flags before and after positional dir", func(t *testing.T) {
		fs, id, mode, dryRun, asJSON, _ := newAdoptFS()
		pos, err := parseRunnerFlags(fs, []string{
			"--mode", "offscreen",
			"/Users/e2e/runner",
			"--id", "r1",
			"--dry-run",
		})
		if err != nil {
			t.Fatalf("parseRunnerFlags failed: %v", err)
		}
		if len(pos) != 1 || pos[0] != "/Users/e2e/runner" || *id != "r1" || *mode != "offscreen" || !*dryRun || *asJSON {
			t.Fatalf("unexpected result: pos=%v id=%q mode=%q dryRun=%t json=%t", pos, *id, *mode, *dryRun, *asJSON)
		}
	})

	t.Run("double dash stops flag parsing", func(t *testing.T) {
		fs, id, _, dryRun, _, _ := newAdoptFS()
		pos, err := parseRunnerFlags(fs, []string{"--dry-run", "--", "--id", "literal"})
		if err != nil {
			t.Fatalf("parseRunnerFlags failed: %v", err)
		}
		if !*dryRun || *id != "" || len(pos) != 2 || pos[0] != "--id" || pos[1] != "literal" {
			t.Fatalf("unexpected -- handling: pos=%v id=%q dryRun=%t", pos, *id, *dryRun)
		}
	})

	t.Run("flag value equal to double dash is not a terminator", func(t *testing.T) {
		fs, id, _, dryRun, _, _ := newAdoptFS()
		pos, err := parseRunnerFlags(fs, []string{"--id", "--", "/Users/xd/runner", "--dry-run"})
		if err != nil {
			t.Fatalf("parseRunnerFlags failed: %v", err)
		}
		if *id != "--" || !*dryRun || len(pos) != 1 || pos[0] != "/Users/xd/runner" {
			t.Fatalf("unexpected -- value handling: pos=%v id=%q dryRun=%t", pos, *id, *dryRun)
		}
	})

	t.Run("unknown flag after positional still fails", func(t *testing.T) {
		fs, _, _, _, _, _ := newAdoptFS()
		if _, err := parseRunnerFlags(fs, []string{"/Users/xd/runner", "--no-such-flag"}); err == nil {
			t.Fatalf("expected unknown flag error")
		}
	})

	t.Run("missing flag value after positional still fails", func(t *testing.T) {
		fs, _, _, _, _, _ := newAdoptFS()
		if _, err := parseRunnerFlags(fs, []string{"/Users/xd/runner", "--id"}); err == nil {
			t.Fatalf("expected missing argument error")
		}
	})

	t.Run("help after positional returns ErrHelp", func(t *testing.T) {
		fs, _, _, _, _, _ := newAdoptFS()
		if _, err := parseRunnerFlags(fs, []string{"/Users/xd/runner", "--help"}); !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("expected flag.ErrHelp, got %v", err)
		}
	})

	t.Run("runnerPositionalID with flags after id", func(t *testing.T) {
		fs := flag.NewFlagSet("test-detach", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		flagID := fs.String("id", "", "")
		restore := fs.Bool("restore-legacy", false, "")
		dryRun := fs.Bool("dry-run", false, "")
		pos, err := parseRunnerFlags(fs, []string{"inferyard-64g-arm64", "--restore-legacy", "--dry-run"})
		if err != nil {
			t.Fatalf("parseRunnerFlags failed: %v", err)
		}
		id, err := runnerPositionalID(pos, *flagID)
		if err != nil || id != "inferyard-64g-arm64" || !*restore || !*dryRun {
			t.Fatalf("unexpected detach parse: id=%q err=%v restore=%t dryRun=%t", id, err, *restore, *dryRun)
		}
	})
}
