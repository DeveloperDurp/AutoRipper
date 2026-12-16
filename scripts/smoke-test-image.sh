#!/bin/sh
set -eu

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "usage: $0 <image-tag>" >&2
  exit 2
fi

IMAGE_TAG="$1"

# Smoke-test binaries inside the built image (without touching any physical drive).
docker run --rm --entrypoint sh "$IMAGE_TAG" -c '
  set -eu
  makemkvcon -r info list 2>&1 | grep -q "MakeMKV"
  ffprobe -version >/dev/null
  for bin in blkid eject udevadm autoripper; do
    command -v "$bin" >/dev/null
  done
'
