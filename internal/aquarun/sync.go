package aquarun

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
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

func rsyncSSHCommand(sshKey string) string {
	rsh := []string{"ssh", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new"}
	if key := ExpandHome(sshKey); key != "" {
		rsh = append(rsh, "-i", key)
	}
	quotedRsh := make([]string, len(rsh))
	for i, part := range rsh {
		quotedRsh[i] = ShellQuote(part)
	}
	return strings.Join(quotedRsh, " ")
}

func BuildRsyncArgs(root, dest, user, sshKey string, preservePaths, extraExcludes []string) []string {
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
	args = append(args, "-e", rsyncSSHCommand(sshKey), root+"/", fmt.Sprintf("%s@127.0.0.1:%s/", user, dest))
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

func sanitizeSyncBackRelPath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("sync-back path contains NUL byte")
	}
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" || trimmed == "." {
		return "", errors.New("sync-back path is empty")
	}
	if strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("sync-back path %q contains backslash", raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("sync-back path %q escapes workspace root", raw)
		}
	}
	cleaned := filepath.ToSlash(filepath.Clean(trimmed))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("sync-back path %q escapes workspace root", raw)
	}
	return cleaned, nil
}

func sanitizeWorkspaceRelPaths(items []string) ([]string, error) {
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range items {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		clean, err := sanitizeSyncBackRelPath(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out, nil
}

func walkSafeSubpath(root, rawRel, label string, createDirs bool) (string, string, error) {
	rel, err := sanitizeSyncBackRelPath(rawRel)
	if err != nil {
		return "", "", err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", err
	}
	cur := realRoot
	for _, seg := range strings.Split(rel, "/") {
		next := filepath.Join(cur, seg)
		info, err := os.Lstat(next)
		if err != nil {
			if createDirs && os.IsNotExist(err) {
				if mkErr := os.Mkdir(next, 0o755); mkErr != nil {
					return "", "", mkErr
				}
				cur = next
				continue
			}
			return "", "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("%s %q traverses symlink", label, rawRel)
		}
		if createDirs && !info.IsDir() {
			return "", "", fmt.Errorf("%s %q component is not a directory", label, rawRel)
		}
		cur = next
	}
	realTarget, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", "", err
	}
	relCheck, err := filepath.Rel(realRoot, realTarget)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("%s %q escapes root", label, rawRel)
	}
	return realRoot, realTarget, nil
}

func safeWorkspaceSubpath(workspaceRoot, rawRel string) (string, error) {
	_, realTarget, err := walkSafeSubpath(workspaceRoot, rawRel, "workspace path", false)
	return realTarget, err
}

func ensureSafeLocalSyncBackDir(localRoot, rel string) (string, string, error) {
	return walkSafeSubpath(localRoot, rel, "sync-back destination", true)
}

func validateRemoteRsyncPath(remotePath string) error {
	if remotePath == "" {
		return errors.New("remote rsync path is empty")
	}
	for i := 0; i < len(remotePath); i++ {
		c := remotePath[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if isAlpha || isDigit || c == '/' || c == '.' || c == '-' || c == '_' || c == '+' || c == '@' {
			continue
		}
		return fmt.Errorf("remote rsync path contains shell-active character %q", c)
	}
	return nil
}

func BuildSyncBackArgs(remoteRoot, localRoot, relPath, user, sshKey string) []string {
	cleanRel, err := sanitizeSyncBackRelPath(relPath)
	if err != nil {
		return nil
	}
	remoteDir := filepath.Join(remoteRoot, cleanRel)
	if err := validateRemoteRsyncPath(remoteDir); err != nil {
		return nil
	}
	remoteSrc := fmt.Sprintf("%s@127.0.0.1:%s/", user, remoteDir)
	localDst := filepath.Join(localRoot, cleanRel) + "/"
	return []string{
		"-r", "-t",
		"--no-links", "--no-devices", "--no-specials", "--no-owner", "--no-group",
		"-e", rsyncSSHCommand(sshKey),
		remoteSrc, localDst,
	}
}

func sanitizeSyncedBackTree(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return os.Remove(root)
	}
	if !info.IsDir() {
		return nil
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		st, err := os.Lstat(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		mode := st.Mode()
		if mode&os.ModeSymlink != 0 || (!mode.IsRegular() && !mode.IsDir()) {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		if mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			if err := os.Chmod(path, mode.Perm()); err != nil {
				return err
			}
		}
		return nil
	})
}

func buildRemoteSyncBackDirCheckCmd(remoteRoot, rel string) string {
	var b strings.Builder
	b.WriteString("cur=")
	b.WriteString(ShellQuote(remoteRoot))
	b.WriteString(`; [ -d "$cur" ] || exit 0`)
	for _, seg := range strings.Split(rel, "/") {
		b.WriteString(`; cur="$cur"/`)
		b.WriteString(ShellQuote(seg))
		b.WriteString(`; if [ -L "$cur" ]; then echo SYMLINK; exit 0; fi; [ -d "$cur" ] || exit 0`)
	}
	b.WriteString("; echo EXISTS")
	return "/bin/sh -c " + ShellQuote(b.String())
}

func SyncBackWorkspacePaths(remoteRoot, localRoot, user, sshKey string, relPaths []string) {
	for _, rawRel := range cleanRelPaths(relPaths) {
		rel, err := sanitizeSyncBackRelPath(rawRel)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: skipping unsafe sync-back path %q: %v\n", rawRel, err)
			continue
		}
		if err := validateRemoteRsyncPath(filepath.Join(remoteRoot, rel)); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: skipping unsafe remote sync-back path %q: %v\n", rawRel, err)
			continue
		}
		checkCmd := buildRemoteSyncBackDirCheckCmd(remoteRoot, rel)
		out, err := sshRun(user, sshKey, checkCmd, nil)
		if err != nil {
			continue
		}
		probe := strings.TrimSpace(string(out))
		if strings.Contains(probe, "SYMLINK") {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: skipping unsafe remote sync-back source %q: traverses symlink\n", rawRel)
			continue
		}
		if !strings.Contains(probe, "EXISTS") {
			continue
		}
		realRoot, safeLocalDir, err := ensureSafeLocalSyncBackDir(localRoot, rel)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: skipping unsafe sync-back destination %q: %v\n", rawRel, err)
			continue
		}
		args := BuildSyncBackArgs(remoteRoot, realRoot, rel, user, sshKey)
		if len(args) == 0 {
			continue
		}
		if out, err := exec.Command("rsync", args...).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: sync-back %s failed: %v (%s)\n", rel, err, strings.TrimSpace(string(out)))
		}
		if err := sanitizeSyncedBackTree(safeLocalDir); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: sanitize sync-back %s failed: %v\n", rel, err)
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
