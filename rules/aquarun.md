# macOS Offscreen UI E2E (`aquarun`)

When running native macOS GUI, XCUITest, or Metal GPU UI E2E tests on macOS (or setting up `aquarun`):

1. **Auto-detect**: If `uname -s == Darwin`, `command -v aquarun` exists, the current user is not the offscreen test user, and the user did not explicitly request foreground execution, use `aquarun`.
2. **Preflight first, never hijack silently**: Run `aquarun check` first.
   - Exit `0`: execute `aquarun <original-command>`.
   - Non-zero: **do NOT silently fall back to foreground execution** unless the user explicitly approves. Run `aquarun init --non-interactive --json` (first-time setup) or `aquarun connect --wait 0` (offline after reboot) and guide the user through the remaining macOS touchpoints.
3. **Skip for headless tests**: Pure headless unit/integration tests that do not open GUI windows should run directly without `aquarun`.
4. **Keep repositories clean**: Never commit local offscreen usernames, SSH keys, or machine-specific wrapper scripts into project repositories.
5. **GitHub runner management**: Before adding, adopting, removing, or cleaning a GitHub runner, run `aquarun runner plan --json` read-only first; explain the selected `offscreen`/`host` mode, target user, directory, legacy adoption, token source, and undo/rollback command to the user and get confirmation. Never ask the user to paste a long-lived PAT into chat. Execute mutations with `--actor agent --json`, and tell the user they can open `aquarun runner ui` anytime to see live state and the transparent operation audit stream.
