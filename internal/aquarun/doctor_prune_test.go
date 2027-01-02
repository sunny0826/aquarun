package aquarun

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func contractEvaluateXcodeFirstLaunchCheck(t *testing.T) {
	if _, ok := evaluateXcodeFirstLaunchCheck("/Library/Developer/CommandLineTools", errors.New("exit 1"), ""); ok {
		t.Fatal("command line tools path must not emit Xcode first launch check")
	}
	if _, ok := evaluateXcodeFirstLaunchCheck("", nil, ""); ok {
		t.Fatal("empty developer dir must be skipped")
	}

	passChk, ok := evaluateXcodeFirstLaunchCheck("/Applications/Xcode.app/Contents/Developer", nil, "")
	if !ok || passChk.Status != "PASS" || passChk.Name != "Xcode first launch" {
		t.Fatalf("expected PASS check, got ok=%t chk=%+v", ok, passChk)
	}

	exitCmd := exec.Command("/bin/sh", "-c", "exit 69")
	exitErr := exitCmd.Run()
	warnChk, ok := evaluateXcodeFirstLaunchCheck("/Applications/Xcode.app/Contents/Developer", exitErr, "")
	if !ok || warnChk.Status != "WARN" {
		t.Fatalf("expected WARN check on exit 69, got ok=%t chk=%+v", ok, warnChk)
	}
	if !strings.Contains(warnChk.Detail, "exit 69") {
		t.Fatalf("expected exit 69 in detail, got %q", warnChk.Detail)
	}
	if warnChk.Fix != "sudo xcodebuild -runFirstLaunch" {
		t.Fatalf("unexpected fix hint: %q", warnChk.Fix)
	}

	licenseChk, ok := evaluateXcodeFirstLaunchCheck("/Applications/Xcode-beta.app/Contents/Developer/", errors.New("failed"), "Agreeing to the Xcode/Apple SDKs license requires admin privileges")
	if !ok || licenseChk.Status != "WARN" || !strings.Contains(licenseChk.Detail, "Agreeing to the Xcode") {
		t.Fatalf("expected first line of output in detail, got ok=%t chk=%+v", ok, licenseChk)
	}
}

func contractPruneStaleRemoteBinariesShellSafety(t *testing.T) {
	root := filepath.Join(t.TempDir(), "R&D")
	binDir := filepath.Join(root, "bin")
	runsDir := filepath.Join(root, "runs")
	activeRunDir := filepath.Join(runsDir, "run-active")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(activeRunDir, 0o755); err != nil {
		t.Fatal(err)
	}

	keepBin := filepath.Join(binDir, "aquarun-001122334455")
	staleBin1 := filepath.Join(binDir, "aquarun-aabbccddeeff")
	staleBin2 := filepath.Join(binDir, "aquarun-112233445566")
	inUseBin := filepath.Join(binDir, "aquarun-deadbeefcafe")
	freshTmp := filepath.Join(binDir, "aquarun-abcdef012345.tmp.12345")
	oldTmp := filepath.Join(binDir, "aquarun-fedcba987654.tmp.11111")
	oldTmpBak := filepath.Join(binDir, "aquarun-fedcba987654.tmp.11111.bak")
	unmanaged1 := filepath.Join(binDir, "aquarun-helper")
	unmanaged2 := filepath.Join(binDir, "aquarun-short123")
	unrelated := filepath.Join(binDir, "helper-other")

	for _, p := range []string{keepBin, staleBin1, staleBin2, inUseBin, freshTmp, oldTmp, oldTmpBak, unmanaged1, unmanaged2, unrelated} {
		if err := os.WriteFile(p, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	symlinkBin := filepath.Join(binDir, "aquarun-998877665544")
	if err := os.Symlink(keepBin, symlinkBin); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	for _, p := range []string{oldTmp, oldTmpBak} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	plistBytes := buildLaunchAgentPlist("local.aquarun.run-active", []string{inUseBin, "_exec", "/tmp/job.json"}, DefaultPath, "/tmp/out.log")
	if !strings.Contains(string(plistBytes), "R&amp;D") {
		t.Fatalf("expected XML-escaped shared root in plist: %s", string(plistBytes))
	}
	if err := os.WriteFile(filepath.Join(activeRunDir, "local.aquarun.run-active.plist"), plistBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	cmdStr := buildPruneStaleRemoteBinariesCmd(binDir, runsDir, keepBin, true)
	out, err := exec.Command("/bin/sh", "-c", cmdStr).CombinedOutput()
	if err != nil {
		t.Fatalf("prune shell command failed: %v (%s)", err, string(out))
	}
	if got := parsePrunedCount(string(out)); got != 3 {
		t.Fatalf("expected PRUNED=3 (2 stale + 1 old tmp), got %d (out=%q)", got, string(out))
	}

	for _, mustExist := range []string{keepBin, inUseBin, freshTmp, oldTmpBak, unmanaged1, unmanaged2, unrelated, symlinkBin} {
		if _, err := os.Lstat(mustExist); err != nil {
			t.Fatalf("expected %s to be preserved: %v", filepath.Base(mustExist), err)
		}
	}
	for _, mustRemove := range []string{staleBin1, staleBin2, oldTmp} {
		if _, err := os.Lstat(mustRemove); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, stat err=%v", filepath.Base(mustRemove), err)
		}
	}
}

func contractPruneStaleRemoteBinariesFailClosedOnUnreadablePlist(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 000 read restriction")
	}
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	runDir := filepath.Join(root, "runs", "run-locked")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keepBin := filepath.Join(binDir, "aquarun-001122334455")
	candBin := filepath.Join(binDir, "aquarun-aabbccddeeff")
	for _, p := range []string{keepBin, candBin} {
		if err := os.WriteFile(p, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	plistPath := filepath.Join(runDir, "local.aquarun.run-locked.plist")
	if err := os.WriteFile(plistPath, []byte("<plist></plist>"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(plistPath, 0o644) })

	cmdStr := buildPruneStaleRemoteBinariesCmd(binDir, filepath.Join(root, "runs"), keepBin, true)
	out, err := exec.Command("/bin/sh", "-c", cmdStr).CombinedOutput()
	if err != nil {
		t.Fatalf("prune shell command failed: %v (%s)", err, string(out))
	}
	if got := parsePrunedCount(string(out)); got != 0 {
		t.Fatalf("expected fail-closed PRUNED=0 with unreadable plist, got %d", got)
	}
	if _, err := os.Stat(candBin); err != nil {
		t.Fatalf("candidate binary must be preserved when plist cannot be read: %v", err)
	}
}

func TestPruneStaleRemoteBinariesZshEmptyRunsAndEmptyBin(t *testing.T) {
	zshPath, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	root := filepath.Join(t.TempDir(), "R&D")
	binDir := filepath.Join(root, "bin")
	runsDir := filepath.Join(root, "runs")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keepBin := filepath.Join(binDir, "aquarun-001122334455")
	staleBin := filepath.Join(binDir, "aquarun-aabbccddeeff")
	if err := os.WriteFile(keepBin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleBin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	pruneCmd := buildPruneStaleRemoteBinariesCmd(binDir, runsDir, keepBin, true)
	checkCmd := "[ -x " + ShellQuote(keepBin) + " ] && { " + pruneCmd + "; echo READY; }"
	out, runErr := exec.Command(zshPath, "-f", "-c", checkCmd).CombinedOutput()
	if runErr != nil {
		t.Fatalf("zsh -f -c failed on empty runs dir: %v (%s)", runErr, string(out))
	}
	if !strings.Contains(string(out), "READY") || parsePrunedCount(string(out)) != 1 {
		t.Fatalf("unexpected zsh output: %q", string(out))
	}
	if _, err := os.Stat(staleBin); !os.IsNotExist(err) {
		t.Fatalf("expected stale binary removed under zsh, stat err=%v", err)
	}

	emptyBin := filepath.Join(root, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	emptyCmd := buildPruneStaleRemoteBinariesCmd(emptyBin, runsDir, filepath.Join(emptyBin, "aquarun-001122334455"), true)
	out2, err2 := exec.Command(zshPath, "-f", "-c", emptyCmd).CombinedOutput()
	if err2 != nil {
		t.Fatalf("zsh -f -c failed on empty bin dir: %v (%s)", err2, string(out2))
	}
	if parsePrunedCount(string(out2)) != 0 {
		t.Fatalf("expected PRUNED=0 on empty bin dir, got %q", string(out2))
	}
}

func TestEnsureRemoteBinaryPrunesOnHitAndUpload(t *testing.T) {
	sharedRoot := t.TempDir()
	binDir := filepath.Join(sharedRoot, "bin")
	runsDir := filepath.Join(sharedRoot, "runs")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleHit := filepath.Join(binDir, "aquarun-aabbccddeeff")
	if err := os.WriteFile(staleHit, []byte("stale"), 0o755); err != nil {
		t.Fatal(err)
	}

	hitCalls := 0
	binPath, err := ensureRemoteBinary("e2e", "/tmp/k", sharedRoot, func(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error) {
		hitCalls++
		cmd := exec.Command("/bin/sh", "-c", remoteCmd)
		cmd.Stdin = bytes.NewReader(stdin)
		return cmd.CombinedOutput()
	})
	if err != nil {
		t.Fatalf("ensureRemoteBinary upload failed: %v", err)
	}
	if hitCalls != 2 {
		t.Fatalf("expected miss check + upload command, got %d calls", hitCalls)
	}
	if _, statErr := os.Stat(binPath); statErr != nil {
		t.Fatalf("uploaded binary missing at %s: %v", binPath, statErr)
	}
	if _, statErr := os.Stat(staleHit); !os.IsNotExist(statErr) {
		t.Fatalf("stale binary must be pruned on upload, stat err=%v", statErr)
	}

	staleOnHit := filepath.Join(binDir, "aquarun-112233445566")
	if err := os.WriteFile(staleOnHit, []byte("stale2"), 0o755); err != nil {
		t.Fatal(err)
	}
	cacheHitCalls := 0
	gotHitPath, err := ensureRemoteBinary("e2e", "/tmp/k", sharedRoot, func(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error) {
		cacheHitCalls++
		cmd := exec.Command("/bin/sh", "-c", remoteCmd)
		cmd.Stdin = bytes.NewReader(stdin)
		return cmd.CombinedOutput()
	})
	if err != nil || gotHitPath != binPath || cacheHitCalls != 1 {
		t.Fatalf("expected single-RPC cache hit returning %s, got path=%s calls=%d err=%v", binPath, gotHitPath, cacheHitCalls, err)
	}
	if _, statErr := os.Stat(staleOnHit); !os.IsNotExist(statErr) {
		t.Fatalf("stale binary must be pruned on cache hit, stat err=%v", statErr)
	}
}

func contractApplyPrivilegedXcodeFirstLaunch(t *testing.T) {
	origProbe := probeXcodeFirstLaunchFn
	origRun := privilegedXcodeRunFirstLaunchFn
	t.Cleanup(func() {
		probeXcodeFirstLaunchFn = origProbe
		privilegedXcodeRunFirstLaunchFn = origRun
	})

	runCalls := 0
	privilegedXcodeRunFirstLaunchFn = func() (string, error) {
		runCalls++
		return "", nil
	}

	probeXcodeFirstLaunchFn = func() xcodeFirstLaunchProbe {
		return xcodeFirstLaunchProbe{Status: xcodeFirstLaunchNotApplicable}
	}
	var out, errBuf bytes.Buffer
	applyPrivilegedXcodeFirstLaunch(&out, &errBuf)
	if runCalls != 0 || out.Len() != 0 || errBuf.Len() != 0 {
		t.Fatalf("expected silent skip when Xcode.app absent: calls=%d out=%q err=%q", runCalls, out.String(), errBuf.String())
	}

	probeXcodeFirstLaunchFn = func() xcodeFirstLaunchProbe {
		return evaluateXcodeFirstLaunchProbe("/Applications/Xcode.app/Contents/Developer", nil, "", true)
	}
	out.Reset()
	errBuf.Reset()
	applyPrivilegedXcodeFirstLaunch(&out, &errBuf)
	if runCalls != 0 || !strings.Contains(out.String(), "already completed") || errBuf.Len() != 0 {
		t.Fatalf("expected no-op when already completed: calls=%d out=%q err=%q", runCalls, out.String(), errBuf.String())
	}

	exit69Err := exec.Command("/bin/sh", "-c", "exit 69").Run()
	probeXcodeFirstLaunchFn = func() xcodeFirstLaunchProbe {
		return evaluateXcodeFirstLaunchProbe("/Applications/Xcode.app/Contents/Developer", exit69Err, "You have not agreed to the Xcode license agreements.", true)
	}
	out.Reset()
	errBuf.Reset()
	applyPrivilegedXcodeFirstLaunch(&out, &errBuf)
	if runCalls != 0 || !strings.Contains(errBuf.String(), "Xcode license not accepted") || !strings.Contains(errBuf.String(), "sudo xcodebuild -license") {
		t.Fatalf("must never run -runFirstLaunch when output indicates license pending: calls=%d out=%q err=%q", runCalls, out.String(), errBuf.String())
	}

	licenseChecks := 0
	probeXcodeFirstLaunchFn = func() xcodeFirstLaunchProbe {
		return probeXcodeFirstLaunchWith(
			func() (string, error) { return "/Applications/Xcode.app/Contents/Developer", nil },
			func() (string, error) { return "", exit69Err },
			func() bool {
				licenseChecks++
				return false
			},
		)
	}
	out.Reset()
	errBuf.Reset()
	applyPrivilegedXcodeFirstLaunch(&out, &errBuf)
	if runCalls != 0 || licenseChecks != 1 || !strings.Contains(errBuf.String(), "Xcode license not accepted") {
		t.Fatalf("must run license check once and refuse -runFirstLaunch when unaccepted: calls=%d licenseChecks=%d out=%q err=%q", runCalls, licenseChecks, out.String(), errBuf.String())
	}

	licenseChecks = 0
	probeXcodeFirstLaunchFn = func() xcodeFirstLaunchProbe {
		return probeXcodeFirstLaunchWith(
			func() (string, error) { return "/Applications/Xcode.app/Contents/Developer", nil },
			func() (string, error) { return "", exit69Err },
			func() bool {
				licenseChecks++
				return true
			},
		)
	}
	out.Reset()
	errBuf.Reset()
	applyPrivilegedXcodeFirstLaunch(&out, &errBuf)
	if runCalls != 1 || licenseChecks != 1 || !strings.Contains(out.String(), "Completed Xcode first-launch setup") || errBuf.Len() != 0 {
		t.Fatalf("expected exit 69 with accepted license to classify as components pending and run -runFirstLaunch once: calls=%d licenseChecks=%d out=%q err=%q", runCalls, licenseChecks, out.String(), errBuf.String())
	}
	chk, ok := defaultCheckXcodeFirstLaunch()
	if !ok || chk.Status != "WARN" || !strings.Contains(chk.Detail, "exit 69") || chk.Fix != "sudo xcodebuild -runFirstLaunch" {
		t.Fatalf("expected doctor check from same probe to match components pending, got ok=%t chk=%+v", ok, chk)
	}

	privilegedXcodeRunFirstLaunchFn = func() (string, error) {
		runCalls++
		return "Agreeing to the Xcode/Apple SDKs license requires admin privileges", exit69Err
	}
	out.Reset()
	errBuf.Reset()
	applyPrivilegedXcodeFirstLaunch(&out, &errBuf)
	if runCalls != 2 || !strings.Contains(errBuf.String(), "WARN: xcodebuild -runFirstLaunch failed") || !strings.Contains(errBuf.String(), "sudo xcodebuild -license") {
		t.Fatalf("expected license WARN hint on exit 69: calls=%d out=%q err=%q", runCalls, out.String(), errBuf.String())
	}
}

func contractEvaluateInitPlanXcodeFirstLaunchPending(t *testing.T) {
	checks, actions, ready := EvaluateInitPlan(InitPlanInput{
		User:                    "e2e",
		ExecutablePath:          "/Users/alice/.local/bin/aquarun",
		SSHPubKeyPath:           "/Users/alice/.ssh/id_e2e_local.pub",
		UserExists:              true,
		TargetUID:               502,
		RemoteLoginOn:           true,
		ScreenSharingOn:         true,
		PasswordlessSSHOK:       true,
		DevToolsOK:              true,
		AutomationModeOK:        true,
		XcodeFirstLaunchPending: true,
		AquaSessionOK:           true,
	})
	if ready || len(actions) != 1 || actions[0].ID != "privileged_setup" {
		t.Fatalf("expected privileged_setup when Xcode components pending: ready=%v actions=%+v", ready, actions)
	}
	if !slices.Equal(actions[0].Covers, []string{"xcode_first_launch"}) {
		t.Fatalf("expected covers=[xcode_first_launch], got %v", actions[0].Covers)
	}
	foundCheck := false
	for _, c := range checks {
		if c.Name == "xcode_first_launch" && c.Status == "missing" {
			foundCheck = true
		}
	}
	if !foundCheck {
		t.Fatalf("expected missing xcode_first_launch check, got %+v", checks)
	}

	licChecks, licActions, licReady := EvaluateInitPlan(InitPlanInput{
		User:                    "e2e",
		ExecutablePath:          "/Users/alice/.local/bin/aquarun",
		SSHPubKeyPath:           "/Users/alice/.ssh/id_e2e_local.pub",
		UserExists:              true,
		TargetUID:               502,
		RemoteLoginOn:           true,
		ScreenSharingOn:         true,
		PasswordlessSSHOK:       true,
		DevToolsOK:              true,
		AutomationModeOK:        true,
		XcodeFirstLaunchPending: true,
		XcodeLicensePending:     true,
		AquaSessionOK:           true,
	})
	if licReady || len(licActions) != 1 || licActions[0].ID != "xcode_license" {
		t.Fatalf("expected manual xcode_license action when license pending: ready=%v actions=%+v", licReady, licActions)
	}
	if !strings.Contains(licActions[0].Command, "sudo xcodebuild -license") {
		t.Fatalf("expected manual license command, got %q", licActions[0].Command)
	}
	foundLicCheck := false
	for _, c := range licChecks {
		if c.Name == "xcode_license" && c.Status == "missing" {
			foundLicCheck = true
		}
	}
	if !foundLicCheck {
		t.Fatalf("expected missing xcode_license check, got %+v", licChecks)
	}

	skipChecks, skipActions, skipReady := EvaluateInitPlan(InitPlanInput{
		User:                    "e2e",
		SkipXCUITest:            true,
		UserExists:              true,
		TargetUID:               502,
		RemoteLoginOn:           true,
		ScreenSharingOn:         true,
		PasswordlessSSHOK:       true,
		XcodeFirstLaunchPending: true,
		XcodeLicensePending:     true,
		AquaSessionOK:           true,
	})
	if !skipReady || len(skipActions) != 0 {
		t.Fatalf("expected --skip-xcuitest to skip Xcode checks: ready=%v actions=%+v checks=%+v", skipReady, skipActions, skipChecks)
	}
}

func contractDefaultCheckXcodeFirstLaunchIgnoresCallerPATH(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	baseChk, baseOK := defaultCheckXcodeFirstLaunch()
	if !baseOK {
		t.Skip("full Xcode.app not selected on this host")
	}
	t.Setenv("PATH", t.TempDir())
	isoChk, isoOK := defaultCheckXcodeFirstLaunch()
	if !isoOK || isoChk.Status != baseChk.Status {
		t.Fatalf("isolated PATH altered Xcode check: base=(%v,%q) isolated=(%v,%q)", baseOK, baseChk.Status, isoOK, isoChk.Status)
	}
}
