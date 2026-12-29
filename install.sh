#!/usr/bin/env bash
set -euo pipefail

REPO_SLUG="sunny0826/aquarun"
BIN_DIR="${AQUARUN_BIN_DIR:-${HOME}/.local/bin}"
WITH_AGENT="${AQUARUN_WITH_AGENT:-auto}"

for arg in "$@"; do
  case "${arg}" in
    --with-skill|--with-agent) WITH_AGENT="1" ;;
    --no-agent|--without-agent) WITH_AGENT="0" ;;
    --help|-h)
      echo "Usage: install.sh [--with-agent|--no-agent]"
      echo "Env: AQUARUN_VERSION=v0.1.0  AQUARUN_BIN_DIR=~/.local/bin  AQUARUN_FORCE_DOWNLOAD=1  AQUARUN_WITH_AGENT=auto|1|0"
      exit 0
      ;;
  esac
done

SCRIPT_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi

mkdir -p "${BIN_DIR}"

if [ "${AQUARUN_FORCE_DOWNLOAD:-0}" != "1" ] && [ -n "${SCRIPT_DIR}" ] && [ -f "${SCRIPT_DIR}/cmd/aquarun/main.go" ] && command -v go >/dev/null 2>&1; then
  (
    cd "${SCRIPT_DIR}"
    VER="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
    CGO_ENABLED=0 go build -trimpath \
      -ldflags="-s -w -X github.com/sunny0826/aquarun/internal/aquarun.Version=${VER}" \
      -o "${BIN_DIR}/aquarun" ./cmd/aquarun
  )
  chmod 755 "${BIN_DIR}/aquarun"
  echo "Built and installed CLI: ${BIN_DIR}/aquarun"
else
  if [ "$(uname -s)" != "Darwin" ]; then
    echo "ERROR: aquarun requires macOS (detected $(uname -s))." >&2
    exit 1
  fi
  RAW_ARCH="$(uname -m)"
  case "${RAW_ARCH}" in
    arm64|aarch64) ARCH="arm64" ;;
    x86_64) ARCH="amd64" ;;
    *) echo "ERROR: unsupported architecture: ${RAW_ARCH}" >&2; exit 1 ;;
  esac

  TAG="${AQUARUN_VERSION:-}"
  if [ "${TAG}" = "latest" ]; then
    TAG=""
  elif [ -n "${TAG}" ] && [ "${TAG#v}" = "${TAG}" ]; then
    TAG="v${TAG}"
  fi
  if [ -z "${TAG}" ]; then
    API_URL="https://api.github.com/repos/${REPO_SLUG}/releases/latest"
    TOKEN="${AQUARUN_GITHUB_TOKEN:-}"
    if [ -n "${TOKEN}" ]; then
      case "${TOKEN}" in
        *$'\n'*|*$'\r'*|*'"'*)
          echo "ERROR: invalid characters in GitHub token" >&2
          exit 1
          ;;
      esac
      API_JSON="$(printf 'header = "Authorization: Bearer %s"\n' "${TOKEN}" | curl --proto '=https' --tlsv1.2 -fsSL -K - -H "Accept: application/vnd.github+json" "${API_URL}")"
    else
      API_JSON="$(curl --proto '=https' --tlsv1.2 -fsSL -H "Accept: application/vnd.github+json" "${API_URL}")"
    fi
    TAG="$(printf '%s\n' "${API_JSON}" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  fi
  if [ -z "${TAG}" ]; then
    echo "ERROR: failed to resolve latest release tag from GitHub (set AQUARUN_VERSION=v0.1.0 to override)." >&2
    exit 1
  fi
  if ! [[ "${TAG}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$ ]]; then
    echo "ERROR: invalid release tag: ${TAG}" >&2
    exit 1
  fi
  VER="${TAG#v}"
  ARCHIVE="aquarun_${VER}_darwin_${ARCH}.tar.gz"
  BASE_URL="https://github.com/${REPO_SLUG}/releases/download/${TAG}"

  TMP_DIR="$(mktemp -d)"
  trap 'rm -rf "${TMP_DIR}"' EXIT

  echo "Downloading ${ARCHIVE} (${TAG})..."
  curl --proto '=https' --tlsv1.2 -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMP_DIR}/${ARCHIVE}"
  curl --proto '=https' --tlsv1.2 -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt"

  EXPECTED_SHA="$(awk -v f="${ARCHIVE}" '$2 == f { print $1 }' "${TMP_DIR}/checksums.txt")"
  if [ -z "${EXPECTED_SHA}" ]; then
    echo "ERROR: checksum entry missing for ${ARCHIVE}" >&2
    exit 1
  fi
  ACTUAL_SHA="$(shasum -a 256 "${TMP_DIR}/${ARCHIVE}" | awk '{ print $1 }')"
  if [ "${EXPECTED_SHA}" != "${ACTUAL_SHA}" ]; then
    echo "ERROR: SHA-256 mismatch for ${ARCHIVE} (expected ${EXPECTED_SHA}, got ${ACTUAL_SHA})" >&2
    exit 1
  fi

  tar -C "${TMP_DIR}" -xzf "${TMP_DIR}/${ARCHIVE}" aquarun
  install -m 755 "${TMP_DIR}/aquarun" "${BIN_DIR}/aquarun"
  echo "Installed verified CLI (${TAG}): ${BIN_DIR}/aquarun"
fi

if [ "${WITH_AGENT}" = "1" ]; then
  "${BIN_DIR}/aquarun" install-agent
elif [ "${WITH_AGENT}" = "auto" ] && [ -z "${CI:-}" ] && [ -z "${GITHUB_ACTIONS:-}" ]; then
  if [ -d "${HOME}/.agents" ] || [ -d "${HOME}/.gemini" ] || [ -d "${HOME}/.codex" ] || [ -d "${HOME}/.claude" ]; then
    "${BIN_DIR}/aquarun" install-agent
  fi
fi

case ":${PATH}:" in
  *":${BIN_DIR}:"*) ;;
  *)
    echo ""
    echo "NOTE: ${BIN_DIR} is not in your PATH. Add it to your shell profile:"
    echo "  export PATH=\"${BIN_DIR}:\$PATH\""
    ;;
esac

echo "Next steps:"
echo "  Interactive terminal: run 'aquarun init' (or 'aquarun status' if already configured)."
echo "  AI agents / scripts:  run 'aquarun init --non-interactive --json' (no sudo, non-blocking; creates SSH key & config, installs agent skill/rules, and returns ordered next_actions)."
