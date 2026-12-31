package aquarun

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const stagedBinaryHexGlob = "[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]"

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
	escapedBinDir := escapeXML(binDir)
	var b strings.Builder
	b.WriteString("pruned=0; skip_bins=0; ")
	b.WriteString("if [ -d ")
	b.WriteString(ShellQuote(runsDir))
	b.WriteString(" ]; then ")
	b.WriteString("if [ ! -r ")
	b.WriteString(ShellQuote(runsDir))
	b.WriteString(" ] || [ ! -x ")
	b.WriteString(ShellQuote(runsDir))
	b.WriteString(" ]; then skip_bins=1; else ")
	b.WriteString("for d in ")
	b.WriteString(ShellQuote(runsDir))
	b.WriteString("/*; do [ -d \"$d\" ] || continue; if [ ! -r \"$d\" ] || [ ! -x \"$d\" ]; then skip_bins=1; break; fi; done; ")
	b.WriteString("fi; fi; ")
	b.WriteString("for f in ")
	b.WriteString(ShellQuote(binDir))
	b.WriteString("/aquarun-*; do ")
	b.WriteString("[ -f \"$f\" ] && [ ! -L \"$f\" ] || continue; ")
	b.WriteString("[ \"$f\" = ")
	b.WriteString(ShellQuote(keepPath))
	b.WriteString(" ] && continue; ")
	b.WriteString("base=\"${f##*/}\"; ")
	b.WriteString("case \"$base\" in ")
	b.WriteString("aquarun-" + stagedBinaryHexGlob + ".tmp.[0-9]*) ")
	b.WriteString("case \"${base##*.tmp.}\" in ''|*[!0-9]*) continue ;; esac; ")
	b.WriteString("if [ -n \"$(find \"$f\" -maxdepth 0 -mmin +60 2>/dev/null)\" ]; then rm -f \"$f\" 2>/dev/null && pruned=$((pruned+1)) || true; fi; ")
	b.WriteString("continue ;; ")
	b.WriteString("aquarun-" + stagedBinaryHexGlob + ") ;; ")
	b.WriteString("*) continue ;; ")
	b.WriteString("esac; ")
	b.WriteString("[ \"$skip_bins\" -eq 1 ] && continue; ")
	b.WriteString("in_use=0; ")
	b.WriteString("if [ -d ")
	b.WriteString(ShellQuote(runsDir))
	b.WriteString(" ]; then ")
	b.WriteString("for p in ")
	b.WriteString(ShellQuote(runsDir))
	b.WriteString("/*/*.plist; do ")
	b.WriteString("[ -e \"$p\" ] || continue; ")
	b.WriteString("if [ ! -r \"$p\" ]; then in_use=1; break; fi; ")
	b.WriteString("grep -Fq \"$f\" \"$p\" 2>/dev/null; rc=$?; ")
	b.WriteString("if [ \"$rc\" -ne 1 ]; then in_use=1; break; fi; ")
	if escapedBinDir != binDir {
		b.WriteString("grep -Fq ")
		b.WriteString(ShellQuote(escapedBinDir))
		b.WriteString("\"/\"\"$base\" \"$p\" 2>/dev/null; rc=$?; ")
		b.WriteString("if [ \"$rc\" -ne 1 ]; then in_use=1; break; fi; ")
	}
	b.WriteString("done; fi; ")
	b.WriteString("[ \"$in_use\" -eq 1 ] && continue; ")
	b.WriteString("rm -f \"$f\" 2>/dev/null && pruned=$((pruned+1)) || true; ")
	b.WriteString("done")
	if emitCount {
		b.WriteString("; printf 'PRUNED=%d\\n' \"$pruned\"")
	}
	return "/bin/sh -c " + ShellQuote(b.String())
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
