#!/bin/sh
# First launch and the installed CLI share the same per-user runtime.
set -eu
resources=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
runtime="$resources/runtime"
export TARMAC_CONFIG_DIR="${TARMAC_CONFIG_DIR:-$HOME/.tarmac}"
export PYTHONDONTWRITEBYTECODE=1
case "$1" in
install)
    mkdir -p "$HOME/.local/bin"
    for name in tarmac tarmacd tarmac-mcp; do
        target="$HOME/.local/bin/$name"
        if [ -L "$target" ] || { [ -e "$target" ] && ! /usr/bin/grep -q '^# TARMAC_MANAGED_WRAPPER$' "$target"; }; then
            echo "已有自定义命令，保留 $target" >&2
            continue
        fi
        tmp=$(/usr/bin/mktemp "$target.XXXXXX")
        echo '#!/bin/sh' > "$tmp"
        echo '# TARMAC_MANAGED_WRAPPER' >> "$tmp"
        "$runtime/bin/python3.12" -IB -c 'import shlex,sys; print("exec " + shlex.quote(sys.argv[1]) + " " + sys.argv[2] + " \"$@\"")' "$resources/bootstrap.sh" "$name" >> "$tmp"
        chmod 755 "$tmp"
        mv -f "$tmp" "$target"
    done
    exec "$runtime/bin/python3.12" -IB "$runtime/bin/tarmac" open --no-browser
    ;;
tarmac|tarmacd|tarmac-mcp)
    name=$1
    shift
    exec "$runtime/bin/python3.12" -IB "$runtime/bin/$name" "$@"
    ;;
*) exit 2 ;;
esac
