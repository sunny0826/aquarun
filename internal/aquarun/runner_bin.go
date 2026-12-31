package aquarun

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func currentRemoteBinaryName() (string, []byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", nil, fmt.Errorf("resolve executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		return "", nil, fmt.Errorf("read executable %s: %w", exe, err)
	}
	sum := sha256.Sum256(data)
	return "aquarun-" + hex.EncodeToString(sum[:6]), data, nil
}

func buildPruneStaleRemoteBinariesCmd(binDir, runsDir, keepPath string, emitCount bool) string {
	var b strings.Builder
	b.WriteString("pruned=0; ")
	b.WriteString("for f in ")
	b.WriteString(ShellQuote(binDir))
	b.WriteString("/aquarun-*; do ")
	b.WriteString("[ -f \"$f\" ] || continue; ")
	b.WriteString("[ \"$f\" = ")
	b.WriteString(ShellQuote(keepPath))
	b.WriteString(" ] && continue; ")
	b.WriteString("case \"$f\" in *.tmp.*) ")
	b.WriteString("if [ -n \"$(find \"$f\" -maxdepth 0 -mmin +60 2>/dev/null)\" ]; then rm -f \"$f\" 2>/dev/null && pruned=$((pruned+1)) || true; fi; ")
	b.WriteString("continue ;; esac; ")
	b.WriteString("if grep -Fq \"$f\" ")
	b.WriteString(ShellQuote(runsDir))
	b.WriteString("/*/*.plist 2>/dev/null; then continue; fi; ")
	b.WriteString("rm -f \"$f\" 2>/dev/null && pruned=$((pruned+1)) || true; ")
	b.WriteString("done")
	if emitCount {
		b.WriteString("; printf 'PRUNED=%d\\n' \"$pruned\"")
	}
	return b.String()
}

func pruneStaleRemoteBinaries(user, sshKey, sharedRoot string, runSSH sshRunFunc) int {
	if runSSH == nil {
		runSSH = sshRun
	}
	binName, _, err := currentRemoteBinaryName()
	if err != nil {
		return 0
	}
	binDir := filepath.Join(sharedRoot, "bin")
	runsDir := filepath.Join(sharedRoot, "runs")
	remoteBin := filepath.Join(binDir, binName)
	cmd := buildPruneStaleRemoteBinariesCmd(binDir, runsDir, remoteBin, true)
	out, err := runSSH(user, sshKey, cmd, nil)
	if err != nil {
		return 0
	}
	return parsePrunedCount(string(out))
}
