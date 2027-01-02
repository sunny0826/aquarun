package aquarun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func captureTestStdio(t *testing.T, fn func() int) (int, string, string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		_ = rOut.Close()
		_ = wOut.Close()
		t.Fatalf("stderr pipe: %v", err)
	}
	os.Stdout, os.Stderr = wOut, wErr
	defer func() {
		os.Stdout = oldOut
		os.Stderr = oldErr
	}()
	outDone := make(chan string, 1)
	errDone := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(rOut)
		outDone <- string(raw)
	}()
	go func() {
		raw, _ := io.ReadAll(rErr)
		errDone <- string(raw)
	}()
	rc := fn()
	_ = wOut.Close()
	_ = wErr.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	outText := <-outDone
	errText := <-errDone
	_ = rOut.Close()
	_ = rErr.Close()
	return rc, outText, errText
}

func contractCaptureOutput(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	os.Stderr = w
	defer func() {
		os.Stdout = oldOut
		os.Stderr = oldErr
	}()
	done := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(r)
		done <- string(raw)
	}()
	rc := fn()
	_ = w.Close()
	os.Stdout = oldOut
	os.Stderr = oldErr
	out := <-done
	_ = r.Close()
	return rc, out
}

func contractAssertPrivilegedFlagIsolation(t *testing.T) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "setup.go", nil, 0)
	if err != nil {
		t.Fatalf("parse setup.go: %v", err)
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		ifStmt, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		star, ok := ifStmt.Cond.(*ast.StarExpr)
		if !ok {
			return true
		}
		ident, ok := star.X.(*ast.Ident)
		if !ok || ident.Name != "flagPrivileged" {
			return true
		}
		found = true
		var lit *ast.CompositeLit
		ast.Inspect(ifStmt.Body, func(n ast.Node) bool {
			cl, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if id, ok := cl.Type.(*ast.Ident); ok && id.Name == "privilegedInitOptions" {
				lit = cl
				return false
			}
			return true
		})
		if lit == nil {
			t.Fatal("privileged branch must construct privilegedInitOptions")
		}
		if len(lit.Elts) != 4 {
			t.Fatalf("privilegedInitOptions must declare exactly 4 fields, got %d", len(lit.Elts))
		}
		wantKeys := map[string]bool{"User": true, "SSHPubKey": true, "SkipXCUITest": true, "SkipPower": true}
		allowedIdents := map[string]bool{
			"strings": true, "TrimSpace": true, "ExpandHome": true,
			"flagUser": true, "flagSSHPubKey": true, "flagSkipXCUI": true, "flagSkipPower": true,
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				t.Fatalf("unexpected privilegedInitOptions element %T", elt)
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || !wantKeys[key.Name] {
				t.Fatalf("unexpected privilegedInitOptions field %v", kv.Key)
			}
			ast.Inspect(kv.Value, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if !allowedIdents[id.Name] {
					t.Fatalf("privileged field %s must only reference explicit CLI flags, found %q", key.Name, id.Name)
				}
				return true
			})
		}
		return false
	})
	if !found {
		t.Fatal("privileged branch not found in RunInit")
	}
}

func TestContractPrivilegedInitIgnoresConfigAndEnv(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	cfgDir := filepath.Join(home, ".config", "aquarun")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.json")
	cfgKey := filepath.Join(dir, "cfgevil_key")
	cfgRoot := filepath.Join(dir, "cfgevil_root")
	origCfg := []byte(`{"user":"cfgevil","ssh_key":"` + cfgKey + `","shared_root":"` + cfgRoot + `","timeout":60}`)
	if err := os.WriteFile(cfgPath, origCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	envKey := filepath.Join(dir, "envevil_key")
	envRoot := filepath.Join(dir, "envevil_root")
	t.Setenv("HOME", home)
	t.Setenv("AQUARUN_USER", "envevil")
	t.Setenv("AQUARUN_SSH_KEY", envKey)
	t.Setenv("AQUARUN_SHARED_ROOT", envRoot)

	rc, out := contractCaptureOutput(t, func() int {
		return Main([]string{"init", "--privileged", "--config", cfgPath})
	})
	if rc != 2 {
		t.Fatalf("privileged init without root must refuse with exit 2, got %d (%s)", rc, out)
	}
	if runtime.GOOS == "darwin" && os.Geteuid() != 0 && !strings.Contains(out, "--privileged must be run with sudo") {
		t.Fatalf("expected sudo refusal message, got %q", out)
	}
	for _, leaked := range []string{"envevil", "cfgevil"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("privileged init output leaked env/config value %q: %s", leaked, out)
		}
	}
	gotCfg, err := os.ReadFile(cfgPath)
	if err != nil || !bytes.Equal(gotCfg, origCfg) {
		t.Fatalf("privileged init must not rewrite config: %q err=%v", gotCfg, err)
	}
	for _, p := range []string{
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".agents"),
		envKey,
		envRoot,
		cfgKey,
		cfgRoot,
	} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("privileged init must not create %s", p)
		}
	}

	rcDirect, outDirect := contractCaptureOutput(t, func() int {
		return RunPrivilegedInit(privilegedInitOptions{})
	})
	if rcDirect != 2 {
		t.Fatalf("privileged init without explicit --user must return exit 2, got %d (%s)", rcDirect, outDirect)
	}

	contractAssertPrivilegedFlagIsolation(t)
}

func contractInode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		t.Fatalf("no stat_t for %s", path)
	}
	return uint64(st.Ino)
}

func TestContractGUILockIgnoresTmpdirAndRetainsInode(t *testing.T) {
	tmp1 := t.TempDir()
	t.Setenv("TMPDIR", tmp1)
	root := t.TempDir()
	want := filepath.Join(root, "locks", "gui-501.lock")
	if got := GUILockPath(root, 501); got != want {
		t.Fatalf("GUILockPath=%q want %q", got, want)
	}
	if strings.HasPrefix(want, tmp1) {
		t.Fatalf("GUI lock must not live under TMPDIR: %q", want)
	}
	if got := GUILockPath("", 502); got != filepath.Join("/tmp", "aquarun-gui-502.lock") {
		t.Fatalf("empty shared root fallback=%q", got)
	}
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp2 := t.TempDir()
	t.Setenv("TMPDIR", tmp2)
	fallback := GUILockPath(blocker, 54321)
	if fallback != filepath.Join("/tmp", "aquarun-gui-54321.lock") {
		t.Fatalf("fallback path=%q", fallback)
	}
	defer os.Remove(fallback)

	var nilLock *GUILock
	if nilLock.Path() != "" {
		t.Fatal("nil lock Path must be empty")
	}
	if err := nilLock.Release(); err != nil {
		t.Fatalf("nil lock Release must be a no-op: %v", err)
	}

	lock, err := AcquireGUILock(context.Background(), GUILockOptions{SharedRoot: root, User: "e2e", UID: 501})
	if err != nil {
		t.Fatalf("acquire lock: %v", err)
	}
	path := lock.Path()
	if path != want {
		t.Fatalf("lock path=%q want %q", path, want)
	}
	ino1 := contractInode(t, path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var meta GUILockMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("parse lock meta: %v", err)
	}
	if meta.PID != os.Getpid() || meta.User != "e2e" || meta.UID != 501 || meta.AcquiredAt == "" {
		t.Fatalf("unexpected lock meta: %+v", meta)
	}
	if strings.Contains(string(raw), "command") || strings.Contains(string(raw), "args") {
		t.Fatalf("lock meta must not record command arguments: %s", raw)
	}

	var status bytes.Buffer
	if second, err := AcquireGUILock(context.Background(), GUILockOptions{
		SharedRoot: root, User: "e2e", UID: 501,
		Timeout: 120 * time.Millisecond, PollInterval: 15 * time.Millisecond, StatusWriter: &status,
	}); !errors.Is(err, ErrGUILockTimeout) || second != nil {
		t.Fatalf("expected ErrGUILockTimeout, lock=%v err=%v", second, err)
	}
	if !strings.Contains(status.String(), "gui/501") || !strings.Contains(status.String(), "pid=") {
		t.Fatalf("unexpected queue status %q", status.String())
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("second release must be a no-op: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file must be retained after release: %v", err)
	}
	if ino2 := contractInode(t, path); ino2 != ino1 {
		t.Fatalf("lock inode changed across release: %d -> %d", ino1, ino2)
	}
	reacquired, err := AcquireGUILock(context.Background(), GUILockOptions{SharedRoot: root, User: "e2e", UID: 501})
	if err != nil {
		t.Fatalf("reacquire lock: %v", err)
	}
	if ino3 := contractInode(t, reacquired.Path()); ino3 != ino1 {
		t.Fatalf("lock inode changed across reacquire: %d -> %d", ino1, ino3)
	}
	other, err := AcquireGUILock(context.Background(), GUILockOptions{SharedRoot: root, User: "e2e2", UID: 502})
	if err != nil {
		t.Fatalf("different uid must not block: %v", err)
	}
	_ = other.Release()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	if canceled, err := AcquireGUILock(ctx, GUILockOptions{
		SharedRoot: root, User: "e2e", UID: 501, PollInterval: 10 * time.Millisecond, StatusWriter: io.Discard,
	}); !errors.Is(err, ErrGUILockCanceled) || canceled != nil {
		t.Fatalf("expected ErrGUILockCanceled, lock=%v err=%v", canceled, err)
	}
	if err := reacquired.Release(); err != nil {
		t.Fatalf("release reacquired lock: %v", err)
	}
	for _, tmp := range []string{tmp1, tmp2} {
		entries, err := os.ReadDir(tmp)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("TMPDIR %q must remain untouched by GUI lock, found %v", tmp, entries)
		}
	}
}

func TestContractLoopbackOnlyBoundaries(t *testing.T) {
	sshArgs := SSHBaseArgs("e2e", "/keys/id_e2e_local")
	if len(sshArgs) == 0 || sshArgs[len(sshArgs)-1] != "e2e@127.0.0.1" {
		t.Fatalf("SSHBaseArgs must target loopback last, got %v", sshArgs)
	}
	for _, want := range []string{"BatchMode=yes", "StrictHostKeyChecking=accept-new", "-i", "/keys/id_e2e_local"} {
		if !slices.Contains(sshArgs, want) {
			t.Fatalf("SSHBaseArgs missing %q: %v", want, sshArgs)
		}
	}
	rsyncArgs := BuildRsyncArgs("/src", "/dest", "e2e", "/key", []string{"build"}, nil)
	if rsyncArgs[len(rsyncArgs)-1] != "e2e@127.0.0.1:/dest/" {
		t.Fatalf("rsync destination must be loopback: %v", rsyncArgs)
	}
	joined := strings.Join(rsyncArgs, " ")
	for _, want := range []string{"BatchMode=yes", "StrictHostKeyChecking=accept-new", "127.0.0.1"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("rsync args missing %q: %v", want, rsyncArgs)
		}
	}
	syncBack := BuildSyncBackArgs("/remote/ws", "/local", "artifacts", "e2e", "/key")
	if len(syncBack) < 2 || !strings.Contains(syncBack[len(syncBack)-2], "e2e@127.0.0.1:/remote/ws/artifacts/") {
		t.Fatalf("sync-back source must be loopback: %v", syncBack)
	}

	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	authPath := filepath.Join(sshDir, "authorized_keys")
	otherKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB other@mac"
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, []byte(otherKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := InstallAuthorizedKeyFile(home, testValidEd25519PubKey, 502, 20, nil)
	if err != nil || st != "added" {
		t.Fatalf("install key status=%q err=%v", st, err)
	}
	raw, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), loopbackAuthorizedKeyOption+" "+testValidEd25519PubKey) || !strings.Contains(string(raw), otherKey) {
		t.Fatalf("unexpected authorized_keys: %q", string(raw))
	}
	if info, err := os.Stat(authPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("authorized_keys perm=%v err=%v", info, err)
	}
	if info, err := os.Stat(sshDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf(".ssh perm=%v err=%v", info, err)
	}
	if st, err := InstallAuthorizedKeyFile(home, testValidEd25519PubKey, 502, 20, nil); err != nil || st != "ok" {
		t.Fatalf("second install must be idempotent, got %q err=%v", st, err)
	}

	symHome := t.TempDir()
	if err := os.Mkdir(filepath.Join(symHome, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(symHome, "evil")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(symHome, ".ssh", "authorized_keys")); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallAuthorizedKeyFile(symHome, testValidEd25519PubKey, 502, 20, nil); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked authorized_keys must be refused, got %v", err)
	}

	dirKeyHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirKeyHome, ".ssh", "authorized_keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallAuthorizedKeyFile(dirKeyHome, testValidEd25519PubKey, 502, 20, nil); err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("directory authorized_keys must be refused, got %v", err)
	}

	symSSHHome := t.TempDir()
	realSSH := filepath.Join(symSSHHome, "real-ssh")
	if err := os.Mkdir(realSSH, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSSH, filepath.Join(symSSHHome, ".ssh")); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallAuthorizedKeyFile(symSSHHome, testValidEd25519PubKey, 502, 20, nil); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked .ssh must be refused, got %v", err)
	}

	symHomeDir := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(t.TempDir(), symHomeDir); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallAuthorizedKeyFile(symHomeDir, testValidEd25519PubKey, 502, 20, nil); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("symlinked home must be refused, got %v", err)
	}

	uiHome := "/Users/xd"
	host := newFakeHost(RunnerModeHost, "xd", 501, uiHome)
	uiSeedReadyRunner(t, host, uiHome, "alpha")
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})
	if !strings.HasPrefix(srv.Addr, "127.0.0.1:") {
		t.Fatalf("runner UI must bind loopback only, got %q", srv.Addr)
	}
	if srv.URL != "http://"+srv.Addr {
		t.Fatalf("runner UI URL=%q addr=%q", srv.URL, srv.Addr)
	}
	if len(srv.SessionToken) != 64 || len(srv.CSRFToken) != 64 || srv.SessionToken == srv.CSRFToken {
		t.Fatalf("unexpected tokens: session=%d csrf=%d", len(srv.SessionToken), len(srv.CSRFToken))
	}

	resp, rawBody := uiRequest(t, srv, http.MethodGet, "/", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, rawBody, http.StatusOK)
	for header, want := range map[string]string{
		"Cache-Control":           "no-store",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'",
	} {
		if got := resp.Header.Get(header); got != want {
			t.Fatalf("header %s=%q want %q", header, got, want)
		}
	}
	if !strings.Contains(string(rawBody), srv.CSRFToken) {
		t.Fatal("index page must embed the CSRF token")
	}

	for _, spoof := range []string{"evil.example", "localhost:" + strings.TrimPrefix(srv.Addr, "127.0.0.1:"), "10.0.0.1:8080"} {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = spoof
		req.Header.Set("X-Aquarun-Token", srv.SessionToken)
		res, err := uiNoRedirectClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		uiExpectStatus(t, res, body, http.StatusForbidden)
	}

	for _, hdrs := range []map[string]string{nil, {"X-Aquarun-Token": "wrong"}, {"Cookie": "aquarun_ui_session=wrong"}} {
		resp, rawBody = uiRequest(t, srv, http.MethodGet, "/api/overview", nil, hdrs)
		uiExpectStatus(t, resp, rawBody, http.StatusUnauthorized)
	}

	resp, err = uiNoRedirectClient().Get(srv.TokenURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	uiExpectStatus(t, resp, body, http.StatusFound)
	cookie := resp.Header.Get("Set-Cookie")
	for _, want := range []string{"aquarun_ui_session=" + srv.SessionToken, "Path=/", "HttpOnly", "SameSite=Strict"} {
		if !strings.Contains(cookie, want) {
			t.Fatalf("cookie %q missing %q", cookie, want)
		}
	}

	startPath := "/api/runners/alpha/start"
	badWrites := []map[string]string{
		{"X-Aquarun-Token": srv.SessionToken, "Origin": srv.URL},
		{"X-Aquarun-Token": srv.SessionToken, "Origin": srv.URL, "X-Aquarun-CSRF": "bogus"},
		{"X-Aquarun-Token": srv.SessionToken, "Origin": "http://evil.example", "X-Aquarun-CSRF": srv.CSRFToken},
	}
	for _, hdrs := range badWrites {
		resp, rawBody = uiRequest(t, srv, http.MethodPost, startPath, map[string]any{}, hdrs)
		uiExpectStatus(t, resp, rawBody, http.StatusForbidden)
	}
	if len(host.bootstrapped) != 0 {
		t.Fatal("rejected UI writes must not mutate host state")
	}
	resp, rawBody = uiRequest(t, srv, http.MethodPost, startPath, map[string]any{}, uiWriteHeaders(srv))
	uiExpectStatus(t, resp, rawBody, http.StatusOK)
	var rec RunnerReceipt
	uiDecode(t, rawBody, &rec)
	if !rec.OK || rec.Actor != "ui" {
		t.Fatalf("unexpected UI receipt: %+v", rec)
	}
	noOrigin := map[string]string{"X-Aquarun-Token": srv.SessionToken, "X-Aquarun-CSRF": srv.CSRFToken}
	resp, rawBody = uiRequest(t, srv, http.MethodPost, "/api/runners/alpha/stop", map[string]any{}, noOrigin)
	uiExpectStatus(t, resp, rawBody, http.StatusOK)

	if _, err := StartRunnerUIServer(RunnerUIOptions{Manager: nil}); err == nil {
		t.Fatal("nil manager must be rejected")
	}
	if _, err := StartRunnerUIServer(RunnerUIOptions{Manager: mgr, Port: 70000}); err == nil {
		t.Fatal("invalid port must be rejected")
	}
	if _, err := ParseGitHubRunnerURL("http://github.com/acme/demo"); err == nil {
		t.Fatal("non-loopback http URL must be rejected")
	}
	for _, rawURL := range []string{"http://127.0.0.1:8080/acme/demo", "http://localhost:8080/acme/demo", "http://[::1]:8080/acme/demo"} {
		target, err := ParseGitHubRunnerURL(rawURL)
		if err != nil {
			t.Fatalf("loopback http URL %q must be accepted: %v", rawURL, err)
		}
		if target.Scheme != "http" || target.Kind != "repo" {
			t.Fatalf("unexpected loopback target for %q: %+v", rawURL, target)
		}
	}
}

func TestContractAutoModeNeverSilentlyHijacksForeground(t *testing.T) {
	if DefaultUnavailableExitCode != 75 {
		t.Fatalf("DefaultUnavailableExitCode=%d want 75", DefaultUnavailableExitCode)
	}
	offline := func() (int, []string, error) {
		return 0, nil, errors.New("user \"e2e\" has no active GUI session.\nRun 'aquarun connect'")
	}
	online := func() (int, []string, error) {
		return 502, []string{"warn"}, nil
	}
	cases := []struct {
		name       string
		goos       string
		configured bool
		check      func() (int, []string, error)
		fallback   bool
		wantMode   string
		wantUID    int
	}{
		{"darwin configured online", "darwin", true, online, false, "offscreen", 502},
		{"darwin configured offline refuses", "darwin", true, offline, false, "unavailable", 0},
		{"darwin offline fallback requires explicit opt-in", "darwin", true, offline, true, "foreground", 0},
		{"darwin unconfigured stays foreground", "darwin", false, offline, false, "foreground", 0},
		{"non-darwin stays foreground", "linux", true, offline, false, "foreground", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision, warnings := ResolveAutoMode(tc.goos, tc.configured, tc.check, tc.fallback)
			if decision.Mode != tc.wantMode || decision.UID != tc.wantUID {
				t.Fatalf("decision=%+v want mode=%s uid=%d", decision, tc.wantMode, tc.wantUID)
			}
			if decision.Reason == "" {
				t.Fatal("decision reason must not be empty")
			}
			if tc.goos == "darwin" && tc.configured && tc.wantMode == "offscreen" {
				if len(warnings) != 1 || warnings[0] != "warn" {
					t.Fatalf("expected warnings passthrough, got %v", warnings)
				}
			}
		})
	}

	dir := t.TempDir()
	missingCfg := filepath.Join(dir, "missing.json")
	if HasExplicitConfig(missingCfg, "", "") {
		t.Fatal("missing config with no env/flag user must be unconfigured")
	}
	if !HasExplicitConfig(missingCfg, "e2e", "") {
		t.Fatal("env user must count as explicit config")
	}
	if !HasExplicitConfig(missingCfg, "", "e2e") {
		t.Fatal("flag user must count as explicit config")
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"user":"aquarun_missing_user_xyz","shared_root":"/tmp/aquarun-test-root","timeout":5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !HasExplicitConfig(cfgPath, "", "") {
		t.Fatal("existing config file must count as explicit config")
	}

	ghOut := filepath.Join(dir, "github_output")
	if err := os.WriteFile(ghOut, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AQUARUN_USER", "")
	t.Setenv("AQUARUN_SSH_KEY", "")
	t.Setenv("AQUARUN_SHARED_ROOT", "")
	t.Setenv("AQUARUN_MEMORY_ADMISSION", "")
	t.Setenv("GITHUB_OUTPUT", ghOut)
	origReadMemoryPressure := readMemoryPressureFn
	readMemoryPressureFn = func() (MemoryPressureSnapshot, error) {
		return MemoryPressureSnapshot{Level: MemoryPressureNormal, Label: "normal"}, nil
	}
	t.Cleanup(func() { readMemoryPressureFn = origReadMemoryPressure })

	rc := RunAuto([]string{"--config", missingCfg, "--", "/bin/sh", "-c", "exit 0"})
	if rc != 0 {
		t.Fatalf("unconfigured auto must run foreground and succeed, got %d", rc)
	}
	rawOut, _ := os.ReadFile(ghOut)
	if !strings.Contains(string(rawOut), "mode=foreground") {
		t.Fatalf("expected mode=foreground in GITHUB_OUTPUT, got %q", string(rawOut))
	}

	if runtime.GOOS == "darwin" {
		if err := os.WriteFile(ghOut, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		rc = RunAuto([]string{"--config", cfgPath, "--", "/bin/sh", "-c", "exit 0"})
		if rc != DefaultUnavailableExitCode {
			t.Fatalf("configured offline host must refuse foreground with exit %d, got %d", DefaultUnavailableExitCode, rc)
		}
		rawOut, _ = os.ReadFile(ghOut)
		if !strings.Contains(string(rawOut), "mode=unavailable") {
			t.Fatalf("expected mode=unavailable in GITHUB_OUTPUT, got %q", string(rawOut))
		}

		if err := os.WriteFile(ghOut, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		rc = RunAuto([]string{"--config", cfgPath, "--unavailable-exit", "42", "--", "/bin/sh", "-c", "exit 0"})
		if rc != 42 {
			t.Fatalf("custom unavailable exit must be honored, got %d", rc)
		}

		if err := os.WriteFile(ghOut, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		rc = RunAuto([]string{"--config", cfgPath, "--fallback-foreground", "--", "/bin/sh", "-c", "exit 0"})
		if rc != 0 {
			t.Fatalf("explicit fallback-foreground must run foreground, got %d", rc)
		}
		rawOut, _ = os.ReadFile(ghOut)
		if !strings.Contains(string(rawOut), "mode=foreground") {
			t.Fatalf("expected mode=foreground with explicit fallback, got %q", string(rawOut))
		}
	}
}

func TestContractRunnerAuditRedactsSecretsAndCapsRing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit", "runner-events.jsonl")
	if err := AppendRunnerEvent("   ", RunnerEvent{Action: "add"}); err == nil {
		t.Fatal("empty event path must fail")
	}
	secretToken := "ghp_" + strings.Repeat("A", 36)
	patToken := "github_pat_" + strings.Repeat("B", 24)
	ev := RunnerEvent{
		Actor:           "token=" + secretToken,
		Action:          "add",
		RunnerID:        "demo",
		Mode:            "host",
		User:            "e2e",
		Status:          "ok password=hunter2",
		Message:         "failed " + secretToken + " " + patToken + " api_key=abc123 AQUARUN_RUNNER_TOKEN=supersecret",
		RollbackCommand: "aquarun runner remove demo --token " + secretToken,
		Changes: []RunnerChange{{
			Kind:    "file",
			Action:  "write",
			Target:  "https://example.invalid/?token=leakme",
			Summary: "password=topsecret",
		}},
	}
	if err := AppendRunnerEvent(path, ev); err != nil {
		t.Fatalf("append event: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("audit log perm=%o want 0600", perm)
	}
	if dirInfo, err := os.Stat(filepath.Dir(path)); err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("audit dir perm=%v err=%v", dirInfo, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, secret := range []string{secretToken, patToken, "hunter2", "abc123", "supersecret", "leakme", "topsecret"} {
		if strings.Contains(text, secret) {
			t.Fatalf("audit log leaked secret %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, "[REDACTED]") {
		t.Fatalf("audit log missing redaction marker: %s", text)
	}
	events, err := ReadRunnerEvents(path, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("read events len=%d err=%v", len(events), err)
	}
	if events[0].Time == "" {
		t.Fatal("append must fill missing timestamp")
	}
	if _, err := time.Parse(time.RFC3339, events[0].Time); err != nil {
		t.Fatalf("timestamp %q is not RFC3339: %v", events[0].Time, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "runner-events.jsonl" {
		t.Fatalf("unexpected leftover temp files: %v", entries)
	}

	for i := 1; i <= RunnerEventLimit+7; i++ {
		if err := AppendRunnerEvent(path, RunnerEvent{
			Time:     "2026-01-02T03:04:05Z",
			Actor:    "tester",
			Action:   "add",
			RunnerID: fmt.Sprintf("r%d", i),
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	all, err := ReadRunnerEvents(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != RunnerEventLimit {
		t.Fatalf("ring cap=%d want %d", len(all), RunnerEventLimit)
	}
	if all[0].RunnerID != fmt.Sprintf("r%d", 7+1) || all[len(all)-1].RunnerID != fmt.Sprintf("r%d", RunnerEventLimit+7) {
		t.Fatalf("unexpected ring window: first=%q last=%q", all[0].RunnerID, all[len(all)-1].RunnerID)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(raw), "\n"); lines != RunnerEventLimit {
		t.Fatalf("expected %d JSONL lines, got %d", RunnerEventLimit, lines)
	}
	entries, err = os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected temp artifacts after rewrite: %v err=%v", entries, err)
	}
	tail, err := ReadRunnerEvents(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail) != 3 || tail[0].RunnerID != fmt.Sprintf("r%d", RunnerEventLimit+5) || tail[2].RunnerID != fmt.Sprintf("r%d", RunnerEventLimit+7) {
		t.Fatalf("unexpected tail window: %+v", tail)
	}
	if missing, err := ReadRunnerEvents(filepath.Join(dir, "missing.jsonl"), 10); err != nil || len(missing) != 0 {
		t.Fatalf("missing file must yield empty events, got %v err=%v", missing, err)
	}
	badPath := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(badPath, []byte("not-json\n"+`{"action":"add","runner_id":"ok"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := ReadRunnerEvents(badPath, 0)
	if err != nil || len(parsed) != 1 || parsed[0].RunnerID != "ok" {
		t.Fatalf("malformed lines must be skipped, got %+v err=%v", parsed, err)
	}
}

func TestContractValidationBoundaries(t *testing.T) {
	for _, user := range []string{"e2e", "ui_test", "runner-1", "test.bot", "a.b-c_d", strings.Repeat("a", 31)} {
		if err := ValidateUsername(user); err != nil {
			t.Fatalf("ValidateUsername(%q) unexpected error: %v", user, err)
		}
	}
	for _, user := range []string{
		"", "root", "daemon", "nobody", "_www", "_spotlight", "Admin", "E2E",
		"e2e user", "../etc", "1bot", "a/b", "a@b", strings.Repeat("a", 32), "a\n", "-abc",
	} {
		if err := ValidateUsername(user); err == nil {
			t.Fatalf("ValidateUsername(%q) must fail", user)
		}
	}
	if err := ValidatePrivilegedTargetUID("e2e", 500, "alice"); err != nil {
		t.Fatalf("uid 500 must be allowed: %v", err)
	}
	if err := ValidatePrivilegedTargetUID("e2e", 501, ""); err != nil {
		t.Fatalf("empty SUDO_USER must be allowed: %v", err)
	}
	for _, tc := range []struct {
		user string
		uid  int
		sudo string
	}{
		{"alice", 501, "alice"},
		{"e2e", 499, "alice"},
		{"e2e", 0, ""},
	} {
		if err := ValidatePrivilegedTargetUID(tc.user, tc.uid, tc.sudo); err == nil {
			t.Fatalf("ValidatePrivilegedTargetUID(%q, %d, %q) must fail", tc.user, tc.uid, tc.sudo)
		}
	}

	home := "/Users/e2e"
	for _, dir := range []string{
		"/Users/e2e/.local/share/aquarun/runners/demo",
		"/opt/aquarun/runners/demo",
		"/Users/e2e/runner",
	} {
		if err := ValidateRunnerDir(dir, home); err != nil {
			t.Fatalf("ValidateRunnerDir(%q) unexpected error: %v", dir, err)
		}
	}
	for _, dir := range []string{
		"", "   ", "relative/path", "/", "/Users", "/System", "/Applications", "/Library",
		"/tmp", "/var", "/private/tmp", "/private/var", "/private/etc",
		home, "/Users/other", "/Users/e2e/../other", "/opt", "/Users/e2e/runner/..",
		"/Users/e2e/runner\x00evil",
	} {
		if err := ValidateRunnerDir(dir, home); err == nil {
			t.Fatalf("ValidateRunnerDir(%q) must fail", dir)
		}
	}

	for _, id := range []string{"a", "my-runner", "a.b_c-1", strings.Repeat("a", 49)} {
		if err := ValidateRunnerID(id); err != nil {
			t.Fatalf("ValidateRunnerID(%q) unexpected error: %v", id, err)
		}
	}
	for _, id := range []string{
		"", "-abc", "ABC", "a/b", `a\b`, "a b", "a\tb", "a\nb", "a..b", "..", ".",
		strings.Repeat("a", 50), "a?b", "a:b", "_abc",
	} {
		if err := ValidateRunnerID(id); err == nil {
			t.Fatalf("ValidateRunnerID(%q) must fail", id)
		}
	}
	for _, raw := range []string{"My Repo!!", "  Foo/Bar  ", "", "...", "a..b", "---abc---", "Owner_1.test", strings.Repeat("A", 120)} {
		got := SanitizeRunnerID(raw)
		if err := ValidateRunnerID(got); err != nil {
			t.Fatalf("SanitizeRunnerID(%q)=%q invalid: %v", raw, got, err)
		}
	}
	if got := SanitizeRunnerID("My Repo!!"); got != "my-repo" {
		t.Fatalf("SanitizeRunnerID=%q want my-repo", got)
	}

	repo, err := ParseGitHubRunnerURL("https://GitHub.com/Owner/Repo.git/")
	if err != nil {
		t.Fatalf("repo parse: %v", err)
	}
	if repo.Kind != "repo" || repo.Host != "github.com" || repo.Owner != "Owner" || repo.Repo != "Repo" ||
		repo.URL != "https://github.com/Owner/Repo" || repo.APIBase != "https://api.github.com" || repo.DefaultID != "repo" {
		t.Fatalf("unexpected repo target: %+v", repo)
	}
	if repo.RegistrationTokenEndpoint() != "https://api.github.com/repos/Owner/Repo/actions/runners/registration-token" ||
		repo.RemoveTokenEndpoint() != "https://api.github.com/repos/Owner/Repo/actions/runners/remove-token" ||
		repo.RunnersListEndpoint() != "https://api.github.com/repos/Owner/Repo/actions/runners?per_page=100" ||
		repo.NewRunnerWebURL() != "https://github.com/Owner/Repo/settings/actions/runners/new" {
		t.Fatalf("unexpected repo endpoints: %+v", repo)
	}
	org, err := ParseGitHubRunnerURL("https://github.com/MyOrg")
	if err != nil || org.Kind != "org" || org.Owner != "MyOrg" || org.DefaultID != "myorg" ||
		org.RegistrationTokenEndpoint() != "https://api.github.com/orgs/MyOrg/actions/runners/registration-token" {
		t.Fatalf("unexpected org target: %+v err=%v", org, err)
	}
	ent, err := ParseGitHubRunnerURL("https://github.com/enterprises/acme")
	if err != nil || ent.Kind != "enterprise" || ent.Enterprise != "acme" || ent.DefaultID != "acme" ||
		ent.RemoveTokenEndpoint() != "https://api.github.com/enterprises/acme/actions/runners/remove-token" {
		t.Fatalf("unexpected enterprise target: %+v err=%v", ent, err)
	}
	ghes, err := ParseGitHubRunnerURL("https://ghe.example.com/acme/demo")
	if err != nil || ghes.APIBase != "https://ghe.example.com/api/v3" || ghes.URL != "https://ghe.example.com/acme/demo" ||
		ghes.RegistrationTokenEndpoint() != "https://ghe.example.com/api/v3/repos/acme/demo/actions/runners/registration-token" {
		t.Fatalf("unexpected GHES target: %+v err=%v", ghes, err)
	}
	for _, raw := range []string{
		"", "github.com/a/b", "ftp://github.com/a/b", "http://github.com/a/b",
		"https://github.com", "https://github.com/a/b/c", "https://github.com/a/b?x=1",
		"https://github.com/a/b#frag", "https://github.com/a/..", "https://github.com/a//b",
		"https://user:pass@github.com/a/b", "https://github.com/enterprises",
		"https://github.com/a/re po", "https://github.com/" + strings.Repeat("a", 101) + "/b",
		"https://github.com/enterprises/", "https://bad_host.com/a/b", "https://-bad.com/a/b",
		"https://github.com/a/./b",
	} {
		if got, err := ParseGitHubRunnerURL(raw); err == nil {
			t.Fatalf("ParseGitHubRunnerURL(%q) must fail, got %+v", raw, got)
		}
	}
	if _, err := ParseGitHubRunnerURL("https://user:secretpass@github.com/a/b"); err == nil || strings.Contains(err.Error(), "secretpass") {
		t.Fatalf("credentials must be redacted in errors, got %v", err)
	}
	for raw, want := range map[string]string{
		"git@github.com:acme/demo.git":             "https://github.com/acme/demo",
		"acme/demo":                                "https://github.com/acme/demo",
		"ssh://git@github.com/acme/demo":           "https://github.com/acme/demo",
		"https://ghe.example.com/enterprises/acme": "https://ghe.example.com/enterprises/acme",
	} {
		got, err := NormalizeRunnerTargetInput(raw)
		if err != nil || got != want {
			t.Fatalf("NormalizeRunnerTargetInput(%q)=%q err=%v want %q", raw, got, err, want)
		}
	}
	if _, err := NormalizeRunnerTargetInput("https://user:secret@github.com/acme/demo"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("normalize must redact credentials, got %v", err)
	}

	dir := "/Users/xd/runner"
	for _, cmd := range []string{
		"/Users/xd/runner/bin/Runner.Worker",
		`"/Users/xd/runner"`,
		"--work=/Users/xd/runner/_work",
		"(--config /Users/xd/runner/config.sh)",
		"/Users/xd/runner",
		"env FOO=/Users/xd/runner; echo",
	} {
		if !commandReferencesRunnerDir(cmd, dir) {
			t.Fatalf("commandReferencesRunnerDir(%q, %q) must be true", cmd, dir)
		}
	}
	for _, cmd := range []string{
		"/Users/xd/runner-2/bin/Runner.Worker",
		"/Users/xd/runner2/bin/Runner.Worker",
		"/Users/xd/runner.bak/bin/Runner.Worker",
		"/Users/xd/runnerfoo",
		"/Users/xd/other/bin/Runner.Worker",
		"",
	} {
		if commandReferencesRunnerDir(cmd, dir) {
			t.Fatalf("commandReferencesRunnerDir(%q, %q) must be false", cmd, dir)
		}
	}
	for _, badDir := range []string{"", ".", "/", "   "} {
		if commandReferencesRunnerDir("/Users/xd/runner/bin/Runner.Worker", badDir) {
			t.Fatalf("commandReferencesRunnerDir must reject dir %q", badDir)
		}
	}
	psOutput := strings.Join([]string{
		"101 /Users/xd/runner-2/bin/Runner.Worker run",
		"202 /Users/xd/runner/bin/Runner.Worker run",
	}, "\n")
	if pid, busy := parseBusyWorkerPS(psOutput, dir); !busy || pid != 202 {
		t.Fatalf("parseBusyWorkerPS=%d,%v want 202,true", pid, busy)
	}
	if pid, busy := parseBusyWorkerPS("101 /Users/xd/runner-2/bin/Runner.Worker", dir); busy || pid != 0 {
		t.Fatalf("sibling runner must not be reported busy, got %d,%v", pid, busy)
	}
}

func TestContractRunnerPlistDefaults(t *testing.T) {
	clearPassthroughEnv(t)
	home := t.TempDir()
	runnerDir := filepath.Join(home, ".local", "share", "aquarun", "runners", "demo")
	minimal := RunnerPlistSpec{ID: "demo", RunnerDir: runnerDir, HomeDir: home}
	plist := BuildRunnerLaunchAgentPlist(minimal)
	if !bytes.Equal(plist, BuildRunnerLaunchAgentPlist(minimal)) {
		t.Fatal("plist output must be deterministic")
	}
	parsed, err := parsePlistXML(plist)
	if err != nil {
		t.Fatalf("parse plist: %v\n%s", err, plist)
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		t.Fatalf("plist root is %T", parsed)
	}
	if dict["Label"] != "local.aquarun.runner.demo" {
		t.Fatalf("default label=%v", dict["Label"])
	}
	if dict["LimitLoadToSessionType"] != RunnerSessionAqua {
		t.Fatalf("default session type=%v", dict["LimitLoadToSessionType"])
	}
	if dict["ProcessType"] != "Interactive" {
		t.Fatalf("ProcessType=%v", dict["ProcessType"])
	}
	if dict["WorkingDirectory"] != runnerDir {
		t.Fatalf("WorkingDirectory=%v", dict["WorkingDirectory"])
	}
	prog, ok := dict["ProgramArguments"].([]any)
	if !ok || len(prog) != 1 || prog[0] != filepath.Join(runnerDir, "runsvc.sh") {
		t.Fatalf("default ProgramArguments=%v", dict["ProgramArguments"])
	}
	if dict["RunAtLoad"] != true {
		t.Fatalf("RunAtLoad=%v", dict["RunAtLoad"])
	}
	keepAlive, ok := dict["KeepAlive"].(map[string]any)
	if !ok || keepAlive["SuccessfulExit"] != false {
		t.Fatalf("KeepAlive=%v", dict["KeepAlive"])
	}
	if dict["ThrottleInterval"] != int64(10) || dict["ExitTimeOut"] != int64(120) {
		t.Fatalf("unexpected intervals: %v / %v", dict["ThrottleInterval"], dict["ExitTimeOut"])
	}
	defaultLog := filepath.Join(runnerDir, "_diag", "aquarun-launchd.log")
	if dict["StandardOutPath"] != defaultLog || dict["StandardErrorPath"] != defaultLog {
		t.Fatalf("default log paths: %v / %v", dict["StandardOutPath"], dict["StandardErrorPath"])
	}
	env, ok := dict["EnvironmentVariables"].(map[string]any)
	if !ok {
		t.Fatalf("EnvironmentVariables missing: %v", dict["EnvironmentVariables"])
	}
	if env["HOME"] != home || env["LANG"] != "en_US.UTF-8" || env["LC_ALL"] != "en_US.UTF-8" {
		t.Fatalf("unexpected default env: %v", env)
	}
	pathValue, _ := env["PATH"].(string)
	for _, want := range []string{"/opt/homebrew/bin", "/usr/bin", "/bin"} {
		if !strings.Contains(pathValue, want) {
			t.Fatalf("PATH %q missing %q", pathValue, want)
		}
	}
	if _, hasTmp := env["TMPDIR"]; hasTmp {
		t.Fatalf("default plist must not inject isolation env keys: %v", env)
	}

	custom := BuildRunnerLaunchAgentPlist(RunnerPlistSpec{
		ID:               "demo",
		Label:            "custom.label.demo",
		RunnerDir:        runnerDir,
		HomeDir:          home,
		SessionType:      "background",
		ExtraPaths:       []string{"/opt/custom/bin", "~/tools/bin"},
		LogPath:          "/var/log/custom.log",
		ProgramArguments: []string{"/bin/sh", "-c", "exec run"},
		Env: map[string]string{
			"ZZZ":      "last",
			"AAA":      "first",
			"XML":      "<x&y>",
			"NUL":      "a\x00b",
			"BAD\nKEY": "ignored",
			"":         "ignored",
		},
	})
	customParsed, err := parsePlistXML(custom)
	if err != nil {
		t.Fatalf("parse custom plist: %v", err)
	}
	customDict := customParsed.(map[string]any)
	if customDict["Label"] != "custom.label.demo" {
		t.Fatalf("custom label=%v", customDict["Label"])
	}
	if customDict["LimitLoadToSessionType"] != RunnerSessionBackground {
		t.Fatalf("background session type=%v", customDict["LimitLoadToSessionType"])
	}
	if customDict["StandardOutPath"] != "/var/log/custom.log" || customDict["StandardErrorPath"] != "/var/log/custom.log" {
		t.Fatalf("custom log paths: %v / %v", customDict["StandardOutPath"], customDict["StandardErrorPath"])
	}
	customProg := customDict["ProgramArguments"].([]any)
	if len(customProg) != 3 || customProg[0] != "/bin/sh" || customProg[2] != "exec run" {
		t.Fatalf("custom ProgramArguments=%v", customProg)
	}
	customEnv := customDict["EnvironmentVariables"].(map[string]any)
	if customEnv["ZZZ"] != "last" || customEnv["AAA"] != "first" || customEnv["XML"] != "<x&y>" || customEnv["NUL"] != "ab" {
		t.Fatalf("unexpected custom env: %v", customEnv)
	}
	if _, exists := customEnv["BAD\nKEY"]; exists {
		t.Fatal("invalid env key with newline must be skipped")
	}
	rawCustom := string(custom)
	idxAAA := strings.Index(rawCustom, "<key>AAA</key>")
	idxHOME := strings.Index(rawCustom, "<key>HOME</key>")
	idxZZZ := strings.Index(rawCustom, "<key>ZZZ</key>")
	if idxAAA < 0 || idxHOME < 0 || idxZZZ < 0 || !(idxAAA < idxHOME && idxHOME < idxZZZ) {
		t.Fatalf("env keys not sorted: AAA=%d HOME=%d ZZZ=%d", idxAAA, idxHOME, idxZZZ)
	}
	if !strings.Contains(rawCustom, "&lt;x&amp;y&gt;") {
		t.Fatalf("XML value not escaped: %s", rawCustom)
	}
	if strings.Contains(rawCustom, "\x00") {
		t.Fatal("plist must not contain NUL bytes")
	}
	if got := BuildRunnerLaunchAgentPlist(RunnerPlistSpec{ID: "x", RunnerDir: runnerDir, SessionType: "Aqua"}); !strings.Contains(string(got), "<string>Aqua</string>") {
		t.Fatal("explicit Aqua session type not preserved")
	}
	if got := BuildRunnerLaunchAgentPlist(RunnerPlistSpec{ID: "x", RunnerDir: runnerDir, SessionType: "weird"}); !strings.Contains(string(got), "<string>Aqua</string>") {
		t.Fatal("unknown session type must normalize to Aqua")
	}

	notLoaded := ParseLaunchctlPrint("Could not find service \"local.aquarun.runner.demo\" in domain")
	if notLoaded.Loaded || notLoaded.Running() {
		t.Fatalf("not-loaded status=%+v", notLoaded)
	}
	running := ParseLaunchctlPrint("gui/501/local.aquarun.runner.demo = {\n\tstate = running\n\tpid = 4242\n\tlast exit code = (never exited)\n}")
	if !running.Loaded || !running.Running() || running.PID != 4242 || running.State != "running" || running.HasLastExit {
		t.Fatalf("running status=%+v", running)
	}
	exited := ParseLaunchctlPrint("program = /bin/true\nlast exit code = 75\n")
	if !exited.Loaded || !exited.HasLastExit || exited.LastExitCode != 75 {
		t.Fatalf("exited status=%+v", exited)
	}
}
