# aquarun

[中文文档](README.zh-CN.md)

Run macOS native GUI tests, XCUITest suites, and Apple Silicon Metal GPU workloads in a secondary local macOS user's offscreen Aqua desktop—without hijacking your primary mouse, keyboard focus, input method, or windows, and without modifying target Git repositories.

Single static Go binary (`CGO_ENABLED=0`, zero runtime dependencies) for Apple Silicon developer Macs, AI coding agents, and macOS self-hosted GitHub Actions runners.

## Quick Start

### 1. Install

```bash
curl -fsSL https://raw.githubusercontent.com/sunny0826/aquarun/main/install.sh | bash
```

Also available via `CGO_ENABLED=0 go install github.com/sunny0826/aquarun/cmd/aquarun@latest` or [GitHub Releases](https://github.com/sunny0826/aquarun/releases).

### 2. Initialize (one-time)

```bash
aquarun init
```

`aquarun init` checks prerequisites (local user `e2e`, Screen Sharing, Remote Login), configures loopback SSH and `~/.config/aquarun/config.json`, installs AI agent hooks, opens the secondary desktop login (**Log in as yourself**, then minimize), and verifies Metal GPU access. To let an AI agent drive setup instead, follow the [Agent Guide](#agent-guide).

### 3. Daily Usage

```bash
aquarun connect              # reconnect offscreen desktop once after reboot
aquarun check                # fast preflight (Aqua session + SSH + Metal GPU)
aquarun xcodebuild test -scheme MyAppUITests -destination platform=macOS
aquarun peek                 # open the offscreen desktop live for debugging
aquarun status               # quick overview (supports --json)
aquarun doctor               # step-by-step diagnostics (supports --json)
```

Common run flags:
- `--preserve-path <dir>`: keep build/cache paths across syncs and grant caller ACLs back.
- `--sync-back <dir>`: copy failure artifacts/results back to the host workspace after the run.
- `--stage-asset ENV=/local/path`: expose large local models/fixtures via APFS copy-on-write.

Manage persistent settings via `aquarun config`, reclaim shared cache via `aquarun clean`, update via `aquarun upgrade`, and run `aquarun --help` for all flags.

## Agent Guide

`aquarun` embeds its agent Skill and rules directly in the binary (source: [skills/aquarun/SKILL.md](skills/aquarun/SKILL.md), [rules/aquarun.md](rules/aquarun.md)).

### Install Agent Hooks

```bash
aquarun install-agent            # auto-detects Antigravity, Codex, and Claude Code
aquarun install-agent --dry-run  # preview files without writing
```

(`aquarun init` runs this automatically unless `--skip-agent` is passed.)

### Operating Rules for AI Agents

- **Preflight first, never hijack silently**: run `aquarun check` before launching GUI/XCUITest/Metal tests. If it fails, do not fall back to foreground execution unless the user explicitly approves.
- **Skip for headless tests**: run pure headless unit tests directly without `aquarun`.
- **Never block or ask for secrets**: do not run interactive `aquarun init`, do not run `sudo` directly, and never ask users for passwords or long-lived GitHub PATs in chat.
- **Keep repos clean**: never commit local usernames, SSH keys, or machine-specific wrapper scripts into project repositories.

### Standard Agent Workflows

**1. First-time setup (non-interactive)**
1. Install the binary via `install.sh` if `command -v aquarun` is missing.
2. Run `aquarun init --non-interactive --json`.
3. Resolve `next_actions` one user step at a time, re-running `aquarun init --non-interactive --json` after each confirmation:
   - `kind == "user_sudo"`: give the user the exact `command` to run in their terminal.
   - `kind == "system_settings"`: run `open "<pane_url>"` and list the `missing` toggles to enable.
   - `kind == "connect_gui"`: run `aquarun connect --wait 0` and ask the user to log in (**Log in as yourself**) and minimize.
4. When `ready` is `true`, verify with `aquarun check`.

**2. Run offscreen UI / Metal E2E**
1. Run `aquarun check`.
2. On exit `0`, run `aquarun [--preserve-path <dir>] [--sync-back <dir>] [--stage-asset ENV=/path] -- <test-command>`.
3. On non-zero exit, inspect with `aquarun status --json` or `aquarun doctor --json`. If the session is offline after reboot, run `aquarun connect --wait 0` and ask the user to log in.

**3. Manage macOS GitHub Runners**
1. Inspect read-only first: `aquarun runner plan --json`.
2. Summarize the planned mode (`offscreen`/`host`), target user, directory, legacy adoption, auth source (`gh` / env token), and rollback command, then get user confirmation.
3. Execute idempotently: `aquarun runner up [owner/repo] --actor agent --json`.
4. Return the JSON receipt, status, rollback command, and point the user to `aquarun runner ui` for live state and audit history.

## GitHub Actions & Self-Hosted Runners

Use the composite action ([`action.yml`](action.yml)) so one workflow works across GitHub-hosted `macos-*` runners, dedicated Mac minis, and daily-driver self-hosted Macs:

```yaml
- id: ui-e2e
  uses: sunny0826/aquarun@v0.3.2
  with:
    run: xcodebuild test -scheme MyAppUITests -destination platform=macOS
    preserve-paths: build,DerivedData
    unavailable-exit-code: "75"
```

When `aquarun` is configured and online, tests run offscreen (`outputs.mode == offscreen`); if offline after reboot, it exits `75` instead of hijacking the screen (`outputs.mode == unavailable`); on unconfigured runners it runs in foreground (`outputs.mode == foreground`). Set `auto-install: "true"` to install `aquarun` automatically when missing.

Manage local macOS self-hosted runners with the same binary:

```bash
aquarun runner plan --json               # read-only inventory & readiness check
aquarun runner up [owner/repo]           # idempotent start, adopt, or register (defaults to git origin)
aquarun runner list --discover --remote  # inspect managed & unmanaged runners
aquarun runner doctor --json             # runner diagnostics
aquarun runner ui                        # local 127.0.0.1 dashboard & audit stream
```

Run `aquarun runner --help` for full subcommands (`add`, `adopt`, `detach`, `update`, `clean`, `logs`, `remove`, `history`) and multi-user options.

## Boundaries & License

- **Target machines**: intended for personal Apple Silicon development Macs, not multi-tenant servers. SSH connects strictly to `127.0.0.1` with a dedicated key and `0600` config.
- **XCUITest banner**: macOS's SIP-protected `AutomationModeUI` displays a translucent *"Automation Running"* banner during XCUITest (input, focus, and windows stay isolated). Use a headless Tart VM if you need zero banner without real Metal GPU compute.
- **Shared hardware**: heavy Metal GPU workloads share Apple Silicon unified memory and GPU bandwidth with your primary desktop.
- **License**: [MIT](LICENSE).
