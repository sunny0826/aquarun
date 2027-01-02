package aquarun

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestHardeningR1Regressions(t *testing.T) {
	t.Run("r1_b1_rejects_traversal_before_jobspec_and_in_exec_acl", func(t *testing.T) {
		sharedRoot := t.TempDir()
		sshCalled := false
		opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
			return LaunchdStatus{Loaded: true, PID: 1, State: "running"}, nil
		})
		opts.SyncBackPaths = []string{"../reports"}
		opts.sshRunFn = func(string, string, string, []byte) ([]byte, error) {
			sshCalled = true
			return nil, nil
		}
		opts.preflightFn = func(string) error { return nil }
		if rc, err := RunInAquaSession(opts); err == nil || rc != 1 {
			t.Fatalf("expected traversal sync-back rejected in RunInAquaSession, rc=%d err=%v", rc, err)
		}
		if sshCalled {
			t.Fatal("RunInAquaSession must reject unsafe sync-back path before SSH staging")
		}

		opts.SyncBackPaths = nil
		opts.PreservePaths = []string{"../outside"}
		if rc, err := RunInAquaSession(opts); err == nil || rc != 1 {
			t.Fatalf("expected traversal preserve path rejected in RunInAquaSession, rc=%d err=%v", rc, err)
		}

		base := t.TempDir()
		ws := filepath.Join(base, "ws")
		outside := filepath.Join(base, "reports")
		inside := filepath.Join(ws, "ok")
		if err := os.MkdirAll(inside, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(ws, "link_out")); err != nil {
			t.Fatal(err)
		}

		binDir := t.TempDir()
		logFile := filepath.Join(t.TempDir(), "chmod.log")
		fakeChmod := filepath.Join(binDir, "chmod")
		script := "#!/bin/sh\necho \"$@\" >> " + ShellQuote(logFile) + "\nexit 0\n"
		if err := os.WriteFile(fakeChmod, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		jobPath := filepath.Join(base, "job.json")
		exitPath := filepath.Join(base, "exit_code")
		spec := JobSpec{
			Workdir:       ws,
			WorkspaceRoot: ws,
			Command:       []string{"/bin/sh", "-c", "exit 0"},
			CallerUser:    "alice",
			PreservePaths: []string{"../reports", "link_out", "ok"},
			SyncBackPaths: []string{"../reports", "link_out"},
			ExitFile:      exitPath,
		}
		raw, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(jobPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if rc := ExecJobFile(jobPath, exitPath); rc != 0 {
			t.Fatalf("ExecJobFile rc=%d want 0", rc)
		}
		loggedBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatalf("expected chmod invoked for safe inside path: %v", err)
		}
		logged := string(loggedBytes)
		if strings.Contains(logged, "reports") || strings.Contains(logged, "link_out") {
			t.Fatalf("chmod must not run on outside or symlink paths: %s", logged)
		}
		if !strings.Contains(logged, "/ok") {
			t.Fatalf("chmod must still run on legitimate inside path: %s", logged)
		}
	})

	t.Run("r1_b2_blocks_symlink_ancestor_and_target_in_sync_back", func(t *testing.T) {
		base := t.TempDir()
		repo := filepath.Join(base, "repo")
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(outside, "keep.link")
		if err := os.Symlink("/etc/hosts", sentinel); err != nil {
			t.Fatal(err)
		}
		parentLink := filepath.Join(repo, "sub")
		if err := os.Symlink(outside, parentLink); err != nil {
			t.Fatal(err)
		}
		targetLink := filepath.Join(repo, "direct")
		if err := os.Symlink(outside, targetLink); err != nil {
			t.Fatal(err)
		}

		if _, _, err := ensureSafeLocalSyncBackDir(repo, "sub/out"); err == nil {
			t.Fatal("symlink parent must be rejected")
		}
		if _, _, err := ensureSafeLocalSyncBackDir(repo, "direct"); err == nil {
			t.Fatal("symlink target dir must be rejected")
		}
		if _, _, err := ensureSafeLocalSyncBackDir(repo, "../escape"); err == nil {
			t.Fatal("parent traversal must be rejected directly by ensureSafeLocalSyncBackDir")
		}
		if _, _, err := ensureSafeLocalSyncBackDir(repo, ".."); err == nil {
			t.Fatal("dot-dot traversal must be rejected directly by ensureSafeLocalSyncBackDir")
		}
		if _, err := os.Lstat(filepath.Join(outside, "out")); !os.IsNotExist(err) {
			t.Fatalf("outside directory must not be created, err=%v", err)
		}
		if _, err := os.Lstat(sentinel); err != nil {
			t.Fatalf("outside symlink must remain untouched, err=%v", err)
		}
		if _, err := os.Lstat(parentLink); err != nil {
			t.Fatalf("repo parent symlink must remain untouched, err=%v", err)
		}
		if _, err := os.Lstat(targetLink); err != nil {
			t.Fatalf("repo target symlink must remain untouched, err=%v", err)
		}
	})

	t.Run("r1_b3_sanitizes_even_when_rsync_exits_partial", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 000 read restriction")
		}
		if _, err := exec.LookPath("rsync"); err != nil {
			t.Skip("rsync not installed")
		}
		base := t.TempDir()
		remoteRoot := filepath.Join(base, "remote")
		remoteOut := filepath.Join(remoteRoot, "out")
		localRoot := filepath.Join(base, "local")
		if err := os.MkdirAll(remoteOut, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(localRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		suidSrc := filepath.Join(remoteOut, "result.bin")
		if err := os.WriteFile(suidSrc, []byte("ok"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(suidSrc, 0o755|os.ModeSetuid|os.ModeSetgid); err != nil {
			t.Fatal(err)
		}
		unreadable := filepath.Join(remoteOut, "denied.txt")
		if err := os.WriteFile(unreadable, []byte("nope"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

		realRsync, err := exec.LookPath("rsync")
		if err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		rcLog := filepath.Join(base, "rsync.rc")
		fakeRsync := filepath.Join(binDir, "rsync")
		rsyncShim := "#!/bin/sh\n" +
			ShellQuote(realRsync) + " \"$@\"\n" +
			"rc=$?\n" +
			"printf '%d' \"$rc\" > " + ShellQuote(rcLog) + "\n" +
			"exit \"$rc\"\n"
		if err := os.WriteFile(fakeRsync, []byte(rsyncShim), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeSSH := filepath.Join(binDir, "ssh")
		sshShim := "#!/bin/sh\n" +
			"while [ $# -gt 0 ]; do\n" +
			"  case \"$1\" in\n" +
			"    *EXISTS*) echo EXISTS; exit 0 ;;\n" +
			"    rsync) shift; exec " + ShellQuote(realRsync) + " \"$@\" ;;\n" +
			"  esac\n" +
			"  shift\n" +
			"done\n" +
			"exit 0\n"
		if err := os.WriteFile(fakeSSH, []byte(sshShim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+filepath.Dir(realRsync)+string(os.PathListSeparator)+os.Getenv("PATH"))

		SyncBackWorkspacePaths(remoteRoot, localRoot, "e2e", "", []string{"out"})

		rawRC, err := os.ReadFile(rcLog)
		if err != nil {
			t.Fatalf("expected rsync shim to record exit status: %v", err)
		}
		if strings.TrimSpace(string(rawRC)) == "0" {
			t.Fatalf("expected rsync partial failure (non-zero exit), got exit 0")
		}

		synced := filepath.Join(localRoot, "out", "result.bin")
		st, err := os.Lstat(synced)
		if err != nil {
			t.Fatalf("expected partial synced artifact result.bin: %v", err)
		}
		if st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			t.Fatalf("setuid/setgid must be stripped even after partial rsync failure, got mode=%v", st.Mode())
		}
	})

	t.Run("rejects_remote_source_symlink_in_sync_back", func(t *testing.T) {
		if _, err := exec.LookPath("rsync"); err != nil {
			t.Skip("rsync not installed")
		}
		base := t.TempDir()
		remoteRoot := filepath.Join(base, "remote")
		outside := filepath.Join(base, "outside")
		localRoot := filepath.Join(base, "local")
		for _, dir := range []string{filepath.Join(remoteRoot, "good"), outside, localRoot} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top-secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remoteRoot, "good", "ok.txt"), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(remoteRoot, "direct_link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(remoteRoot, "ancestor")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(outside, "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "nested", "secret2.txt"), []byte("top-secret-2"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(remoteRoot, "a*"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remoteRoot, "a*", "literal.txt"), []byte("lit"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(remoteRoot, "ab")); err != nil {
			t.Fatal(err)
		}

		realRsync, err := exec.LookPath("rsync")
		if err != nil {
			t.Fatal(err)
		}
		remoteShell := "/bin/sh"
		if _, err := os.Stat("/bin/zsh"); err == nil {
			remoteShell = "/bin/zsh"
		}
		binDir := t.TempDir()
		fakeSSH := filepath.Join(binDir, "ssh")
		sshShim := "#!/bin/sh\n" +
			"while [ $# -gt 0 ]; do\n" +
			"  case \"$1\" in\n" +
			"    -O) exit 1 ;;\n" +
			"    *@127.0.0.1|127.0.0.1)\n" +
			"      shift\n" +
			"      exec " + remoteShell + " -c \"$*\"\n" +
			"      ;;\n" +
			"  esac\n" +
			"  shift\n" +
			"done\n" +
			"exit 1\n"
		if err := os.WriteFile(fakeSSH, []byte(sshShim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+filepath.Dir(realRsync)+string(os.PathListSeparator)+os.Getenv("PATH"))

		SyncBackWorkspacePaths(remoteRoot, localRoot, "e2e", "", []string{"direct_link", "ancestor/nested", "a*", "good"})

		if _, err := os.Lstat(filepath.Join(localRoot, "direct_link", "secret.txt")); !os.IsNotExist(err) {
			t.Fatalf("remote target symlink must not sync external file, err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(localRoot, "ancestor", "nested", "secret2.txt")); !os.IsNotExist(err) {
			t.Fatalf("remote ancestor symlink must not sync external file, err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(localRoot, "a*", "secret.txt")); !os.IsNotExist(err) {
			t.Fatalf("remote glob path must not expand to sibling symlink, err=%v", err)
		}
		if got := BuildSyncBackArgs(remoteRoot, localRoot, "a*", "e2e", ""); got != nil {
			t.Fatalf("BuildSyncBackArgs must reject shell-active path, got %v", got)
		}
		got, err := os.ReadFile(filepath.Join(localRoot, "good", "ok.txt"))
		if err != nil || string(got) != "ok" {
			t.Fatalf("legitimate directory must still sync back, got=%q err=%v", string(got), err)
		}
	})

	t.Run("r1_b4_auto_offline_foreground_fallback_enforces_memory_admission", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("darwin-only admission path")
		}
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"user":"aquarun_missing_user_r1b4","shared_root":"/tmp/aquarun-r1b4","timeout":5}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ghOut := filepath.Join(dir, "github_output")
		if err := os.WriteFile(ghOut, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(dir, "ran_fg")
		t.Setenv("AQUARUN_USER", "")
		t.Setenv("AQUARUN_SSH_KEY", "")
		t.Setenv("AQUARUN_SHARED_ROOT", "")
		t.Setenv("AQUARUN_MEMORY_ADMISSION", "")
		t.Setenv("GITHUB_OUTPUT", ghOut)

		prevRead := readMemoryPressureFn
		reads := 0
		readMemoryPressureFn = func() (MemoryPressureSnapshot, error) {
			reads++
			return MemoryPressureSnapshot{Level: MemoryPressureCritical, Label: "critical"}, nil
		}
		defer func() { readMemoryPressureFn = prevRead }()

		rc := RunAuto([]string{"--config", cfgPath, "--fallback-foreground", "--", "/bin/sh", "-c", "touch " + ShellQuote(marker)})
		if rc != DefaultUnavailableExitCode {
			t.Fatalf("expected exit %d under critical pressure, got %d", DefaultUnavailableExitCode, rc)
		}
		if reads == 0 {
			t.Fatal("expected memory pressure check before configured foreground fallback")
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("foreground command must not execute when memory admission denies")
		}
		rawOut, _ := os.ReadFile(ghOut)
		if strings.TrimSpace(string(rawOut)) != "mode=unavailable" {
			t.Fatalf("expected single mode=unavailable output, got %q", string(rawOut))
		}

		if err := os.WriteFile(ghOut, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		rcOff := RunAuto([]string{"--config", cfgPath, "--fallback-foreground", "--memory-admission=off", "--", "/bin/sh", "-c", "touch " + ShellQuote(marker)})
		if rcOff != 0 {
			t.Fatalf("expected --memory-admission=off to allow foreground fallback, got %d", rcOff)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("expected foreground command to run with --memory-admission=off: %v", err)
		}
	})

	t.Run("r1_b5_rfb_canary_rejects_non_apple_banner_and_invalid_dh", func(t *testing.T) {
		serve := func(fn func(net.Conn)) string {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			go func() {
				for {
					c, aErr := ln.Accept()
					if aErr != nil {
						return
					}
					go func(conn net.Conn) {
						defer conn.Close()
						fn(conn)
					}(c)
				}
			}()
			return ln.Addr().String()
		}

		addr008 := serve(func(c net.Conn) {
			_, _ = c.Write([]byte("RFB 003.008\n"))
		})
		if _, err := ProbeRFBProtocolCanary(context.Background(), addr008); err == nil || !strings.Contains(err.Error(), "RFB 003.889") {
			t.Fatalf("RFB 003.008 must be rejected, got %v", err)
		}

		addrZeroDH := serve(func(c net.Conn) {
			_, _ = c.Write([]byte("RFB 003.889\n"))
			var ver [12]byte
			_, _ = io.ReadFull(c, ver[:])
			_, _ = c.Write([]byte{1, 30})
			var chosen [1]byte
			_, _ = io.ReadFull(c, chosen[:])
			var hdr [4]byte
			binary.BigEndian.PutUint16(hdr[0:2], 5)
			binary.BigEndian.PutUint16(hdr[2:4], 64)
			_, _ = c.Write(hdr[:])
			_, _ = c.Write(make([]byte, 128))
		})
		if _, err := ProbeRFBProtocolCanary(context.Background(), addrZeroDH); err == nil || !strings.Contains(err.Error(), "prime") {
			t.Fatalf("all-zero DH challenge must be rejected, got %v", err)
		}

		addrBadGen := serve(func(c net.Conn) {
			_, _ = c.Write([]byte("RFB 003.889\n"))
			var ver [12]byte
			_, _ = io.ReadFull(c, ver[:])
			_, _ = c.Write([]byte{1, 30})
			var chosen [1]byte
			_, _ = io.ReadFull(c, chosen[:])
			var hdr [4]byte
			binary.BigEndian.PutUint16(hdr[0:2], 1)
			binary.BigEndian.PutUint16(hdr[2:4], 64)
			_, _ = c.Write(hdr[:])
		})
		if _, err := ProbeRFBProtocolCanary(context.Background(), addrBadGen); err == nil || !strings.Contains(err.Error(), "generator") {
			t.Fatalf("generator=1 must be rejected, got %v", err)
		}

		addrBadPub := serve(func(c net.Conn) {
			_, _ = c.Write([]byte("RFB 003.889\n"))
			var ver [12]byte
			_, _ = io.ReadFull(c, ver[:])
			_, _ = c.Write([]byte{1, 30})
			var chosen [1]byte
			_, _ = io.ReadFull(c, chosen[:])
			var hdr [4]byte
			binary.BigEndian.PutUint16(hdr[0:2], 5)
			binary.BigEndian.PutUint16(hdr[2:4], 64)
			_, _ = c.Write(hdr[:])
			prime := new(big.Int).Lsh(big.NewInt(1), 511)
			prime.Add(prime, big.NewInt(1))
			primeBytes := make([]byte, 64)
			prime.FillBytes(primeBytes)
			pubBytes := make([]byte, 64)
			_, _ = c.Write(primeBytes)
			_, _ = c.Write(pubBytes)
		})
		if _, err := ProbeRFBProtocolCanary(context.Background(), addrBadPub); err == nil || !strings.Contains(err.Error(), "server public key") {
			t.Fatalf("zero DH server public key must be rejected, got %v", err)
		}
	})
}
