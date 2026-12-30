package aquarun

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func (h *sshRunnerHost) BatchWatchdogScan(home string, skipRemoteWhenLocked bool) (bool, string, []watchdogBatchRunner, bool, error) {
	consoleReady := true
	consoleDetail := ""
	rawIoreg, ioregErr := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if ioregErr != nil {
		consoleReady = false
		consoleDetail = fmt.Sprintf("query ioreg console users: %v", ioregErr)
	} else if parseErr := ParseConsoleSession(rawIoreg, h.uid, h.user, CurrentUsername()); parseErr != nil {
		consoleReady = false
		consoleDetail = firstLine(parseErr.Error())
	}
	if !consoleReady && skipRemoteWhenLocked {
		return false, consoleDetail, nil, true, nil
	}

	descDir := RunnerDescriptorsDir(home)
	nonce := randomHex(6)
	prefix := "===AQB_" + nonce + "_"
	inner := fmt.Sprintf(
		`P='===AQB_'; T=%s; M="${P}${T}_"; dir=%s; home=%s; `+
			`if launchctl print "gui/%d" >/dev/null 2>&1; then printf '%%sAQUA_OK\n' "$M"; fi; `+
			`printf '%%sPS_START\n' "$M"; ps -axo pid=,command= || true; printf '%%sPS_END\n' "$M"; `+
			`if [ -d "$dir" ]; then for f in "$dir"/*.json; do [ -e "$f" ] || continue; printf '%%sREC_START:%%s\n' "$M" "$f"; cat "$f"; printf '\n%%sREC_END\n' "$M"; done; fi; `+
			`printf '%%sLC_LIST\n' "$M"; `+
			`if [ -d "$dir" ]; then for f in "$dir"/*.json; do [ -e "$f" ] || continue; base=$(basename "$f" .json); lbl="local.aquarun.runner.$base"; plist="$home/Library/LaunchAgents/$lbl.plist"; pe=0; [ -f "$plist" ] && pe=1; rdir=$(sed -n 's/.*"dir"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$f" | head -n 1); de=2; if [ -n "$rdir" ]; then case "$rdir" in *\\*) de=2;; *) if [ -d "$rdir" ]; then de=1; else de=0; fi;; esac; fi; printf '%%sLC_START:%%s\t%%s\t%%s\n' "$M" "$lbl" "$de" "$pe"; launchctl print "gui/%d/$lbl" 2>&1; lc_rc=$?; printf '\n%%sLC_END:%%d\n' "$M" "$lc_rc"; done; fi; `+
			`printf '%%sBATCH_END\n' "$M"`,
		ShellQuote(nonce), ShellQuote(descDir), ShellQuote(home), h.uid, h.uid,
	)
	out, err := sshRun(h.user, h.sshKey, "/bin/sh -c "+ShellQuote(inner), nil)
	if err != nil {
		return false, "", nil, false, fmt.Errorf("batch watchdog scan on %s: %w (%s)", h.user, err, firstLine(string(out)))
	}
	guiOK, items, framedOK := parseWatchdogBatchOutputWithPrefix(string(out), h.user, prefix)
	if !framedOK {
		return false, "", nil, false, fmt.Errorf("batch watchdog scan on %s returned incomplete framing", h.user)
	}
	if !consoleReady {
		return false, consoleDetail, items, false, nil
	}
	if !guiOK {
		return false, fmt.Sprintf("gui/%d launchd domain unavailable for %s", h.uid, h.user), items, false, nil
	}
	return true, fmt.Sprintf("Aqua session active and unlocked for %s (gui/%d)", h.user, h.uid), items, false, nil
}

type batchLaunchdInfo struct {
	status       LaunchdStatus
	launchdErr   bool
	dirExists    bool
	dirChecked   bool
	plistExists  bool
	plistChecked bool
}

func parseWatchdogBatchOutput(raw, user string) (bool, []watchdogBatchRunner) {
	guiOK, items, _ := parseWatchdogBatchOutputWithPrefix(raw, user, "===AQB_TEST_")
	return guiOK, items
}

func parseWatchdogBatchOutputWithPrefix(raw, user, prefix string) (bool, []watchdogBatchRunner, bool) {
	type rawRec struct {
		path string
		body string
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	guiOK := false
	sawPSStart := false
	sawPSEnd := false
	sawLCList := false
	sawBatchEnd := false
	section := ""
	var psLines []string
	var curRecPath string
	var curRecLines []string
	var rawRecs []rawRec
	var curLCLabel string
	var curLCInfo batchLaunchdInfo
	var curLCLines []string
	launchdByLabel := map[string]batchLaunchdInfo{}

	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			tag := strings.TrimPrefix(line, prefix)
			switch section {
			case "ps":
				if tag == "PS_END" {
					sawPSEnd = true
					section = ""
					continue
				}
				psLines = append(psLines, line)
				continue
			case "rec":
				if tag == "REC_END" {
					rawRecs = append(rawRecs, rawRec{path: curRecPath, body: strings.Join(curRecLines, "\n")})
					curRecPath = ""
					curRecLines = nil
					section = ""
					continue
				}
				curRecLines = append(curRecLines, line)
				continue
			case "lc":
				if rcStr, ok := strings.CutPrefix(tag, "LC_END:"); ok {
					rc, _ := strconv.Atoi(strings.TrimSpace(rcStr))
					body := strings.Join(curLCLines, "\n")
					curLCInfo.status = ParseLaunchctlPrint(body)
					if rc != 0 && !isLaunchdNotLoadedOutput(body) {
						curLCInfo.launchdErr = true
					}
					if curLCLabel != "" {
						launchdByLabel[curLCLabel] = curLCInfo
					}
					curLCLabel = ""
					curLCLines = nil
					section = "lc_list"
					continue
				}
				curLCLines = append(curLCLines, line)
				continue
			}
			switch {
			case tag == "AQUA_OK":
				guiOK = true
			case tag == "PS_START":
				sawPSStart = true
				section = "ps"
			case strings.HasPrefix(tag, "REC_START:"):
				curRecPath = strings.TrimSpace(strings.TrimPrefix(tag, "REC_START:"))
				curRecLines = nil
				section = "rec"
			case tag == "LC_LIST":
				sawLCList = true
				section = "lc_list"
			case strings.HasPrefix(tag, "LC_START:"):
				parts := strings.Split(strings.TrimPrefix(tag, "LC_START:"), "\t")
				curLCLabel = strings.TrimSpace(parts[0])
				curLCInfo = batchLaunchdInfo{}
				if len(parts) >= 2 {
					switch strings.TrimSpace(parts[1]) {
					case "1":
						curLCInfo.dirChecked = true
						curLCInfo.dirExists = true
					case "0":
						curLCInfo.dirChecked = true
						curLCInfo.dirExists = false
					}
				}
				if len(parts) >= 3 {
					switch strings.TrimSpace(parts[2]) {
					case "1":
						curLCInfo.plistChecked = true
						curLCInfo.plistExists = true
					case "0":
						curLCInfo.plistChecked = true
						curLCInfo.plistExists = false
					}
				}
				curLCLines = nil
				section = "lc"
			case tag == "BATCH_END":
				sawBatchEnd = true
				section = ""
			}
			continue
		}
		switch section {
		case "ps":
			psLines = append(psLines, line)
		case "rec":
			curRecLines = append(curRecLines, line)
		case "lc":
			curLCLines = append(curLCLines, line)
		}
	}

	framedOK := sawPSStart && sawPSEnd && sawLCList && sawBatchEnd && section == ""
	psText := strings.Join(psLines, "\n")
	var results []watchdogBatchRunner
	for _, rr := range rawRecs {
		id := strings.TrimSuffix(filepath.Base(rr.path), ".json")
		if err := ValidateRunnerID(id); err != nil {
			continue
		}
		var rec RunnerRecord
		if err := json.Unmarshal([]byte(strings.TrimSpace(rr.body)), &rec); err != nil {
			continue
		}
		if strings.TrimSpace(rec.ID) == "" {
			rec.ID = id
		}
		if strings.TrimSpace(rec.Label) == "" {
			rec.Label = RunnerLabelForID(rec.ID)
		}
		if strings.TrimSpace(rec.SessionType) == "" {
			rec.SessionType = RunnerSessionAqua
		}
		rec.Mode = RunnerModeOffscreen
		if strings.TrimSpace(rec.User) == "" {
			rec.User = user
		}
		lc := launchdByLabel[rec.Label]
		workerPID := 0
		busy := false
		if lc.status.Running() {
			workerPID, busy = parseBusyWorkerPS(psText, rec.Dir)
		}
		results = append(results, watchdogBatchRunner{
			Record:       rec,
			Launchd:      lc.status,
			LaunchdErr:   lc.launchdErr && guiOK,
			DirExists:    lc.dirExists,
			DirChecked:   lc.dirChecked,
			PlistExists:  lc.plistExists,
			PlistChecked: lc.plistChecked,
			WorkerPID:    workerPID,
			WorkerBusy:   busy,
		})
	}
	return guiOK, results, framedOK
}
