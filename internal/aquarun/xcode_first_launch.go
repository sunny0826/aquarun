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

type xcodeFirstLaunchProbe struct {
	Status xcodeFirstLaunchStatus
	Check  DoctorCheck
}

var (
	probeXcodeFirstLaunchFn         = defaultProbeXcodeFirstLaunch
	checkXcodeFirstLaunchFn         = defaultCheckXcodeFirstLaunch
	checkXcodeLicenseAcceptedFn     = defaultCheckXcodeLicenseAccepted
	privilegedXcodeRunFirstLaunchFn = defaultRunXcodeFirstLaunch
)

func isXcodeAppDeveloperDir(devDir string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(devDir), "/")
	return strings.HasSuffix(trimmed, ".app/Contents/Developer")
}

func evaluateXcodeFirstLaunchProbe(devDir string, firstLaunchErr error, firstLaunchOut string, licenseAccepted bool) xcodeFirstLaunchProbe {
	if !isXcodeAppDeveloperDir(devDir) {
		return xcodeFirstLaunchProbe{Status: xcodeFirstLaunchNotApplicable}
	}
	if firstLaunchErr == nil {
		return xcodeFirstLaunchProbe{
			Status: xcodeFirstLaunchReady,
			Check: DoctorCheck{
				Name:   "Xcode first launch",
				Status: "PASS",
				Detail: "system components installed",
			},
		}
	}
	outMentionsLicense := strings.Contains(strings.ToLower(firstLaunchOut), "license")
	if !licenseAccepted || outMentionsLicense {
		detail := "Xcode license agreement not accepted (required for XCUITest)"
		if outMentionsLicense {
			if line := strings.TrimSpace(firstLine(firstLaunchOut)); line != "" {
				detail = line
			}
		}
		return xcodeFirstLaunchProbe{
			Status: xcodeFirstLaunchLicensePending,
			Check: DoctorCheck{
				Name:   "Xcode first launch",
				Status: "WARN",
				Detail: detail,
				Fix:    "sudo xcodebuild -license && sudo xcodebuild -runFirstLaunch",
			},
		}
	}
	detail := "system components pending (needed for XCUITest)"
	var exitErr *exec.ExitError
	if errors.As(firstLaunchErr, &exitErr) {
		detail = fmt.Sprintf("pending (exit %d; system components required for XCUITest)", exitErr.ExitCode())
	} else if line := strings.TrimSpace(firstLine(firstLaunchOut)); line != "" {
		detail = line
	}
	return xcodeFirstLaunchProbe{
		Status: xcodeFirstLaunchComponentsPending,
		Check: DoctorCheck{
			Name:   "Xcode first launch",
			Status: "WARN",
			Detail: detail,
			Fix:    "sudo xcodebuild -runFirstLaunch",
		},
	}
}

func evaluateXcodeFirstLaunchCheck(devDir string, firstLaunchErr error, firstLaunchOut string) (DoctorCheck, bool) {
	probe := evaluateXcodeFirstLaunchProbe(devDir, firstLaunchErr, firstLaunchOut, true)
	if probe.Status == xcodeFirstLaunchNotApplicable {
		return DoctorCheck{}, false
	}
	return probe.Check, true
}

func defaultCheckXcodeLicenseAccepted() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, xcodebuildPath, "-license", "check").Run() == nil
}

func probeXcodeFirstLaunchWith(
	selectDevDir func() (string, error),
	checkFirstLaunch func() (string, error),
	checkLicenseAccepted func() bool,
) xcodeFirstLaunchProbe {
	devDir, devErr := selectDevDir()
	if devErr != nil || !isXcodeAppDeveloperDir(devDir) {
		return xcodeFirstLaunchProbe{Status: xcodeFirstLaunchNotApplicable}
	}
	flOut, flErr := checkFirstLaunch()
	if flErr == nil {
		return evaluateXcodeFirstLaunchProbe(devDir, nil, "", true)
	}
	return evaluateXcodeFirstLaunchProbe(devDir, flErr, flOut, checkLicenseAccepted())
}

func defaultProbeXcodeFirstLaunch() xcodeFirstLaunchProbe {
	if runtime.GOOS != "darwin" {
		return xcodeFirstLaunchProbe{Status: xcodeFirstLaunchNotApplicable}
	}
	return probeXcodeFirstLaunchWith(
		func() (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, xcodeSelectPath, "-p").Output()
			return strings.TrimSpace(string(out)), err
		},
		func() (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, xcodebuildPath, "-checkFirstLaunchStatus").CombinedOutput()
			return string(out), err
		},
		checkXcodeLicenseAcceptedFn,
	)
}

func defaultCheckXcodeFirstLaunch() (DoctorCheck, bool) {
	probe := probeXcodeFirstLaunchFn()
	if probe.Status == xcodeFirstLaunchNotApplicable {
		return DoctorCheck{}, false
	}
	return probe.Check, true
}

func inspectXcodeFirstLaunch() xcodeFirstLaunchStatus {
	return probeXcodeFirstLaunchFn().Status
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
