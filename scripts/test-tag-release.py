#!/usr/bin/env python3
"""Unit tests for scripts/tag-release.py."""

from __future__ import annotations

import importlib.util
import subprocess
import tempfile
import unittest
from pathlib import Path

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


def init_repo(repo: Path) -> None:
    run_git(repo, "init", "-b", "main")
    run_git(repo, "config", "user.name", "Test")
    run_git(repo, "config", "user.email", "test@example.com")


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
        self._tag_gets = 0
        self.deleted_releases: list[str] = []

    def __call__(self, method: str, path: str, payload: dict | None = None) -> tuple[int, dict]:
        if method == "POST" and path == "/repository/tags":
            return 403, {"message": "403 Forbidden for CI_JOB_TOKEN"}
        if method == "DELETE" and path.startswith("/releases/"):
            name = path.split("/releases/", 1)[1]
            self.deleted_releases.append(name)
            self.releases.pop(name, None)
            return 200, {}
        if method == "GET" and path.startswith("/repository/tags/"):
            self._tag_gets += 1
            if self._tag_gets >= 2 and self._fail_verify_tag_get_status is not None:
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
    def test_initial_release_starts_at_v0_1_0(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            init_repo(repo)
            c1 = commit_file(repo, "main.go", "package main\n", "init")
            self.assertEqual(tag_release.plan(c1, cwd=str(repo)), ("v0.1.0", False))

    def test_increments_patch_and_ignores_non_semver_tags(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            init_repo(repo)
            c0 = commit_file(repo, "main.go", "v0\n", "c0")
            c1 = commit_file(repo, "main.go", "v1\n", "c1")
            run_git(repo, "tag", "v0.1.0", c1)
            run_git(repo, "tag", "notes-2026", c1)
            self.assertEqual(tag_release.plan(c0, cwd=str(repo)), (None, False))
            self.assertEqual(tag_release.plan(c1, cwd=str(repo)), ("v0.1.0", True))

            c2 = commit_file(repo, "main.go", "v2\n", "c2")
            self.assertEqual(tag_release.plan(c2, cwd=str(repo)), ("v0.1.1", False))
            run_git(repo, "tag", "v0.2.0", c2)

            c3 = commit_file(repo, "main.go", "v3\n", "c3")
            self.assertEqual(tag_release.plan(c3, cwd=str(repo)), ("v0.2.1", False))

    def test_rejects_divergent_latest_tag(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            init_repo(repo)
            c1 = commit_file(repo, "main.go", "base\n", "base")
            run_git(repo, "checkout", "-b", "other")
            side = commit_file(repo, "side.txt", "side\n", "side")
            run_git(repo, "tag", "v0.1.0", side)
            run_git(repo, "checkout", "main")
            c2 = commit_file(repo, "main.go", "main\n", "main")
            self.assertNotEqual(c1, c2)
            with self.assertRaises(ValueError):
                tag_release.plan(c2, cwd=str(repo))

    def test_failed_release_post_after_existing_tag_reconciled_on_retry(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            init_repo(repo)
            c1 = commit_file(repo, "main.go", "v1\n", "c1")
            run_git(repo, "tag", "v0.1.0", c1)
            api = FakeJobTokenGitLabAPI(
                existing_tags={"v0.1.0": c1},
                fail_first_release_post=True,
            )

            with self.assertRaises(ValueError):
                tag_release.release_commit(
                    ref=c1,
                    branch_tip=c1,
                    request_fn=api,
                    cwd=str(repo),
                )
            self.assertEqual(api.releases, {})

            tag = tag_release.release_commit(
                ref=c1,
                branch_tip=c1,
                request_fn=api,
                cwd=str(repo),
            )
            self.assertEqual(tag, "v0.1.0")
            self.assertIn("v0.1.0", api.releases)

            # Subsequent retry sees the Release already exists and exits cleanly.
            self.assertIsNone(
                tag_release.release_commit(
                    ref=c1,
                    branch_tip=c1,
                    request_fn=api,
                    cwd=str(repo),
                )
            )

    def test_409_and_inconclusive_verify_does_not_delete_existing_release(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            init_repo(repo)
            c1 = commit_file(repo, "main.go", "v1\n", "c1")
            api = FakeJobTokenGitLabAPI(
                existing_tags={"v0.1.0": c1},
                existing_releases={"v0.1.0": {"tag_name": "v0.1.0", "name": "v0.1.0"}},
                fail_verify_tag_get_status=502,
            )

            with self.assertRaises(ValueError):
                tag_release.publish_release(api, c1, "v0.1.0")
            self.assertEqual(api.deleted_releases, [])
            self.assertIn("v0.1.0", api.releases)

    def test_newer_branch_tip_without_newer_release_still_releases_commit(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            init_repo(repo)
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
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            init_repo(repo)
            c1 = commit_file(repo, "main.go", "v1\n", "c1")
            c2 = commit_file(repo, "main.go", "v2\n", "c2")
            api = FakeJobTokenGitLabAPI(existing_tags={"v0.1.0": c2})

            with self.assertRaises(ValueError):
                tag_release.release_commit(
                    ref=c1,
                    branch_tip=c2,
                    request_fn=api,
                    cwd=str(repo),
                )
            self.assertEqual(api.releases, {})


if __name__ == "__main__":
    unittest.main()
