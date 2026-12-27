---
name: aquarun
description: "Run macOS native GUI, XCUITest, or Metal GPU E2E tests in a secondary local macOS user's offscreen Aqua desktop via aquarun without stealing the primary desktop's mouse, keyboard focus, or windows."
---

# macOS Offscreen UI E2E (`aquarun`)

Use `aquarun` when running macOS native GUI, XCUITest, or Metal GPU E2E tests on a daily-driver Mac so the primary desktop stays uninterrupted and zero offscreen plumbing is committed to project repositories.

## Workflow

1. Run a preflight check before launching native UI tests:
   ```bash
   aquarun check
   ```
   - Exit `0`: wrap the test command with `aquarun <original-command>`.
   - Non-zero: run `aquarun doctor` and ask the user to run `aquarun connect` (after reboot) or `aquarun init` (first-time setup). **Do not silently fall back to foreground execution** unless the user explicitly asks.
2. Run UI E2E from the project root (syncs uncommitted edits via incremental `rsync`, preserves configured build/cache paths, and grants caller ACLs back on preserved artifact directories):
   ```bash
   aquarun --preserve-path build -- xcodebuild test -scheme MyAppUITests -destination platform=macOS
   ```
3. Stage large local models or fixtures via APFS copy-on-write (zero extra disk):
   ```bash
   aquarun --stage-asset MODEL_PATH=/path/to/model.gguf -- pytest tests/ui/
   ```
4. Skip `aquarun` for headless unit tests (`go test`, `vitest`, `pytest` without GUI) that do not open windows.

## Boundaries

- XCUITest triggers macOS's system-wide `AutomationModeUI` banner while active (SIP-protected); mouse cursor, keyboard focus, IME, clipboard, and app windows remain isolated to the secondary desktop.
- Heavy Metal GPU workloads still share Apple Silicon unified memory and GPU compute bandwidth with the primary desktop.
