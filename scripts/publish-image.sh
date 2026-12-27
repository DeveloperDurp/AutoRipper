#!/bin/sh
set -eu

[ -n "${CI_REGISTRY:-}" ] && [ "${CI_COMMIT_REF_PROTECTED:-false}" = true ] || exit 0

if [ -n "${CI_COMMIT_TAG:-}" ]; then
    if printf '%s\n' "$CI_COMMIT_TAG" | grep -Eq '^(latest|[0-9a-f]{8})$'; then
        echo "Release tag conflicts with a branch image alias" >&2
        exit 1
    fi
    target="$CI_REGISTRY_IMAGE:$CI_COMMIT_TAG"
    docker tag "$1" "$target"
elif [ "${CI_COMMIT_BRANCH:-}" = "$CI_DEFAULT_BRANCH" ]; then
    target="$1"
else
    exit 0
fi

printf '%s' "$CI_REGISTRY_PASSWORD" | docker login -u "$CI_REGISTRY_USER" --password-stdin "$CI_REGISTRY"
docker push "$target"

# The container job holds the branch resource group through this tip check and push.
if [ -z "${CI_COMMIT_TAG:-}" ]; then
    branch="refs/heads/$CI_DEFAULT_BRANCH"
    refs=$(git ls-remote --exit-code origin "$branch") || exit 1
    tip=$(printf '%s\n' "$refs" | awk -v branch="$branch" '$2 == branch {print $1}')
    [ -n "$tip" ] || exit 1
    if [ "$tip" = "$CI_COMMIT_SHA" ]; then
        docker tag "$target" "$CI_REGISTRY_IMAGE:latest"
        docker push "$CI_REGISTRY_IMAGE:latest"
    else
        echo "Skipping latest promotion for a superseded commit" >&2
    fi
fi
