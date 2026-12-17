#!/bin/sh
set -eu

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ] || [ -z "$1" ]; then
  echo "usage: $0 <image-tag> [expected-version]" >&2
  exit 2
fi

IMAGE_TAG="$1"
EXPECTED_VERSION="${2:-}"

# Smoke-test binaries inside the built image (without touching any physical drive).
docker run --rm -e "EXPECTED_VERSION=${EXPECTED_VERSION}" --entrypoint sh "$IMAGE_TAG" -c '
  set -eu
  makemkvcon -r info list 2>&1 | grep -q "MakeMKV"
  ffprobe -version >/dev/null
  for bin in blkid eject udevadm autoripper; do
    command -v "$bin" >/dev/null
  done
  ver="$(autoripper -version)"
  test -n "$ver"
  if [ -n "$EXPECTED_VERSION" ] && [ "$ver" != "$EXPECTED_VERSION" ]; then
    echo "expected autoripper -version to be \"$EXPECTED_VERSION\", got \"$ver\"" >&2
    exit 1
  fi
'
