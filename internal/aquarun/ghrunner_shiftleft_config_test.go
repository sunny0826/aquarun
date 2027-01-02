package aquarun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type printFailHost struct {
	*fakeRunnerHost
	failLabel string
	failAfter int
	calls     int
}

func (h *printFailHost) LaunchctlPrint(label string) (LaunchdStatus, error) {
	if label == h.failLabel {
		h.calls++
		if h.calls > h.failAfter {
			return LaunchdStatus{}, errors.New("launchctl print denied")
		}
	}
	return h.fakeRunnerHost.LaunchctlPrint(label)
}

func parsePlistDictForTest(t *testing.T, plistBytes []byte) map[string]any {
	t.Helper()
	parsed, err := parsePlistXML(plistBytes)
	if err != nil {
		t.Fatalf("parse plist: %v\n%s", err, string(plistBytes))
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		t.Fatalf("plist root is %T", parsed)
	}
	return dict
}

func parsePlistEnvMapForTest(t *testing.T, plistBytes []byte) map[string]string {
	t.Helper()
	dict := parsePlistDictForTest(t, plistBytes)
	rawEnv, ok := dict["EnvironmentVariables"].(map[string]any)
	if !ok {
		t.Fatalf("plist missing EnvironmentVariables: %+v", dict)
	}
	out := make(map[string]string, len(rawEnv))
	for k, v := range rawEnv {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func splitShellCommandForTest(t *testing.T, cmd string) []string {
	t.Helper()
	var tokens []string
	rest := strings.TrimSpace(cmd)
	for rest != "" {
		tok, next, ok := extractNextShellToken(rest)
		if !ok {
			t.Fatalf("failed to tokenize shell command %q at %q", cmd, rest)
		}
		tokens = append(tokens, tok)
		rest = strings.TrimSpace(next)
	}
	return tokens
}

func hasFlagValuePair(tokens []string, flagName, wantValue string) bool {
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i] == flagName && tokens[i+1] == wantValue {
			return true
		}
	}
	return false
}

func TestShiftLeftRunnerConfigTruthDriftTmpdirRollbackAndRetry(t *testing.T) {
	t.Run("up_reconciles_env_and_extra_paths_across_descriptor_dotenv_and_plist", func(t *testing.T) {
		clearPassthroughEnv(t)
		home := "/Users/e2e"
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		local := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
		tarBytes := makeRunnerTarGz(t)
		gh, _ := newReleaseGitHubForOps(t, tarBytes)
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
			RunnerModeOffscreen: host,
			RunnerModeHost:      local,
		}, gh)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = local
		mgr.AquarunBin = "/usr/local/bin/aquarun"
		mgr.Sleep = func(time.Duration) {}

		dir := RunnerInstallDir(home, "inferyard-64g-arm64")
		staleLockDir := filepath.Join(dir, "_aquarun", "host-lock")
		sharedLockDir := "/Users/Shared/inferyard-host-lock"
		addRec, err := mgr.Add(AddOptions{
			ID:           "inferyard-64g-arm64",
			URL:          "https://github.com/evolocal/inferyard",
			QoS:          RunnerQoSDefault,
			ExtraPaths:   []string{"/opt/homebrew/bin"},
			Env:          map[string]string{"INFERYARD_HOST_LOCK_DIR": staleLockDir},
			TokenOptions: TokenOptions{Token: "reg-tok", Getenv: envLookupNone},
		})
		if err != nil || !addRec.OK {
			t.Fatalf("Add failed: err=%v rec=%+v", err, addRec)
		}
		if err := host.WriteFile(filepath.Join(dir, ".runner"), opsDotRunner("7", "inferyard-64g-arm64", "https://github.com/evolocal/inferyard"), 0o644); err != nil {
			t.Fatal(err)
		}

		upRec, err := mgr.Up(UpOptions{
			URL:           "https://github.com/evolocal/inferyard",
			ID:            "inferyard-64g-arm64",
			Env:           map[string]string{"INFERYARD_HOST_LOCK_DIR": sharedLockDir},
			ExtraPaths:    []string{"/Users/e2e/.local/share/mise/shims"},
			WaitOnlineSec: 0,
		})
		if err != nil || !upRec.OK {
			t.Fatalf("Up env/extra-path reconcile failed: err=%v rec=%+v", err, upRec)
		}

		stored, err := ReadRunnerRecord(host, home, "inferyard-64g-arm64")
		if err != nil {
			t.Fatalf("ReadRunnerRecord: %v", err)
		}
		if stored.Env["INFERYARD_HOST_LOCK_DIR"] != sharedLockDir {
			t.Fatalf("descriptor env not updated: got %q want %q", stored.Env["INFERYARD_HOST_LOCK_DIR"], sharedLockDir)
		}
		plistEnv := parsePlistEnvMapForTest(t, host.files[RunnerPlistPath(home, "inferyard-64g-arm64")])
		if plistEnv["INFERYARD_HOST_LOCK_DIR"] != sharedLockDir {
			t.Fatalf("plist env not updated: got %q want %q", plistEnv["INFERYARD_HOST_LOCK_DIR"], sharedLockDir)
		}
		if !slices.Contains(filepath.SplitList(plistEnv["PATH"]), "/Users/e2e/.local/share/mise/shims") {
			t.Fatalf("plist PATH missing reconciled extra-path: %q", plistEnv["PATH"])
		}
		dotEnv := ParseDotEnv(string(host.files[filepath.Join(dir, ".env")]))
		if dotEnv["INFERYARD_HOST_LOCK_DIR"] != sharedLockDir {
			t.Fatalf(".env not updated with new lock dir: %+v", dotEnv)
		}
		dotPathEntries := filepath.SplitList(strings.TrimSpace(string(host.files[filepath.Join(dir, ".path")])))
		if !slices.Contains(dotPathEntries, "/Users/e2e/.local/share/mise/shims") {
			t.Fatalf(".path missing reconciled extra-path: %v", dotPathEntries)
		}
		rbTokens := splitShellCommandForTest(t, upRec.RollbackCommand)
		if len(rbTokens) < 4 || rbTokens[0] != "aquarun" || rbTokens[1] != "runner" || rbTokens[2] != "up" {
			t.Fatalf("unexpected Up rollback command: %q", upRec.RollbackCommand)
		}
		rbOpts, _, rbErr := parseRunnerUpArgs(rbTokens[3:], mgr.ConfigPath)
		if rbErr != nil || rbOpts.Env["INFERYARD_HOST_LOCK_DIR"] != staleLockDir {
			t.Fatalf("Up config rollback command missing previous env value: err=%v opts=%+v cmd=%q", rbErr, rbOpts, upRec.RollbackCommand)
		}

		unsetRec, err := mgr.Up(UpOptions{
			URL:           "https://github.com/evolocal/inferyard",
			ID:            "inferyard-64g-arm64",
			UnsetEnv:      []string{"INFERYARD_HOST_LOCK_DIR"},
			WaitOnlineSec: 0,
		})
		if err != nil || !unsetRec.OK {
			t.Fatalf("Up --unset-env failed: err=%v rec=%+v", err, unsetRec)
		}
		storedAfterUnset, err := ReadRunnerRecord(host, home, "inferyard-64g-arm64")
		if err != nil {
			t.Fatalf("ReadRunnerRecord after unset: %v", err)
		}
		if _, exists := storedAfterUnset.Env["INFERYARD_HOST_LOCK_DIR"]; exists {
			t.Fatalf("descriptor still contains unset env key: %+v", storedAfterUnset.Env)
		}
		plistAfterUnset := parsePlistEnvMapForTest(t, host.files[RunnerPlistPath(home, "inferyard-64g-arm64")])
		if _, exists := plistAfterUnset["INFERYARD_HOST_LOCK_DIR"]; exists {
			t.Fatalf("plist still contains unset env key: %+v", plistAfterUnset)
		}
		dotEnvAfterUnset := ParseDotEnv(string(host.files[filepath.Join(dir, ".env")]))
		if _, exists := dotEnvAfterUnset["INFERYARD_HOST_LOCK_DIR"]; exists {
			t.Fatalf(".env still contains unset env key: %+v", dotEnvAfterUnset)
		}
		if _, err := mgr.Up(UpOptions{
			URL:      "https://github.com/evolocal/inferyard",
			ID:       "inferyard-64g-arm64",
			Env:      map[string]string{"DUP_KEY": "1"},
			UnsetEnv: []string{"DUP_KEY"},
		}); err == nil {
			t.Fatal("Up must reject key passed to both --env and --unset-env")
		}
		if _, err := mgr.Up(UpOptions{
			URL:             "https://github.com/evolocal/inferyard",
			ID:              "inferyard-64g-arm64",
			ExtraPaths:      []string{"/opt/conflict/bin"},
			UnsetExtraPaths: []string{"/opt/conflict/bin"},
		}); err == nil {
			t.Fatal("Up must reject path passed to both --extra-path and --unset-extra-path")
		}
	})

	t.Run("doctor_detects_dotenv_plist_drift_and_restart_resyncs_with_stable_proxy", func(t *testing.T) {
		clearPassthroughEnv(t)
		t.Setenv("HTTP_PROXY", "http://127.0.0.1:7897")

		home := "/Users/e2e"
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		local := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
		tarBytes := makeRunnerTarGz(t)
		gh, _ := newReleaseGitHubForOps(t, tarBytes)
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
			RunnerModeOffscreen: host,
			RunnerModeHost:      local,
		}, gh)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = local
		mgr.AquarunBin = "/usr/local/bin/aquarun"
		mgr.Sleep = func(time.Duration) {}

		dir := RunnerInstallDir(home, "inferyard-64g-arm64")
		staleLockDir := filepath.Join(dir, "_aquarun", "host-lock")
		addRec, err := mgr.Add(AddOptions{
			ID:           "inferyard-64g-arm64",
			URL:          "https://github.com/evolocal/inferyard",
			Env:          map[string]string{"INFERYARD_HOST_LOCK_DIR": staleLockDir},
			TokenOptions: TokenOptions{Token: "reg-tok", Getenv: envLookupNone},
		})
		if err != nil || !addRec.OK {
			t.Fatalf("Add failed: err=%v rec=%+v", err, addRec)
		}
		if err := host.WriteFile(filepath.Join(dir, ".runner"), opsDotRunner("7", "inferyard-64g-arm64", "https://github.com/evolocal/inferyard"), 0o644); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HTTP_PROXY", "")

		envPath := filepath.Join(dir, ".env")
		if err := host.WriteFile(envPath, []byte(RemoveDotEnvKeys(string(host.files[envPath]), []string{"INFERYARD_HOST_LOCK_DIR"})), 0o600); err != nil {
			t.Fatal(err)
		}

		report, err := mgr.Doctor()
		if err != nil {
			t.Fatalf("Doctor failed: %v", err)
		}
		chk := findDoctorCheck(report.Checks, "Runner config sync")
		if chk == nil || chk.Status != "WARN" || !strings.Contains(chk.Detail, "INFERYARD_HOST_LOCK_DIR") {
			t.Fatalf("Doctor must flag .env/plist/descriptor drift for INFERYARD_HOST_LOCK_DIR: %+v", report.Checks)
		}

		restartRec, err := mgr.Restart("inferyard-64g-arm64", false, 0, false, false)
		if err != nil || !restartRec.OK {
			t.Fatalf("Restart failed: err=%v rec=%+v", err, restartRec)
		}
		afterDotEnv := ParseDotEnv(string(host.files[envPath]))
		if afterDotEnv["INFERYARD_HOST_LOCK_DIR"] != staleLockDir {
			t.Fatalf("Restart must resync .env from canonical descriptor so .env and plist never diverge: %+v", afterDotEnv)
		}
		afterPlistEnv := parsePlistEnvMapForTest(t, host.files[RunnerPlistPath(home, "inferyard-64g-arm64")])
		if afterPlistEnv["HTTP_PROXY"] != "http://127.0.0.1:7897" {
			t.Fatalf("Restart in clean shell dropped persisted HTTP_PROXY from plist: %+v", afterPlistEnv)
		}
	})

	t.Run("isolated_tmpdir_fits_macos_unix_socket_sun_path_budget", func(t *testing.T) {
		clearPassthroughEnv(t)
		home := "/Users/e2e"
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		local := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
		tarBytes := makeRunnerTarGz(t)
		gh, _ := newReleaseGitHubForOps(t, tarBytes)
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
			RunnerModeOffscreen: host,
			RunnerModeHost:      local,
		}, gh)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = local
		mgr.AquarunBin = "/usr/local/bin/aquarun"

		addRec, err := mgr.Add(AddOptions{
			ID:           "inferyard-64g-arm64",
			URL:          "https://github.com/evolocal/inferyard",
			TokenOptions: TokenOptions{Token: "reg-tok", Getenv: envLookupNone},
		})
		if err != nil || !addRec.OK {
			t.Fatalf("Add failed: err=%v rec=%+v", err, addRec)
		}
		plistEnv := parsePlistEnvMapForTest(t, host.files[RunnerPlistPath(home, "inferyard-64g-arm64")])
		tmpDir := plistEnv["TMPDIR"]
		if tmpDir == "" {
			t.Fatalf("plist missing TMPDIR: %+v", plistEnv)
		}
		const maxSocketSafeTmpDirLen = 48
		if len(tmpDir) > maxSocketSafeTmpDirLen {
			t.Fatalf("isolated TMPDIR %q length=%d exceeds %d-byte budget for macOS 104-byte Unix socket sun_path", tmpDir, len(tmpDir), maxSocketSafeTmpDirLen)
		}
		simulatedSock := filepath.Join(tmpDir, "TestLocalNodeDaemonLifecycle", "localnode.sock")
		if len(simulatedSock) >= 104 {
			t.Fatalf("unix socket under isolated TMPDIR exceeds 104 bytes: len=%d path=%q", len(simulatedSock), simulatedSock)
		}
		probeRoot, mkErr := os.MkdirTemp("/tmp", "aqsock-")
		if mkErr != nil {
			t.Fatalf("create unique /tmp probe dir: %v", mkErr)
		}
		t.Cleanup(func() { _ = os.RemoveAll(probeRoot) })
		probeSub := filepath.Join(probeRoot, "TestLocalNodeDaemonLifecycle")
		if len(probeRoot) < len(tmpDir) {
			pad := strings.Repeat("x", len(tmpDir)-len(probeRoot)-1)
			if pad != "" {
				probeSub = filepath.Join(probeRoot, pad, "TestLocalNodeDaemonLifecycle")
			}
		}
		if err := os.MkdirAll(probeSub, 0o700); err != nil {
			t.Fatalf("mkdir socket budget probe dir: %v", err)
		}
		probeSock := filepath.Join(probeSub, "localnode.sock")
		if len(probeSock) < len(simulatedSock) {
			t.Fatalf("probe socket %q (len=%d) shorter than simulated socket (len=%d)", probeSock, len(probeSock), len(simulatedSock))
		}
		ln, lErr := net.Listen("unix", probeSock)
		if lErr != nil {
			t.Fatalf("socket bind at simulated budget length %d (%s) failed: %v", len(probeSock), probeSock, lErr)
		}
		_ = ln.Close()
	})

	t.Run("remove_rollback_command_preserves_runner_config_and_redacts_secrets", func(t *testing.T) {
		home := "/Users/xd"
		host := newFakeHost(RunnerModeHost, "xd", 501, home)
		host.runFn = func(cmd string, stdin []byte) ([]byte, error) {
			return []byte("ok"), nil
		}
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
		customDir := "/Users/xd/actions-runner-inferyard"
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:            "inferyard-64g-arm64",
			Dir:           customDir,
			Mode:          RunnerModeHost,
			User:          "xd",
			SessionType:   RunnerSessionAqua,
			QoS:           RunnerQoSUtility,
			MinFreeDiskGB: 40,
			ExtraPaths:    []string{"/opt/homebrew/bin"},
			Env: map[string]string{
				"HTTP_PROXY": "http://127.0.0.1:7897",
				"API_TOKEN":  "ghp_1234567890abcdef1234567890abcdef",
			},
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			configSH:    true,
			dotRunner:   opsDotRunner("7", "inferyard-64g-arm64", "https://github.com/evolocal/inferyard"),
		})

		rec, err := mgr.Remove("inferyard-64g-arm64", RemoveOptions{
			KeepDir:      true,
			TokenOptions: TokenOptions{Token: "remove-tok", Getenv: envLookupNone},
		})
		if err != nil || !rec.OK {
			t.Fatalf("Remove failed: err=%v rec=%+v", err, rec)
		}
		rbTokens := splitShellCommandForTest(t, rec.RollbackCommand)
		if len(rbTokens) < 4 || rbTokens[0] != "aquarun" || rbTokens[1] != "runner" || rbTokens[2] != "add" {
			t.Fatalf("unexpected Remove RollbackCommand prefix: %q", rec.RollbackCommand)
		}
		for _, want := range [][2]string{
			{"--mode", "host"},
			{"--dir", "/Users/xd/actions-runner-inferyard"},
			{"--qos", "utility"},
			{"--min-free-disk-gb", "40"},
			{"--extra-path", "/opt/homebrew/bin"},
			{"--env", "HTTP_PROXY=http://127.0.0.1:7897"},
		} {
			if !hasFlagValuePair(rbTokens[3:], want[0], want[1]) {
				t.Fatalf("Remove RollbackCommand dropped %s %s: %q", want[0], want[1], rec.RollbackCommand)
			}
		}
		if strings.Contains(rec.RollbackCommand, "ghp_1234567890abcdef1234567890abcdef") {
			t.Fatalf("Remove RollbackCommand leaked secret token: %q", rec.RollbackCommand)
		}
	})

	t.Run("github_client_survives_transient_eof_and_gateway_errors", func(t *testing.T) {
		tarBytes := makeRunnerTarGz(t)
		sum := sha256.Sum256(tarBytes)
		digest := hex.EncodeToString(sum[:])

		var releaseCalls atomic.Int32
		var downloadCalls atomic.Int32
		var listCalls atomic.Int32
		var tokenCalls atomic.Int32

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hijackEOF := func() bool {
				hj, ok := w.(http.Hijacker)
				if !ok {
					return false
				}
				conn, _, err := hj.Hijack()
				if err != nil {
					return false
				}
				_ = conn.Close()
				return true
			}
			switch r.URL.Path {
			case "/repos/actions/runner/releases/latest":
				n := releaseCalls.Add(1)
				if n == 1 && hijackEOF() {
					return
				}
				if n == 2 {
					http.Error(w, "bad gateway", http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tag_name": "v2.339.1",
					"assets": []map[string]any{{
						"name":                 "actions-runner-osx-arm64-2.339.1.tar.gz",
						"browser_download_url": srv.URL + "/download/runner.tar.gz",
						"digest":               "sha256:" + digest,
						"size":                 len(tarBytes),
					}},
				})
			case "/download/runner.tar.gz":
				if downloadCalls.Add(1) == 1 && hijackEOF() {
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(tarBytes)
			case "/api/v3/repos/evolocal/inferyard/actions/runners":
				if listCalls.Add(1) == 1 {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"total_count": 1,
					"runners": []map[string]any{{
						"id":     7,
						"name":   "inferyard-64g-arm64",
						"os":     "macOS",
						"status": "online",
						"busy":   false,
					}},
				})
			case "/api/v3/repos/evolocal/inferyard/actions/runners/registration-token":
				if tokenCalls.Add(1) == 1 && hijackEOF() {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": "MINTED_TOK"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		gh := &GitHubClient{
			HTTPClient:            srv.Client(),
			RunnerReleasesAPIBase: srv.URL,
			GHTokenFn:             func(string) (string, error) { return "gh-tok", nil },
			Sleep:                 func(time.Duration) {},
		}
		asset, err := gh.ResolveRunnerRelease("", "arm64")
		if err != nil {
			t.Fatalf("ResolveRunnerRelease failed under transient EOF/502: %v", err)
		}
		if _, data, err := gh.DownloadAndVerifyRunner(t.TempDir(), asset); err != nil || len(data) != len(tarBytes) {
			t.Fatalf("DownloadAndVerifyRunner failed under transient EOF: err=%v len=%d", err, len(data))
		}
		target, err := ParseGitHubRunnerURL(srv.URL + "/evolocal/inferyard")
		if err != nil {
			t.Fatal(err)
		}
		if runners, err := gh.ListRemoteRunners(target, TokenOptions{}); err != nil || len(runners) != 1 {
			t.Fatalf("ListRemoteRunners failed under transient 503: err=%v runners=%+v", err, runners)
		}
		if tok, _, err := gh.ResolveRunnerToken(target, "registration", TokenOptions{Getenv: envLookupNone}); err != nil || tok != "MINTED_TOK" {
			t.Fatalf("ResolveRunnerToken failed under transient EOF: err=%v tok=%q", err, tok)
		}
	})

	t.Run("cli_unset_env_and_short_tmpdir_cleanup", func(t *testing.T) {
		opts, _, err := parseRunnerUpArgs([]string{
			"evolocal/inferyard", "--id", "inferyard-64g-arm64",
			"--env", "A=1", "--unset-env", "B", "--session-type", "Background", "--no-isolate-dirs",
		}, "/tmp/nonexistent-config.json")
		if err != nil {
			t.Fatalf("parseRunnerUpArgs failed: %v", err)
		}
		if len(opts.UnsetEnv) != 1 || opts.UnsetEnv[0] != "B" || !opts.SessionTypeExplicit || !opts.NoIsolateDirsExplicit {
			t.Fatalf("unexpected parsed up options: %+v", opts)
		}
		if _, _, err := parseRunnerUpArgs([]string{
			"evolocal/inferyard", "--env", "DUP=1", "--unset-env", "DUP",
		}, "/tmp/nonexistent-config.json"); err == nil {
			t.Fatal("parseRunnerUpArgs must reject overlapping --env and --unset-env")
		}

		home := "/Users/e2e"
		dir := RunnerInstallDir(home, "inferyard-64g-arm64")
		sockTmp := RunnerSocketSafeTmpDir(home, dir)
		if sockTmp == RunnerIsolatedTmpDir(dir) || len(sockTmp) > MaxRunnerIsolatedTmpDirLen {
			t.Fatalf("expected distinct short socket-safe tmp dir, got %q", sockTmp)
		}
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		local := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
			RunnerModeOffscreen: host,
			RunnerModeHost:      local,
		}, nil)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		seedFakeRunner(t, host, home, RunnerRecord{ID: "inferyard-64g-arm64", Dir: dir, Mode: RunnerModeOffscreen, User: "e2e"}, seedRunnerOptions{createDir: true, createPlist: true})
		if err := EnsureRunnerIsolatedDirsForHome(host, home, dir); err != nil {
			t.Fatal(err)
		}
		host.dirSizes[filepath.Clean(RunnerIsolatedTmpDir(dir))] = 100
		host.dirSizes[filepath.Clean(sockTmp)] = 250
		cleanRec, err := mgr.Clean(CleanOptions{ID: "inferyard-64g-arm64", Work: true})
		if err != nil || !cleanRec.OK || cleanRec.ReleasedBytes != 350 {
			t.Fatalf("Clean --work must reclaim both runner tmp and socket-safe tmp: err=%v rec=%+v", err, cleanRec)
		}
		if !host.hasDir(sockTmp) || host.dirPerms[sockTmp] != 0o700 {
			t.Fatalf("Clean --work must recreate socket-safe tmp dir 0700: hasDir=%t perm=%o", host.hasDir(sockTmp), host.dirPerms[sockTmp])
		}

		t.Setenv("HOME", home)
		var cleanedPaths []string
		hookRec, rc := RunHookComplete(HookCompleteOptions{
			ID:         "inferyard-64g-arm64",
			RunnerDir:  dir,
			SelfPID:    999,
			TargetUID:  502,
			EventsPath: filepath.Join(t.TempDir(), "events.jsonl"),
			ListProcsFn: func(int) ([]HookProcessInfo, error) {
				return nil, nil
			},
			HdiutilInfoFn: func() ([]byte, error) {
				return nil, nil
			},
			CleanTmpFn: func(tmpDir string) (int, error) {
				cleanedPaths = append(cleanedPaths, tmpDir)
				return 1, nil
			},
		})
		if rc != 0 || !hookRec.OK {
			t.Fatalf("RunHookComplete failed: rc=%d rec=%+v", rc, hookRec)
		}
		seenRunnerTmp, seenSockTmp := false, false
		for _, p := range cleanedPaths {
			if p == RunnerIsolatedTmpDir(dir) {
				seenRunnerTmp = true
			}
			if p == sockTmp {
				seenSockTmp = true
			}
		}
		if !seenRunnerTmp || !seenSockTmp {
			t.Fatalf("RunHookComplete must clean both _aquarun/tmp and socket-safe tmp: cleaned=%v", cleanedPaths)
		}
	})

	t.Run("r1_review_regressions_proxy_literal_retry_hook_adopt_path_read_migration", func(t *testing.T) {
		const testHome = "/Users/ci"
		const testURL = "https://github.com/acme/demo"
		newLive := func(t *testing.T) (*RunnerManager, *fakeRunnerHost, string) {
			t.Helper()
			clearPassthroughEnv(t)
			h := newFakeHost(RunnerModeHost, "ci", 501, testHome)
			m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
			m.Sleep = func(time.Duration) {}
			m.FlagMode = RunnerModeHost
			m.WatchdogHost = h
			m.AquarunBin = "/usr/local/bin/aquarun"
			d := RunnerInstallDir(testHome, "demo")
			seedFakeRunner(t, h, testHome, RunnerRecord{ID: "demo", Dir: d, NoJobHooks: true}, seedRunnerOptions{
				createDir:   true,
				createPlist: true,
				configSH:    true,
				dotRunner:   dotRunnerFixture("demo", testURL),
				launchd:     &LaunchdStatus{Loaded: true, PID: 4242, State: "running"},
			})
			return m, h, d
		}

		t.Run("proxy_userinfo_redacted_in_rollback_and_audit", func(t *testing.T) {
			m, h, _ := newLive(t)
			marker := "secret-proxy-pass-999"
			if rec, err := m.Up(UpOptions{URL: testURL, ID: "demo", Env: map[string]string{"HTTPS_PROXY": "http://ci:" + marker + "@proxy.invalid:3128"}}); err != nil || !rec.OK {
				t.Fatalf("Up proxy failed: err=%v rec=%+v", err, rec)
			}
			h.runFn = func(string, []byte) ([]byte, error) { return []byte("ok"), nil }
			rmRec, err := m.Remove("demo", RemoveOptions{TokenOptions: TokenOptions{Token: "rm-tok", Getenv: envLookupNone}})
			if err != nil || !rmRec.OK {
				t.Fatalf("Remove failed: err=%v rec=%+v", err, rmRec)
			}
			auditRaw, err := os.ReadFile(m.EventsPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(rmRec.RollbackCommand, marker) || strings.Contains(string(auditRaw), marker) {
				t.Fatalf("proxy userinfo leaked: rollback=%q audit=%q", rmRec.RollbackCommand, string(auditRaw))
			}
			if !strings.Contains(rmRec.RollbackCommand, "http://[REDACTED]@proxy.invalid:3128") {
				t.Fatalf("expected redacted proxy URL in rollback: %q", rmRec.RollbackCommand)
			}
		})

		t.Run("dotenv_preserves_literal_spaces_for_runner_listener", func(t *testing.T) {
			m, h, d := newLive(t)
			want := "/Users/Shared/Build Locks"
			rec, err := m.Up(UpOptions{URL: testURL, ID: "demo", Env: map[string]string{"LOCK_DIR": want}})
			if err != nil || !rec.OK {
				t.Fatalf("Up spaced env failed: err=%v rec=%+v", err, rec)
			}
			found := false
			for _, line := range strings.Split(string(h.files[d+"/.env"]), "\n") {
				if k, got, ok := strings.Cut(line, "="); ok && k == "LOCK_DIR" {
					found = true
					if got != want {
						t.Fatalf(".env value must be literal without shell quotes: got=%q want=%q", got, want)
					}
				}
			}
			if !found {
				t.Fatalf("missing LOCK_DIR in .env: %q", string(h.files[d+"/.env"]))
			}
		})

		t.Run("failed_bootout_rolls_back_config_so_retry_reloads", func(t *testing.T) {
			m, h, _ := newLive(t)
			h.bootoutErr = errors.New("launchctl unavailable")
			if _, err := m.Up(UpOptions{URL: testURL, ID: "demo", Env: map[string]string{"LOCK_DIR": "/Users/Shared/ci"}}); err == nil {
				t.Fatal("expected bootout failure")
			}
			h.bootoutErr = nil
			rec, err := m.Up(UpOptions{URL: testURL, ID: "demo", Env: map[string]string{"LOCK_DIR": "/Users/Shared/ci"}})
			if err != nil || !rec.OK {
				t.Fatalf("retry Up failed: err=%v rec=%+v", err, rec)
			}
			if len(h.bootstrapped) == 0 {
				t.Fatalf("retry Up skipped reload after failed bootout: rec=%+v", rec)
			}
		})

		t.Run("hook_complete_custom_dir_outside_home_kills_detaches_and_cleans", func(t *testing.T) {
			t.Setenv("HOME", testHome)
			for _, customDir := range []string{
				filepath.Join(t.TempDir(), "custom-installation-outside-home"),
				"/Users/other/.local/share/aquarun/runners/cross-user-custom",
			} {
				tmp := BuildRunnerIsolatedEnvForHome(testHome, customDir, nil, false)["TMPDIR"]
				killed, detached, cleaned := false, false, false
				_, rc := RunHookComplete(HookCompleteOptions{
					ID:         "demo",
					RunnerDir:  customDir,
					SelfPID:    991,
					TargetUID:  501,
					JobTag:     "probe",
					EventsPath: filepath.Join(t.TempDir(), "events"),
					ListProcsFn: func(int) ([]HookProcessInfo, error) {
						return []HookProcessInfo{{UID: 501, PID: 992, CWD: tmp + "/build", Command: "helper"}}, nil
					},
					SignalFn: func(int, syscall.Signal) error {
						killed = true
						return nil
					},
					AliveFn: func(int) bool { return false },
					HdiutilInfoFn: func() ([]byte, error) {
						return []byte(`<plist><dict><key>images</key><array><dict><key>system-entities</key><array><dict><key>mount-point</key><string>` + tmp + `/mount</string></dict></array></dict></array></dict></plist>`), nil
					},
					DetachDMGFn: func(string, bool) error {
						detached = true
						return nil
					},
					CleanTmpFn: func(p string) (int, error) {
						if p == tmp {
							cleaned = true
						}
						return 0, nil
					},
				})
				if rc != 0 || !killed || !detached || !cleaned {
					t.Fatalf("custom dir hook cleanup incomplete for %s: rc=%d killed=%t detached=%t cleaned=%t tmp=%q", customDir, rc, killed, detached, cleaned, tmp)
				}
			}
		})

		t.Run("up_unset_env_applies_during_legacy_adopt", func(t *testing.T) {
			clearPassthroughEnv(t)
			h := newFakeHost(RunnerModeHost, "ci", 501, testHome)
			m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
			m.Sleep = func(time.Duration) {}
			m.FlagMode = RunnerModeHost
			m.WatchdogHost = h
			d := RunnerInstallDir(testHome, "demo")
			seedLegacyRunner(t, h, testHome, legacySeedOptions{
				Dir: d, AgentName: "demo", GitHubURL: testURL, RunsvcInBin: true, Env: "LOCK_DIR=/old\nKEEP_VAR=ok\n",
			})
			rec, err := m.Up(UpOptions{URL: testURL, ID: "demo", UnsetEnv: []string{"LOCK_DIR"}})
			if err != nil || !rec.OK || rec.Runner == nil || !rec.Runner.Adopted {
				t.Fatalf("Up adopt with --unset-env failed: err=%v rec=%+v", err, rec)
			}
			dotEnv := ParseDotEnv(string(h.files[d+"/.env"]))
			if _, ok := dotEnv["LOCK_DIR"]; ok || dotEnv["KEEP_VAR"] != "ok" {
				t.Fatalf("adopt must drop unset key and retain others: %+v", dotEnv)
			}
		})

		t.Run("up_extra_path_rollback_removes_added_path", func(t *testing.T) {
			m, h, d := newLive(t)
			rec, err := m.Up(UpOptions{URL: testURL, ID: "demo", ExtraPaths: []string{"/ci/tools"}})
			if err != nil || !rec.OK {
				t.Fatalf("Up --extra-path failed: err=%v rec=%+v", err, rec)
			}
			args := splitShellCommandForTest(t, rec.RollbackCommand)
			if len(args) < 4 || args[0] != "aquarun" || args[1] != "runner" || args[2] != "up" {
				t.Fatalf("unexpected extra-path rollback command: %q", rec.RollbackCommand)
			}
			opts, _, err := parseRunnerUpArgs(args[3:], m.ConfigPath)
			if err != nil || !slices.Contains(opts.UnsetExtraPaths, "/ci/tools") {
				t.Fatalf("parse rollback args failed or missing unset extra path: err=%v opts=%+v cmd=%q", err, opts, rec.RollbackCommand)
			}
			opts.WaitOnlineSec = 0
			rb, err := m.Up(opts)
			if err != nil || !rb.OK {
				t.Fatalf("replay rollback failed: err=%v rec=%+v", err, rb)
			}
			if slices.Contains(filepath.SplitList(strings.TrimSpace(string(h.files[d+"/.path"]))), "/ci/tools") {
				t.Fatalf(".path still contains rolled-back extra path: %q", string(h.files[d+"/.path"]))
			}
			plistEnv := parsePlistEnvMapForTest(t, h.files[RunnerPlistPath(testHome, "demo")])
			if slices.Contains(filepath.SplitList(plistEnv["PATH"]), "/ci/tools") {
				t.Fatalf("plist PATH still contains rolled-back extra path: %q", plistEnv["PATH"])
			}
		})

		t.Run("transient_dotenv_read_error_fails_closed_without_clobbering", func(t *testing.T) {
			m, h, d := newLive(t)
			if err := h.WriteFile(d+"/.env", []byte("JAVA_HOME=/tools/jdk\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			failPath := d + "/.env"
			failed := false
			h.readFileFn = func(path string) ([]byte, error) {
				if path == failPath && !failed {
					failed = true
					return nil, errors.New("transient read error")
				}
				return h.defaultReadFile(path)
			}
			if rec, err := m.Restart("demo", false, 0, false, false); err == nil || rec.OK {
				t.Fatalf("Restart must fail closed when existing .env cannot be read: err=%v rec=%+v", err, rec)
			}
			if dotEnv := ParseDotEnv(string(h.files[d+"/.env"])); dotEnv["JAVA_HOME"] != "/tools/jdk" {
				t.Fatalf("Restart clobbered .env after read error: %+v", dotEnv)
			}
		})

		t.Run("legacy_plist_passthrough_proxy_migrates_once_and_stays_unsettable", func(t *testing.T) {
			clearPassthroughEnv(t)
			t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
			h := newFakeHost(RunnerModeHost, "ci", 501, testHome)
			m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
			m.Sleep = func(time.Duration) {}
			m.FlagMode = RunnerModeHost
			m.WatchdogHost = h
			d := RunnerInstallDir(testHome, "demo")
			seedFakeRunner(t, h, testHome, RunnerRecord{ID: "demo", Dir: d, NoJobHooks: true}, seedRunnerOptions{
				createDir:   true,
				createPlist: true,
				configSH:    true,
				dotRunner:   dotRunnerFixture("demo", testURL),
				launchd:     &LaunchdStatus{Loaded: true, PID: 4242, State: "running"},
			})
			plistPath := RunnerPlistPath(testHome, "demo")
			if parsePlistEnvMapForTest(t, h.files[plistPath])["HTTPS_PROXY"] == "" {
				t.Fatal("expected initial legacy plist proxy")
			}
			if rec, err := m.Restart("demo", false, 0, false, false); err != nil || !rec.OK {
				t.Fatalf("Restart failed: err=%v rec=%+v", err, rec)
			}
			if got := parsePlistEnvMapForTest(t, h.files[plistPath])["HTTPS_PROXY"]; got != "http://proxy.invalid:3128" {
				t.Fatalf("Restart lost legacy plist HTTPS_PROXY: %q", got)
			}
			if rec, err := m.Up(UpOptions{URL: testURL, ID: "demo", UnsetEnv: []string{"HTTPS_PROXY"}}); err != nil || !rec.OK {
				t.Fatalf("Up --unset-env HTTPS_PROXY failed: err=%v rec=%+v", err, rec)
			}
			if rec, err := m.Restart("demo", false, 0, false, false); err != nil || !rec.OK {
				t.Fatalf("Restart after unset failed: err=%v rec=%+v", err, rec)
			}
			if got := parsePlistEnvMapForTest(t, h.files[plistPath])["HTTPS_PROXY"]; got != "" {
				t.Fatalf("explicitly unset HTTPS_PROXY resurrected on Restart: %q", got)
			}
		})

		t.Run("transient_plist_read_error_fails_closed_preserving_legacy_proxy", func(t *testing.T) {
			clearPassthroughEnv(t)
			t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
			h := newFakeHost(RunnerModeHost, "ci", 501, testHome)
			m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
			m.Sleep = func(time.Duration) {}
			m.FlagMode = RunnerModeHost
			m.WatchdogHost = h
			d := RunnerInstallDir(testHome, "demo")
			seedFakeRunner(t, h, testHome, RunnerRecord{ID: "demo", Dir: d, NoJobHooks: true}, seedRunnerOptions{
				createDir:   true,
				createPlist: true,
				configSH:    true,
				dotRunner:   dotRunnerFixture("demo", testURL),
				launchd:     &LaunchdStatus{Loaded: true, PID: 4242, State: "running"},
			})
			plistPath := RunnerPlistPath(testHome, "demo")
			failed := false
			h.readFileFn = func(path string) ([]byte, error) {
				if path == plistPath && !failed {
					failed = true
					return nil, errors.New("transient read error")
				}
				return h.defaultReadFile(path)
			}
			if rec, err := m.Restart("demo", false, 0, false, false); err == nil || rec.OK {
				t.Fatalf("Restart must fail closed on plist read error: err=%v rec=%+v", err, rec)
			}
			if got := parsePlistEnvMapForTest(t, h.files[plistPath])["HTTPS_PROXY"]; got != "http://proxy.invalid:3128" {
				t.Fatalf("Restart overwrote legacy plist proxy after transient read error: %q", got)
			}
		})

		t.Run("unset_extra_path_rollback_preserves_original_path_order", func(t *testing.T) {
			m, h, d := newLive(t)
			if rec, err := m.Up(UpOptions{URL: testURL, ID: "demo", ExtraPaths: []string{"/ci/shims", "/ci/bin"}}); err != nil || !rec.OK {
				t.Fatalf("initial Up extra-paths failed: err=%v rec=%+v", err, rec)
			}
			beforeDotPath := string(h.files[d+"/.path"])
			rmRec, err := m.Up(UpOptions{URL: testURL, ID: "demo", UnsetExtraPaths: []string{"/ci/shims"}})
			if err != nil || !rmRec.OK {
				t.Fatalf("Up --unset-extra-path failed: err=%v rec=%+v", err, rmRec)
			}
			args := splitShellCommandForTest(t, rmRec.RollbackCommand)
			opts, _, err := parseRunnerUpArgs(args[3:], m.ConfigPath)
			if err != nil {
				t.Fatalf("parse rollback args failed: %v (%q)", err, rmRec.RollbackCommand)
			}
			opts.WaitOnlineSec = 0
			rbRec, err := m.Up(opts)
			if err != nil || !rbRec.OK {
				t.Fatalf("replay rollback failed: err=%v rec=%+v", err, rbRec)
			}
			afterDotPath := string(h.files[d+"/.path"])
			rec, err := ReadRunnerRecord(h, testHome, "demo")
			if err != nil {
				t.Fatal(err)
			}
			plistPathParts := filepath.SplitList(parsePlistEnvMapForTest(t, h.files[RunnerPlistPath(testHome, "demo")])["PATH"])
			if afterDotPath != beforeDotPath || len(plistPathParts) < 2 || !slices.Equal(plistPathParts[:2], []string{"/ci/shims", "/ci/bin"}) || !slices.Equal(rec.ExtraPaths, []string{"/ci/shims", "/ci/bin"}) {
				t.Fatalf("rollback failed to restore PATH precedence: before=%q after=%q record=%v plist=%v", beforeDotPath, afterDotPath, rec.ExtraPaths, plistPathParts)
			}
		})
	})

	t.Run("default_locale_syncs_dotenv_and_plist_while_preserving_explicit_override", func(t *testing.T) {
		const testURL = "https://github.com/acme/demo"
		clearPassthroughEnv(t)
		h := newFakeHost(RunnerModeOffscreen, "e2e", 502, "/Users/e2e")
		local := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
		tarBytes := makeRunnerTarGz(t)
		gh, _ := newReleaseGitHubForOps(t, tarBytes)
		m, _ := newFakeManager(t, map[string]*fakeRunnerHost{
			RunnerModeOffscreen: h,
			RunnerModeHost:      local,
		}, gh)
		m.FlagMode = RunnerModeOffscreen
		m.FlagUser = "e2e"
		m.WatchdogHost = local
		m.AquarunBin = "/usr/local/bin/aquarun"
		m.Sleep = func(time.Duration) {}

		d := RunnerInstallDir("/Users/e2e", "locale-demo")
		h.runFn = func(cmd string, stdin []byte) ([]byte, error) {
			if strings.Contains(cmd, "config.sh") {
				_ = h.WriteFile(filepath.Join(d, ".env"), []byte("LANG=C.UTF-8\n"), 0o600)
			}
			return []byte("ok"), nil
		}
		addRec, err := m.Add(AddOptions{
			ID:           "locale-demo",
			URL:          testURL,
			TokenOptions: TokenOptions{Token: "reg-tok", Getenv: envLookupNone},
		})
		if err != nil || !addRec.OK {
			t.Fatalf("Add failed: err=%v rec=%+v", err, addRec)
		}
		if err := h.WriteFile(filepath.Join(d, ".runner"), opsDotRunner("9", "locale-demo", testURL), 0o644); err != nil {
			t.Fatal(err)
		}

		dotEnv := ParseDotEnv(string(h.files[filepath.Join(d, ".env")]))
		plistEnv := parsePlistEnvMapForTest(t, h.files[RunnerPlistPath("/Users/e2e", "locale-demo")])
		if dotEnv["LANG"] != "en_US.UTF-8" || dotEnv["LC_ALL"] != "en_US.UTF-8" {
			t.Fatalf("Add must overwrite config.sh LANG=C.UTF-8 and sync default locale into .env: %+v", dotEnv)
		}
		if plistEnv["LANG"] != "en_US.UTF-8" || plistEnv["LC_ALL"] != "en_US.UTF-8" {
			t.Fatalf("Add plist locale mismatch: %+v", plistEnv)
		}
		stored, err := ReadRunnerRecord(h, "/Users/e2e", "locale-demo")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := stored.Env["LANG"]; ok {
			t.Fatalf("default LANG must not pollute descriptor env: %+v", stored.Env)
		}
		if _, ok := stored.Env["LC_ALL"]; ok {
			t.Fatalf("default LC_ALL must not pollute descriptor env: %+v", stored.Env)
		}
		if drift := InspectRunnerConfigDrift(h, "/Users/e2e", stored); len(drift) != 0 {
			t.Fatalf("expected zero drift after Add: %v", drift)
		}

		if err := h.WriteFile(filepath.Join(d, ".env"), []byte(MergeDotEnv(string(h.files[filepath.Join(d, ".env")]), map[string]string{"LANG": "C.UTF-8"})), 0o600); err != nil {
			t.Fatal(err)
		}
		reportBefore, err := m.Doctor()
		if err != nil {
			t.Fatal(err)
		}
		chkBefore := findDoctorCheck(reportBefore.Checks, "Runner config sync")
		if chkBefore == nil || chkBefore.Status != "WARN" || !strings.Contains(chkBefore.Detail, "LANG") {
			t.Fatalf("Doctor must warn when .env LANG=C.UTF-8 drifts from plist: %+v", reportBefore.Checks)
		}
		if restartRec, err := m.Restart("locale-demo", false, 0, false, false); err != nil || !restartRec.OK {
			t.Fatalf("Restart failed: err=%v rec=%+v", err, restartRec)
		}
		reportAfter, err := m.Doctor()
		if err != nil {
			t.Fatal(err)
		}
		chkAfter := findDoctorCheck(reportAfter.Checks, "Runner config sync")
		if chkAfter == nil || chkAfter.Status != "PASS" {
			t.Fatalf("Restart must clear .env LANG drift so Doctor passes: %+v", chkAfter)
		}

		if upRec, err := m.Up(UpOptions{
			URL:           testURL,
			ID:            "locale-demo",
			Env:           map[string]string{"LANG": "ja_JP.UTF-8"},
			WaitOnlineSec: 0,
		}); err != nil || !upRec.OK {
			t.Fatalf("Up explicit LANG override failed: err=%v rec=%+v", err, upRec)
		}
		dotEnvOverride := ParseDotEnv(string(h.files[filepath.Join(d, ".env")]))
		plistOverride := parsePlistEnvMapForTest(t, h.files[RunnerPlistPath("/Users/e2e", "locale-demo")])
		if dotEnvOverride["LANG"] != "ja_JP.UTF-8" || plistOverride["LANG"] != "ja_JP.UTF-8" {
			t.Fatalf("explicit LANG override must apply to both .env and plist: dotenv=%+v plist=%+v", dotEnvOverride, plistOverride)
		}
		storedOverride, err := ReadRunnerRecord(h, "/Users/e2e", "locale-demo")
		if err != nil {
			t.Fatal(err)
		}
		if drift := InspectRunnerConfigDrift(h, "/Users/e2e", storedOverride); len(drift) != 0 {
			t.Fatalf("expected zero drift with explicit LANG override: %v", drift)
		}

		if unsetRec, err := m.Up(UpOptions{
			URL:           testURL,
			ID:            "locale-demo",
			UnsetEnv:      []string{"LANG"},
			WaitOnlineSec: 0,
		}); err != nil || !unsetRec.OK {
			t.Fatalf("Up --unset-env LANG failed: err=%v rec=%+v", err, unsetRec)
		}
		dotEnvRestored := ParseDotEnv(string(h.files[filepath.Join(d, ".env")]))
		plistRestored := parsePlistEnvMapForTest(t, h.files[RunnerPlistPath("/Users/e2e", "locale-demo")])
		if dotEnvRestored["LANG"] != "en_US.UTF-8" || plistRestored["LANG"] != "en_US.UTF-8" {
			t.Fatalf("unsetting LANG must restore default en_US.UTF-8 in both .env and plist: dotenv=%+v plist=%+v", dotEnvRestored, plistRestored)
		}
		storedRestored, err := ReadRunnerRecord(h, "/Users/e2e", "locale-demo")
		if err != nil {
			t.Fatal(err)
		}
		if drift := InspectRunnerConfigDrift(h, "/Users/e2e", storedRestored); len(drift) != 0 {
			t.Fatalf("expected zero drift after unsetting LANG: %v", drift)
		}

		for _, localeKey := range []string{"LANG", "LC_ALL"} {
			beforeBootouts, beforeBootstraps := len(h.bootouts), len(h.bootstrapped)
			repeatRec, err := m.Up(UpOptions{
				URL:           testURL,
				ID:            "locale-demo",
				UnsetEnv:      []string{localeKey},
				WaitOnlineSec: 0,
			})
			if err != nil || !repeatRec.OK {
				t.Fatalf("repeated Up --unset-env %s failed: err=%v rec=%+v", localeKey, err, repeatRec)
			}
			if len(h.bootouts) != beforeBootouts || len(h.bootstrapped) != beforeBootstraps {
				t.Fatalf("repeated Up --unset-env %s must be a no-op when already at default: bootouts=%d->%d bootstraps=%d->%d", localeKey, beforeBootouts, len(h.bootouts), beforeBootstraps, len(h.bootstrapped))
			}
		}

		if err := h.WriteFile(filepath.Join(d, ".env"), []byte(MergeDotEnv(string(h.files[filepath.Join(d, ".env")]), map[string]string{"LANG": "C.UTF-8"})), 0o600); err != nil {
			t.Fatal(err)
		}
		h.bootoutErr = errors.New("launchctl unavailable")
		driftOpts := UpOptions{
			URL:           testURL,
			ID:            "locale-demo",
			QoS:           RunnerQoSDefault,
			WaitOnlineSec: 0,
		}
		if _, err := m.Up(driftOpts); err == nil {
			t.Fatal("expected bootout error during LANG drift reconcile")
		}
		h.bootoutErr = nil
		if driftAfterFail := InspectRunnerConfigDrift(h, "/Users/e2e", storedRestored); len(driftAfterFail) == 0 {
			t.Fatal("bootout failure must restore pre-sync .env LANG drift so retry still reloads")
		}
		bootstrapsBeforeRetry := len(h.bootstrapped)
		retryRec, err := m.Up(driftOpts)
		if err != nil || !retryRec.OK {
			t.Fatalf("retry Up after bootout failure failed: err=%v rec=%+v", err, retryRec)
		}
		if len(h.bootstrapped) == bootstrapsBeforeRetry {
			t.Fatalf("retry Up after failed bootout skipped reload: rec=%+v", retryRec)
		}
		if driftAfterRetry := InspectRunnerConfigDrift(h, "/Users/e2e", storedRestored); len(driftAfterRetry) != 0 {
			t.Fatalf("expected zero drift after retry reload: %v", driftAfterRetry)
		}
	})

	t.Run("up_rolls_back_hooks_when_descriptor_write_fails", func(t *testing.T) {
		for _, k := range passthroughEnvKeys {
			t.Setenv(k, "")
		}
		home := "/Users/ci"
		h := newFakeHost(RunnerModeHost, "ci", 501, home)
		m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
		m.FlagMode = RunnerModeHost
		m.WatchdogHost = h
		m.AquarunBin = "/usr/local/bin/aquarun"
		m.Sleep = func(time.Duration) {}

		dir := RunnerInstallDir(home, "hook-rb")
		seedFakeRunner(t, h, home, RunnerRecord{
			ID:            "hook-rb",
			Dir:           dir,
			Mode:          RunnerModeHost,
			User:          "ci",
			SessionType:   RunnerSessionAqua,
			MinFreeDiskGB: 30,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   dotRunnerFixture("hook-rb", "https://github.com/acme/demo"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 500, State: "running"},
		})
		if _, err := syncRunnerHookScripts(h, dir, "/usr/local/bin/aquarun", "hook-rb", RunnerSessionAqua, 30); err != nil {
			t.Fatal(err)
		}
		origStart := string(h.files[RunnerStartHookScriptPath(dir)])
		origComplete := string(h.files[RunnerCompleteHookScriptPath(dir)])
		h.writeErrs[RunnerDescriptorPath(home, "hook-rb")] = errors.New("read-only filesystem")

		if _, err := m.Up(UpOptions{
			URL:              "https://github.com/acme/demo",
			ID:               "hook-rb",
			NoJobHooks:       true,
			JobHooksExplicit: true,
			WaitOnlineSec:    0,
		}); err == nil {
			t.Fatal("expected descriptor write error")
		}
		if string(h.files[RunnerStartHookScriptPath(dir)]) != origStart || string(h.files[RunnerCompleteHookScriptPath(dir)]) != origComplete {
			t.Fatalf("failed descriptor write must restore deleted hook scripts:\nstart=%q\ncomplete=%q",
				string(h.files[RunnerStartHookScriptPath(dir)]), string(h.files[RunnerCompleteHookScriptPath(dir)]))
		}
	})

	t.Run("drift_checks_exact_path_dotpath_min_free_gb_disabled_hooks_and_doctor_fix", func(t *testing.T) {
		for _, k := range passthroughEnvKeys {
			t.Setenv(k, "")
		}
		home := "/Users/ci"
		h := newFakeHost(RunnerModeHost, "ci", 501, home)
		h.files["/usr/local/bin/aquarun"] = []byte("#!/bin/sh\n")
		h.perms["/usr/local/bin/aquarun"] = 0o755
		m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
		m.FlagMode = RunnerModeHost
		m.WatchdogHost = h
		m.AquarunBin = "/usr/local/bin/aquarun"
		m.Sleep = func(time.Duration) {}
		m.PMSetFn = func() (string, error) { return "AC Power:\n sleep 0\n", nil }
		m.DiskFreeFn = func(string) (uint64, error) { return 50 << 30, nil }

		dir := RunnerInstallDir(home, "drift-check")
		rec := RunnerRecord{
			ID:            "drift-check",
			Dir:           dir,
			Mode:          RunnerModeHost,
			User:          "ci",
			SessionType:   RunnerSessionAqua,
			ExtraPaths:    []string{"/opt/bin"},
			MinFreeDiskGB: 40,
		}
		seedFakeRunner(t, h, home, rec, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   dotRunnerFixture("drift-check", "https://github.com/acme/demo"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 600, State: "running"},
		})
		if _, err := reconcileRunnerManagedState(h, home, &rec, runnerManagedSyncOptions{
			AquarunBin:      "/usr/local/bin/aquarun",
			WriteDescriptor: true,
		}); err != nil {
			t.Fatal(err)
		}
		if d := InspectRunnerConfigDrift(h, home, rec); len(d) != 0 {
			t.Fatalf("expected zero initial drift, got %v", d)
		}

		h.files[filepath.Join(dir, ".path")] = []byte("/opt/bin-old:/usr/bin:/bin\n")
		dPath := InspectRunnerConfigDrift(h, home, rec)
		if !strings.Contains(strings.Join(dPath, "\n"), ".path missing extra_path /opt/bin") {
			t.Fatalf("expected exact .path segment drift for /opt/bin vs /opt/bin-old, got %v", dPath)
		}

		h.files[RunnerStartHookScriptPath(dir)] = RenderRunnerStartHookScript("/usr/local/bin/aquarun", rec.ID, dir, RunnerSessionAqua, 15)
		dMinGB := InspectRunnerConfigDrift(h, home, rec)
		if !strings.Contains(strings.Join(dMinGB, "\n"), "min_free_disk_gb=15 differs from descriptor=40") {
			t.Fatalf("expected min_free_disk_gb drift, got %v", dMinGB)
		}

		h.files[filepath.Join(dir, ".env")] = []byte(MergeDotEnv(string(h.files[filepath.Join(dir, ".env")]), map[string]string{
			EnvHookJobStarted: "/missing/stale-start.sh",
		}))
		fixReport, err := m.DoctorFix()
		if err != nil {
			t.Fatalf("DoctorFix failed: %v", err)
		}
		hooksChk := findDoctorCheck(fixReport.Checks, "Runner QoS & hooks")
		if hooksChk == nil || hooksChk.Status != "PASS" {
			t.Fatalf("DoctorFix must resync drifted hook path in .env/plist so Runner QoS & hooks passes: %+v", fixReport.Checks)
		}

		rec.NoJobHooks = true
		if err := WriteRunnerRecord(h, home, rec); err != nil {
			t.Fatal(err)
		}
		dDisabled := InspectRunnerConfigDrift(h, home, rec)
		if !strings.Contains(strings.Join(dDisabled, "\n"), "while job hooks are disabled") {
			t.Fatalf("expected drift when disabled job hooks remain in .env/plist, got %v", dDisabled)
		}
		if restartRec, err := m.Restart(rec.ID, false, 0, false, false); err != nil || !restartRec.OK {
			t.Fatalf("Restart must clean disabled hook scripts and clear drift: err=%v rec=%+v", err, restartRec)
		}
		if h.hasFile(RunnerStartHookScriptPath(dir)) || h.hasFile(RunnerCompleteHookScriptPath(dir)) {
			t.Fatal("Restart must delete stale hook scripts when NoJobHooks=true")
		}
		if dAfter := InspectRunnerConfigDrift(h, home, rec); len(dAfter) != 0 {
			t.Fatalf("expected zero drift after Restart cleans disabled hooks, got %v", dAfter)
		}

		h.files[RunnerPlistPath(home, rec.ID)] = []byte("not-xml")
		dCorrupt := InspectRunnerConfigDrift(h, home, rec)
		if !strings.Contains(strings.Join(dCorrupt, "\n"), "plist XML malformed") {
			t.Fatalf("expected malformed plist XML drift, got %v", dCorrupt)
		}
	})

	t.Run("doctor_fix_hook_drift_preserves_legacy_proxy_and_propagates_reload_failure", func(t *testing.T) {
		for _, k := range passthroughEnvKeys {
			t.Setenv(k, "")
		}
		home := "/Users/ci"
		h := newFakeHost(RunnerModeHost, "ci", 501, home)
		h.files["/usr/local/bin/aquarun"] = []byte("#!/bin/sh\n")
		h.perms["/usr/local/bin/aquarun"] = 0o755
		m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
		m.FlagMode = RunnerModeHost
		m.WatchdogHost = h
		m.AquarunBin = "/usr/local/bin/aquarun"
		m.Sleep = func(time.Duration) {}
		m.PMSetFn = func() (string, error) { return "AC Power:\n sleep 0\n", nil }
		m.DiskFreeFn = func(string) (uint64, error) { return 50 << 30, nil }

		dir := RunnerInstallDir(home, "proxy-hook")
		rec := RunnerRecord{ID: "proxy-hook", Dir: dir, Mode: RunnerModeHost, User: "ci", SessionType: RunnerSessionAqua}
		seedFakeRunner(t, h, home, rec, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   dotRunnerFixture("proxy-hook", "https://github.com/acme/demo"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 610, State: "running"},
		})
		plistPath := RunnerPlistPath(home, rec.ID)
		h.files[plistPath] = BuildRunnerLaunchAgentPlist(RunnerPlistSpec{
			ID:                     rec.ID,
			RunnerDir:              dir,
			HomeDir:                home,
			SessionType:            RunnerSessionAqua,
			Env:                    map[string]string{"GOPROXY": "https://proxy.example.org,direct"},
			SkipAmbientPassthrough: true,
		})
		h.files[filepath.Join(dir, ".env")] = []byte(EnvHookJobStarted + "=/missing/stale.sh\n")

		h.bootoutErr = errors.New("bootout denied")
		failedFix, err := m.DoctorFix()
		if err != nil {
			t.Fatalf("DoctorFix failed: %v", err)
		}
		for _, item := range failedFix.Fixed {
			if strings.Contains(item, "proxy-hook") {
				t.Fatalf("DoctorFix must not report fixed when reload failed: %v", failedFix.Fixed)
			}
		}
		events, _ := ReadRunnerEvents(m.EventsPath, 0)
		foundFailedAudit := false
		for _, ev := range events {
			if ev.Action == "hook_repair" && ev.RunnerID == "proxy-hook" {
				if ev.Status == "ok" {
					t.Fatalf("DoctorFix must not emit ok audit event when reload failed: %+v", ev)
				}
				if ev.Status == "failed" {
					foundFailedAudit = true
				}
			}
		}
		if !foundFailedAudit {
			t.Fatalf("expected failed hook_repair audit event on bootout error, got %+v", events)
		}

		h.bootoutErr = nil
		printFault := &printFailHost{fakeRunnerHost: h, failLabel: RunnerLabelForID(rec.ID), failAfter: 1}
		m.HostFactory = func(mode string) (RunnerHost, error) {
			if mode != RunnerModeHost {
				return nil, errors.New("unavailable")
			}
			return printFault, nil
		}
		printFailFix, err := m.DoctorFix()
		if err != nil {
			t.Fatalf("DoctorFix print-fail failed: %v", err)
		}
		for _, item := range printFailFix.Fixed {
			if strings.Contains(item, "proxy-hook") {
				t.Fatalf("DoctorFix must not report fixed when LaunchctlPrint fails: %v", printFailFix.Fixed)
			}
		}
		printEvents, _ := ReadRunnerEvents(m.EventsPath, 0)
		for _, ev := range printEvents {
			if ev.Action == "hook_repair" && ev.RunnerID == "proxy-hook" && ev.Status == "ok" {
				t.Fatalf("DoctorFix must not emit ok audit event when LaunchctlPrint fails: %+v", ev)
			}
		}
		m.HostFactory = func(mode string) (RunnerHost, error) {
			if mode != RunnerModeHost {
				return nil, errors.New("unavailable")
			}
			return h, nil
		}

		okFix, err := m.DoctorFix()
		if err != nil {
			t.Fatalf("DoctorFix retry failed: %v", err)
		}
		hooksChk := findDoctorCheck(okFix.Checks, "Runner QoS & hooks")
		if hooksChk == nil || hooksChk.Status != "PASS" {
			t.Fatalf("expected Runner QoS & hooks PASS after retry: %+v", okFix.Checks)
		}
		if got := parsePlistEnvMapForTest(t, h.files[plistPath])["GOPROXY"]; got != "https://proxy.example.org,direct" {
			t.Fatalf("DoctorFix dropped legacy plist GOPROXY: got %q", got)
		}
		stored, err := ReadRunnerRecord(h, home, rec.ID)
		if err != nil || stored.Env["GOPROXY"] != "https://proxy.example.org,direct" {
			t.Fatalf("DoctorFix failed to migrate legacy GOPROXY into descriptor: err=%v env=%+v", err, stored.Env)
		}
	})

	t.Run("up_env_only_keeps_staged_hook_binary_and_rolls_back_staged_binary_on_failure", func(t *testing.T) {
		for _, k := range passthroughEnvKeys {
			t.Setenv(k, "")
		}
		home := "/Users/ci"
		h := newFakeHost(RunnerModeHost, "ci", 501, home)
		m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
		m.FlagMode = RunnerModeHost
		m.WatchdogHost = h
		m.Sleep = func(time.Duration) {}

		dir := RunnerInstallDir(home, "staged-rb")
		rec := RunnerRecord{ID: "staged-rb", Dir: dir, Mode: RunnerModeHost, User: "ci", SessionType: RunnerSessionAqua, MinFreeDiskGB: 30}
		seedFakeRunner(t, h, home, rec, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   dotRunnerFixture("staged-rb", "https://github.com/acme/demo"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 620, State: "running"},
		})
		staged := RunnerStagedBinaryPath(dir)
		v1Bin := filepath.Join(t.TempDir(), "aquarun-v1")
		if err := os.WriteFile(v1Bin, []byte("#!/bin/sh\necho v1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := reconcileRunnerManagedState(h, home, &rec, runnerManagedSyncOptions{
			AquarunBin:      v1Bin,
			WriteDescriptor: true,
		}); err != nil {
			t.Fatal(err)
		}
		if got := string(h.files[staged]); !strings.Contains(got, "echo v1") {
			t.Fatalf("expected v1 staged binary, got %q", got)
		}

		v2Bin := filepath.Join(t.TempDir(), "aquarun-v2")
		if err := os.WriteFile(v2Bin, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		m.AquarunBin = v2Bin

		if upRec, err := m.Up(UpOptions{
			URL:           "https://github.com/acme/demo",
			ID:            "staged-rb",
			Env:           map[string]string{"ONLY_ENV": "1"},
			WaitOnlineSec: 0,
		}); err != nil || !upRec.OK {
			t.Fatalf("Up env-only failed: err=%v rec=%+v", err, upRec)
		}
		if got := string(h.files[staged]); !strings.Contains(got, "echo v1") {
			t.Fatalf("env-only Up must not overwrite staged hook binary: got %q", got)
		}

		h.writeErrs[RunnerDescriptorPath(home, "staged-rb")] = errors.New("read-only descriptor")
		if _, err := m.Up(UpOptions{
			URL:           "https://github.com/acme/demo",
			ID:            "staged-rb",
			MinFreeDiskGB: 50,
			WaitOnlineSec: 0,
		}); err == nil {
			t.Fatal("expected descriptor write error")
		}
		if got := string(h.files[staged]); !strings.Contains(got, "echo v1") {
			t.Fatalf("failed hook-changing Up must roll back staged hook binary to v1: got %q", got)
		}
	})
}
