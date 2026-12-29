#!/bin/sh
# Build only. Never install, launch, register a worker or change permissions.
set -eu
cd "$(dirname "$0")/.."
if [ "$(uname -s)" != Darwin ]; then
    echo "Building InfiniRemote.app requires a Mac with the macOS SDK." >&2
    exit 1
fi

export CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=14.0
app=bin/InfiniRemote.app
contents="$app/Contents"
mkdir -p "$contents/MacOS" "$contents/Resources"
go build -trimpath -mod=readonly -o "$contents/MacOS/rwd" ./cmd/rwd
cp macos/Info.plist "$contents/Info.plist"
plutil -lint "$contents/Info.plist"

renderer=$(mktemp "${TMPDIR:-/tmp}/infini-icon.XXXXXXXX")
trap 'rm -f "$renderer"' EXIT
clang -fobjc-arc -framework AppKit macos/render-icon.m -o "$renderer"
"$renderer" macos/InfiniRemote.svg "$contents/Resources/InfiniRemote.icns"

codesign --force --sign "${MAC_SIGN_IDENTITY:--}" --options runtime "$app"
codesign --verify --strict --verbose=2 "$app"
echo "Built $app"
