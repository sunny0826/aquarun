# aquarun

[中文文档](README.zh-CN.md)

## Overview

`aquarun` isolates native macOS graphical tests, UI automation suites, and Apple Silicon GPU workloads inside a dedicated secondary local user's offscreen desktop session. It keeps the primary desktop's pointer, keyboard focus, input method, and windows undisturbed while leaving target Git repositories untouched.

The same standalone static executable also manages local macOS self-hosted continuous integration runners with read-only planning, safe in-place adoption, non-destructive detachment, isolated runtime directories, and a host-local observability dashboard.

## Core Requirements and Capabilities

- **Non-intrusive offscreen execution**: Deliver local workspaces and artifacts into an isolated secondary macOS desktop session without mutating target repositories or stealing primary desktop focus.
- **Fail-closed availability semantics**: Refuse silent foreground takeover when an offscreen desktop is configured but unavailable; permit transparent foreground execution on unconfigured hosts or when explicitly approved.
- **Agent-ready automation**: Non-privileged setup, embedded AI coding agent integration installation, and structured readiness planning run directly without prompts or privilege escalation, returning explicit instructions for the remaining operating-system security touchpoints.
- **Local runner lifecycle management**: Plan, register, adopt, inspect, clean, update, detach, and remove macOS self-hosted runners with auditability and clear rollback paths.
- **Zero runtime dependencies**: Distribute as a standalone static macOS binary built purely from the Go standard library with cryptographic verification on remote downloads.

## Operating Boundaries

- **Target environment**: Designed for personal Apple Silicon development Macs and single-owner macOS build hosts, not multi-tenant servers.
- **Operating-system security touchpoints**: macOS intentionally restricts silent automation of privilege escalation, system sharing toggles, and initial interactive desktop sign-in; these remain explicit user actions.
- **System automation banner**: macOS displays a system-protected translucent automation indicator while UI automation runs, even though pointer, keyboard focus, clipboard, and application windows remain isolated to the secondary desktop.
- **Shared hardware resources**: Intensive GPU workloads continue to share Apple Silicon unified memory and compute bandwidth with the primary desktop.

## Navigating Concrete Context

Per the repository's zero-overlap documentation standard, concrete command usage, defaults, flags, network bindings, and deployment specifications live strictly in executable sources rather than prose:

- **Maintenance charter and century-scale principles**: [MAINTENANCE.md](MAINTENANCE.md)
- **Structured network topology, deployment, and governance contracts**: `architecture/`
- **Concrete CLI usage and defaults**: Invoke the compiled binary's built-in help or inspect the source code directly.
- **License**: [MIT](LICENSE)
