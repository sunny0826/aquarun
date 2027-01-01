package aquarun

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func isNoSuchProcessErr(err error) bool {
	return err == syscall.ESRCH
}

func defaultProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

func parsePSLine3ColsAndCmd(line string) (int, int, int, string, bool) {
	s := strings.TrimSpace(line)
	if s == "" {
		return 0, 0, 0, "", false
	}
	var cols [3]int
	pos := 0
	for col := 0; col < 3; col++ {
		for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
			pos++
		}
		start := pos
		for pos < len(s) && s[pos] != ' ' && s[pos] != '\t' {
			pos++
		}
		if start == pos {
			return 0, 0, 0, "", false
		}
		v, err := strconv.Atoi(s[start:pos])
		if err != nil {
			return 0, 0, 0, "", false
		}
		cols[col] = v
	}
	cmd := strings.TrimSpace(s[pos:])
	if cmd == "" {
		return 0, 0, 0, "", false
	}
	return cols[0], cols[1], cols[2], cmd, true
}

func defaultListHookProcesses(uid int) ([]HookProcessInfo, error) {
	out, err := exec.Command("/bin/ps", "-axo", "uid=,pid=,ppid=,command=").Output()
	if err != nil {
		return nil, err
	}
	envMap := map[int]string{}
	if envOut, envErr := exec.Command("/bin/ps", "-Eww", "-u", strconv.Itoa(uid), "-o", "pid=,command=").Output(); envErr == nil {
		for _, line := range strings.Split(string(envOut), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			pos := 0
			for pos < len(trimmed) && trimmed[pos] != ' ' && trimmed[pos] != '\t' {
				pos++
			}
			pid, convErr := strconv.Atoi(trimmed[:pos])
			if convErr != nil || pid <= 0 {
				continue
			}
			envMap[pid] = strings.TrimSpace(trimmed[pos:])
		}
	}
	cwdMap := map[int]string{}
	if cwdOut, cwdErr := exec.Command("/usr/sbin/lsof", "-a", "-u", strconv.Itoa(uid), "-d", "cwd", "-Fn").Output(); cwdErr == nil {
		curPID := 0
		for _, line := range strings.Split(string(cwdOut), "\n") {
			if strings.HasPrefix(line, "p") {
				if p, convErr := strconv.Atoi(strings.TrimSpace(line[1:])); convErr == nil {
					curPID = p
				}
			} else if strings.HasPrefix(line, "n") && curPID > 0 {
				cwdMap[curPID] = strings.TrimSpace(line[1:])
			}
		}
	}
	var procs []HookProcessInfo
	for _, line := range strings.Split(string(out), "\n") {
		puid, pid, ppid, cmdText, ok := parsePSLine3ColsAndCmd(line)
		if !ok || pid <= 0 {
			continue
		}
		procs = append(procs, HookProcessInfo{
			PID:     pid,
			PPID:    ppid,
			UID:     puid,
			Command: cmdText,
			EnvText: envMap[pid],
			CWD:     cwdMap[pid],
		})
	}
	return procs, nil
}

func defaultHdiutilInfoPlist() ([]byte, error) {
	return exec.Command("/usr/bin/hdiutil", "info", "-plist").Output()
}

func defaultDetachDMG(target string, force bool) error {
	args := []string{"detach"}
	if force {
		args = append(args, "-force")
	}
	args = append(args, target)
	out, err := exec.Command("/usr/bin/hdiutil", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w (%s)", err, firstLine(string(out)))
	}
	return nil
}

func defaultCleanIsolatedTmp(tmpDir string) (int, error) {
	info, statErr := os.Lstat(tmpDir)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return 0, nil
		}
		return 0, statErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0, fmt.Errorf("refusing to clean unsafe isolated tmp path %s", tmpDir)
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	var firstErr error
	for _, entry := range entries {
		target := filepath.Join(tmpDir, entry.Name())
		if !pathWithinDir(target, tmpDir) || filepath.Clean(target) == filepath.Clean(tmpDir) {
			continue
		}
		if rmErr := os.RemoveAll(target); rmErr != nil {
			if firstErr == nil {
				firstErr = rmErr
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}
