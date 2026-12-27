package aquarun

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var defaultRsyncExcludes = []string{
	".git",
	"/node_modules/",
	"/.venv/",
	"__pycache__/",
}

func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func DetectSyncRoot(cwd string) (string, string) {
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		absCwd = cwd
	}
	out, err := exec.Command("git", "-C", absCwd, "rev-parse", "--show-toplevel").Output()
	if err == nil {
		root := strings.TrimSpace(string(out))
		if root != "" {
			if absRoot, err := filepath.Abs(root); err == nil {
				if rel, err := filepath.Rel(absRoot, absCwd); err == nil && !strings.HasPrefix(rel, "..") {
					return absRoot, rel
				}
			}
		}
	}
	return absCwd, "."
}

func WorkspaceSlug(root string) string {
	sum := sha1.Sum([]byte(root))
	base := filepath.Base(root)
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	safe := strings.Trim(b.String(), "-")
	if safe == "" {
		safe = "work"
	}
	return fmt.Sprintf("%s-%s", safe, hex.EncodeToString(sum[:4]))
}

func BuildRsyncArgs(root, dest, user, sshKey string, preservePaths, extraExcludes []string) []string {
	rsh := []string{"ssh", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new"}
	if key := ExpandHome(sshKey); key != "" {
		rsh = append(rsh, "-i", key)
	}
	quotedRsh := make([]string, len(rsh))
	for i, part := range rsh {
		quotedRsh[i] = ShellQuote(part)
	}
	args := []string{"-a", "--delete"}
	for _, p := range cleanRelPaths(preservePaths) {
		args = append(args, fmt.Sprintf("--filter=P /%s/", p), fmt.Sprintf("--exclude=/%s/", p))
	}
	for _, pat := range defaultRsyncExcludes {
		args = append(args, "--exclude="+pat)
	}
	for _, pat := range extraExcludes {
		if trimmed := strings.TrimSpace(pat); trimmed != "" {
			args = append(args, "--exclude="+trimmed)
		}
	}
	args = append(args, "-e", strings.Join(quotedRsh, " "), root+"/", fmt.Sprintf("%s@127.0.0.1:%s/", user, dest))
	return args
}

func SyncWorkspace(root, user, sshKey, sharedRoot string, preservePaths, extraExcludes []string) (string, error) {
	dest := filepath.Join(sharedRoot, "workspaces", WorkspaceSlug(root))
	mkArgs := append(SSHBaseArgs(user, sshKey), "mkdir -p "+ShellQuote(dest))
	if out, err := exec.Command("ssh", mkArgs...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("prepare remote workspace %s: %w (%s)", dest, err, strings.TrimSpace(string(out)))
	}
	rsyncArgs := BuildRsyncArgs(root, dest, user, sshKey, preservePaths, extraExcludes)
	cmd := exec.Command("rsync", rsyncArgs...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rsync workspace: %w", err)
	}
	return dest, nil
}

func BuildSyncBackArgs(remoteRoot, localRoot, relPath, user, sshKey string) []string {
	rsh := []string{"ssh", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new"}
	if key := ExpandHome(sshKey); key != "" {
		rsh = append(rsh, "-i", key)
	}
	quotedRsh := make([]string, len(rsh))
	for i, part := range rsh {
		quotedRsh[i] = ShellQuote(part)
	}
	cleanRel := strings.Trim(strings.TrimSpace(relPath), "/")
	remoteSrc := fmt.Sprintf("%s@127.0.0.1:%s/", user, filepath.Join(remoteRoot, cleanRel))
	localDst := filepath.Join(localRoot, cleanRel) + "/"
	return []string{"-a", "-e", strings.Join(quotedRsh, " "), remoteSrc, localDst}
}

func SyncBackWorkspacePaths(remoteRoot, localRoot, user, sshKey string, relPaths []string) {
	for _, rel := range cleanRelPaths(relPaths) {
		remoteDir := filepath.Join(remoteRoot, rel)
		checkCmd := fmt.Sprintf("[ -d %s ] && echo EXISTS", ShellQuote(remoteDir))
		out, err := sshRun(user, sshKey, checkCmd, nil)
		if err != nil || !strings.Contains(string(out), "EXISTS") {
			continue
		}
		localDir := filepath.Join(localRoot, rel)
		if err := os.MkdirAll(localDir, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: create sync-back dir %s: %v\n", localDir, err)
			continue
		}
		args := BuildSyncBackArgs(remoteRoot, localRoot, rel, user, sshKey)
		if out, err := exec.Command("rsync", args...).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: sync-back %s failed: %v (%s)\n", rel, err, strings.TrimSpace(string(out)))
		}
	}
}

func StageAsset(envName, srcRaw, user, sshKey, sharedRoot string) (string, error) {
	src, err := filepath.Abs(ExpandHome(srcRaw))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(src); err != nil {
		return "", fmt.Errorf("asset path not found for %s: %s", envName, src)
	}
	assetsDir := filepath.Join(sharedRoot, "assets")
	caller := CurrentUsername()
	acl := fmt.Sprintf("user:%s allow list,add_file,search,add_subdirectory,delete_child,read,write,execute,delete,append,file_inherit,directory_inherit", caller)
	prepCmd := fmt.Sprintf(
		"mkdir -p %s && chmod 755 %s %s && chmod +a %s %s",
		ShellQuote(assetsDir), ShellQuote(sharedRoot), ShellQuote(assetsDir), ShellQuote(acl), ShellQuote(assetsDir),
	)
	if out, err := sshRun(user, sshKey, prepCmd, nil); err != nil {
		return "", fmt.Errorf("prepare shared assets dir %s: %w (%s)", assetsDir, err, strings.TrimSpace(string(out)))
	}
	sum := sha1.Sum([]byte(envName + ":" + src))
	dst := filepath.Join(assetsDir, fmt.Sprintf("%s-%s", hex.EncodeToString(sum[:5]), filepath.Base(src)))
	_ = os.RemoveAll(dst)
	if err := exec.Command("/bin/cp", "-cR", src, dst).Run(); err != nil {
		if err2 := exec.Command("/bin/cp", "-R", src, dst).Run(); err2 != nil {
			return "", fmt.Errorf("copy asset %s: %w", src, err2)
		}
	}
	_ = exec.Command("chmod", "-R", "a+rX", dst).Run()
	_ = exec.Command("chmod", "-R", "+a", fmt.Sprintf("user:%s allow read,execute,file_inherit,directory_inherit", user), dst).Run()
	return dst, nil
}
