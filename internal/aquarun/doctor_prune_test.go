package aquarun

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEvaluateXcodeFirstLaunchCheck(t *testing.T) {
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

func TestPruneStaleRemoteBinariesShellSafety(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	runsDir := filepath.Join(root, "runs")
	activeRunDir := filepath.Join(runsDir, "run-active")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(activeRunDir, 0o755); err != nil {
		t.Fatal(err)
	}

	keepBin := filepath.Join(binDir, "aquarun-current123456")
	staleBin1 := filepath.Join(binDir, "aquarun-stale1111111")
	staleBin2 := filepath.Join(binDir, "aquarun-stale2222222")
	inUseBin := filepath.Join(binDir, "aquarun-active999999")
	freshTmp := filepath.Join(binDir, "aquarun-new000000000.tmp.12345")
	oldTmp := filepath.Join(binDir, "aquarun-old000000000.tmp.11111")
	unrelated := filepath.Join(binDir, "helper-other")

	for _, p := range []string{keepBin, staleBin1, staleBin2, inUseBin, freshTmp, oldTmp, unrelated} {
		if err := os.WriteFile(p, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldTmp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	plistBody := "<plist><string>" + inUseBin + "</string></plist>"
	if err := os.WriteFile(filepath.Join(activeRunDir, "local.aquarun.run-active.plist"), []byte(plistBody), 0o644); err != nil {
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

	for _, mustExist := range []string{keepBin, inUseBin, freshTmp, unrelated} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("expected %s to be preserved: %v", filepath.Base(mustExist), err)
		}
	}
	for _, mustRemove := range []string{staleBin1, staleBin2, oldTmp} {
		if _, err := os.Stat(mustRemove); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, stat err=%v", filepath.Base(mustRemove), err)
		}
	}
}

func TestEnsureRemoteBinaryPrunesOnHitAndUpload(t *testing.T) {
	sharedRoot := t.TempDir()
	var hitCmds []string
	_, err := ensureRemoteBinary("e2e", "/tmp/k", sharedRoot, func(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error) {
		hitCmds = append(hitCmds, remoteCmd)
		return []byte("READY\n"), nil
	})
	if err != nil {
		t.Fatalf("ensureRemoteBinary hit failed: %v", err)
	}
	if len(hitCmds) != 1 || !strings.Contains(hitCmds[0], "echo READY") || !strings.Contains(hitCmds[0], "grep -Fq") {
		t.Fatalf("expected single check+prune command on hit, got %v", hitCmds)
	}

	var missCmds []string
	_, err = ensureRemoteBinary("e2e", "/tmp/k", sharedRoot, func(user, sshKey, remoteCmd string, stdin []byte) ([]byte, error) {
		missCmds = append(missCmds, remoteCmd)
		if len(missCmds) == 1 {
			return nil, errors.New("missing")
		}
		return nil, nil
	})
	if err != nil {
		t.Fatalf("ensureRemoteBinary upload failed: %v", err)
	}
	if len(missCmds) != 2 || !strings.Contains(missCmds[1], "mv ") || !strings.Contains(missCmds[1], "grep -Fq") {
		t.Fatalf("expected upload+prune command on miss, got %v", missCmds)
	}
}
