package aquarun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

var (
	checkXcodeFirstLaunchFn         = defaultCheckXcodeFirstLaunch
	privilegedXcodeRunFirstLaunchFn = defaultRunXcodeFirstLaunch
)

func isXcodeAppDeveloperDir(devDir string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(devDir), "/")
	return strings.HasSuffix(trimmed, ".app/Contents/Developer")
}

func evaluateXcodeFirstLaunchCheck(devDir string, firstLaunchErr error, firstLaunchOut string) (DoctorCheck, bool) {
	if !isXcodeAppDeveloperDir(devDir) {
		return DoctorCheck{}, false
	}
	if firstLaunchErr == nil {
		return DoctorCheck{
			Name:   "Xcode first launch",
			Status: "PASS",
			Detail: "system components installed",
		}, true
	}
	detail := "system components or license pending (needed for XCUITest)"
	var exitErr *exec.ExitError
	if errors.As(firstLaunchErr, &exitErr) {
		detail = fmt.Sprintf("pending (exit %d; system components or license required for XCUITest)", exitErr.ExitCode())
	} else if line := strings.TrimSpace(firstLine(firstLaunchOut)); line != "" {
		detail = line
	}
	return DoctorCheck{
		Name:   "Xcode first launch",
		Status: "WARN",
		Detail: detail,
		Fix:    "sudo xcodebuild -runFirstLaunch",
	}, true
}

func defaultCheckXcodeFirstLaunch() (DoctorCheck, bool) {
	if runtime.GOOS != "darwin" {
		return DoctorCheck{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	devOut, devErr := exec.CommandContext(ctx, "xcode-select", "-p").Output()
	cancel()
	if devErr != nil {
		return DoctorCheck{}, false
	}
	devDir := strings.TrimSpace(string(devOut))
	if !isXcodeAppDeveloperDir(devDir) {
		return DoctorCheck{}, false
	}
	flCtx, flCancel := context.WithTimeout(context.Background(), 10*time.Second)
	flOut, flErr := exec.CommandContext(flCtx, "xcodebuild", "-checkFirstLaunchStatus").CombinedOutput()
	flCancel()
	return evaluateXcodeFirstLaunchCheck(devDir, flErr, string(flOut))
}

func needsXcodeFirstLaunch() bool {
	chk, ok := checkXcodeFirstLaunchFn()
	return ok && chk.Status != "PASS"
}

func defaultRunXcodeFirstLaunch() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/xcodebuild", "-runFirstLaunch").CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func isXcodeLicensePendingError(out string, err error) bool {
	if strings.Contains(strings.ToLower(out), "license") {
		return true
	}
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 69
}

func applyPrivilegedXcodeFirstLaunch(stdout, stderr io.Writer) {
	chk, ok := checkXcodeFirstLaunchFn()
	if !ok {
		return
	}
	if chk.Status == "PASS" {
		fmt.Fprintln(stdout, "      Xcode first launch already completed")
		return
	}
	out, err := privilegedXcodeRunFirstLaunchFn()
	if err != nil {
		detail := strings.TrimSpace(firstLine(out))
		if isXcodeLicensePendingError(out, err) {
			if detail != "" {
				fmt.Fprintf(stderr, "      WARN: xcodebuild -runFirstLaunch failed: %v (%s; run 'sudo xcodebuild -license' then retry)\n", err, detail)
			} else {
				fmt.Fprintf(stderr, "      WARN: xcodebuild -runFirstLaunch failed: %v (run 'sudo xcodebuild -license' then retry)\n", err)
			}
			return
		}
		fmt.Fprintf(stderr, "      WARN: xcodebuild -runFirstLaunch failed: %v (%s)\n", err, detail)
		return
	}
	fmt.Fprintln(stdout, "      Completed Xcode first-launch setup")
}
