"""Propose the published image to the AutoRipper deployment project."""

import os
import re
import subprocess
import sys
import tempfile
import time
from pathlib import Path

REPOSITORY = "https://gitlab-ci-token@gitlab.durp.info/durfy/homelab/apps/autoripper.git"
PLAYBOOK = ".durpdeploy/steps/001/playbook.yml"
IMAGE = "registry.durp.info/durfy/apps/autoripper"
VERSION = r"v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)"
PIN = re.compile(r"^[ \t]*app_image:[ \t]*(.*)$", re.MULTILINE)


def git(repo: Path, *args: str) -> str:
    # Expand the job token only inside Git's credential helper, never in the URL.
    return subprocess.check_output(
        [
            "git", "-c", "credential.helper=",
            "-c", 'credential.helper=!f() { [ "$1" != get ] || echo "password=$CI_JOB_TOKEN"; }; f',
            "-c", "http.followRedirects=false",
            *args,
        ],
        cwd=repo,
        text=True,
    ).strip()


def version(tag: str) -> tuple[int, ...]:
    return tuple(map(int, tag[1:].split(".")))


def update(repo: Path, tag: str, timeout: int = 720) -> None:
    if not re.fullmatch(VERSION, tag):
        raise ValueError("Expected a vX.Y.Z image tag")

    git(repo, "clone", "--depth=1", "--branch=main", "--no-tags", REPOSITORY, ".")
    path = repo / PLAYBOOK
    if path.resolve() != path or not path.is_file():
        raise ValueError("Expected a regular deployment playbook")
    playbook = path.read_text(encoding="utf-8")
    pins = list(PIN.finditer(playbook))
    if len(pins) != 1 or not re.fullmatch(rf"{re.escape(IMAGE)}:{VERSION}", pins[0][1]):
        raise ValueError("Expected exactly one unquoted AutoRipper image tag in the playbook")
    current = pins[0][1].removeprefix(IMAGE + ":")
    if version(current) > version(tag):
        print(f"Skipping {tag}, deployment already pins {current}.")
        return

    branch = f"release/autoripper-{tag}"
    release_ref = f"refs/tags/{tag}-r"
    branch_ref = f"refs/heads/{branch}"
    refs = git(repo, "ls-remote", "--refs", "origin", branch_ref, release_ref + "*")
    released = re.compile(rf"\t{re.escape(release_ref)}[1-9][0-9]*$", re.MULTILINE)
    branch_exists = any(line.endswith(f"\t{branch_ref}") for line in refs.splitlines())
    if current != tag and not branch_exists and not released.search(refs):
        start, end = pins[0].span(1)
        path.write_text(playbook[:start] + f"{IMAGE}:{tag}" + playbook[end:], encoding="utf-8")
        git(
            repo, "-c", "user.name=AutoRipper CI", "-c", "user.email=autoripper-ci@durp.info",
            "commit", "-m", f"Update AutoRipper to {tag}", "--", PLAYBOOK,
        )
        # A job-token push skips the branch pipeline. Creating an MR starts
        # the homelab project's MR checks, then its normal merge and tag jobs.
        git(
            repo, "push", "-o", "merge_request.create", "-o", "merge_request.target=main",
            "-o", "merge_request.auto_merge", "-o", "merge_request.remove_source_branch",
            "origin", f"HEAD:{branch_ref}",
        )

    # GitLab can accept the push but reject a push option. Also cover retries
    # while an existing MR or the post-merge release job is still running.
    print(f"Waiting for the homelab release tag {tag}-rN.", flush=True)
    deadline = time.monotonic() + timeout
    while not released.search(refs):
        if time.monotonic() >= deadline:
            raise ValueError(f"No deployment tag for {tag}. Check the homelab MR for {branch} and main pipeline.")
        time.sleep(15)
        refs = git(repo, "ls-remote", "--refs", "origin", release_ref + "*")
    print(f"Homelab release tag found for {tag}. Its pipeline creates the DurpDeploy release.")


def main() -> None:
    if (
        os.environ.get("CI_COMMIT_REF_PROTECTED") != "true"
        or os.environ.get("CI_PIPELINE_SOURCE") != "push"
        or os.environ.get("CI_SERVER_HOST") != "gitlab.durp.info"
        or os.environ.get("CI_REGISTRY") != "registry.durp.info"
        or os.environ.get("CI_REGISTRY_IMAGE") != IMAGE
        or not os.environ.get("CI_JOB_TOKEN")
    ):
        raise ValueError("Expected a protected AutoRipper registry publication with a CI job token")
    with tempfile.TemporaryDirectory() as tmp:
        update(Path(tmp).resolve(), os.environ.get("CI_COMMIT_TAG", ""))


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, subprocess.CalledProcessError) as err:
        sys.exit(f"Deployment update failed: {err}")
