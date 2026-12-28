# Maintenance Charter

## Purpose and Requirements

This repository exists to deliver a self-contained macOS tool that isolates graphical user interface testing, UI automation, and local GPU workloads inside a dedicated secondary local user's offscreen desktop session without disturbing the primary user's input focus, windows, or target Git repositories, while also managing local self-hosted continuous integration runners safely and transparently.

Every change must preserve four core product requirements:

- **Primary desktop isolation**: Never silently steal mouse, keyboard, focus, or foreground display when an offscreen desktop is configured but unavailable; require explicit user approval before foreground fallback.
- **Target repository cleanliness**: Never require target software repositories to commit machine-specific credentials, local usernames, or host wrapper scripts.
- **Explicit consent at operating-system boundaries**: Respect macOS security boundaries; keep privilege escalation, system sharing toggles, and initial interactive desktop sign-in as transparent user actions.
- **Safe, reversible runner lifecycle management**: Inspect before mutating, avoid destructive operations on active jobs, keep audit records sanitized, and provide deterministic rollback paths.

## Century-Scale (100-Year) Longevity Standard

This repository is engineered to remain understandable, verifiable, and maintainable across a 100-year horizon under rotating human and automated maintainers:

1. **Zero external dependencies**: Core runtime and repository verification rely strictly on the language standard library and operating-system primitives. External linters, third-party libraries, or transient service dependencies must not become prerequisites for building or verifying correctness.
2. **Single-command self-verification**: The standard language test suite is the sole authoritative verification gate for product behavior, structural integrity, architectural topology, comment prohibition, and documentation hygiene.
3. **Open, plain-text state**: All persisted configurations, descriptors, audit logs, and architectural manifests use plain UTF-8 structured formats with deterministic output and explicit fail-closed validation.
4. **Least privilege and minimal blast radius**: Local control planes bind strictly to host-local interfaces; remote downloads enforce cryptographic integrity checks; destructive operations validate path and ownership boundaries before acting.
5. **Additive evolution**: Persisted schemas, machine-readable outputs, and automation interfaces evolve additively. Breaking removals require a semantic major boundary and automated migration or explicit refusal tests.

## Four-Layer Authority Model

Each repository artifact belongs to exactly one authority layer with zero factual duplication across layers:

1. **Prose documentation** expresses only product requirements, system boundaries, maintenance principles, and irreducible human judgment criteria. It must never restate concrete code symbols, command flags, environment variable names, file paths, network addresses, port numbers, permission literals, exit codes, or release version numbers.
2. **Structured architecture manifests** express network topology, trust zones, storage contracts, build and release targets, continuous integration policies, and the governance rule registry in machine-validated structured files.
3. **Executable code** is the sole concrete context for implementation mechanics, command-line interfaces, defaults, wire protocols, and runtime assets compiled into the binary.
4. **Automated tests** are the sole enforcement mechanism for every convention, operational assumption, security boundary, edge-case judgment, and architectural invariant.

## Repository Maintenance Rules

1. **Zero comments in code**: Explanatory comments are forbidden across source code, scripts, templates, and workflow definitions. Only syntax directives mandated by the compiler or operating system loader are permitted. Clarity is achieved through naming, types, cohesive decomposition, and tests.
2. **Zero concrete intersection between prose documentation and code**: When code changes, prose documentation must not require synchronization unless fundamental product requirements or governance principles change. Concrete interfaces are discovered directly from executable code, structured manifests, and built-in help output.
3. **Encode every rule and judgment as a test**: Whenever a bug is fixed, an edge case is discovered, or an engineering convention is established, codify the constraint as an automated test that fails on violation. Never leave a machine-checkable convention in prose alone.
4. **Bidirectional architecture verification**: Any addition or change to network listeners, outbound hosts, inter-process channels, privilege boundaries, build targets, release artifacts, or repository file categories must update the structured architecture manifests and pass bidirectional verification tests.
5. **Runtime payloads are code**: Embedded assets compiled into the executable for downstream end-user tooling are classified as runtime product payloads, not repository prose documentation, and must be verified against executable command contracts by automated tests.
6. **Complete file classification**: Every file tracked in the repository must belong to a declared architectural class so unmanaged drift cannot accumulate over decades.
