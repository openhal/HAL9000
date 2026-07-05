#!/usr/bin/env zsh
# HAL 9000 launcher — run from any directory
set -e

# Where the source lives (resolves symlinks)
SCRIPT_DIR="${0:A:h}" 2>/dev/null || SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"

# Install symlink to /usr/local/bin on first run
if [[ ! -L /usr/local/bin/hal9000 ]] || [[ "$(readlink /usr/local/bin/hal9000)" != "$SCRIPT_DIR/run.sh" ]]; then
    echo "\033[38;2;204;51;34mInstalling hal9000 to PATH...\033[0m"
    sudo ln -sf "$SCRIPT_DIR/run.sh" /usr/local/bin/hal9000
    echo "\033[38;2;80;220;80mInstalled. You can now run 'hal9000' from anywhere.\033[0m"
fi

# Auto-build if binary missing or sources changed
if [[ ! -f "$SCRIPT_DIR/hal9000.bin" ]] || [[ -n $(find "$SCRIPT_DIR" -maxdepth 1 -name '*.go' -newer "$SCRIPT_DIR/hal9000.bin" 2>/dev/null) ]]; then
    echo "\033[38;2;204;51;34mBuilding HAL 9000...\033[0m"
    (cd "$SCRIPT_DIR" && go build -o hal9000.bin .)
    echo "\033[38;2;80;220;80mReady.\033[0m"
fi

exec "$SCRIPT_DIR/hal9000.bin" "$@"
