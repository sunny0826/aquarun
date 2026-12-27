#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN_DIR="${HOME}/.local/bin"
SKILL_DIR="${HOME}/.agents/skills/aquarun"

mkdir -p "${BIN_DIR}"
(
  cd "${REPO_DIR}"
  VER="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/sunny0826/aquarun/internal/aquarun.Version=${VER}" -o "${BIN_DIR}/aquarun" ./cmd/aquarun
)
chmod 755 "${BIN_DIR}/aquarun"
echo "Installed CLI: ${BIN_DIR}/aquarun"

if [ "${1:-}" = "--with-skill" ]; then
  mkdir -p "${SKILL_DIR}"
  cp "${REPO_DIR}/skills/aquarun/SKILL.md" "${SKILL_DIR}/SKILL.md"
  echo "Installed skill: ${SKILL_DIR}/SKILL.md"
fi

echo "Next step: run 'aquarun init' (or 'aquarun doctor' if already configured)."
