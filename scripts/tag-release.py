#!/usr/bin/env python3
"""Create the next semver GitLab release tag on a validated default-branch push."""

from __future__ import annotations

import json
import os
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request

TAG_RE = re.compile(r"^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")


def git(*args: str, cwd: str | None = None) -> str:
    return subprocess.check_output(["git", *args], cwd=cwd).decode().strip()


def is_ancestor(older: str, newer: str, cwd: str | None = None) -> bool:
    return (
        subprocess.run(
            ["git", "merge-base", "--is-ancestor", older, newer],
            cwd=cwd,
            check=False,
        ).returncode
        == 0
    )


def commit_of(rev: str, cwd: str | None = None) -> str:
    return git("rev-parse", f"{rev}^{{commit}}", cwd=cwd)


def plan(ref: str, cwd: str | None = None) -> tuple[str | None, bool]:
    """Return (tag, existing_same_commit) for ref, or (None, False) if superseded."""
    tags = [t for t in git("tag", "--list", cwd=cwd).splitlines() if t]
    versions: list[tuple[tuple[int, int, int], str]] = []
    exact_matches: list[tuple[tuple[int, int, int], str]] = []
    for tag in tags:
        match = TAG_RE.fullmatch(tag)
        if match:
            ver = tuple(int(part) for part in match.groups())
            versions.append((ver, tag))
            if commit_of(tag, cwd=cwd) == ref:
                exact_matches.append((ver, tag))

    if exact_matches:
        return max(exact_matches)[1], True

    if versions:
        version, previous = max(versions)
        # Never release behind a newer tag on a delayed pipeline.
        if is_ancestor(ref, previous, cwd=cwd):
            return None, False
        if not is_ancestor(previous, ref, cwd=cwd):
            raise ValueError("Latest release tag is not on this branch")
        next_version = (version[0], version[1], version[2] + 1)
    else:
        next_version = (0, 1, 0)

    return f"v{next_version[0]}.{next_version[1]}.{next_version[2]}", False


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def make_api_requester(api: str, project: str, token: str):
    opener = urllib.request.build_opener(NoRedirect)

    def request(method: str, path: str, payload: dict | None = None) -> tuple[int, dict]:
        req = urllib.request.Request(
            f"{api}/projects/{project}{path}",
            method=method,
            headers={"JOB-TOKEN": token, "Content-Type": "application/json"},
            data=None if payload is None else json.dumps(payload).encode(),
        )
        try:
            with opener.open(req, timeout=60) as response:
                body = response.read()
                return response.status, json.loads(body) if body else {}
        except urllib.error.HTTPError as error:
            status = error.code
            error.close()
            return status, {}

    return request


def publish_release(request, ref: str, tag: str) -> None:
    encoded_tag = urllib.parse.quote(tag, safe="")

    status, existing = request("GET", f"/repository/tags/{encoded_tag}")
    if status == 200:
        if existing.get("commit", {}).get("id") != ref:
            raise ValueError("Release tag already points to a different commit")
    elif status != 404:
        raise ValueError(f"Tag lookup failed (HTTP {status})")

    status, _ = request(
        "POST",
        "/releases",
        {
            "tag_name": tag,
            "ref": ref,
            "name": tag,
            "description": f"AutoRipper release {tag} from {ref}",
        },
    )
    if status not in (201, 409):
        raise ValueError(f"Release creation failed (HTTP {status})")

    status, saved = request("GET", f"/repository/tags/{encoded_tag}")
    if status != 200:
        raise ValueError(f"Tag verification failed (HTTP {status})")
    if saved.get("commit", {}).get("id") != ref:
        raise ValueError("Release tag does not point to the expected commit")
    print(f"Release tag ready: {tag} at {ref}")


def release_commit(
    *,
    ref: str,
    branch_tip: str,
    request_fn,
    cwd: str | None = None,
) -> str | None:
    if not is_ancestor(ref, branch_tip, cwd=cwd):
        raise ValueError("Pipeline commit is no longer on the default branch")

    tag, existing_same_commit = plan(ref, cwd=cwd)
    if not tag:
        print("Commit is already superseded by a newer release tag.")
        return None

    if existing_same_commit:
        encoded_tag = urllib.parse.quote(tag, safe="")
        status, _ = request_fn("GET", f"/releases/{encoded_tag}")
        if status == 200:
            print(f"Release {tag} already exists for {ref}.")
            return None
        if status != 404:
            raise ValueError(f"Release lookup failed (HTTP {status})")

    publish_release(request_fn, ref, tag)
    return tag


def main() -> int:
    ref = os.environ.get("CI_COMMIT_SHA", "")
    branch = os.environ.get("CI_DEFAULT_BRANCH", "")
    api = os.environ.get("CI_API_V4_URL", "")
    project = os.environ.get("CI_PROJECT_ID", "")
    token = os.environ.get("CI_JOB_TOKEN", "")

    if (
        os.environ.get("CI_PIPELINE_SOURCE") != "push"
        or not branch
        or os.environ.get("CI_COMMIT_BRANCH") != branch
        or not re.fullmatch(r"[0-9a-f]{40}", ref)
        or not re.fullmatch(r"[1-9][0-9]*", project)
        or not token
        or not re.fullmatch(r"https://[a-zA-Z0-9.:-]+/api/v4", api)
    ):
        raise ValueError("Releasing requires a default-branch push with valid CI context")

    if git("rev-parse", "HEAD") != ref:
        raise ValueError("Checkout does not match the pipeline commit")

    # Fetch inside the resource-group lock, including tags created while queued.
    subprocess.run(["git", "fetch", "--tags", "origin", branch], check=True)
    branch_tip = git("rev-parse", "FETCH_HEAD")

    release_commit(
        ref=ref,
        branch_tip=branch_tip,
        request_fn=make_api_requester(api, project, token),
    )
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (ValueError, KeyError, OSError, subprocess.SubprocessError, urllib.error.URLError) as err:
        print(f"Release tagging failed: {err}", file=sys.stderr)
        raise SystemExit(1)
