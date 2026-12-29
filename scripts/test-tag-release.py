#!/usr/bin/env python3
"""Tests for release tagging and the deployment handoff."""

from __future__ import annotations

import importlib.util
import re
import subprocess
import tempfile
import unittest
from contextlib import contextmanager
from pathlib import Path
from unittest.mock import patch

import update_deployment as deployment

MODULE_PATH = Path(__file__).resolve().with_name("tag-release.py")
SPEC = importlib.util.spec_from_file_location("tag_release", MODULE_PATH)
assert SPEC and SPEC.loader
tag_release = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(tag_release)


def run_git(repo: Path, *args: str) -> str:
    return (
        subprocess.check_output(
            ["git", *args],
            cwd=repo,
            stderr=subprocess.DEVNULL,
        )
        .decode()
        .strip()
    )


@contextmanager
def temporary_repo():
    with tempfile.TemporaryDirectory() as tmp:
        repo = Path(tmp)
        run_git(repo, "init", "-b", "main")
        run_git(repo, "config", "user.name", "Test")
        run_git(repo, "config", "user.email", "test@example.com")
        yield repo


def commit_file(repo: Path, rel: str, content: str, msg: str) -> str:
    target = repo / rel
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(content, encoding="utf-8")
    run_git(repo, "add", rel)
    run_git(repo, "commit", "-m", msg)
    return run_git(repo, "rev-parse", "HEAD")


class FakeJobTokenGitLabAPI:
    """Simulates GitLab's CI_JOB_TOKEN permissions (GET tags + GET/POST releases)."""

    def __init__(
        self,
        existing_tags: dict[str, str] | None = None,
        existing_releases: dict[str, dict] | None = None,
        fail_first_release_post: bool = False,
        fail_verify_tag_get_status: int | None = None,
    ) -> None:
        self.tags: dict[str, str] = dict(existing_tags or {})
        self.releases: dict[str, dict] = dict(existing_releases or {})
        self._fail_first_release_post = fail_first_release_post
        self._fail_verify_tag_get_status = fail_verify_tag_get_status
        self.calls: list[tuple[str, str]] = []

    def __call__(self, method: str, path: str, payload: dict | None = None) -> tuple[int, dict]:
        self.calls.append((method, path))
        if method == "GET" and path.startswith("/repository/tags/"):
            if self._fail_verify_tag_get_status is not None and len(self.calls) == 3:
                return self._fail_verify_tag_get_status, {}
            name = path.split("/repository/tags/", 1)[1]
            if name not in self.tags:
                return 404, {}
            return 200, {"name": name, "commit": {"id": self.tags[name]}}
        if method == "GET" and path.startswith("/releases/"):
            name = path.split("/releases/", 1)[1]
            if name not in self.releases:
                return 404, {}
            return 200, self.releases[name]
        if method == "POST" and path == "/releases":
            assert payload is not None
            name = payload["tag_name"]
            if self._fail_first_release_post:
                self._fail_first_release_post = False
                return 500, {"message": "transient error"}
            if name in self.releases:
                return 409, {"message": "Release already exists"}
            if name not in self.tags:
                self.tags[name] = payload["ref"]
            self.releases[name] = payload
            return 201, payload
        raise AssertionError(f"Unexpected API call: {method} {path}")


class TagReleaseTests(unittest.TestCase):
    def test_release_tag_opts_out_of_auto_cancel(self):
        ci = (MODULE_PATH.parents[1] / ".gitlab-ci.yml").read_text(encoding="utf-8")
        job = ci.partition("\nrelease-tag:\n")[2]
        self.assertIn("  interruptible: false", re.split(r"\n(?=\S)", job, maxsplit=1)[0].splitlines())

    def test_initial_release_starts_at_v0_1_0(self) -> None:
        with temporary_repo() as repo:
            c1 = commit_file(repo, "main.go", "package main\n", "init")
            self.assertEqual(tag_release.plan(c1, cwd=str(repo)), ("v0.1.0", False))

    def test_increments_patch_and_ignores_non_semver_tags(self) -> None:
        with temporary_repo() as repo:
            c0 = commit_file(repo, "main.go", "v0\n", "c0")
            c1 = commit_file(repo, "main.go", "v1\n", "c1")
            run_git(repo, "tag", "-a", "v0.1.0", "-m", "release", c1)
            run_git(repo, "tag", "notes-2026", c1)
            self.assertEqual(tag_release.plan(c0, cwd=str(repo)), (None, False))
            self.assertEqual(tag_release.plan(c1, cwd=str(repo)), ("v0.1.0", True))

            c2 = commit_file(repo, "main.go", "v2\n", "c2")
            self.assertEqual(tag_release.plan(c2, cwd=str(repo)), ("v0.1.1", False))
            run_git(repo, "tag", "v0.2.0", c2)

            c3 = commit_file(repo, "main.go", "v3\n", "c3")
            self.assertEqual(tag_release.plan(c3, cwd=str(repo)), ("v0.2.1", False))

    def test_rejects_divergent_latest_tag(self) -> None:
        with temporary_repo() as repo:
            commit_file(repo, "main.go", "base\n", "base")
            run_git(repo, "checkout", "-b", "other")
            side = commit_file(repo, "side.txt", "side\n", "side")
            run_git(repo, "tag", "v0.1.0", side)
            run_git(repo, "checkout", "main")
            c2 = commit_file(repo, "main.go", "main\n", "main")
            with self.assertRaisesRegex(ValueError, "^Latest release tag is not on this branch$"):
                tag_release.plan(c2, cwd=str(repo))

    def test_failed_release_post_after_existing_tag_reconciled_on_retry(self) -> None:
        with temporary_repo() as repo:
            c1 = commit_file(repo, "main.go", "v1\n", "c1")
            run_git(repo, "tag", "v0.1.0", c1)
            api = FakeJobTokenGitLabAPI(
                existing_tags={"v0.1.0": c1},
                fail_first_release_post=True,
            )

            with self.assertRaisesRegex(ValueError, r"^Release creation failed \(HTTP 500\)$"):
                tag_release.release_commit(
                    ref=c1,
                    branch_tip=c1,
                    request_fn=api,
                    cwd=str(repo),
                )
            self.assertEqual(api.calls, [
                ("GET", "/releases/v0.1.0"),
                ("GET", "/repository/tags/v0.1.0"),
                ("POST", "/releases"),
            ])
            self.assertEqual(api.releases, {})

            tag = tag_release.release_commit(
                ref=c1,
                branch_tip=c1,
                request_fn=api,
                cwd=str(repo),
            )
            self.assertEqual(tag, "v0.1.0")
            self.assertIn("v0.1.0", api.releases)

            self.assertIsNone(
                tag_release.release_commit(
                    ref=c1,
                    branch_tip=c1,
                    request_fn=api,
                    cwd=str(repo),
                )
            )

    def test_409_and_inconclusive_verify_does_not_delete_existing_release(self) -> None:
        c1 = "a" * 40
        api = FakeJobTokenGitLabAPI(
            existing_tags={"v0.1.0": c1},
            existing_releases={"v0.1.0": {"tag_name": "v0.1.0", "name": "v0.1.0"}},
            fail_verify_tag_get_status=502,
        )

        with self.assertRaisesRegex(ValueError, r"^Tag verification failed \(HTTP 502\)$"):
            tag_release.publish_release(api, c1, "v0.1.0")
        self.assertEqual(api.calls, [
            ("GET", "/repository/tags/v0.1.0"),
            ("POST", "/releases"),
            ("GET", "/repository/tags/v0.1.0"),
        ])
        self.assertEqual(set(api.releases), {"v0.1.0"})

    def test_newer_branch_tip_without_newer_release_still_releases_commit(self) -> None:
        with temporary_repo() as repo:
            c1 = commit_file(repo, "main.go", "v1\n", "feature")
            c2 = commit_file(repo, "README.md", "docs\n", "docs [ci skip]")
            api = FakeJobTokenGitLabAPI()

            tag = tag_release.release_commit(
                ref=c1,
                branch_tip=c2,
                request_fn=api,
                cwd=str(repo),
            )
            self.assertEqual(tag, "v0.1.0")
            self.assertEqual(api.tags, {"v0.1.0": c1})
            self.assertIn("v0.1.0", api.releases)

    def test_conflicting_tag_aborts_before_creating_release(self) -> None:
        with temporary_repo() as repo:
            c1 = commit_file(repo, "main.go", "v1\n", "c1")
            c2 = commit_file(repo, "main.go", "v2\n", "c2")
            api = FakeJobTokenGitLabAPI(existing_tags={"v0.1.0": c2})

            with self.assertRaisesRegex(ValueError, "^Release tag already points to a different commit$"):
                tag_release.release_commit(
                    ref=c1,
                    branch_tip=c2,
                    request_fn=api,
                    cwd=str(repo),
                )
            self.assertEqual(api.calls, [("GET", "/repository/tags/v0.1.0")])
            self.assertEqual(api.releases, {})


class DeploymentTests(unittest.TestCase):
    pin = f"    app_image: {deployment.IMAGE}:v0.1.9\n"
    branch = "release/autoripper-v0.1.10"

    @contextmanager
    def homelab(self, playbook: str):
        with temporary_repo() as repo, patch.object(deployment, "REPOSITORY", repo.as_uri()):
            commit_file(repo, deployment.PLAYBOOK, playbook, "Initial pin")
            run_git(repo, "config", "receive.advertisePushOptions", "true")
            yield repo

    def update(self, tag="v0.1.10"):
        with tempfile.TemporaryDirectory() as tmp:
            deployment.update(Path(tmp).resolve(), tag, timeout=0)

    def test_proposes_only_the_pin_and_waits_for_a_release_on_retry(self):
        playbook = self.pin + "    other: v0.1.9\n"
        with self.homelab(playbook) as repo:
            # ls-remote patterns can also return suffix matches from unrelated branches.
            run_git(repo, "branch", f"other/refs/heads/{self.branch}")
            hook = repo / ".git/hooks/pre-receive"
            hook.write_text(
                "#!/bin/sh\n"
                'test "$GIT_PUSH_OPTION_COUNT" = 4 &&\n'
                'test "$GIT_PUSH_OPTION_0" = merge_request.create &&\n'
                'test "$GIT_PUSH_OPTION_1" = merge_request.target=main &&\n'
                'test "$GIT_PUSH_OPTION_2" = merge_request.auto_merge &&\n'
                'test "$GIT_PUSH_OPTION_3" = merge_request.remove_source_branch\n'
            )
            hook.chmod(0o755)
            with self.assertRaisesRegex(ValueError, "No deployment tag"):
                self.update()
            proposed = run_git(repo, "rev-parse", self.branch)
            self.assertEqual(run_git(repo, "rev-parse", proposed + "^"), run_git(repo, "rev-parse", "main"))
            self.assertEqual(
                run_git(repo, "show", f"{proposed}:{deployment.PLAYBOOK}"),
                playbook.replace("v0.1.9", "v0.1.10", 1).strip(),
            )
            with self.assertRaisesRegex(ValueError, "No deployment tag"):
                self.update()
            self.assertEqual(run_git(repo, "rev-parse", self.branch), proposed)
            run_git(repo, "merge", "--ff-only", self.branch)
            run_git(repo, "tag", "v0.1.10-r1")
            self.update()

    def test_rejects_ambiguous_pins_and_skips_older_tags(self):
        with self.homelab(self.pin + self.pin):
            with self.assertRaisesRegex(ValueError, "exactly one"):
                self.update()
        with self.homelab(self.pin) as repo:
            self.update("v0.1.8")
            self.assertEqual(run_git(repo, "branch", "--list", "release/*"), "")


if __name__ == "__main__":
    unittest.main()
