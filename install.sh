#!/bin/sh
# tracepack installer — downloads the matching prebuilt binary from GitHub Releases.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/chinmaya-nw/tracepack/main/install.sh | sh
#
# Optional overrides (env vars or flags):
#   TRACEPACK_REPO="owner/repo"      or  --repo owner/repo
#   TRACEPACK_VERSION="v0.1.0"       or  --version v0.1.0   (default: latest)
#   TRACEPACK_INSTALL_DIR="/dir"     or  --dir /dir         (default: ~/.local/bin)
#   TRACEPACK_SKIP_CHECKSUM=1        or  --skip-checksum

set -eu

# Change this once after pushing the repository to GitHub.
DEFAULT_REPO="chinmaya-nw/tracepack"

REPO="${TRACEPACK_REPO:-$DEFAULT_REPO}"
VERSION="${TRACEPACK_VERSION:-latest}"
INSTALL_DIR="${TRACEPACK_INSTALL_DIR:-$HOME/.local/bin}"
SKIP_CHECKSUM="${TRACEPACK_SKIP_CHECKSUM:-0}"

usage() {
  cat <<EOF
tracepack installer

Usage:
  sh install.sh [options]

Options:
  --repo OWNER/REPO    GitHub repository (default: $DEFAULT_REPO, or \$TRACEPACK_REPO)
  --version TAG        Release tag, e.g. v0.1.0 (default: latest, or \$TRACEPACK_VERSION)
  --dir PATH           Install directory (default: \$HOME/.local/bin, or \$TRACEPACK_INSTALL_DIR)
  --skip-checksum      Skip SHA-256 verification against checksums.txt
  -h, --help           Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --repo)
      [ $# -ge 2 ] || { echo "error: --repo requires a value" >&2; exit 1; }
      REPO="$2"
      shift 2
      ;;
    --version)
      [ $# -ge 2 ] || { echo "error: --version requires a value" >&2; exit 1; }
      VERSION="$2"
      shift 2
      ;;
    --dir)
      [ $# -ge 2 ] || { echo "error: --dir requires a value" >&2; exit 1; }
      INSTALL_DIR="$2"
      shift 2
      ;;
    --skip-checksum)
      SKIP_CHECKSUM=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

if [ "$REPO" = "OWNER/tracepack" ] || [ -z "$REPO" ]; then
  echo "error: set DEFAULT_REPO in install.sh or pass TRACEPACK_REPO=\"your-org/your-repo\" (or --repo)." >&2
  exit 1
fi

# Detect OS
UNAME_S="$(uname -s)"
EXT=""
case "$UNAME_S" in
  Darwin)
    OS="darwin"
    ;;
  Linux)
    OS="linux"
    ;;
  MINGW*|MSYS*|CYGWIN*)
    OS="windows"
    EXT=".exe"
    ;;
  *)
    echo "error: unsupported OS: $UNAME_S" >&2
    exit 1
    ;;
esac

# Detect Architecture
UNAME_M="$(uname -m)"
case "$UNAME_M" in
  arm64|aarch64)
    ARCH="arm64"
    ;;
  x86_64|amd64)
    ARCH="amd64"
    ;;
  *)
    echo "error: unsupported architecture: $UNAME_M" >&2
    exit 1
    ;;
esac

# On Apple Silicon running under Rosetta 2, prefer native arm64 binary.
if [ "$OS" = "darwin" ] && [ "$ARCH" = "amd64" ]; then
  if [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = "1" ]; then
    ARCH="arm64"
  fi
fi

# Windows releases currently ship amd64 only.
if [ "$OS" = "windows" ] && [ "$ARCH" = "arm64" ]; then
  ARCH="amd64"
fi

ASSET="tracepack-${OS}-${ARCH}${EXT}"
if [ -n "${TRACEPACK_BASE_URL:-}" ]; then
  BASE_URL="${TRACEPACK_BASE_URL%/}"
elif [ "$VERSION" = "latest" ]; then
  BASE_URL="https://github.com/${REPO}/releases/latest/download"
else
  BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
fi
DOWNLOAD_URL="${BASE_URL}/${ASSET}"
CHECKSUMS_URL="${BASE_URL}/checksums.txt"

download() {
  url="$1"
  out="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fL --retry 3 --retry-delay 1 -o "$out" "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$out" "$url"
  else
    echo "error: curl or wget is required to download tracepack" >&2
    exit 1
  fi
}

sha256_file() {
  file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print $1}'
  else
    echo ""
  fi
}

TMP_DIR="$(mktemp -d 2>/dev/null || mktemp -d -t tracepack)"
trap 'rm -rf "$TMP_DIR"' EXIT INT TERM

TMP_BIN="${TMP_DIR}/${ASSET}"
TMP_SUMS="${TMP_DIR}/checksums.txt"

echo "Downloading ${ASSET} from ${REPO} (${VERSION})..."
download "$DOWNLOAD_URL" "$TMP_BIN"

if [ "$SKIP_CHECKSUM" != "1" ]; then
  if download "$CHECKSUMS_URL" "$TMP_SUMS" 2>/dev/null; then
    EXPECTED="$(awk -v f="$ASSET" '$2 == f || $2 == ("*" f) || $2 == ("dist/" f) {print $1; exit}' "$TMP_SUMS")"
    if [ -n "$EXPECTED" ]; then
      ACTUAL="$(sha256_file "$TMP_BIN")"
      if [ -n "$ACTUAL" ]; then
        if [ "$ACTUAL" != "$EXPECTED" ]; then
          echo "error: checksum mismatch for ${ASSET}" >&2
          echo "  expected: $EXPECTED" >&2
          echo "  actual:   $ACTUAL" >&2
          exit 1
        fi
        echo "Verified SHA-256 checksum."
      fi
    fi
  fi
fi

mkdir -p "$INSTALL_DIR"
TARGET="${INSTALL_DIR}/tracepack${EXT}"
mv "$TMP_BIN" "$TARGET"
chmod +x "$TARGET"

# Clear quarantine attribute on macOS if present.
if [ "$OS" = "darwin" ] && command -v xattr >/dev/null 2>&1; then
  xattr -d com.apple.quarantine "$TARGET" 2>/dev/null || true
fi

echo ""
echo "Installed tracepack to: ${TARGET}"
"$TARGET" --version || true

case ":${PATH}:" in
  *":${INSTALL_DIR}:"*)
    echo ""
    echo "Run it now:"
    echo "  tracepack"
    ;;
  *)
    echo ""
    echo "Note: ${INSTALL_DIR} is not in your PATH yet."
    echo "Run directly:"
    echo "  ${TARGET}"
    echo ""
    echo "Or add it to your shell profile:"
    echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
    ;;
esac
