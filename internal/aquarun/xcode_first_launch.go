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

const (
	xcodeSelectPath = "/usr/bin/xcode-select"
	xcodebuildPath  = "/usr/bin/xcodebuild"
)

type xcodeFirstLaunchStatus int

const (
	xcodeFirstLaunchNotApplicable xcodeFirstLaunchStatus = iota
	xcodeFirstLaunchReady
	xcodeFirstLaunchComponentsPending
	xcodeFirstLaunchLicensePending
)

var (
	checkXcodeFirstLaunchFn         = defaultCheckXcodeFirstLaunch
	checkXcodeLicenseAcceptedFn     = defaultCheckXcodeLicenseAccepted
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
	licensePending := isXcodeLicensePendingError(firstLaunchOut, firstLaunchErr)
	detail := "system components pending (needed for XCUITest)"
	var exitErr *exec.ExitError
	if errors.As(firstLaunchErr, &exitErr) {
		if licensePending {
			detail = fmt.Sprintf("pending (exit %d; system components or license required for XCUITest)", exitErr.ExitCode())
		} else {
			detail = fmt.Sprintf("pending (exit %d; system components required for XCUITest)", exitErr.ExitCode())
		}
	} else if line := strings.TrimSpace(firstLine(firstLaunchOut)); line != "" {
		detail = line
	}
	fix := "sudo xcodebuild -runFirstLaunch"
	if licensePending && strings.Contains(strings.ToLower(firstLaunchOut), "license") {
		fix = "sudo xcodebuild -license && sudo xcodebuild -runFirstLaunch"
	}
	return DoctorCheck{
		Name:   "Xcode first launch",
		Status: "WARN",
		Detail: detail,
		Fix:    fix,
	}, true
}

func defaultCheckXcodeLicenseAccepted() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, xcodebuildPath, "-license", "check").Run() == nil
}

func defaultCheckXcodeFirstLaunch() (DoctorCheck, bool) {
	if runtime.GOOS != "darwin" {
		return DoctorCheck{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	devOut, devErr := exec.CommandContext(ctx, xcodeSelectPath, "-p").Output()
	cancel()
	if devErr != nil {
		return DoctorCheck{}, false
	}
	devDir := strings.TrimSpace(string(devOut))
	if !isXcodeAppDeveloperDir(devDir) {
		return DoctorCheck{}, false
	}
	flCtx, flCancel := context.WithTimeout(context.Background(), 10*time.Second)
	flOut, flErr := exec.CommandContext(flCtx, xcodebuildPath, "-checkFirstLaunchStatus").CombinedOutput()
	flCancel()
	if flErr != nil && !checkXcodeLicenseAcceptedFn() {
		return DoctorCheck{
			Name:   "Xcode first launch",
			Status: "WARN",
			Detail: "Xcode license agreement not accepted (required for XCUITest)",
			Fix:    "sudo xcodebuild -license && sudo xcodebuild -runFirstLaunch",
		}, true
	}
	return evaluateXcodeFirstLaunchCheck(devDir, flErr, string(flOut))
}

func isXcodeLicensePendingCheck(chk DoctorCheck) bool {
	lower := strings.ToLower(chk.Detail)
	return strings.Contains(lower, "license") || strings.Contains(lower, "exit 69")
}

func inspectXcodeFirstLaunch() xcodeFirstLaunchStatus {
	chk, ok := checkXcodeFirstLaunchFn()
	if !ok {
		return xcodeFirstLaunchNotApplicable
	}
	if chk.Status == "PASS" {
		return xcodeFirstLaunchReady
	}
	if isXcodeLicensePendingCheck(chk) || !checkXcodeLicenseAcceptedFn() {
		return xcodeFirstLaunchLicensePending
	}
	return xcodeFirstLaunchComponentsPending
}

func defaultRunXcodeFirstLaunch() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, xcodebuildPath, "-runFirstLaunch").CombinedOutput()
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
	switch inspectXcodeFirstLaunch() {
	case xcodeFirstLaunchNotApplicable:
		return
	case xcodeFirstLaunchReady:
		fmt.Fprintln(stdout, "      Xcode first launch already completed")
		return
	case xcodeFirstLaunchLicensePending:
		fmt.Fprintln(stderr, "      WARN: Xcode license not accepted; run 'sudo xcodebuild -license' then 'sudo xcodebuild -runFirstLaunch'")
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
