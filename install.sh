#!/bin/sh
# Build gh-agent and install it to $PREFIX/bin (default ~/.local/bin).
set -eu
cd "$(dirname "$0")"
PREFIX="${PREFIX:-$HOME/.local}"
VERSION="${VERSION:-0.1.0}"
GO="$(command -v go || echo "$HOME/.local/go/bin/go")"
"$GO" build -trimpath -ldflags "-s -w -X gh-agent/internal/cli.Version=$VERSION" -o bin/gh-agent ./cmd/gh-agent
install -d "$PREFIX/bin"
install -m 755 bin/gh-agent "$PREFIX/bin/gh-agent"
echo "Installed $PREFIX/bin/gh-agent ($("$PREFIX/bin/gh-agent" --version))"
