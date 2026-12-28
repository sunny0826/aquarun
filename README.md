# aquarun

[中文文档](README.zh-CN.md)

Run macOS native GUI tests, XCUITest suites, and Apple Silicon **Metal GPU** workloads in a secondary local macOS user's offscreen Aqua virtual desktop—without stealing your primary screen's mouse, keyboard focus, input method, or windows, and without modifying any target Git repository.

Built as a single static **zero-dependency Go binary** (`CGO_ENABLED=0`, no Python or Node runtime required on either account) for Apple Silicon developers and AI coding agents (Claude Code, Codex, Antigravity) running native desktop E2E tests on a daily-driver Mac.

## Why not a VM or virtual display?

| Approach | Real Apple Silicon Metal GPU | No Mouse/Focus Hijack | No Extra Hardware | No `AutomationModeUI` Banner |
| :--- | :---: | :---: | :---: | :---: |
| **`aquarun` (secondary Aqua user)** | Yes | Yes | Yes | No (during XCUITest) |
| **macOS VM (Tart / UTM)** | No (paravirtualized GPU) | Yes | Yes | Yes |
| **Dummy HDMI / BetterDisplay virtual display** | Yes | No (shared HID/clipboard) | Yes | No |
| **Second Mac (Mac mini)** | Yes | Yes | No | Yes |

### What it solves & honest boundaries

- **Solves**: App windows, mouse clicks, keyboard focus, IME switching, clipboard, and screen captures happen inside a separate macOS `WindowServer` / `Aqua` login session while you keep working normally. Zero extra disk space for large fixtures/models via APFS copy-on-write (`--stage-asset`). Zero project repository edits.
- **Cannot hide**: When running **XCUITest**, macOS's SIP-protected `AutomationModeUI` shows a machine-wide *"Automation Running"* translucent banner while the test executes (it disappears automatically when the test ends and does not hijack input). If you need zero visual banner and do not need Metal GPU compute, use a headless Tart macOS VM instead.
- **Shared hardware**: Heavy Metal GPU workloads still share Apple Silicon unified memory and GPU compute bandwidth with your primary desktop.

## Quick Start (3 Steps)

### 1. One-time macOS System Settings (~30s)
- **System Settings → Users & Groups**: create a local macOS user named `e2e` (Administrator recommended for Xcode / XCUITest).
- **System Settings → General → Sharing**: enable **Screen Sharing** and **Remote Login (SSH)** and allow `e2e`.

### 2. Install & run `aquarun init`

Install the SHA-256 verified binary (no Go required) and run interactive setup:

```bash
curl -fsSL https://raw.githubusercontent.com/sunny0826/aquarun/main/install.sh | bash
aquarun init
```

*(Alternative: `CGO_ENABLED=0 go install github.com/sunny0826/aquarun/cmd/aquarun@latest && aquarun init`, or download from [GitHub Releases](https://github.com/sunny0826/aquarun/releases).)*

`aquarun init` guides you through everything in one shot:
- verifies user `e2e`, SSH (:22), and Screen Sharing (:5900) (opens the exact System Settings pane if missing);
- generates a dedicated loopback SSH key (`~/.ssh/id_e2e_local`) and configures passwordless loopback login;
- writes `~/.config/aquarun/config.json` (`0600`);
- optionally enables `DevToolsSecurity` and non-interactive `Automation Mode` for XCUITest;
- automatically installs the embedded AI agent skill & rules for detected agents (Antigravity, Codex, Claude Code; skip with `--skip-agent`);
- opens Screen Sharing for you to choose **Log in as yourself**, waits until `gui/<uid>` is active, and runs `aquarun doctor` to verify Metal GPU access.

> If macOS's built-in Screen Sharing client still blocks loopback, connect to `127.0.0.1:5900` with TigerVNC Viewer and choose **Log in as yourself**, then minimize the window (do not log out).

### 3. Daily Usage
```bash
# Once after rebooting your Mac (opens virtual display & waits until ready)
aquarun connect

# Instant overview of session, SSH, config, and agent hooks (<0.2s; supports --json)
aquarun status
aquarun status --json

# Open the secondary desktop window anytime to watch or debug a failing test live
aquarun peek

# Manage config without hand-editing JSON
aquarun config show
aquarun config add-preserve studio/build
aquarun config add-extra-path ~/flutter/bin

# Inspect or reclaim shared cache space (/Users/Shared/aquarun)
aquarun clean --dry-run
aquarun clean             # clears runs, assets, old binaries
aquarun clean --all       # also clears synced workspaces

# Check for or install the latest verified GitHub Release
aquarun upgrade --check
aquarun upgrade

# Fast preflight check (Aqua session + SSH + Metal GPU)
aquarun check

# Step-by-step diagnostics with copy-paste fixes (supports --json)
aquarun doctor

# Run any GUI / XCUITest / Metal command from your repo root
# (works with Xcode/Swift, Rust/Tauri, Electron/Playwright, Python/MLX, Go, Flutter, mise, etc.)
aquarun xcodebuild test -scheme MyAppUITests -destination platform=macOS
aquarun cargo test --test ui_e2e
aquarun pnpm test:e2e
aquarun uv run pytest tests/ui/

# Preserve build/test artifact directories across runs (and auto-grant caller ACL back)
aquarun --preserve-path build -- xcodebuild test -scheme MyAppUITests -destination platform=macOS

# Stage large local models or fixtures via APFS CoW (0 extra disk)
aquarun --stage-asset MODEL_PATH=/path/to/model.gguf -- uv run pytest tests/ui/

# Add custom SDK directories to PATH inside the offscreen user session
aquarun --extra-path ~/flutter/bin -- flutter test integration_test/

# Run without syncing the current directory
aquarun --no-sync -- swift -e 'import Metal; print(MTLCreateSystemDefaultDevice()?.name ?? "NONE")'
```

## Configuration (`~/.config/aquarun/config.json`)

Created automatically by `aquarun init` with mode `0600`:

```json
{
  "user": "e2e",
  "ssh_key": "~/.ssh/id_e2e_local",
  "shared_root": "/Users/Shared/aquarun",
  "preserve_paths": ["build", "DerivedData"],
  "extra_paths": ["~/flutter/bin"]
}
```

Standard developer toolchains installed under the offscreen user's home (`~/.cargo/bin`, `~/go/bin`, `~/.volta/bin`, `~/.asdf/shims`, `~/.pyenv/shims`, `~/.rbenv/shims`, `~/.local/share/mise/shims`, `~/.local/bin`, `/opt/homebrew/bin`) are automatically added to `PATH` when present (if a repo contains `mise.toml` and `mise` is installed, `aquarun` also auto-runs `mise trust`/`install`; disable with `--no-mise`).

Override any field via CLI flags (`--user`, `--ssh-key`, `--shared-root`, `--timeout`, `--preserve-path`, `--extra-path`) or env vars (`AQUARUN_USER`, `AQUARUN_SSH_KEY`, `AQUARUN_SHARED_ROOT`, `AQUARUN_TIMEOUT`).

## GitHub Actions & Self-Hosted Runners

`aquarun` ships with a zero-dependency GitHub Composite Action ([`action.yml`](action.yml)) and `aquarun auto` subcommand so the **same workflow** works across GitHub-hosted `macos-15`, dedicated Mac minis, and daily-driver self-hosted Macs with zero boilerplate:

```yaml
- id: ui-e2e
  uses: sunny0826/aquarun@v0.3.2
  with:
    run: xcodebuild test -scheme MyAppUITests -destination platform=macOS
    preserve-paths: build,DerivedData
    unavailable-exit-code: "75"
```

- **Cloud runners / dedicated Mac minis** (no `aquarun` installed or no local config): runs transparently in foreground (`outputs.mode == foreground`, zero overhead).
- **Daily-driver self-hosted Mac** (`aquarun` configured & secondary session online): runs offscreen in `gui/<uid>` (`outputs.mode == offscreen`).
- **Configured Mac after reboot** (secondary session not reconnected yet): refuses to hijack your desktop and exits with `unavailable-exit-code` (`75` by default, `outputs.mode == unavailable`) so your workflow can cleanly fall back to a cloud runner.
- **Optional auto-install**: set `auto-install: "true"` to install a SHA-256 verified `aquarun` binary on macOS runners when missing (defaults to matching a semver action ref, otherwise latest release; override via `aquarun-version`, e.g. `"v0.3.2"` or `"latest"`).

> For fully unattended reboot-proof CI on a dedicated Mac mini, prefer single-user auto-login + an HDMI dummy plug + running `actions-runner` as a `LaunchAgent` (no second user needed).

### Manage macOS GitHub Runners (`aquarun runner`)

`aquarun` can also install, adopt, and operate self-hosted GitHub Actions runners on macOS with one binary:

```bash
aquarun runner up                            # one-shot idempotent up (derives repo from git origin)
aquarun runner up owner/repo --actor agent --json
aquarun runner up https://github.com/org/repo --wait-online 30
aquarun runner plan --json                 # read-only inventory: managed runners, legacy plists, Aqua/auth readiness
aquarun runner add --url https://github.com/org/repo --actor agent --json
aquarun runner adopt --actor agent --json /path/to/existing-runner
aquarun runner detach <id>                  # stop managing without deleting runner dir or _work
aquarun runner list --discover --remote --json
aquarun runner update --all --check
aquarun runner clean --all --work --dry-run
aquarun config add-user e2e2 --ssh-key ~/.ssh/id_e2e2   # register an additional offscreen user
aquarun runner up --mode offscreen --user e2e2           # bring up a runner for that user
aquarun runner doctor --json
aquarun runner ui                           # local loopback dashboard + audit stream
```

- **One-shot idempotent `up`**: `aquarun runner up` with no target derives the repository from the current directory's git `origin`, or accepts `owner/repo` / a full URL. It reuses an already running managed runner, starts a stopped one, adopts a single matching legacy runner in place, or installs and registers a new one. Supports `--dry-run`, `--no-adopt`, `--no-connect`, and `--wait-online <sec>`.
- **Automatic `offscreen` / `host` mode**: with an offscreen secondary user configured, runner management targets that user by default; otherwise it targets the current user. Override with `--mode host|offscreen`.
- **Per-runner directory isolation**: each runner defaults to `<runnerDir>/_aquarun/{tmp,cache}` for `TMPDIR` / `RUNNER_TEMP` / `XDG_CACHE_HOME` without overriding non-empty user values; disable with `--no-isolate-dirs`. `clean --work` only cleans the isolated `tmp`.
- **Per-user GUI serialization lock**: `aquarun` takes a cross-process lock (`<shared_root>/locks/gui-<uid>.lock`, auto-released on crash) before running commands in an offscreen Aqua session; skip with `--no-gui-lock` or `AQUARUN_NO_GUI_LOCK=1`.
- **Multiple offscreen users**: `aquarun config add-user <user> [--ssh-key <path>]` / `remove-user <user>` manage `offscreen_users`; `runner up --mode offscreen --user <user>` only matches that user's managed runners and shifts auto-assigned runner IDs when occupied (e.g. `repo-2`).
- **Agent-friendly planning and audit**: `plan --json` is read-only; mutations accept `--actor agent` and emit JSON receipts, warnings, next actions, and rollback commands into the local audit stream (`history`).
- **Existing runners**: `discover`/`adopt` take over an existing `actions.runner.*` LaunchAgent without re-registering or `chown`; `detach` never runs `config.sh remove` and never deletes `_work`.
- **Lightweight visual panel**: `aquarun runner ui` binds `127.0.0.1` with a session token, shows live states, logs, remnant plists, doctor warnings, and every Agent/CLI/UI action (supports `--read-only --no-open`).

## AI Coding Agent Integration

The Skill and global rule are embedded directly inside the `aquarun` binary (no repo clone needed). Run:

```bash
aquarun install-agent          # auto-detects Antigravity, Codex, and Claude Code
aquarun install-agent --dry-run
```

`aquarun init` runs this automatically. Installed hooks tell coding agents to auto-detect `aquarun`, run `aquarun check` first, and guide first-time setup (`aquarun init --non-interactive --json` + one-shot `sudo aquarun init --privileged`) or post-reboot reconnect (`aquarun connect --wait 0`) instead of blocking on TTY prompts or silently hijacking your screen.

## Security & Scope Notes

- Intended for **personal Apple Silicon development machines**, not multi-tenant servers.
- SSH connects strictly to `127.0.0.1` using a dedicated key; `~/.config/aquarun/config.json` is written with mode `0600`.
- `automationmodetool enable-automationmode-without-authentication` allows non-interactive XCUITest authorization on the machine—`aquarun init` asks explicitly before enabling it (`--skip-xcuitest` skips it).
- Verified on Apple Silicon macOS (including Metal 4 / Xcode XCUITest). Provided as-is under the [MIT License](LICENSE).
