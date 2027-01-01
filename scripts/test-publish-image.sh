#!/bin/sh
set -eu

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

if [ "${1:-}" = --build-context ]; then
    mkdir -p "$tmp/context/data/config/.MakeMKV" "$tmp/context/.cache/go-build"
    cp .dockerignore "$tmp/context/"
    touch "$tmp/context/go.mod" "$tmp/context/data/config/.MakeMKV/settings.conf" "$tmp/context/.cache/go-build/cache"
    printf 'FROM scratch\nCOPY . /\n' | docker build -f - --output "type=local,dest=$tmp/result" "$tmp/context"
    test -f "$tmp/result/go.mod"
    test ! -e "$tmp/result/data"
    test ! -e "$tmp/result/.cache"
    exit 0
fi

CI_REGISTRY=registry.invalid
CI_REGISTRY_IMAGE=$CI_REGISTRY/autoripper
CI_REGISTRY_USER='test'
CI_REGISTRY_PASSWORD='dummy password'
CI_DEFAULT_BRANCH=main
CI_COMMIT_SHA=abcd1234abcd1234abcd1234abcd1234abcd1234
image="$CI_REGISTRY_IMAGE:abcd1234"
login="login -u $CI_REGISTRY_USER --password-stdin $CI_REGISTRY"
printf '%s' "$CI_REGISTRY_PASSWORD" >"$tmp/password"

docker() {
    case "$1" in
        login) cmp -s "$tmp/password" - || exit 1 ;;
        tag|push) ;;
        *) exit 1 ;;
    esac
    echo "$*"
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

check_fail() {
    expected=$1 error=$2
    shift 2
    status=0
    actual=$(publish "$@" 2>"$tmp/stderr") || status=$?
    if [ "$status" -ne 1 ] || [ "$actual" != "$expected" ] || [ "$(cat "$tmp/stderr")" != "$error" ]; then
        printf 'Unexpected failure for %s (exit %s)\n%s\n' "$*" "$status" "$actual" >&2
        cat "$tmp/stderr" >&2
        exit 1
    fi
}

branch_push="$login
push $image"
check "$branch_push
tag $image $CI_REGISTRY_IMAGE:latest
push $CI_REGISTRY_IMAGE:latest" main '' true "$CI_COMMIT_SHA"
check "$branch_push" main '' true newer
check "tag $image $CI_REGISTRY_IMAGE:v1.0.0
$login
push $CI_REGISTRY_IMAGE:v1.0.0" '' v1.0.0 true ''
check '' main '' false "$CI_COMMIT_SHA"
check '' feature '' true "$CI_COMMIT_SHA"
check '' '' '' true "$CI_COMMIT_SHA"
for tag in latest abcd1234; do
    check_fail '' 'Release tag conflicts with a branch image alias' '' "$tag" true ''
done
for tip in '' absent; do
    check_fail "$branch_push" '' main '' true "$tip"
done
