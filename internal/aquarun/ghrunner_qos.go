package aquarun

import (
	"fmt"
	"strings"
)

const (
	RunnerQoSDefault    = "default"
	RunnerQoSUtility    = "utility"
	RunnerQoSBackground = "background"
)

func NormalizeRunnerQoS(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return RunnerQoSDefault, nil
	}
	switch strings.ToLower(trimmed) {
	case RunnerQoSDefault:
		return RunnerQoSDefault, nil
	case RunnerQoSUtility:
		return RunnerQoSUtility, nil
	case RunnerQoSBackground:
		return RunnerQoSBackground, nil
	default:
		return "", fmt.Errorf("invalid --qos %q (expected %q, %q, or %q)", raw, RunnerQoSDefault, RunnerQoSUtility, RunnerQoSBackground)
	}
}

func normalizeRunnerQoSValue(raw string) string {
	qos, err := NormalizeRunnerQoS(raw)
	if err != nil {
		return RunnerQoSDefault
	}
	return qos
}

func runnerPlistQoSSummary(qos string) string {
	switch normalizeRunnerQoSValue(qos) {
	case RunnerQoSUtility:
		return "Background, Nice=5, LowPriorityBackgroundIO"
	case RunnerQoSBackground:
		return "Background, Nice=10, LowPriorityIO"
	default:
		return "Interactive"
	}
}
