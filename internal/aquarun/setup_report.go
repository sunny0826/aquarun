package aquarun

import (
	"encoding/json"
	"fmt"
	"os"
)

func printInitReport(report InitReport, asJSON bool, rc int) int {
	if asJSON {
		raw, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(raw))
		return rc
	}
	tty := isTTY(os.Stdout)
	fmt.Printf("== aquarun init (non-interactive, target user: %s) ==\n", report.User)
	if report.Error != "" {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %s\n", report.Error)
	}
	for _, s := range report.AutoCompleted {
		badge := "OK"
		if s.Status == "error" {
			badge = "ERROR"
		}
		fmt.Printf("  %s auto %-12s %s (%s)\n", colorBadge(badge, tty), s.Step, s.Detail, s.Status)
	}
	if report.SkillPath != "" {
		fmt.Printf("  %s skill %-11s %s\n", colorBadge("OK", tty), "path", report.SkillPath)
	}
	fmt.Println("\nSystem checks:")
	for _, chk := range report.Checks {
		badge := map[string]string{"ok": "PASS", "missing": "FAIL", "error": "ERROR"}[chk.Status]
		if badge == "" {
			badge = "WARN"
		}
		fmt.Printf("  %s %-18s %s\n", colorBadge(badge, tty), chk.Name, chk.Detail)
	}
	if report.Ready {
		fmt.Printf("\nAll checks passed! Run '%s' to verify Metal GPU.\n", report.VerifyCommand)
		return rc
	}
	if len(report.NextActions) > 0 {
		fmt.Println("\nNext actions:")
		for i, act := range report.NextActions {
			tag := ""
			if act.Actor == "user" {
				tag = "[user terminal] "
			} else if act.Actor == "agent_then_user" {
				tag = "[agent -> user] "
			}
			fmt.Printf("  %d. %s%s\n", i+1, tag, act.Summary)
			if act.Command != "" {
				fmt.Printf("     cmd:  %s\n", act.Command)
			}
			if act.PaneURL != "" {
				fmt.Printf("     pane: open %s\n", FormatShellArg(act.PaneURL))
			}
			if act.AgentInstruction != "" {
				fmt.Printf("     note: %s\n", act.AgentInstruction)
			}
		}
		if report.RecheckCommand != "" {
			fmt.Printf("\nAfter each user step, re-run: %s\n", report.RecheckCommand)
		}
	}
	return rc
}
