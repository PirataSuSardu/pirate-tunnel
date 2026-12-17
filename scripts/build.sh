#!/usr/bin/env bash
# Builds everything into dist/:
#   piratetunnel-linux-{arm64,armv7,amd64}   panel binaries (root / Magisk installs, self-update)
#   piratetunnel-magisk-<v>.zip    Magisk module
#   PirateTunnel-<v>.apk             Android app (signed if android/keystore.properties exists)
#   update.json, SHA256SUMS
# Needs: Go, JDK 17+, Android SDK (ANDROID_HOME or android/local.properties), Python 3.
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)
V=$(sed -n 's/^const version = "\(.*\)"/\1/p' server/main.go)
REPO=${REPO:-PirataSuSardu/pirate-tunnel}
echo "== version $V"
rm -rf dist && mkdir -p dist

build() { # GOARCH GOARM name jniabi
  (cd server && CGO_ENABLED=0 GOOS=linux GOARCH=$1 GOARM=$2 go build -trimpath \
     -ldflags "-s -w -X main.updateRepo=$REPO" -o "$ROOT/dist/$3" .)
  mkdir -p "android/app/src/main/jniLibs/$4"
  cp "dist/$3" "android/app/src/main/jniLibs/$4/libpiratetunnel.so"
}
build arm64 "" piratetunnel-linux-arm64 arm64-v8a
build arm 7 piratetunnel-linux-armv7 armeabi-v7a
build amd64 "" piratetunnel-linux-amd64 x86_64

echo "== magisk module"
STAGE=$(mktemp -d); cp -r magisk/. "$STAGE/"; mkdir -p "$STAGE/bin"
cp dist/piratetunnel-linux-* "$STAGE/bin/"
sed -i "s/^version=.*/version=v$V/; s/^versionCode=.*/versionCode=${V//./}/; s#releases/latest/download#releases/latest/download#; s#github.com/[^/]*/[^/]*/releases#github.com/$REPO/releases#" "$STAGE/module.prop"
"${PYTHON:-python3}" - "$STAGE" "$ROOT/dist/piratetunnel-magisk-$V.zip" <<'PY'
import os, sys, zipfile
src, out = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED, compresslevel=9) as z:
    for d, _, files in os.walk(src):
        for f in sorted(files):
            full = os.path.join(d, f)
            z.write(full, os.path.relpath(full, src).replace(os.sep, "/"))
PY
rm -rf "$STAGE"
cat > dist/update.json <<JSON
{"version":"v$V","versionCode":${V//./},"zipUrl":"https://github.com/$REPO/releases/download/v$V/piratetunnel-magisk-$V.zip","changelog":"https://github.com/$REPO/releases/tag/v$V"}
JSON

echo "== android app"
(cd android && ./gradlew --quiet assembleRelease)
APK=$(ls android/app/build/outputs/apk/release/*.apk | head -1)
cp "$APK" "dist/PirateTunnel-$V.apk"

(cd dist && sha256sum piratetunnel-linux-* *.zip *.apk > SHA256SUMS)
ls -la dist
