#!/bin/sh
# First launch and the installed CLI share the same single Pure Go binary.
set -eu
resources=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
tarmac_bin="$resources/bin/tarmac"
export TARMAC_CONFIG_DIR="${TARMAC_CONFIG_DIR:-$HOME/.tarmac}"
case "${1:-}" in
install)
    mkdir -p "$HOME/.local/bin"
    for name in tarmac tarmacd tarmac-mcp; do
        target="$HOME/.local/bin/$name"
        if [ -L "$target" ] || { [ -e "$target" ] && ! /usr/bin/grep -q '^# TARMAC_MANAGED_WRAPPER$' "$target"; }; then
            echo "Existing custom command preserved: $target" >&2
            continue
        fi
        tmp=$(/usr/bin/mktemp "$target.XXXXXX")
        {
            printf '%s\n' '#!/bin/sh'
            printf '%s\n' '# TARMAC_MANAGED_WRAPPER'
            printf 'exec "%s" "%s" "$@"\n' "$resources/bootstrap.sh" "$name"
        } > "$tmp"
        chmod 755 "$tmp"
        mv -f "$tmp" "$target"
    done
    exec "$tarmac_bin" open --no-browser
    ;;
tarmac|tarmacd|tarmac-mcp)
    name=$1
    shift
    TARMAC_ENTRYPOINT="$name" exec "$tarmac_bin" "$@"
    ;;
*) exit 2 ;;
esac
