# macOS Offscreen UI E2E (`aquarun`)

When running native macOS GUI, XCUITest, or Metal GPU UI E2E tests on macOS:

1. **Auto-detect**: If `uname -s == Darwin`, `command -v aquarun` exists, the current user is not the offscreen test user, and the user did not explicitly request foreground execution, use `aquarun`.
2. **Preflight first, never hijack silently**: Run `aquarun check` first.
   - Exit `0`: execute `aquarun <original-command>`.
   - Non-zero (e.g. secondary Aqua desktop not logged in after reboot): **do NOT silently fall back to foreground execution**; stop and ask the user to run `aquarun connect` (or `aquarun init` for first-time setup) unless they explicitly approve foreground execution.
3. **Skip for headless tests**: Pure headless unit/integration tests that do not open GUI windows should run directly without `aquarun`.
4. **Keep repositories clean**: Never commit local offscreen usernames, SSH keys, or machine-specific wrapper scripts into project repositories.
