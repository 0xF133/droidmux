#!/usr/bin/env bash
# Single verification gate for droidmux. Run from anywhere; exits non-zero on
# the first failing check.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

WITH_ANDROID=0
WITH_E2E=1
for arg in "$@"; do
  case "$arg" in
    --android) WITH_ANDROID=1 ;;
    --no-e2e) WITH_E2E=0 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done

step() { printf '\n==> %s\n' "$1"; }

step "gofmt"
unformatted="$(gofmt -l protocol server agent internal)"
if [ -n "$unformatted" ]; then
  echo "gofmt required for:" >&2
  echo "$unformatted" >&2
  exit 1
fi

step "go vet"
go vet ./...

step "go test -race"
go test ./... -count=1 -race

if [ "$WITH_E2E" = 1 ]; then
  step "e2e"
  ./scripts/e2e.sh
fi

step "size gates"
make size-check
SERVER_SIZE=$(stat -c %s bin/droidmux-server)

DIST_DIR="server/web/dist"
if [ -d "$DIST_DIR" ]; then
  if find "$DIST_DIR" -name '*.map' | grep -q .; then
    echo "ERROR: source maps found in $DIST_DIR" >&2
    exit 1
  fi
  DIST_SIZE=$(find "$DIST_DIR" -type f -exec stat -c %s {} + | awk '{s+=$1} END {print s}')
  JS_GZIP=$(find "$DIST_DIR" -name '*.js' -exec sh -c 'gzip -c "$1" | wc -c' _ {} \; | awk '{s+=$1} END {print s}')
  echo "web dist: $DIST_SIZE bytes (limit 307200), js gzip: $JS_GZIP bytes (limit 102400)"
  if [ "$DIST_SIZE" -gt 307200 ] || [ "$JS_GZIP" -gt 102400 ]; then
    echo "ERROR: WebUI bundle exceeds budget" >&2
    exit 1
  fi
fi

BASELINE="scripts/size-baseline.txt"
if [ -f "$BASELINE" ] && [ -n "${DIST_SIZE:-}" ]; then
  echo "-- size baseline (current -> baseline) --"
  echo "server:   $SERVER_SIZE -> $(grep '^server_bytes=' "$BASELINE" | cut -d= -f2 || echo n/a)"
  echo "web dist: $DIST_SIZE -> $(grep '^web_dist_bytes=' "$BASELINE" | cut -d= -f2 || echo n/a)"
  echo "js gzip:  $JS_GZIP -> $(grep '^web_js_gzip_bytes=' "$BASELINE" | cut -d= -f2 || echo n/a)"
fi

if [ "$WITH_ANDROID" = 1 ]; then
  step "entry-app unit tests and APK builds"
  export JAVA_HOME="${JAVA_HOME:-/usr/lib/jvm/java-21-openjdk-amd64}"
  (cd entry-app && ./gradlew testDebugUnitTest assembleDebug assembleRelease)
  DEBUG_APK="entry-app/app/build/outputs/apk/debug/app-debug.apk"
  RELEASE_APK="entry-app/app/build/outputs/apk/release/app-release-unsigned.apk"
  for apk in "$DEBUG_APK" "$RELEASE_APK"; do
    if [ -f "$apk" ]; then
      echo "$(basename "$apk"): $(stat -c %s "$apk") bytes"
    fi
  done
fi

printf '\nverify.sh: all checks passed\n'
