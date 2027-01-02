package aquarun

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestContractSyncBackAdmissionJitterAndRFBCanary(t *testing.T) {
	t.Run("sync_back_args_and_traversal", func(t *testing.T) {
		args := BuildSyncBackArgs("/Users/Shared/aquarun/workspaces/app-1", "/tmp/work", "/artifacts/out/", "e2e", "/tmp/id_e2e")
		if len(args) == 0 {
			t.Fatal("expected valid sync-back args")
		}
		if slices.Contains(args, "-a") {
			t.Fatalf("sync-back must not use -a archive mode: %v", args)
		}
		for _, want := range []string{"-r", "-t", "--no-links", "--no-devices", "--no-specials", "--no-owner", "--no-group"} {
			if !slices.Contains(args, want) {
				t.Fatalf("sync-back args missing %q: %v", want, args)
			}
		}
		for _, unsafe := range []string{"", ".", "..", "../.ssh", "ok/../../escape", `a\b`, "bad\x00path", "/../etc"} {
			if got := BuildSyncBackArgs("/remote", "/local", unsafe, "e2e", "/key"); got != nil {
				t.Fatalf("unsafe sync-back path %q must return nil args, got %v", unsafe, got)
			}
		}
	})

	t.Run("sync_back_tree_sanitizes_links_fifos_and_suid", func(t *testing.T) {
		root := t.TempDir()
		sub := filepath.Join(root, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		regPath := filepath.Join(sub, "artifact.bin")
		if err := os.WriteFile(regPath, []byte("ok"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(regPath, 0o755|os.ModeSetuid|os.ModeSetgid|os.ModeSticky); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(sub, "escape.link")
		if err := os.Symlink("/etc/hosts", linkPath); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(sub, "pipe.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
			t.Fatal(err)
		}

		if err := sanitizeSyncedBackTree(root); err != nil {
			t.Fatalf("sanitizeSyncedBackTree failed: %v", err)
		}
		if _, err := os.Lstat(linkPath); !os.IsNotExist(err) {
			t.Fatalf("symlink must be removed, lstat err=%v", err)
		}
		if _, err := os.Lstat(fifoPath); !os.IsNotExist(err) {
			t.Fatalf("fifo must be removed, lstat err=%v", err)
		}
		info, err := os.Lstat(regPath)
		if err != nil {
			t.Fatalf("regular artifact must remain: %v", err)
		}
		if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			t.Fatalf("special mode bits must be stripped, got mode=%v", info.Mode())
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("regular permissions must be preserved, got %o", info.Mode().Perm())
		}
	})

	t.Run("sync_back_real_rsync_and_sanitize_pipeline", func(t *testing.T) {
		if _, err := exec.LookPath("rsync"); err != nil {
			t.Skip("rsync not installed")
		}
		src := t.TempDir()
		dst := t.TempDir()
		srcFile := filepath.Join(src, "report.txt")
		if err := os.WriteFile(srcFile, []byte("report"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(srcFile, 0o755|os.ModeSetuid|os.ModeSetgid); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/hosts", filepath.Join(src, "evil")); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(src, "fifo"), 0o644); err != nil {
			t.Fatal(err)
		}
		prodArgs := BuildSyncBackArgs(src, dst, "out", "e2e", "")
		if len(prodArgs) < 4 {
			t.Fatalf("BuildSyncBackArgs returned too few args: %v", prodArgs)
		}
		var localRsyncArgs []string
		for i := 0; i < len(prodArgs)-2; i++ {
			if prodArgs[i] == "-e" {
				i++
				continue
			}
			localRsyncArgs = append(localRsyncArgs, prodArgs[i])
		}
		localRsyncArgs = append(localRsyncArgs, src+"/", dst+"/")
		out, err := exec.Command("rsync", localRsyncArgs...).CombinedOutput()
		if err != nil {
			t.Fatalf("rsync failed: %v (%s)", err, string(out))
		}
		if err := sanitizeSyncedBackTree(dst); err != nil {
			t.Fatalf("sanitizeSyncedBackTree: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dst, "evil")); !os.IsNotExist(err) {
			t.Fatalf("symlink must not be copied to dst, err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(dst, "fifo")); !os.IsNotExist(err) {
			t.Fatalf("fifo must not be copied to dst, err=%v", err)
		}
		st, err := os.Lstat(filepath.Join(dst, "report.txt"))
		if err != nil {
			t.Fatalf("expected report.txt in dst: %v", err)
		}
		if st.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			t.Fatalf("expected setuid/setgid stripped after sync-back, got %v", st.Mode())
		}
	})

	t.Run("memory_pressure_admission_policy_and_auto_exit", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want string
		}{
			{"", MemoryAdmissionCritical},
			{"critical", MemoryAdmissionCritical},
			{"WARN", MemoryAdmissionWarn},
			{"off", MemoryAdmissionOff},
		} {
			got, err := NormalizeMemoryAdmission(tc.in)
			if err != nil || got != tc.want {
				t.Fatalf("NormalizeMemoryAdmission(%q)=(%q,%v) want %q", tc.in, got, err, tc.want)
			}
		}
		if _, err := NormalizeMemoryAdmission("extreme"); err == nil {
			t.Fatal("invalid memory admission policy must fail")
		}

		for _, tc := range []struct {
			raw  string
			want int
		}{
			{"1\n", MemoryPressureNormal},
			{"2", MemoryPressureWarn},
			{"4 ", MemoryPressureCritical},
		} {
			got, err := ParseSysctlMemoryPressure(tc.raw)
			if err != nil || got != tc.want {
				t.Fatalf("ParseSysctlMemoryPressure(%q)=(%d,%v) want %d", tc.raw, got, err, tc.want)
			}
		}
		for _, bad := range []string{"", "abc", "0", "3", "9"} {
			if _, err := ParseSysctlMemoryPressure(bad); err == nil {
				t.Fatalf("ParseSysctlMemoryPressure(%q) must fail", bad)
			}
		}

		readLevel := func(level int) func() (MemoryPressureSnapshot, error) {
			return func() (MemoryPressureSnapshot, error) {
				return MemoryPressureSnapshot{Level: level, Label: MemoryPressureLabel(level)}, nil
			}
		}
		if err := CheckMemoryAdmission(MemoryAdmissionCritical, readLevel(MemoryPressureNormal)); err != nil {
			t.Fatalf("normal pressure must pass: %v", err)
		}
		if err := CheckMemoryAdmission(MemoryAdmissionCritical, readLevel(MemoryPressureWarn)); err != nil {
			t.Fatalf("warn pressure must pass critical threshold: %v", err)
		}
		if err := CheckMemoryAdmission(MemoryAdmissionCritical, readLevel(MemoryPressureCritical)); !errors.Is(err, ErrMemoryPressureAdmission) {
			t.Fatalf("critical pressure must fail critical threshold, got %v", err)
		}
		if err := CheckMemoryAdmission(MemoryAdmissionWarn, readLevel(MemoryPressureWarn)); !errors.Is(err, ErrMemoryPressureAdmission) {
			t.Fatalf("warn pressure must fail warn threshold, got %v", err)
		}
		if err := CheckMemoryAdmission(MemoryAdmissionOff, readLevel(MemoryPressureCritical)); err != nil {
			t.Fatalf("off policy must bypass critical pressure: %v", err)
		}
		if err := CheckMemoryAdmission(MemoryAdmissionCritical, func() (MemoryPressureSnapshot, error) {
			return MemoryPressureSnapshot{}, errors.New("sysctl unavailable")
		}); err != nil {
			t.Fatalf("unreadable pressure metric must not false-block: %v", err)
		}

		if !isOffscreenPreflightError(ErrMemoryPressureAdmission) {
			t.Fatal("ErrMemoryPressureAdmission must be classified as preflight error")
		}
		mode, rc, _ := autoPrepFailureOutcome(ErrMemoryPressureAdmission, 1, true, DefaultUnavailableExitCode)
		if mode != "unavailable" || rc != DefaultUnavailableExitCode {
			t.Fatalf("memory admission failure must refuse foreground fallback: mode=%q rc=%d", mode, rc)
		}

		prevRead := readMemoryPressureFn
		readMemoryPressureFn = readLevel(MemoryPressureCritical)
		defer func() { readMemoryPressureFn = prevRead }()
		sharedRoot := t.TempDir()
		_, prepRC, prepErr := prepareOffscreenRun(offscreenPrepOptions{
			User:            "offscreen",
			UID:             598,
			SharedRoot:      sharedRoot,
			Timeout:         5,
			MemoryAdmission: MemoryAdmissionCritical,
		})
		if !errors.Is(prepErr, ErrMemoryPressureAdmission) || prepRC != 1 {
			t.Fatalf("expected admission error rc=1, got rc=%d err=%v", prepRC, prepErr)
		}
		lock, err := AcquireGUILock(context.Background(), GUILockOptions{SharedRoot: sharedRoot, User: "offscreen", UID: 598, Timeout: time.Second})
		if err != nil {
			t.Fatalf("GUI lock must be released after admission denial: %v", err)
		}
		_ = lock.Release()

		if chk := CheckMemoryPressureDoctor(readLevel(MemoryPressureNormal)); chk.Status != "PASS" {
			t.Fatalf("normal pressure doctor check=%+v", chk)
		}
		if chk := CheckMemoryPressureDoctor(readLevel(MemoryPressureWarn)); chk.Status != "WARN" {
			t.Fatalf("warn pressure doctor check=%+v", chk)
		}
		if chk := CheckMemoryPressureDoctor(readLevel(MemoryPressureCritical)); chk.Status != "WARN" {
			t.Fatalf("critical pressure doctor check=%+v", chk)
		}

		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"user":"e2e","memory_admission":"warn"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := LoadConfig(cfgPath)
		if cfg.MemoryAdmission != MemoryAdmissionWarn {
			t.Fatalf("loaded memory_admission=%q want warn", cfg.MemoryAdmission)
		}
	})

	t.Run("rfb_jittered_backoff_spreads_retries", func(t *testing.T) {
		if got := rfbJitteredBackoff(30*time.Second, 0.0); got != 24*time.Second {
			t.Fatalf("min jitter=%v want 24s", got)
		}
		if got := rfbJitteredBackoff(30*time.Second, 0.5); got != 30*time.Second {
			t.Fatalf("mid jitter=%v want 30s", got)
		}
		if got := rfbJitteredBackoff(30*time.Second, 1.0); got != 36*time.Second {
			t.Fatalf("max jitter=%v want 36s", got)
		}
		if got := rfbJitteredBackoff(30*time.Second, math.NaN()); got != 30*time.Second {
			t.Fatalf("NaN jitter=%v want 30s", got)
		}
		if got := rfbJitteredBackoff(rfbMaxBackoff, 1.0); got != 360*time.Second {
			t.Fatalf("max cap jitter=%v want 360s", got)
		}

		distinct := map[float64]bool{}
		for i := 0; i < 16; i++ {
			u := cryptoRandUnitFloat()
			if u < 0 || u >= 1 {
				t.Fatalf("cryptoRandUnitFloat out of [0,1): %v", u)
			}
			distinct[u] = true
		}
		if len(distinct) < 2 {
			t.Fatal("cryptoRandUnitFloat must produce non-constant samples")
		}

		baseNow := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		currentNow := baseNow
		seq := []float64{0.0, 1.0}
		idx := 0
		dials := map[string]int{}
		mgr := NewRFBKeepaliveManager(nil)
		mgr.NowFn = func() time.Time { return currentNow }
		mgr.HasKeychainFn = func(string) bool { return true }
		mgr.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
		mgr.IsLockedFn = func(string) bool { return true }
		mgr.JitterFn = func() float64 {
			u := seq[idx%len(seq)]
			idx++
			return u
		}
		mgr.ConnectFn = func(_ context.Context, opts RFBClientOptions) (RFBKeepaliveSession, bool, error) {
			dials[opts.User]++
			return nil, false, errors.New("transient dial error")
		}

		users := []string{"offscreen_a", "offscreen_b"}
		st0 := mgr.EnsureUsers(context.Background(), users)
		if dials["offscreen_a"] != 1 || dials["offscreen_b"] != 1 || st0["offscreen_a"].State != HeadlessStateError || st0["offscreen_b"].State != HeadlessStateError {
			t.Fatalf("expected initial dial errors for both users: dials=%v statuses=%+v", dials, st0)
		}

		currentNow = baseNow.Add(23 * time.Second)
		st23 := mgr.EnsureUsers(context.Background(), users)
		if dials["offscreen_a"] != 1 || dials["offscreen_b"] != 1 || st23["offscreen_a"].State != HeadlessStateBackoff || st23["offscreen_b"].State != HeadlessStateBackoff {
			t.Fatalf("expected both users in backoff at +23s: dials=%v statuses=%+v", dials, st23)
		}

		currentNow = baseNow.Add(24 * time.Second)
		st24 := mgr.EnsureUsers(context.Background(), users)
		if dials["offscreen_a"] != 2 || dials["offscreen_b"] != 1 || st24["offscreen_a"].State != HeadlessStateError || st24["offscreen_b"].State != HeadlessStateBackoff {
			t.Fatalf("expected offscreen_a retry at +24s and offscreen_b still in backoff: dials=%v statuses=%+v", dials, st24)
		}

		currentNow = baseNow.Add(35 * time.Second)
		st35 := mgr.EnsureUsers(context.Background(), users)
		if dials["offscreen_b"] != 1 || st35["offscreen_b"].State != HeadlessStateBackoff {
			t.Fatalf("expected offscreen_b still in backoff at +35s: dials=%v statuses=%+v", dials, st35)
		}

		currentNow = baseNow.Add(36 * time.Second)
		st36 := mgr.EnsureUsers(context.Background(), users)
		if dials["offscreen_b"] != 2 || st36["offscreen_b"].State != HeadlessStateError {
			t.Fatalf("expected offscreen_b retry at +36s: dials=%v statuses=%+v", dials, st36)
		}
	})

	t.Run("rfb_protocol_canary_no_credentials", func(t *testing.T) {
		if _, err := ProbeRFBProtocolCanary(context.Background(), "192.168.1.9:5900"); err == nil {
			t.Fatal("canary must reject non-loopback address")
		}

		srv := startMockAppleRFBServer(t, "e2e", "secret", true, true)
		res, err := ProbeRFBProtocolCanary(context.Background(), srv.addr())
		if err != nil {
			t.Fatalf("ProbeRFBProtocolCanary failed: %v", err)
		}
		if res.Banner != "RFB 003.889" || !res.SupportsAppleDH || res.DHGenerator != 5 || res.DHKeyBytes != 64 {
			t.Fatalf("unexpected canary result: %+v", res)
		}
		if !srv.locked.Load() || srv.gotClick.Load() || srv.gotReturn.Load() {
			t.Fatal("canary probe must not unlock or send input")
		}
		if chk := CheckRFBProtocolCanary(srv.addr()); chk.Status != "PASS" || !strings.Contains(chk.Detail, "Apple DH type 30") {
			t.Fatalf("unexpected PASS canary check: %+v", chk)
		}

		driftedLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer driftedLn.Close()
		go func() {
			for {
				conn, aErr := driftedLn.Accept()
				if aErr != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_, _ = c.Write([]byte("RFB 003.889\n"))
					var ver [12]byte
					_, _ = io.ReadFull(c, ver[:])
					_, _ = c.Write([]byte{1, 2})
				}(conn)
			}
		}()
		if _, err := ProbeRFBProtocolCanary(context.Background(), driftedLn.Addr().String()); !errors.Is(err, ErrRFBCanarySecurityType) {
			t.Fatalf("expected ErrRFBCanarySecurityType, got %v", err)
		}
		if chk := CheckRFBProtocolCanary(driftedLn.Addr().String()); chk.Status != "WARN" {
			t.Fatalf("expected WARN for drifted RFB server, got %+v", chk)
		}

		badDHLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer badDHLn.Close()
		go func() {
			for {
				conn, aErr := badDHLn.Accept()
				if aErr != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_, _ = c.Write([]byte("RFB 003.889\n"))
					var ver [12]byte
					_, _ = io.ReadFull(c, ver[:])
					_, _ = c.Write([]byte{1, 30})
					var chosen [1]byte
					_, _ = io.ReadFull(c, chosen[:])
					var hdr [4]byte
					binary.BigEndian.PutUint16(hdr[0:2], 5)
					binary.BigEndian.PutUint16(hdr[2:4], 16)
					_, _ = c.Write(hdr[:])
				}(conn)
			}
		}()
		if _, err := ProbeRFBProtocolCanary(context.Background(), badDHLn.Addr().String()); !errors.Is(err, ErrRFBCanaryDHParams) {
			t.Fatalf("expected ErrRFBCanaryDHParams for invalid DH key length, got %v", err)
		}
	})
}
