---
name: aquarun
description: "Run macOS native GUI, XCUITest, or Metal GPU E2E tests in a secondary local macOS user's offscreen Aqua desktop via aquarun without stealing primary desktop focus, guide semi-automated aquarun installation, first-time init setup, post-reboot reconnect, and diagnostics, and manage macOS GitHub Actions self-hosted runners safely."
---

# macOS Offscreen UI E2E & Setup (`aquarun`)

Use `aquarun` on macOS when running native GUI, XCUITest, or Metal GPU E2E tests without hijacking the primary desktop, or when installing, initializing, reconnecting, or troubleshooting `aquarun`.

## Workflow 1: Assisted Setup & Init (`aquarun init`)

Use when the user asks to set up/init `aquarun`, `aquarun` is missing, or `aquarun check` fails on an unconfigured Mac.

1. Verify macOS (`uname -s == Darwin`). If `command -v aquarun` is missing, install the verified binary (outside CI, it also auto-installs agent skill/rules when local agent directories exist; pass `--no-agent` to opt out):
   ```bash
   curl -fsSL https://raw.githubusercontent.com/sunny0826/aquarun/main/install.sh | bash
   ```
2. Run non-interactive setup and planning (never run blocking interactive `aquarun init` in a non-TTY shell; pass `--user <name>` or `--skip-xcuitest` if requested):
   ```bash
   aquarun init --non-interactive --json
   ```
   This runs without `sudo` and never blocks: it generates the loopback SSH key, writes `~/.config/aquarun/config.json` (`0600`), installs agent hooks, and returns self-describing `next_actions` (`actor`, `agent_command`, `agent_instruction`, `blocked_by`, `recheck_command`, `verify_command`, `skill_path`). If an older binary does not support `--non-interactive`, run `aquarun upgrade` first or fall back to `aquarun doctor --json`.
3. Handle `next_actions` **in order, one user touch at a time** (respecting `blocked_by`), re-running `recheck_command` (`aquarun init --non-interactive --json`) after each confirmation:
   - `kind == "user_sudo"` (`actor == "user"`): give the user the exact single `command` to run in their terminal (one `sudo` creates the admin user via interactive `sysadminctl`, writes a loopback-restricted `from="127.0.0.1,::1"` entry into `authorized_keys` without `ssh-copy-id`, updates existing SSH/Screen Sharing allowlists, and enables XCUITest switches). **Do not run `sudo` yourself or ask for passwords in chat.**
   - `kind == "system_settings"` (`actor == "agent_then_user"`): run `agent_command` (`open "<pane_url>"`) to pop the Sharing pane, and tell the user which toggles (`missing`) to turn on and allow `<user>`.
   - `kind == "connect_gui"` (`actor == "agent_then_user"`): run `agent_command` (`aquarun connect --wait 0`, adding `--user` / `--config` if non-default) to connect without blocking; ask the user to log in as `<user>`, choose **Log in as yourself**, and hide (`Cmd+H`) or minimize the window (or run `aquarun connect --save-keychain` once in their terminal for zero-window headless auto-unlock across reboots).
4. Once `ready` is `true`, verify end-to-end with `verify_command` (`aquarun check`: Aqua session + SSH + Metal GPU).

## Workflow 2: Run Offscreen UI / Metal E2E

1. Run a preflight check before launching native UI tests:
   ```bash
   aquarun check
   ```
   - Exit `0`: wrap the test command with `aquarun <original-command>`.
   - Non-zero: run `aquarun status --json` or `aquarun doctor --json` (use `aquarun doctor --fix` for safe non-sudo self-healing of screensaver auto-lock, watchdog restart/start, or headless Keychain unlock). If the GUI session is still offline without Keychain credentials, run `aquarun connect --wait 0` and ask the user to unlock/log in; if unconfigured, run Workflow 1. **Do not silently fall back to foreground execution** unless the user explicitly approves.
2. Run UI E2E from the project root (syncs uncommitted edits via incremental `rsync`, preserves configured build/cache paths, grants caller ACLs, and optionally syncs failure artifacts back):
   ```bash
   aquarun --preserve-path build --sync-back test-results -- xcodebuild test -scheme MyAppUITests -destination platform=macOS
   ```
3. Stage large local models or fixtures via APFS copy-on-write (zero extra disk):
   ```bash
   aquarun --stage-asset MODEL_PATH=/path/to/model.gguf -- pytest tests/ui/
   ```
4. Capture a zero-TCC PNG screenshot of the offscreen desktop directly via encrypted loopback RFB (requires `aquarun connect --save-keychain`, supports `--display main|all|<index>` and `--json`):
   ```bash
   aquarun screenshot -o offscreen.png
   ```
5. Skip `aquarun` for headless unit tests (`go test`, `vitest`, `pytest` without GUI) that do not open windows.

## Workflow 3: Manage macOS GitHub Runners (`aquarun runner`)

Use when the user asks to add, inspect, adopt, repair, update, clean, or remove a self-hosted GitHub Actions runner on their Mac.

1. **Read-only inventory first**: run `aquarun runner plan --json` (or `aquarun runner plan --url <github-url> --json`) to inspect existing managed runners, unmanaged legacy `actions.runner.*` LaunchAgents, Aqua session readiness, and automatic GitHub auth readiness without changing anything.
2. **Explain before mutating**: summarize the plan in plain language before running `up`, `add`, `adopt`, `remove`, or `clean --work`: the automatically selected `offscreen` vs `host` mode, target macOS user, runner install directory, whether an existing legacy plist/runner will be adopted, the token source, and the exact rollback/undo command. Get explicit user confirmation first.
3. **Execute safely**: prefer the idempotent one-shot command `aquarun runner up [url|owner/repo]` — with no target it derives the repository from the current directory's git `origin`; it reuses/starts an existing managed runner, adopts a single matching legacy runner in place, or installs a new one. Pass `owner/repo` or `--url <github-url>` when outside the repo, and add `--dry-run`, `--no-adopt`, `--no-connect`, `--wait-online <sec>`, `--qos default|utility|background`, `--env KEY=VALUE`, `--unset-env KEY`, `--extra-path <dir>`, `--unset-extra-path <dir>`, `--keep-awake`, `--aqua-watchdog`, `--no-job-hooks`, and `--actor agent --json` as needed. To modify environment variables, PATH entries, session type, or QoS on an existing runner, always use `aquarun runner up --id <id> ...` (never hand-edit `.env` or `runners.d/*.json`), so descriptor, `.env`, `.path`, and LaunchAgent plist stay synchronized and audited (`aquarun runner doctor` checks for config drift). Use `aquarun runner add --url <github-url> --actor agent --json` only when you deliberately bypass adoption. Never ask the user to paste a long-lived GitHub PAT into chat; rely on `gh auth login`, `GITHUB_TOKEN`/`GH_TOKEN` from the environment, `--token-stdin`, or `AQUARUN_RUNNER_TOKEN`. Runners isolate `TMPDIR` (using a short socket-safe path under 48 bytes), `RUNNER_TEMP`, and `XDG_CACHE_HOME` under `<runnerDir>/_aquarun` by default (`--no-isolate-dirs` disables) and register native Pre/Post-Job hygiene hooks (`aquarun runner hook start` / `aquarun runner hook complete`, disabled via `--no-job-hooks`); manage idle sleep prevention, headless RFB keepalive, and Aqua screen-lock auto-drain with `aquarun runner watchdog start|stop|restart|status` (and `aquarun runner doctor --fix` for safe self-healing). Offscreen GUI commands take a per-user cross-process lock (`--no-gui-lock` or `AQUARUN_NO_GUI_LOCK=1` skips). For additional offscreen users, register them with `aquarun config add-user <user> [--ssh-key <path>]` and target them via `aquarun runner up --mode offscreen --user <user>`; IDs occupied by another user are auto-shifted (e.g. `repo-2`).
4. **Report and hand off**: return the JSON receipt, status, and rollback command, then tell the user they can open `aquarun runner ui` to visually inspect live runner state and the transparent operation audit stream (including Agent/CLI/UI actors).

## Boundaries

- macOS blocks fully silent automation of Screen Sharing toggles, `sudo` privilege prompts, and initial Aqua GUI login—keep those as explicit user touches.
- XCUITest triggers macOS's system-wide `AutomationModeUI` banner while active (SIP-protected); mouse cursor, keyboard focus, IME, clipboard, and app windows remain isolated to the secondary desktop.
- Heavy Metal GPU workloads still share Apple Silicon unified memory and GPU compute bandwidth with the primary desktop. Never override a cross-user host lock environment variable with a per-runner private directory (use a controlled shared group-writable lock directory instead), and note that `--qos utility` schedules on efficiency cores while `--qos default` uses interactive performance cores.
