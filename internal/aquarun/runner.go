package aquarun

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type JobSpec struct {
	Workdir       string            `json:"workdir"`
	WorkspaceRoot string            `json:"workspace_root"`
	Command       []string          `json:"command"`
	Env           map[string]string `json:"env"`
	CallerUser    string            `json:"caller_user"`
	UseMise       bool              `json:"use_mise"`
	PreservePaths []string          `json:"preserve_paths"`
	SyncBackPaths []string          `json:"sync_back_paths,omitempty"`
	ExtraPaths    []string          `json:"extra_paths,omitempty"`
	ExitFile      string            `json:"exit_file"`
}

type RunOptions struct {
	User          string
	UID           int
	SSHKey        string
	SharedRoot    string
	Workdir       string
	WorkspaceRoot string
	Command       []string
	EnvVars       map[string]string
	Timeout       int
	UseMise       bool
	PreservePaths []string
	SyncBackPaths []string
	ExtraPaths    []string
	Output        io.Writer
	NoGUILock     bool
	sshRunFn      func(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error)
	probeWorkerFn func(user, sshKey string, uid int, label string) (LaunchdStatus, error)
	pollInterval  time.Duration
	probeInterval time.Duration
	nowFn         func() time.Time
}

type sshRunFunc func(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error)

const (
	defaultWorkerPollInterval  = 250 * time.Millisecond
	defaultWorkerProbeInterval = 2 * time.Second
	workerDeadConfirmations    = 2
)

func sshControlArgsForHome(home, user, sshKey string) []string {
	home = strings.TrimSpace(home)
	user = strings.TrimSpace(user)
	if home == "" || user == "" {
		return nil
	}
	dir := filepath.Join(home, ".cache", "aquarun", "ssh")
	sum := sha256.Sum256([]byte(user + "\x00" + ExpandHome(sshKey)))
	sock := filepath.Join(dir, "cm-"+hex.EncodeToString(sum[:6])+".sock")
	if len(sock) >= 96 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	_ = os.Chmod(dir, 0o700)
	return []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=60",
		"-o", "ControlPath=" + sock,
	}
}

func sshControlArgs(user, sshKey string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return sshControlArgsForHome(home, user, sshKey)
}

func sshRun(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error) {
	base := SSHBaseArgs(user, sshKey)
	ctrl := sshControlArgs(user, sshKey)
	args := make([]string, 0, len(ctrl)+len(base)+1)
	args = append(args, ctrl...)
	args = append(args, base...)
	args = append(args, remoteCmd)
	cmd := exec.Command("ssh", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd.CombinedOutput()
}

func ensureRemoteBinary(user, sshKey, sharedRoot string, runSSH sshRunFunc) (string, error) {
	if runSSH == nil {
		runSSH = sshRun
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		return "", fmt.Errorf("read executable %s: %w", exe, err)
	}
	sum := sha256.Sum256(data)
	binDir := filepath.Join(sharedRoot, "bin")
	remoteBin := filepath.Join(binDir, "aquarun-"+hex.EncodeToString(sum[:6]))
	checkCmd := fmt.Sprintf("[ -x %s ] && echo READY", ShellQuote(remoteBin))
	if out, err := runSSH(user, sshKey, checkCmd, nil); err == nil && strings.Contains(string(out), "READY") {
		return remoteBin, nil
	}
	tmpBin := fmt.Sprintf("%s.tmp.%d", remoteBin, time.Now().UnixNano())
	uploadCmd := fmt.Sprintf(
		"mkdir -p %s && chmod 755 %s %s && cat > %s && chmod 755 %s && mv %s %s",
		ShellQuote(binDir), ShellQuote(sharedRoot), ShellQuote(binDir),
		ShellQuote(tmpBin), ShellQuote(tmpBin), ShellQuote(tmpBin), ShellQuote(remoteBin),
	)
	if out, err := runSSH(user, sshKey, uploadCmd, data); err != nil {
		return "", fmt.Errorf("stage aquarun binary for %s: %w (%s)", user, err, strings.TrimSpace(string(out)))
	}
	return remoteBin, nil
}

func probeLaunchAgentOverSSH(user, sshKey string, uid int, label string) (LaunchdStatus, error) {
	host := &sshRunnerHost{user: user, sshKey: sshKey, uid: uid}
	return host.LaunchctlPrint(label)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func RunInAquaSession(opts RunOptions) (int, error) {
	runSSH := opts.sshRunFn
	if runSSH == nil {
		runSSH = sshRun
	}
	probeWorker := opts.probeWorkerFn
	if probeWorker == nil {
		probeWorker = probeLaunchAgentOverSSH
	}
	pollInterval := opts.pollInterval
	if pollInterval <= 0 {
		pollInterval = defaultWorkerPollInterval
	}
	probeInterval := opts.probeInterval
	if probeInterval <= 0 {
		probeInterval = defaultWorkerProbeInterval
	}
	nowFn := opts.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	if !opts.NoGUILock {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		lock, lockErr := AcquireGUILock(ctx, GUILockOptions{
			SharedRoot: opts.SharedRoot,
			User:       opts.User,
			UID:        opts.UID,
			Timeout:    time.Duration(opts.Timeout) * time.Second,
		})
		stop()
		if lockErr != nil {
			switch {
			case errors.Is(lockErr, ErrGUILockTimeout):
				fmt.Fprintln(os.Stderr, "\n[aquarun] Timed out waiting for GUI session lock")
				return 124, nil
			case errors.Is(lockErr, ErrGUILockCanceled):
				fmt.Fprintln(os.Stderr, "\n[aquarun] Interrupted while waiting for GUI session lock")
				return 130, nil
			default:
				return 1, lockErr
			}
		}
		defer func() { _ = lock.Release() }()
	}
	remoteBin, err := ensureRemoteBinary(opts.User, opts.SSHKey, opts.SharedRoot, runSSH)
	if err != nil {
		return 1, err
	}
	runID := fmt.Sprintf("%d-%s", time.Now().Unix(), randomHex(4))
	runDir := filepath.Join(opts.SharedRoot, "runs", runID)
	logPath := filepath.Join(runDir, "output.log")
	exitFile := filepath.Join(runDir, "exit_code")
	jobPath := filepath.Join(runDir, "job.json")
	label := "local.aquarun." + runID
	plistPath := filepath.Join(runDir, label+".plist")

	spec := JobSpec{
		Workdir:       opts.Workdir,
		WorkspaceRoot: opts.WorkspaceRoot,
		Command:       opts.Command,
		Env:           opts.EnvVars,
		CallerUser:    CurrentUsername(),
		UseMise:       opts.UseMise,
		PreservePaths: cleanRelPaths(opts.PreservePaths),
		SyncBackPaths: cleanRelPaths(opts.SyncBackPaths),
		ExtraPaths:    cleanExtraPaths(opts.ExtraPaths),
		ExitFile:      exitFile,
	}
	jobBytes, err := json.Marshal(spec)
	if err != nil {
		return 1, err
	}
	plistBytes := buildLaunchAgentPlist(label, []string{remoteBin, "_exec", jobPath, exitFile}, DefaultPath, logPath)

	prepCmd := fmt.Sprintf(
		"mkdir -p %s && chmod 755 %s %s %s && : > %s && chmod 644 %s",
		ShellQuote(runDir), ShellQuote(opts.SharedRoot), ShellQuote(filepath.Join(opts.SharedRoot, "runs")),
		ShellQuote(runDir), ShellQuote(logPath), ShellQuote(logPath),
	)
	if out, err := runSSH(opts.User, opts.SSHKey, prepCmd, nil); err != nil {
		return 1, fmt.Errorf("prepare run dir: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := runSSH(opts.User, opts.SSHKey, fmt.Sprintf("cat > %s && chmod 644 %s", ShellQuote(jobPath), ShellQuote(jobPath)), jobBytes); err != nil {
		return 1, fmt.Errorf("write job spec: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := runSSH(opts.User, opts.SSHKey, fmt.Sprintf("cat > %s && chmod 644 %s", ShellQuote(plistPath), ShellQuote(plistPath)), plistBytes); err != nil {
		return 1, fmt.Errorf("write launch agent plist: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	bootCmd := fmt.Sprintf("launchctl bootout gui/%d/%s 2>/dev/null || true; launchctl bootstrap gui/%d %s", opts.UID, label, opts.UID, ShellQuote(plistPath))
	if out, err := runSSH(opts.User, opts.SSHKey, bootCmd, nil); err != nil {
		return 1, fmt.Errorf("bootstrap gui/%d launch agent: %w (%s)", opts.UID, err, strings.TrimSpace(string(out)))
	}

	defer func() {
		cleanup := fmt.Sprintf("launchctl bootout gui/%d/%s 2>/dev/null || true; rm -rf %s", opts.UID, label, ShellQuote(runDir))
		_, _ = runSSH(opts.User, opts.SSHKey, cleanup, nil)
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	outWriter := opts.Output
	if outWriter == nil {
		outWriter = os.Stdout
	}
	var offset int64
	drainLog := func() {
		f, err := os.Open(logPath)
		if err != nil {
			return
		}
		defer f.Close()
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return
		}
		n, _ := io.Copy(outWriter, f)
		offset += n
	}

	readExitCode := func() (int, bool, error) {
		raw, err := os.ReadFile(exitFile)
		if err != nil {
			return 0, false, nil
		}
		text := strings.TrimSpace(string(raw))
		if text == "" {
			return 0, false, nil
		}
		rc, parseErr := strconv.Atoi(text)
		if parseErr != nil {
			return 0, false, fmt.Errorf("invalid exit code %q", text)
		}
		return rc, true, nil
	}

	deadline := nowFn().Add(time.Duration(opts.Timeout) * time.Second)
	nextProbe := nowFn().Add(probeInterval)
	deadConfirmations := 0
	for {
		drainLog()
		rc, done, readErr := readExitCode()
		if readErr != nil {
			drainLog()
			return 1, readErr
		}
		if done {
			drainLog()
			return rc, nil
		}
		now := nowFn()
		if !now.Before(deadline) {
			drainLog()
			fmt.Fprintf(os.Stderr, "\n[aquarun] Timed out after %ds\n", opts.Timeout)
			return 124, nil
		}
		if !now.Before(nextProbe) {
			nextProbe = now.Add(probeInterval)
			status, probeErr := probeWorker(opts.User, opts.SSHKey, opts.UID, label)
			if probeErr != nil || status.Running() {
				deadConfirmations = 0
			} else {
				deadConfirmations++
				if deadConfirmations >= workerDeadConfirmations {
					drainLog()
					if rc, done, readErr := readExitCode(); readErr != nil {
						return 1, readErr
					} else if done {
						return rc, nil
					}
					return 1, fmt.Errorf("offscreen worker %s exited without writing exit code", label)
				}
			}
		}
		select {
		case <-sigCh:
			drainLog()
			fmt.Fprintln(os.Stderr, "\n[aquarun] Interrupted; stopping offscreen Aqua job...")
			return 130, nil
		case <-time.After(pollInterval):
		}
	}
}

func writeExitCode(exitFile string, rc int) error {
	tmp := exitFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%d\n", rc)), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, exitFile)
}

func ExecJobFile(path, fallbackExitFile string) int {
	exitFile := strings.TrimSpace(fallbackExitFile)
	rc := 1
	parsed := false
	var spec JobSpec
	defer func() {
		if parsed && spec.WorkspaceRoot != "" && spec.CallerUser != "" {
			acl := fmt.Sprintf("user:%s allow read,write,execute,delete,append,file_inherit,directory_inherit", spec.CallerUser)
			aclPaths := cleanRelPaths(append(append([]string{}, spec.PreservePaths...), spec.SyncBackPaths...))
			for _, rel := range aclPaths {
				target := filepath.Join(spec.WorkspaceRoot, rel)
				if _, err := os.Stat(target); err == nil {
					_ = exec.Command("chmod", "-R", "+a", acl, target).Run()
				}
			}
		}
		if exitFile != "" {
			_ = writeExitCode(exitFile, rc)
		}
	}()

	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] read job spec: %v\n", err)
		return 1
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] parse job spec: %v\n", err)
		return 1
	}
	parsed = true
	if spec.ExitFile != "" {
		exitFile = spec.ExitFile
	}

	home, _ := os.UserHomeDir()
	pathEnv := BuildExecPath(home, spec.ExtraPaths)
	envMap := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	envMap["PATH"] = pathEnv
	envMap["PYTHONUNBUFFERED"] = "1"
	for k, v := range spec.Env {
		envMap[k] = v
	}
	envList := make([]string, 0, len(envMap))
	for k, v := range envMap {
		envList = append(envList, k+"="+v)
	}

	if spec.UseMise && spec.WorkspaceRoot != "" {
		if _, err := os.Stat(filepath.Join(spec.WorkspaceRoot, "mise.toml")); err == nil {
			if misePath, err := lookPathIn("mise", pathEnv); err == nil {
				trust := exec.Command(misePath, "trust", "-q", spec.WorkspaceRoot)
				trust.Env = envList
				_ = trust.Run()
				inst := exec.Command(misePath, "install", "-q")
				inst.Dir = spec.WorkspaceRoot
				inst.Env = envList
				inst.Stdout = os.Stdout
				inst.Stderr = os.Stderr
				if err := inst.Run(); err != nil {
					fmt.Fprintf(os.Stderr, "[aquarun] mise install failed: %v\n", err)
					return 1
				}
			}
		}
	}

	if len(spec.Command) == 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] empty command in job spec")
		return 2
	}
	bin := spec.Command[0]
	if !strings.Contains(bin, "/") {
		if resolved, err := lookPathIn(bin, pathEnv); err == nil {
			bin = resolved
		}
	}
	cmd := exec.Command(bin, spec.Command[1:]...)
	cmd.Dir = spec.Workdir
	cmd.Env = envList
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	if err == nil {
		rc = 0
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		rc = exitErr.ExitCode()
		return rc
	}
	fmt.Fprintf(os.Stderr, "[aquarun] exec %s: %v\n", spec.Command[0], err)
	return 1
}

func lookPathIn(name, pathEnv string) (string, error) {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	return "", fmt.Errorf("%s not found in PATH", name)
}

func ProbeMetal(user string, uid int, sshKey, sharedRoot string) (int, string, error) {
	var buf bytes.Buffer
	rc, err := RunInAquaSession(RunOptions{
		User:       user,
		UID:        uid,
		SSHKey:     sshKey,
		SharedRoot: sharedRoot,
		Workdir:    "/tmp",
		Command:    []string{"/usr/bin/swift", "-e", `import Metal; let d = MTLCreateSystemDefaultDevice(); print("Metal:", d?.name ?? "NONE", "Unified:", d?.hasUnifiedMemory ?? false)`},
		Timeout:    60,
		Output:     &buf,
		NoGUILock:  true,
	})
	return rc, strings.TrimSpace(buf.String()), err
}
