package aquarun

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	aquarunassets "github.com/sunny0826/aquarun"
)

const testValidEd25519PubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl alice@mac"

func TestValidateUsernameAndPrivilegedTargetUID(t *testing.T) {
	for _, ok := range []string{"e2e", "ui_test", "runner-1", "test.bot"} {
		if err := ValidateUsername(ok); err != nil {
			t.Fatalf("expected valid username %q, got %v", ok, err)
		}
	}
	for _, bad := range []string{"", "root", "daemon", "nobody", "_www", "_spotlight", "Admin", "e2e user", "../etc", "1bot", "a/b", strings.Repeat("a", 32)} {
		if err := ValidateUsername(bad); err == nil {
			t.Fatalf("expected error for invalid/system username %q", bad)
		}
	}
	if err := ValidatePrivilegedTargetUID("e2e", 502, "alice"); err != nil {
		t.Fatalf("expected valid uid 502, got %v", err)
	}
	if err := ValidatePrivilegedTargetUID("e2e", 499, "alice"); err == nil || !strings.Contains(err.Error(), "uid=499 < 500") {
		t.Fatalf("expected system uid < 500 rejection, got %v", err)
	}
	if err := ValidatePrivilegedTargetUID("alice", 501, "alice"); err == nil || !strings.Contains(err.Error(), "SUDO_USER") {
		t.Fatalf("expected SUDO_USER rejection, got %v", err)
	}
}

func TestValidateOpenSSHPublicKey(t *testing.T) {
	got, err := ValidateOpenSSHPublicKey("  " + testValidEd25519PubKey + "\n")
	if err != nil || got != testValidEd25519PubKey {
		t.Fatalf("expected valid key, got %q err=%v", got, err)
	}
	for _, bad := range []string{
		"",
		"not-a-key AAAA",
		"ssh-ed25519",
		"ssh-ed25519 not_valid_base64!!!",
		"ssh-ed25519 AAAA",
		`command="/bin/sh" ` + testValidEd25519PubKey,
		testValidEd25519PubKey + "\n" + testValidEd25519PubKey,
	} {
		if _, err := ValidateOpenSSHPublicKey(bad); err == nil {
			t.Fatalf("expected error for invalid pubkey %q", bad)
		}
	}
}

func TestParseDSCLHomeDir(t *testing.T) {
	home, err := ParseDSCLHomeDir("NFSHomeDirectory: /Users/e2e\n")
	if err != nil || home != "/Users/e2e" {
		t.Fatalf("expected /Users/e2e, got %q err=%v", home, err)
	}
	multi, err := ParseDSCLHomeDir("NFSHomeDirectory:\n /Users/Test User\n")
	if err != nil || multi != "/Users/Test User" {
		t.Fatalf("expected /Users/Test User, got %q err=%v", multi, err)
	}
	if _, err := ParseDSCLHomeDir("NFSHomeDirectory: /\n"); err == nil {
		t.Fatal("expected root path to be rejected")
	}
	if _, err := ParseDSCLHomeDir("OtherKey: /Users/e2e\n"); err == nil {
		t.Fatal("expected missing NFSHomeDirectory error")
	}
}

func TestInstallAuthorizedKeyFileLoopbackRestrictedIdempotentAndNoFollow(t *testing.T) {
	home := t.TempDir()
	wantLine := loopbackAuthorizedKeyOption + " " + testValidEd25519PubKey

	var chowned []string
	chownRec := func(path string, uid, gid int) error {
		chowned = append(chowned, path)
		if uid != 502 || gid != 20 {
			t.Fatalf("unexpected uid:gid %d:%d", uid, gid)
		}
		return nil
	}

	st1, err := InstallAuthorizedKeyFile(home, testValidEd25519PubKey+"\n", 502, 20, chownRec)
	if err != nil || st1 != "added" {
		t.Fatalf("expected added, got %q err=%v", st1, err)
	}
	authPath := filepath.Join(home, ".ssh", "authorized_keys")
	info, err := os.Stat(authPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 authorized_keys, got info=%v err=%v", info, err)
	}
	raw, _ := os.ReadFile(authPath)
	if strings.TrimSpace(string(raw)) != wantLine {
		t.Fatalf("expected loopback-restricted key line %q, got %q", wantLine, string(raw))
	}
	if len(chowned) != 2 {
		t.Fatalf("expected chown on .ssh and temp authorized_keys, got %v", chowned)
	}

	st2, err := InstallAuthorizedKeyFile(home, testValidEd25519PubKey, 502, 20, chownRec)
	if err != nil || st2 != "ok" {
		t.Fatalf("expected idempotent ok, got %q err=%v", st2, err)
	}

	// Upgrades an existing bare key with a DIFFERENT comment in-place without duplicating,
	// preserves other keys and custom extra options, and drops trailing bare duplicates.
	otherKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB other@mac"
	bareDifferentComment := strings.Replace(testValidEd25519PubKey, "alice@mac", "old-laptop@mac", 1)
	if err := os.WriteFile(authPath, []byte(otherKey+"\n"+bareDifferentComment+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st3, err := InstallAuthorizedKeyFile(home, testValidEd25519PubKey, 502, 20, chownRec)
	if err != nil || st3 != "restricted" {
		t.Fatalf("expected restricted upgrade for different comment, got %q err=%v", st3, err)
	}
	raw3, _ := os.ReadFile(authPath)
	blob := strings.Fields(testValidEd25519PubKey)[1]
	if !strings.Contains(string(raw3), otherKey) || strings.Count(string(raw3), blob) != 1 || !strings.Contains(string(raw3), loopbackAuthorizedKeyOption+" "+bareDifferentComment) {
		t.Fatalf("unexpected upgraded authorized_keys: %q", string(raw3))
	}

	// Mixed order (restricted + trailing bare copy) drops bare copy and preserves custom options.
	customRestricted := `no-port-forwarding,` + loopbackAuthorizedKeyOption + " " + bareDifferentComment
	if err := os.WriteFile(authPath, []byte(bareDifferentComment+"\n"+customRestricted+"\n"+bareDifferentComment+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st4, err := InstallAuthorizedKeyFile(home, testValidEd25519PubKey, 502, 20, chownRec)
	if err != nil || st4 != "restricted" {
		t.Fatalf("expected restricted cleanup for mixed copies, got %q err=%v", st4, err)
	}
	raw4, _ := os.ReadFile(authPath)
	if strings.TrimSpace(string(raw4)) != customRestricted {
		t.Fatalf("expected custom restricted entry only, got %q", string(raw4))
	}
	// Idempotent on second call with custom extra options.
	st5, err := InstallAuthorizedKeyFile(home, testValidEd25519PubKey, 502, 20, chownRec)
	if err != nil || st5 != "ok" {
		t.Fatalf("expected idempotent ok on custom restricted entry, got %q err=%v", st5, err)
	}

	// Reject symlinked authorized_keys via O_NOFOLLOW.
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
		t.Fatalf("expected symlink rejection, got %v", err)
	}
}

func TestEvaluateInitPlanFreshMachine(t *testing.T) {
	checks, actions, ready := EvaluateInitPlan(InitPlanInput{
		User:           "e2e",
		ExecutablePath: "/Users/alice/.local/bin/aquarun",
		SSHPubKeyPath:  "/Users/alice/.ssh/id_e2e_local.pub",
	})
	if ready || len(checks) != 7 || len(actions) != 3 {
		t.Fatalf("unexpected fresh plan: ready=%v checks=%d actions=%+v", ready, len(checks), actions)
	}
	if actions[0].ID != "privileged_setup" || !strings.Contains(actions[0].Command, "sudo /Users/alice/.local/bin/aquarun init --privileged --user e2e --ssh-pubkey /Users/alice/.ssh/id_e2e_local.pub") {
		t.Fatalf("unexpected sudo action: %+v", actions[0])
	}
	if !slices.Equal(actions[0].Covers, []string{"target_user", "passwordless_ssh", "devtools_security", "automation_mode"}) {
		t.Fatalf("unexpected sudo covers: %v", actions[0].Covers)
	}
	if actions[1].ID != "enable_sharing" || actions[1].PaneURL != paneSharing || len(actions[1].Missing) != 2 {
		t.Fatalf("unexpected sharing action: %+v", actions[1])
	}
	if actions[2].ID != "connect_desktop" || actions[2].Command != "aquarun connect --wait 0" {
		t.Fatalf("unexpected connect action: %+v", actions[2])
	}
}

func TestEvaluateInitPlanAfterRebootAndSkipXCUITest(t *testing.T) {
	_, actions, ready := EvaluateInitPlan(InitPlanInput{
		User:              "uitest",
		ConfigPath:        "/tmp/custom config.json",
		ExecutablePath:    "/opt/bin/aquarun",
		SSHPubKeyPath:     "/Users/alice/.ssh/id_uitest_local.pub",
		SkipXCUITest:      true,
		UserExists:        true,
		TargetUID:         502,
		RemoteLoginOn:     true,
		ScreenSharingOn:   true,
		PasswordlessSSHOK: true,
		AquaSessionOK:     false,
	})
	if ready || len(actions) != 1 || actions[0].ID != "connect_desktop" {
		t.Fatalf("expected only connect_desktop action, got ready=%v actions=%+v", ready, actions)
	}
	if !strings.Contains(actions[0].Command, "--config '/tmp/custom config.json'") || !strings.Contains(actions[0].Command, "--user uitest") {
		t.Fatalf("expected quoted custom config and user in connect cmd, got %s", actions[0].Command)
	}

	_, readyActions, isReady := EvaluateInitPlan(InitPlanInput{
		User:              "e2e",
		SkipXCUITest:      true,
		UserExists:        true,
		TargetUID:         502,
		RemoteLoginOn:     true,
		ScreenSharingOn:   true,
		PasswordlessSSHOK: true,
		AquaSessionOK:     true,
	})
	if !isReady || len(readyActions) != 0 {
		t.Fatalf("expected ready with 0 actions, got ready=%v actions=%+v", isReady, readyActions)
	}
}

func TestBuildPrivilegedInitCommandQuotesSpaces(t *testing.T) {
	cmd := BuildPrivilegedInitCommand("/Users/My Mac/.local/bin/aquarun", "e2e", "/Users/My Mac/.ssh/id_e2e_local.pub", true)
	want := "sudo '/Users/My Mac/.local/bin/aquarun' init --privileged --user e2e --ssh-pubkey '/Users/My Mac/.ssh/id_e2e_local.pub' --skip-xcuitest"
	if cmd != want {
		t.Fatalf("got %q, want %q", cmd, want)
	}
}

func TestRunNonInteractiveInitRejectsSelfBeforeMutatingFiles(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	keyPath := filepath.Join(dir, "ssh", "id_self_local")
	origCfg := `{"user":"e2e","shared_root":"/Users/Shared/aquarun","timeout":2400}`
	if err := os.WriteFile(cfgPath, []byte(origCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	selfUser := CurrentUsername()
	rc := RunNonInteractiveInit(nonInteractiveInitOptions{
		ConfigPath:   cfgPath,
		Existing:     LoadConfig(cfgPath),
		User:         selfUser,
		SSHKey:       keyPath,
		SharedRoot:   DefaultSharedRoot,
		SkipXCUITest: true,
		SkipAgent:    true,
		AsJSON:       true,
	})
	if rc != 2 {
		t.Fatalf("expected rc=2 for self user %q, got %d", selfUser, rc)
	}
	if fileExists(keyPath) {
		t.Fatalf("should not generate SSH key when target user is self")
	}
	gotRaw, _ := os.ReadFile(cfgPath)
	if string(gotRaw) != origCfg {
		t.Fatalf("existing config should not be overwritten on self-user error: got %q", string(gotRaw))
	}
}

func TestRunNonInteractiveInitCreatesKeyAndConfigInTempDir(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	keyPath := filepath.Join(dir, "ssh", "id_test_local")

	rc := RunNonInteractiveInit(nonInteractiveInitOptions{
		ConfigPath:   cfgPath,
		Existing:     DefaultConfig(),
		User:         "aquarun_missing_test",
		SSHKey:       keyPath,
		SharedRoot:   DefaultSharedRoot,
		SkipXCUITest: true,
		SkipAgent:    true,
		AsJSON:       true,
	})
	if rc != 1 {
		t.Fatalf("expected rc=1 for missing macOS user, got %d", rc)
	}
	if !fileExists(keyPath) || !fileExists(keyPath+".pub") {
		t.Fatalf("expected SSH keypair created at %s", keyPath)
	}
	gotCfg := LoadConfig(cfgPath)
	if gotCfg.User != "aquarun_missing_test" || gotCfg.SSHKey != keyPath {
		t.Fatalf("unexpected saved config: %+v", gotCfg)
	}
	rawPub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateOpenSSHPublicKey(string(rawPub)); err != nil {
		t.Fatalf("generated public key failed validation: %v", err)
	}
}

func TestEmbeddedSkillAndRuleContract(t *testing.T) {
	skill := aquarunassets.SkillMD
	if !strings.HasPrefix(skill, "---\nname: aquarun\n") || !strings.Contains(skill, "description:") {
		t.Fatalf("embedded SKILL.md missing valid frontmatter")
	}
	for _, want := range []string{
		"aquarun init --non-interactive --json",
		"aquarun connect --wait 0",
		"aquarun check",
		`from="127.0.0.1,::1"`,
		"Workflow 3: Manage macOS GitHub Runners (`aquarun runner`)",
		"aquarun runner plan --json",
		"--actor agent --json",
		"aquarun runner ui",
		"clean --work",
	} {
		if !strings.Contains(skill, want) {
			t.Fatalf("embedded SKILL.md missing %q", want)
		}
	}
	rule := aquarunassets.RuleMD
	for _, want := range []string{
		"aquarun check",
		"aquarun init --non-interactive --json",
		"aquarun connect --wait 0",
		"aquarun runner plan --json",
		"aquarun runner ui",
		"--actor agent --json",
		"PAT",
	} {
		if !strings.Contains(rule, want) {
			t.Fatalf("embedded rules/aquarun.md missing %q", want)
		}
	}
}

func TestIsTerminalRejectsDevNullAndPipe(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if isTerminal(devNull) {
		t.Fatal("/dev/null must not be treated as a terminal")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if isTerminal(r) {
		t.Fatal("pipe must not be treated as a terminal")
	}
}
