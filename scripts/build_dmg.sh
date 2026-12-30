#!/bin/sh
# Build and verify the offline Apple Silicon Pure Go + Swift Tarmac v1.0.2 DMG.
set -eu

REPO=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
OUTPUT="${1:?Usage: scripts/build_dmg.sh <output-dir> [license-path]}"
LICENSE_SRC="${2:-$REPO/LICENSE}"
VERSION="1.0.2"
IMAGE="Tarmac-v${VERSION}-Installer.dmg"
GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/.local/bin/go")}"

mkdir -p "$OUTPUT"
STAGE_PARENT=$(/usr/bin/mktemp -d "$OUTPUT/.stage-v1.XXXXXX")
MOUNT_DEV=""
cleanup() {
    if [ -n "$MOUNT_DEV" ]; then
        /usr/bin/hdiutil detach -quiet "$MOUNT_DEV" >/dev/null 2>&1 || /usr/bin/hdiutil detach -force -quiet "$MOUNT_DEV" >/dev/null 2>&1 || true
    fi
    rm -rf "$STAGE_PARENT"
}
trap cleanup EXIT

# Privacy & hygiene gate: blocks private state files, Python runtime files, unexpected symlinks,
# host/volume identifiers, and credential patterns across staged and mounted DMG trees.
assert_clean() {
    TARGET_ROOT="$1"
    OUT_VOL_NAME=""
    case "$OUTPUT" in
        /Volumes/*)
            OUT_VOL_NAME=$(printf '%s' "$OUTPUT" | /usr/bin/awk -F/ '{print $3}')
            ;;
    esac
    FILE_COUNT=0
    TMP_LIST="$STAGE_PARENT/scan-files.txt"
    /usr/bin/find "$TARGET_ROOT" -mindepth 1 > "$TMP_LIST"
    while IFS= read -r entry; do
        rel="${entry#"$TARGET_ROOT"/}"
        if [ -L "$entry" ]; then
            link_target=$(/usr/bin/readlink "$entry")
            if [ "$rel" = "Applications" ] && [ "$link_target" = "/Applications" ]; then
                continue
            fi
            echo "ERROR: Unexpected symlink in DMG: $rel -> $link_target" >&2
            exit 1
        fi
        [ -f "$entry" ] || continue
        FILE_COUNT=$((FILE_COUNT + 1))
        base=$(basename "$entry")
        case "$base" in
            .env|models.yaml|daemon.json|.DS_Store)
                echo "ERROR: Private state file in DMG: $rel" >&2
                exit 1
                ;;
            *.db|*.sqlite|*.sqlite3|*.log|*.pyc|*.pyo|*.py|*.grist|*.env|*.key)
                echo "ERROR: Disallowed state or Python file in DMG: $rel" >&2
                exit 1
                ;;
        esac
        # Scan file path and binary/text bytes for host home, external volume name, and credentials.
        if [ -n "${HOME:-}" ] && /usr/bin/grep -aFq -- "$HOME" "$entry"; then
            echo "ERROR: Host home path leaked in $rel" >&2
            exit 1
        fi
        if [ -n "$OUT_VOL_NAME" ] && /usr/bin/grep -aFq -- "$OUT_VOL_NAME" "$entry"; then
            echo "ERROR: External volume name leaked in $rel" >&2
            exit 1
        fi
        if /usr/bin/grep -aEq -- '-----BEGIN (RSA |EC |OPENSSH )?PRIVATE KEY-----|(sk-proj-|ghp_|gho_|hf_)[A-Za-z0-9_-]{20,}|192\.168\.[0-9]+\.[0-9]+' "$entry"; then
            echo "ERROR: Credential or private LAN IP leaked in $rel" >&2
            exit 1
        fi
        if [ -n "${TARMAC_FORBIDDEN_TERMS:-}" ]; then
            OLD_IFS="$IFS"
            IFS='|'
            for term in $TARMAC_FORBIDDEN_TERMS; do
                [ -z "$term" ] && continue
                if /usr/bin/grep -aFq -- "$term" "$entry"; then
                    IFS="$OLD_IFS"
                    echo "ERROR: Forbidden term matched in $rel" >&2
                    exit 1
                fi
            done
            IFS="$OLD_IFS"
        fi
    done < "$TMP_LIST"
    echo "Verified $FILE_COUNT clean files in $TARGET_ROOT"
}

STAGE="$STAGE_PARENT/image"
APP="$STAGE/Tarmac.app"
CONTENTS="$APP/Contents"
MACOS="$CONTENTS/MacOS"
RES="$CONTENTS/Resources"
mkdir -p "$MACOS" "$RES/bin"

# 1. Build Pure Go arm64 single binary (zero CGo, zero embedded Python)
(
    cd "$REPO"
    GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 "$GO_BIN" build \
        -trimpath \
        -ldflags="-s -w -X github.com/gkgy/tarmac/internal/version.Version=${VERSION}" \
        -o "$RES/bin/tarmac" \
        ./cmd/tarmac
)
chmod 755 "$RES/bin/tarmac"

# 2. Compile native Swift desktop shell (Apple Silicon arm64)
DESKTOP_DIR="$REPO/desktop"
/usr/bin/swiftc -parse-as-library -O -target arm64-apple-macos14.0 \
    "$DESKTOP_DIR"/*.swift \
    -o "$MACOS/Tarmac"
chmod 755 "$MACOS/Tarmac"

# 3. Copy desktop JS, icon, aircraft silhouettes, bootstrap.sh, and LICENSE
cp "$DESKTOP_DIR/Airfield.js" "$RES/Airfield.js"
cp "$REPO/scripts/bootstrap.sh" "$RES/bootstrap.sh"
chmod 755 "$RES/bootstrap.sh"
if [ -f "$LICENSE_SRC" ]; then
    cp "$LICENSE_SRC" "$RES/LICENSE"
fi
if [ -f "$REPO/assets/Tarmac.icns" ]; then
    cp "$REPO/assets/Tarmac.icns" "$RES/Tarmac.icns"
fi

# Extract aircraft silhouette SVGs from embedded dashboard.html
DASH="$REPO/internal/webui/static/dashboard.html"
for tier in exclusive warm micro; do
    path_d=$(/usr/bin/sed -nE "s/^  ${tier}: \"([Mm0-9a-zA-Z., -]+)\",$/\1/p" "$DASH" | head -n 1)
    if [ -n "$path_d" ]; then
        printf '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path d="%s"/></svg>' "$path_d" > "$RES/${tier}.svg"
    fi
done

# 4. Write sanitized Info.plist (CFBundleShortVersionString = 1.0.2, local.tarmac.launcher)
cat > "$CONTENTS/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key>
	<string>zh_CN</string>
	<key>CFBundleDisplayName</key>
	<string>Tarmac</string>
	<key>CFBundleExecutable</key>
	<string>Tarmac</string>
	<key>CFBundleIconFile</key>
	<string>Tarmac</string>
	<key>CFBundleIdentifier</key>
	<string>local.tarmac.launcher</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>Tarmac</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>${VERSION}</string>
	<key>CFBundleVersion</key>
	<string>${VERSION}</string>
	<key>LSApplicationCategoryType</key>
	<string>public.app-category.utilities</string>
	<key>LSMinimumSystemVersion</key>
	<string>14.0</string>
	<key>LSMultipleInstancesProhibited</key>
	<true/>
	<key>NSHighResolutionCapable</key>
	<true/>
	<key>TarmacGatewayURL</key>
	<string>http://127.0.0.1:19000</string>
</dict>
</plist>
EOF

# 5. Ad-hoc deep codesign & pre-image hygiene gate
/usr/bin/codesign --force --deep --sign - "$APP"
/usr/bin/codesign --verify --deep --strict "$APP"
ln -s /Applications "$STAGE/Applications"
assert_clean "$STAGE"

# 6. Create UDZO DMG & verify mounted read-only image (codesign + assert_clean + bootstrap version)
DMG_TMP="$STAGE_PARENT/$IMAGE"
/usr/bin/hdiutil create -quiet -fs HFS+ -format UDZO -volname "Tarmac ${VERSION}" -srcfolder "$STAGE" "$DMG_TMP"

ATTACH_OUT="$STAGE_PARENT/attach.txt"
LC_ALL=C /usr/bin/hdiutil attach -readonly -nobrowse -noautoopen -noverify "$DMG_TMP" > "$ATTACH_OUT"
MOUNT_DEV=$(/usr/bin/awk '/^\/dev\/disk/ {print $1; exit}' "$ATTACH_OUT")
MOUNT_PT=$(/usr/bin/awk -F'\t' '/^\/dev\/disk/ && NF>=3 && $3 != "" {print $3; exit}' "$ATTACH_OUT")
if [ -z "$MOUNT_PT" ] || [ ! -d "$MOUNT_PT/Tarmac.app" ]; then
    echo "ERROR: Failed to mount DMG for post-build verification" >&2
    exit 1
fi
/usr/bin/codesign --verify --deep --strict "$MOUNT_PT/Tarmac.app"
assert_clean "$MOUNT_PT"
VER_OUT=$("$MOUNT_PT/Tarmac.app/Contents/Resources/bootstrap.sh" tarmac --version)
if [ "$VER_OUT" != "$VERSION" ]; then
    echo "ERROR: Expected version $VERSION from mounted DMG, got: $VER_OUT" >&2
    exit 1
fi
/usr/bin/hdiutil detach -quiet "$MOUNT_DEV"
MOUNT_DEV=""

mv -f "$DMG_TMP" "$OUTPUT/$IMAGE"
(cd "$OUTPUT" && /usr/bin/shasum -a 256 "$IMAGE" > SHA256SUMS.txt)
echo "Built & verified $OUTPUT/$IMAGE"
cat "$OUTPUT/SHA256SUMS.txt"
