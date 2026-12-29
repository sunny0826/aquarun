# aquarun

[中文文档](README.zh-CN.md)

`aquarun` runs native macOS GUI tests, UI automation suites, and Apple Silicon GPU workloads inside a dedicated secondary local user's offscreen desktop—keeping your primary pointer, keyboard focus, windows, and target Git repositories untouched—and manages local macOS GitHub self-hosted runners from the same zero-dependency static binary.

## Connect with an AI Coding Agent

Give your coding agent (Antigravity, Codex, Claude Code, or any skill-compatible agent) this repository URL and state your goal in plain language—for example, installing `aquarun` on this Mac or managing a local GitHub runner.

> **Agent Playbook**: Follow [skills/aquarun/SKILL.md](skills/aquarun/SKILL.md) for step-by-step operations and [rules/aquarun.md](rules/aquarun.md) for always-on rules. Run [install.sh](install.sh) first if the binary is not installed yet.

### Highlights

- **One-prompt cold start**: The agent installs the cryptographically verified binary, registers embedded skills and rules for detected local agents, sets up loopback SSH credentials and config without privilege escalation or prompts, and guides you through the remaining macOS security confirmations (one terminal privilege command, System Sharing toggle, and first virtual desktop sign-in) with automatic re-checks and Metal GPU verification.
- **Fail-closed offscreen execution**: Native GUI, XCUITest, and Metal UI suites run offscreen automatically while pure headless tests run directly; if a configured offscreen desktop is offline, `aquarun` refuses to silently hijack your foreground screen.
- **Plan-first GitHub runner management**: Before changing the machine, the agent presents a read-only plan (offscreen vs. host mode, isolated runtime directories, legacy adoption vs. fresh install, custom machine name, credential source without pasting tokens in chat, and exact rollback path), verifies the runner comes online, and hands off a host-local observability dashboard with a sanitized audit stream.
- **Zero runtime dependencies**: Standalone static macOS binary built purely from the Go standard library, leaving target repositories clean with no checked-in wrapper scripts or host credentials.

## Operating Boundaries

- **Scope**: Personal Apple Silicon development Macs and single-owner macOS build hosts, not multi-tenant servers.
- **macOS security touchpoints**: Privilege escalation, system sharing switches, and initial virtual desktop sign-in remain explicit user actions.
- **Visible trade-offs**: macOS keeps a system-protected translucent automation banner visible during UI automation (while input and windows stay isolated), and heavy GPU workloads still share Apple Silicon unified memory and compute bandwidth.

## Concrete Reference

Per the repository's zero-overlap documentation standard, concrete flags, paths, network bindings, and schemas live strictly in executable sources and structured manifests:

- **Agent operational guide and rules**: [skills/aquarun/SKILL.md](skills/aquarun/SKILL.md) · [rules/aquarun.md](rules/aquarun.md)
- **Installer and CI composite action**: [install.sh](install.sh) · [action.yml](action.yml)
- **Maintenance charter and architecture contracts**: [MAINTENANCE.md](MAINTENANCE.md) · `architecture/`
- **CLI usage and defaults**: Invoke the compiled binary's built-in help or inspect the source code directly.
- **License**: [MIT](LICENSE)
