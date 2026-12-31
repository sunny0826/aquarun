package aquarun

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

const (
	MemoryAdmissionCritical = "critical"
	MemoryAdmissionWarn     = "warn"
	MemoryAdmissionOff      = "off"

	MemoryPressureNormal   = 1
	MemoryPressureWarn     = 2
	MemoryPressureCritical = 4
)

var ErrMemoryPressureAdmission = errors.New("host memory pressure exceeds admission threshold")

type MemoryPressureSnapshot struct {
	Level int
	Label string
}

func NormalizeMemoryAdmission(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", MemoryAdmissionCritical:
		return MemoryAdmissionCritical, nil
	case MemoryAdmissionWarn:
		return MemoryAdmissionWarn, nil
	case MemoryAdmissionOff:
		return MemoryAdmissionOff, nil
	default:
		return "", fmt.Errorf("invalid memory admission policy %q (expected critical, warn, or off)", raw)
	}
}

func MemoryPressureLabel(level int) string {
	switch level {
	case MemoryPressureNormal:
		return "normal"
	case MemoryPressureWarn:
		return "warn"
	case MemoryPressureCritical:
		return "critical"
	default:
		return "unknown"
	}
}

func ParseSysctlMemoryPressure(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("empty sysctl memory pressure output")
	}
	level, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, fmt.Errorf("parse sysctl memory pressure %q: %w", trimmed, err)
	}
	if level != MemoryPressureNormal && level != MemoryPressureWarn && level != MemoryPressureCritical {
		return 0, fmt.Errorf("unexpected sysctl memory pressure level %d", level)
	}
	return level, nil
}

func ReadHostMemoryPressure() (MemoryPressureSnapshot, error) {
	if runtime.GOOS != "darwin" {
		return MemoryPressureSnapshot{Level: MemoryPressureNormal, Label: MemoryPressureLabel(MemoryPressureNormal)}, nil
	}
	out, err := exec.Command("/usr/sbin/sysctl", "-n", "kern.memorystatus_vm_pressure_level").Output()
	if err != nil {
		return MemoryPressureSnapshot{}, fmt.Errorf("read kern.memorystatus_vm_pressure_level: %w", err)
	}
	level, err := ParseSysctlMemoryPressure(string(out))
	if err != nil {
		return MemoryPressureSnapshot{}, err
	}
	return MemoryPressureSnapshot{Level: level, Label: MemoryPressureLabel(level)}, nil
}

func CheckMemoryAdmission(policy string, readFn func() (MemoryPressureSnapshot, error)) error {
	normalized, err := NormalizeMemoryAdmission(policy)
	if err != nil {
		return err
	}
	if normalized == MemoryAdmissionOff {
		return nil
	}
	if readFn == nil {
		readFn = ReadHostMemoryPressure
	}
	snap, err := readFn()
	if err != nil {
		return nil
	}
	threshold := MemoryPressureCritical
	if normalized == MemoryAdmissionWarn {
		threshold = MemoryPressureWarn
	}
	if snap.Level >= threshold {
		label := snap.Label
		if label == "" {
			label = MemoryPressureLabel(snap.Level)
		}
		return fmt.Errorf("%w: level=%s (%d) threshold=%s (pass --memory-admission=off to bypass)", ErrMemoryPressureAdmission, label, snap.Level, normalized)
	}
	return nil
}

func CheckMemoryPressureDoctor(readFn func() (MemoryPressureSnapshot, error)) DoctorCheck {
	if readFn == nil {
		readFn = ReadHostMemoryPressure
	}
	snap, err := readFn()
	if err != nil {
		return DoctorCheck{
			Name:   "Host memory pressure",
			Status: "WARN",
			Detail: firstLine(err.Error()),
		}
	}
	label := snap.Label
	if label == "" {
		label = MemoryPressureLabel(snap.Level)
	}
	switch snap.Level {
	case MemoryPressureNormal:
		return DoctorCheck{
			Name:   "Host memory pressure",
			Status: "PASS",
			Detail: fmt.Sprintf("level=%s (%d)", label, snap.Level),
		}
	case MemoryPressureWarn:
		return DoctorCheck{
			Name:   "Host memory pressure",
			Status: "WARN",
			Detail: fmt.Sprintf("level=%s (%d); heavy GPU/UI workloads may contend with primary desktop", label, snap.Level),
			Fix:    "Close memory-heavy apps or use --memory-admission=warn to pause new offscreen jobs under pressure",
		}
	default:
		return DoctorCheck{
			Name:   "Host memory pressure",
			Status: "WARN",
			Detail: fmt.Sprintf("level=%s (%d); offscreen admission gate will defer new jobs", label, snap.Level),
			Fix:    "Free unified memory before running offscreen GPU suites (or pass --memory-admission=off to override)",
		}
	}
}
