package aquarun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func extractShellRedirectTarget(remoteCmd, prefix, stop string) string {
	rest := strings.TrimPrefix(remoteCmd, prefix)
	if idx := strings.Index(rest, stop); idx >= 0 {
		rest = rest[:idx]
	}
	return strings.Trim(strings.TrimSpace(rest), "'")
}

func fakeWorkerSSHRun(t *testing.T, onBootstrap func(runDir string, plistCmd string)) sshRunFunc {
	t.Helper()
	var mu sync.Mutex
	var lastPlistDir string
	var lastPlistBody string
	return func(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error) {
		if strings.Contains(remoteCmd, "echo READY") {
			return []byte("READY\n"), nil
		}
		if strings.HasPrefix(remoteCmd, "cat > ") && strings.Contains(remoteCmd, "job.json") {
			jobPath := extractShellRedirectTarget(remoteCmd, "cat > ", " && chmod")
			return nil, os.WriteFile(jobPath, stdin, 0o644)
		}
		if strings.HasPrefix(remoteCmd, "cat > ") && strings.Contains(remoteCmd, ".plist") {
			plistPath := extractShellRedirectTarget(remoteCmd, "cat > ", " && chmod")
			if err := os.WriteFile(plistPath, stdin, 0o644); err != nil {
				return nil, err
			}
			mu.Lock()
			lastPlistDir = filepath.Dir(plistPath)
			lastPlistBody = string(stdin)
			mu.Unlock()
			return nil, nil
		}
		if strings.Contains(remoteCmd, "launchctl bootstrap") {
			mu.Lock()
			dir := lastPlistDir
			body := lastPlistBody
			mu.Unlock()
			if onBootstrap != nil && dir != "" {
				onBootstrap(dir, body)
			}
			return nil, nil
		}
		if strings.HasPrefix(remoteCmd, "mkdir -p ") {
			dir := extractShellRedirectTarget(remoteCmd, "mkdir -p ", " && chmod")
			if dir != "" {
				return nil, os.MkdirAll(dir, 0o755)
			}
		}
		return nil, nil
	}
}

func baseFastFailRunOptions(sharedRoot string, probe func(context.Context, string, string, int, string) (LaunchdStatus, error)) RunOptions {
	return RunOptions{
		User:          "offscreen",
		UID:           599,
		SSHKey:        "/tmp/id_ed25519",
		SharedRoot:    sharedRoot,
		Workdir:       "/tmp",
		Command:       []string{"true"},
		Timeout:       600,
		Output:        &bytes.Buffer{},
		NoGUILock:     true,
		probeWorkerFn: probe,
		pollInterval:  time.Millisecond,
		probeInterval: 5 * time.Millisecond,
		preflightFn:   func(string) error { return nil },
	}
}

func TestExecJobFileWritesExitCodeOnMissingSpec(t *testing.T) {
	dir := t.TempDir()
	exitFile := filepath.Join(dir, "exit_code")
	rc := ExecJobFile(filepath.Join(dir, "missing.json"), exitFile)
	if rc != 1 {
		t.Fatalf("expected rc 1, got %d", rc)
	}
	raw, err := os.ReadFile(exitFile)
	if err != nil {
		t.Fatalf("expected exit code file: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "1" {
		t.Fatalf("expected exit code 1, got %q", string(raw))
	}
}

func TestExecJobFileWritesExitCodeOnInvalidSpec(t *testing.T) {
	dir := t.TempDir()
	jobPath := filepath.Join(dir, "job.json")
	if err := os.WriteFile(jobPath, []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	exitFile := filepath.Join(dir, "exit_code")
	rc := ExecJobFile(jobPath, exitFile)
	if rc != 1 {
		t.Fatalf("expected rc 1, got %d", rc)
	}
	raw, err := os.ReadFile(exitFile)
	if err != nil {
		t.Fatalf("expected exit code file: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "1" {
		t.Fatalf("expected exit code 1, got %q", string(raw))
	}
}

func TestExecJobFileUsesFallbackExitFileWithoutLeavingTemp(t *testing.T) {
	dir := t.TempDir()
	exitFile := filepath.Join(dir, "exit_code")
	spec := JobSpec{
		Workdir: dir,
		Command: []string{"/bin/sh", "-c", "exit 7"},
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	jobPath := filepath.Join(dir, "job.json")
	if err := os.WriteFile(jobPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	rc := ExecJobFile(jobPath, exitFile)
	if rc != 7 {
		t.Fatalf("expected rc 7, got %d", rc)
	}
	got, err := os.ReadFile(exitFile)
	if err != nil {
		t.Fatalf("expected exit code file: %v", err)
	}
	if strings.TrimSpace(string(got)) != "7" {
		t.Fatalf("expected exit code 7, got %q", string(got))
	}
	if _, err := os.Stat(exitFile + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("expected atomic write to remove temp file, stat err=%v", err)
	}
}

func TestRunInAquaSessionFailsFastWhenWorkerGone(t *testing.T) {
	sharedRoot := t.TempDir()
	var mu sync.Mutex
	probes := 0
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		mu.Lock()
		probes++
		mu.Unlock()
		return LaunchdStatus{}, nil
	})
	opts.sshRunFn = fakeWorkerSSHRun(t, nil)

	start := time.Now()
	rc, err := RunInAquaSession(opts)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected error when worker disappears, got rc=%d", rc)
	}
	if rc != 1 {
		t.Fatalf("expected rc 1, got %d", rc)
	}
	if !strings.Contains(err.Error(), "exited without writing exit code") {
		t.Fatalf("unexpected error: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("expected fast failure well before timeout, took %s", elapsed)
	}
	mu.Lock()
	gotProbes := probes
	mu.Unlock()
	if gotProbes < workerDeadConfirmations {
		t.Fatalf("expected at least %d probes, got %d", workerDeadConfirmations, gotProbes)
	}
}

func TestRunInAquaSessionFailsFastWhenWorkerLoadedButNotRunning(t *testing.T) {
	sharedRoot := t.TempDir()
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		return LaunchdStatus{Loaded: true, State: "exited", LastExitCode: 9, HasLastExit: true}, nil
	})
	opts.sshRunFn = fakeWorkerSSHRun(t, nil)

	rc, err := RunInAquaSession(opts)
	if err == nil || rc != 1 {
		t.Fatalf("expected fast failure rc=1, got rc=%d err=%v", rc, err)
	}
}

func TestRunInAquaSessionDoesNotFailFastOnTransientNotRunning(t *testing.T) {
	sharedRoot := t.TempDir()
	var mu sync.Mutex
	calls := 0
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		mu.Lock()
		calls++
		c := calls
		mu.Unlock()
		if c == 1 {
			return LaunchdStatus{Loaded: true, State: "waiting"}, nil
		}
		return LaunchdStatus{Loaded: true, PID: 4242, State: "running"}, nil
	})
	var exitPath string
	opts.sshRunFn = fakeWorkerSSHRun(t, func(runDir string, _ string) {
		exitPath = filepath.Join(runDir, "exit_code")
		go func() {
			time.Sleep(40 * time.Millisecond)
			_ = writeExitCode(exitPath, 0)
		}()
	})

	rc, err := RunInAquaSession(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rc != 0 {
		t.Fatalf("expected rc 0, got %d", rc)
	}
}

func TestRunInAquaSessionIgnoresProbeErrors(t *testing.T) {
	sharedRoot := t.TempDir()
	var mu sync.Mutex
	calls := 0
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return LaunchdStatus{}, errors.New("ssh: connection reset")
	})
	opts.sshRunFn = fakeWorkerSSHRun(t, func(runDir string, _ string) {
		go func() {
			time.Sleep(40 * time.Millisecond)
			_ = writeExitCode(filepath.Join(runDir, "exit_code"), 7)
		}()
	})

	rc, err := RunInAquaSession(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rc != 7 {
		t.Fatalf("expected rc 7, got %d", rc)
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls < 2 {
		t.Fatalf("expected repeated probes, got %d", gotCalls)
	}
}

func TestRunInAquaSessionPrefersExitCodeOverDeadWorker(t *testing.T) {
	sharedRoot := t.TempDir()
	var mu sync.Mutex
	var exitPath string
	calls := 0
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		mu.Lock()
		calls++
		c := calls
		path := exitPath
		mu.Unlock()
		if c == workerDeadConfirmations && path != "" {
			_ = writeExitCode(path, 3)
		}
		return LaunchdStatus{}, nil
	})
	opts.sshRunFn = fakeWorkerSSHRun(t, func(runDir string, _ string) {
		mu.Lock()
		exitPath = filepath.Join(runDir, "exit_code")
		mu.Unlock()
	})

	rc, err := RunInAquaSession(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rc != 3 {
		t.Fatalf("expected rc 3, got %d", rc)
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != workerDeadConfirmations {
		t.Fatalf("expected exit code recheck after %d dead probes, got %d probes", workerDeadConfirmations, gotCalls)
	}
}

func TestRunInAquaSessionFailsFastWhenGUISessionDomainGone(t *testing.T) {
	sharedRoot := t.TempDir()
	var mu sync.Mutex
	probes := 0
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		mu.Lock()
		probes++
		mu.Unlock()
		return LaunchdStatus{}, fmt.Errorf("%w: Could not find domain for user gui: 599", errWorkerDomainGone)
	})
	opts.sshRunFn = fakeWorkerSSHRun(t, nil)

	rc, err := RunInAquaSession(opts)
	if err == nil || rc != 1 {
		t.Fatalf("expected fast failure rc=1, got rc=%d err=%v", rc, err)
	}
	if !strings.Contains(err.Error(), "exited without writing exit code") {
		t.Fatalf("unexpected error: %v", err)
	}
	mu.Lock()
	gotProbes := probes
	mu.Unlock()
	if gotProbes != workerDeadConfirmations {
		t.Fatalf("expected %d probes, got %d", workerDeadConfirmations, gotProbes)
	}
}

func TestRunInAquaSessionBoundsSlowProbeByDeadline(t *testing.T) {
	sharedRoot := t.TempDir()
	var mu sync.Mutex
	var exitPath string
	var probeCalled bool
	var probeElapsed time.Duration
	var lateWrite sync.WaitGroup
	opts := baseFastFailRunOptions(sharedRoot, func(ctx context.Context, _, _ string, _ int, _ string) (LaunchdStatus, error) {
		start := time.Now()
		<-ctx.Done()
		mu.Lock()
		probeCalled = true
		probeElapsed = time.Since(start)
		path := exitPath
		mu.Unlock()
		lateWrite.Add(1)
		go func() {
			defer lateWrite.Done()
			time.Sleep(50 * time.Millisecond)
			if path != "" {
				_ = writeExitCode(path, 7)
			}
		}()
		return LaunchdStatus{}, ctx.Err()
	})
	opts.sshRunFn = fakeWorkerSSHRun(t, func(runDir string, _ string) {
		mu.Lock()
		exitPath = filepath.Join(runDir, "exit_code")
		mu.Unlock()
	})
	opts.Timeout = 1
	opts.probeInterval = 600 * time.Millisecond
	opts.pollInterval = 10 * time.Millisecond

	start := time.Now()
	rc, err := RunInAquaSession(opts)
	lateWrite.Wait()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rc != 124 {
		t.Fatalf("expected timeout rc 124, got %d", rc)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected probe to be bounded by deadline, took %s", elapsed)
	}
	mu.Lock()
	called := probeCalled
	gotProbeElapsed := probeElapsed
	mu.Unlock()
	if !called {
		t.Fatal("expected slow worker probe to be invoked before timeout")
	}
	if gotProbeElapsed >= opts.probeInterval {
		t.Fatalf("expected probe budget to be shortened by remaining time, probe ran %s", gotProbeElapsed)
	}
}

func TestIsLaunchdDomainMissingOutput(t *testing.T) {
	cases := []struct {
		output string
		want   bool
	}{
		{"Bad request.\nCould not find domain for user gui: 59999\n", true},
		{"Could not find specified domain", true},
		{"Could not find service local.aquarun.1 in domain for user gui: 501", false},
		{"ssh: connect to host 127.0.0.1 port 22: Connection refused", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isLaunchdDomainMissingOutput(tc.output); got != tc.want {
			t.Fatalf("isLaunchdDomainMissingOutput(%q) = %t, want %t", tc.output, got, tc.want)
		}
	}
}

func TestExecJobFileWritesReturnedExitCodeForEmptyCommand(t *testing.T) {
	dir := t.TempDir()
	exitFile := filepath.Join(dir, "exit_code")
	raw, err := json.Marshal(JobSpec{Workdir: dir})
	if err != nil {
		t.Fatal(err)
	}
	jobPath := filepath.Join(dir, "job.json")
	if err := os.WriteFile(jobPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	rc := ExecJobFile(jobPath, exitFile)
	if rc != 2 {
		t.Fatalf("expected rc 2, got %d", rc)
	}
	got, err := os.ReadFile(exitFile)
	if err != nil {
		t.Fatalf("expected exit code file: %v", err)
	}
	if strings.TrimSpace(string(got)) != "2" {
		t.Fatalf("expected exit code 2, got %q", string(got))
	}
}

func TestRunInAquaSessionPassesExitFileToWorker(t *testing.T) {
	sharedRoot := t.TempDir()
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		return LaunchdStatus{Loaded: true, PID: 1, State: "running"}, nil
	})
	var plistText string
	var runDir string
	opts.sshRunFn = fakeWorkerSSHRun(t, func(dir string, plist string) {
		runDir = dir
		plistText = plist
		_ = writeExitCode(filepath.Join(dir, "exit_code"), 0)
	})

	rc, err := RunInAquaSession(opts)
	if err != nil || rc != 0 {
		t.Fatalf("expected rc 0, got rc=%d err=%v", rc, err)
	}
	parsed, err := parsePlistXML([]byte(plistText))
	if err != nil {
		t.Fatalf("parse worker plist: %v", err)
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		t.Fatalf("expected plist root dict, got %T", parsed)
	}
	rawArgs, ok := dict["ProgramArguments"].([]any)
	if !ok || len(rawArgs) != 4 {
		t.Fatalf("expected 4 ProgramArguments entries, got %#v", dict["ProgramArguments"])
	}
	gotArgs := make([]string, len(rawArgs))
	for i, item := range rawArgs {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("ProgramArguments[%d] is %T, want string", i, item)
		}
		gotArgs[i] = s
	}
	if gotArgs[1] != "_exec" || gotArgs[2] != filepath.Join(runDir, "job.json") || gotArgs[3] != filepath.Join(runDir, "exit_code") {
		t.Fatalf("unexpected ProgramArguments: %v", gotArgs)
	}
}

func TestRunInAquaSessionCleansRunDirOnStagingOrBootstrapFailure(t *testing.T) {
	cases := []struct {
		name   string
		failOn func(string) bool
	}{
		{
			name:   "job_spec_write_failure",
			failOn: func(cmd string) bool { return strings.HasPrefix(cmd, "cat > ") && strings.Contains(cmd, "job.json") },
		},
		{
			name:   "plist_write_failure",
			failOn: func(cmd string) bool { return strings.HasPrefix(cmd, "cat > ") && strings.Contains(cmd, ".plist") },
		},
		{
			name:   "launchctl_bootstrap_failure",
			failOn: func(cmd string) bool { return strings.Contains(cmd, "launchctl bootstrap") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sharedRoot := t.TempDir()
			var cleanedRunDir string
			baseSSH := fakeWorkerSSHRun(t, nil)
			opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
				return LaunchdStatus{}, nil
			})
			opts.sshRunFn = func(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error) {
				if strings.Contains(remoteCmd, "rm -rf ") {
					cleanedRunDir = remoteCmd
					return nil, nil
				}
				if tc.failOn(remoteCmd) {
					return []byte("boom"), errors.New("simulated failure")
				}
				return baseSSH(user, sshKey, remoteCmd, stdin)
			}
			rc, err := RunInAquaSession(opts)
			if err == nil || rc != 1 {
				t.Fatalf("expected failure rc=1, got rc=%d err=%v", rc, err)
			}
			if cleanedRunDir == "" || !strings.Contains(cleanedRunDir, filepath.Join(sharedRoot, "runs")) {
				t.Fatalf("expected defer cleanup to remove runDir, got %q", cleanedRunDir)
			}
		})
	}
}
