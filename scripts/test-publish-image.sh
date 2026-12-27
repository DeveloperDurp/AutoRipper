#!/bin/sh
set -eu

CI_REGISTRY=registry.invalid
CI_REGISTRY_IMAGE=$CI_REGISTRY/autoripper
CI_REGISTRY_USER=test
CI_REGISTRY_PASSWORD=dummy
CI_DEFAULT_BRANCH=main
CI_COMMIT_SHA=abcd1234abcd1234abcd1234abcd1234abcd1234
image="$CI_REGISTRY_IMAGE:abcd1234"

docker() {
    case "$1" in
        login) cat >/dev/null ;;
        tag|push) echo "$*" ;;
        *) exit 1 ;;
    esac
}

git() {
    [ "$*" = "ls-remote --exit-code origin refs/heads/main" ] && [ -n "$tip_sha" ] || return 1
    printf '%s\trefs/heads/feature/refs/heads/main\n' "$CI_COMMIT_SHA"
    [ "$tip_sha" != absent ] || return 0
    printf '%s\trefs/heads/main\n' "$tip_sha"
}

publish() (
    CI_COMMIT_BRANCH=$1 CI_COMMIT_TAG=$2 CI_COMMIT_REF_PROTECTED=$3 tip_sha=$4
    set -- "$image"
    . ./scripts/publish-image.sh
)

check() {
    expected=$1
    shift
    actual=$(publish "$@")
    if [ "$actual" != "$expected" ]; then
        printf 'Unexpected publication for %s\n%s\n' "$*" "$actual" >&2
        exit 1
    fi
}

check "push $image
tag $image $CI_REGISTRY_IMAGE:latest
push $CI_REGISTRY_IMAGE:latest" main '' true "$CI_COMMIT_SHA"
check "push $image" main '' true newer
check "tag $image $CI_REGISTRY_IMAGE:v1.0.0
push $CI_REGISTRY_IMAGE:v1.0.0" '' v1.0.0 true ''
check '' main '' false "$CI_COMMIT_SHA"
check '' feature '' true "$CI_COMMIT_SHA"
check '' '' '' true "$CI_COMMIT_SHA"
for tag in latest abcd1234; do
    if publish '' "$tag" true '' >/dev/null 2>&1; then exit 1; fi
done
for tip in '' absent; do
    if publish main '' true "$tip" >/dev/null 2>&1; then exit 1; fi
done
