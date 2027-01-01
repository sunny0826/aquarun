package aquarun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func parsePlistEnvMapForTest(t *testing.T, plistBytes []byte) map[string]string {
	t.Helper()
	parsed, err := parsePlistXML(plistBytes)
	if err != nil {
		t.Fatalf("parse plist: %v\n%s", err, string(plistBytes))
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		t.Fatalf("plist root is %T", parsed)
	}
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

func TestShiftLeftRunnerConfigTruthDriftTmpdirRollbackAndRetry(t *testing.T) {
	t.Run("up_reconciles_env_and_extra_paths_across_descriptor_dotenv_and_plist", func(t *testing.T) {
		for _, key := range passthroughEnvKeys {
			t.Setenv(key, "")
		}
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
		host.files[filepath.Join(dir, ".runner")] = opsDotRunner("7", "inferyard-64g-arm64", "https://github.com/evolocal/inferyard")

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
		if !strings.Contains(plistEnv["PATH"], "/Users/e2e/.local/share/mise/shims") {
			t.Fatalf("plist PATH missing reconciled extra-path: %q", plistEnv["PATH"])
		}
		dotEnv := string(host.files[filepath.Join(dir, ".env")])
		if !strings.Contains(dotEnv, "INFERYARD_HOST_LOCK_DIR="+sharedLockDir) {
			t.Fatalf(".env not updated with new lock dir: %q", dotEnv)
		}
		dotPath := string(host.files[filepath.Join(dir, ".path")])
		if !strings.Contains(dotPath, "/Users/e2e/.local/share/mise/shims") {
			t.Fatalf(".path missing reconciled extra-path: %q", dotPath)
		}
		if !strings.Contains(upRec.RollbackCommand, "--env INFERYARD_HOST_LOCK_DIR="+staleLockDir) {
			t.Fatalf("Up config rollback command missing previous env value: %q", upRec.RollbackCommand)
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
	})

	t.Run("doctor_detects_dotenv_plist_drift_and_restart_resyncs_with_stable_proxy", func(t *testing.T) {
		for _, key := range passthroughEnvKeys {
			t.Setenv(key, "")
		}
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
		host.files[filepath.Join(dir, ".runner")] = opsDotRunner("7", "inferyard-64g-arm64", "https://github.com/evolocal/inferyard")

		t.Setenv("HTTP_PROXY", "")

		envPath := filepath.Join(dir, ".env")
		host.files[envPath] = []byte(RemoveDotEnvKeys(string(host.files[envPath]), []string{"INFERYARD_HOST_LOCK_DIR"}))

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
		afterDotEnv := string(host.files[envPath])
		if !strings.Contains(afterDotEnv, "INFERYARD_HOST_LOCK_DIR="+staleLockDir) {
			t.Fatalf("Restart must resync .env from canonical descriptor so .env and plist never diverge: %q", afterDotEnv)
		}
		afterPlistEnv := parsePlistEnvMapForTest(t, host.files[RunnerPlistPath(home, "inferyard-64g-arm64")])
		if afterPlistEnv["HTTP_PROXY"] != "http://127.0.0.1:7897" {
			t.Fatalf("Restart in clean shell dropped persisted HTTP_PROXY from plist: %+v", afterPlistEnv)
		}
	})

	t.Run("isolated_tmpdir_fits_macos_unix_socket_sun_path_budget", func(t *testing.T) {
		for _, key := range passthroughEnvKeys {
			t.Setenv(key, "")
		}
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
		probeDir := filepath.Join("/tmp", "aq-sock-budget-probe")
		_ = os.RemoveAll(probeDir)
		if err := os.MkdirAll(probeDir, 0o700); err == nil {
			defer os.RemoveAll(probeDir)
			ln, lErr := net.Listen("unix", filepath.Join(probeDir, "daemon.sock"))
			if lErr != nil {
				t.Fatalf("short socket bind sanity check failed: %v", lErr)
			}
			_ = ln.Close()
		}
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
		for _, want := range []string{
			"--mode host",
			"--dir /Users/xd/actions-runner-inferyard",
			"--qos utility",
			"--min-free-disk-gb 40",
			"--extra-path /opt/homebrew/bin",
			"--env HTTP_PROXY=http://127.0.0.1:7897",
		} {
			if !strings.Contains(rec.RollbackCommand, want) {
				t.Fatalf("Remove RollbackCommand dropped %q: %q", want, rec.RollbackCommand)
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
		mgr, _ := newOpsManager(t, map[string]*fakeRunnerHost{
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
}
