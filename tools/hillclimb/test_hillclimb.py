"""Tests for tools.hillclimb (TDD suite covering clustering, gates, holdout, snapshot, Go diff mining)."""

from __future__ import annotations

import hashlib
import json
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from tools.hillclimb.mine_prs import assign_split, extract_go_tests_from_diff, mine_commits
from tools.hillclimb.snapshot import pin_executable_or_file
from tools.hillclimb.stats import (
    NonWinnerHoldoutError,
    TrialRow,
    Verdict,
    cluster_by_unit,
    noise_band,
    paired_binomial_tail,
    evaluate_tournament,
)


def _make_rep_rows(
    unit_ids: list[str],
    passed_by_unit: dict[str, bool],
    reps: int,
    *,
    tool_calls: int = 10,
    tokens: int = 1000,
    critical_failure: bool = False,
    wall_seconds: float = 1.0,
) -> list[TrialRow]:
    rows: list[TrialRow] = []
    for rep in range(reps):
        for uid in unit_ids:
            rows.append(
                TrialRow(
                    unit_id=uid,
                    passed=passed_by_unit[uid],
                    critical_failure=critical_failure,
                    tool_calls=tool_calls,
                    tokens=tokens,
                    rep=rep,
                    wall_seconds=wall_seconds,
                )
            )
    return rows


class TestClusteredStats(unittest.TestCase):
    def test_pseudo_replication_4x10_clusters_to_n4_p_0_0625(self) -> None:
        units = ["u1", "u2", "u3", "u4"]
        base_rows = _make_rep_rows(units, {u: False for u in units}, reps=10)
        cand_rows = _make_rep_rows(units, {u: True for u in units}, reps=10)

        self.assertEqual(len(cluster_by_unit(base_rows)), 4)
        res = evaluate_tournament(base_rows, {"cand": cand_rows}, alpha=0.05)
        cand = res.candidates["cand"]

        self.assertEqual(cand.n_units, 4)
        self.assertEqual(cand.wins, 4)
        self.assertEqual(cand.losses, 0)
        self.assertEqual(cand.raw_p, 0.0625)
        self.assertEqual(res.verdict, Verdict.REJECT_BONFERRONI)

    def test_bonferroni_rejects_5_of_5_with_8_planned_candidates(self) -> None:
        units = ["u1", "u2", "u3", "u4", "u5"]
        base_rows = _make_rep_rows(units, {u: False for u in units}, reps=1)
        cand_rows = _make_rep_rows(units, {u: True for u in units}, reps=1)

        self.assertEqual(paired_binomial_tail(5, 0), 0.03125)
        res = evaluate_tournament(
            base_rows,
            {"cand": cand_rows},
            planned_candidates=8,
            alpha=0.05,
        )
        cand = res.candidates["cand"]
        self.assertEqual(cand.raw_p, 0.03125)
        self.assertEqual(cand.bonferroni_p, 0.25)
        self.assertEqual(res.verdict, Verdict.REJECT_BONFERRONI)

    def test_economy_promotion_requires_zero_losses_and_zero_critical_regressions(self) -> None:
        units = ["u1", "u2", "u3", "u4"]
        base_rows = _make_rep_rows(units, {"u1": True, "u2": True, "u3": False, "u4": False}, reps=1, tool_calls=20, tokens=2000)
        # Tie on pass rate with 0 losses -> economy promotion allowed
        clean_tie = _make_rep_rows(units, {"u1": True, "u2": True, "u3": False, "u4": False}, reps=1, tool_calls=12, tokens=1200)
        res_ok = evaluate_tournament(base_rows, {"clean": clean_tie})
        self.assertEqual(res_ok.verdict, Verdict.PROMOTE)

        # Tie on overall pass rate (2/4) but 1 win + 1 loss -> must NOT economy-promote
        swap_tie = _make_rep_rows(units, {"u1": True, "u2": False, "u3": True, "u4": False}, reps=1, tool_calls=10, tokens=1000)
        res_swap = evaluate_tournament(base_rows, {"swap": swap_tie})
        self.assertEqual(res_swap.verdict, Verdict.REJECT_NOISE)

        # Tie with critical regression -> must reject as critical regression
        crit_tie = [
            TrialRow("u1", True, critical_failure=True, tool_calls=5, tokens=500),
            TrialRow("u2", True, critical_failure=False, tool_calls=5, tokens=500),
            TrialRow("u3", False, critical_failure=False, tool_calls=5, tokens=500),
            TrialRow("u4", False, critical_failure=False, tool_calls=5, tokens=500),
        ]
        res_crit = evaluate_tournament(base_rows, {"crit": crit_tie})
        self.assertEqual(res_crit.verdict, Verdict.REJECT_CRITICAL_REGRESSION)

    def test_lexicographic_ranking_ignores_wall_seconds(self) -> None:
        units = [f"u{i}" for i in range(6)]
        base_rows = _make_rep_rows(units, {u: False for u in units}, reps=1, tool_calls=20, tokens=2000, wall_seconds=1.0)
        slower_fewer_calls = _make_rep_rows(units, {u: True for u in units}, reps=1, tool_calls=8, tokens=900, wall_seconds=999.0)
        faster_more_calls = _make_rep_rows(units, {u: True for u in units}, reps=1, tool_calls=15, tokens=1500, wall_seconds=0.1)

        res = evaluate_tournament(
            base_rows,
            {"faster_more_calls": faster_more_calls, "slower_fewer_calls": slower_fewer_calls},
        )
        self.assertEqual(res.winner, "slower_fewer_calls")
        self.assertEqual(res.verdict, Verdict.PROMOTE)

    def test_noise_band_formula_and_gate(self) -> None:
        # 4 reps with values [0.4, 0.6, 0.4, 0.6]: stdev = sqrt(0.04/3)
        band = noise_band([0.4, 0.6, 0.4, 0.6])
        self.assertGreater(band, 0.15)
        self.assertLess(band, 0.17)

        units = [f"u{i}" for i in range(8)]
        # Rep 0: 4/8, Rep 1: 6/8 -> mean 0.625, band = 2 * stdev([0.5, 0.75]) * sqrt(2/2) = 0.35355
        base_rows = (
            _make_rep_rows(units, {f"u{i}": i < 4 for i in range(8)}, reps=1)
            + [
                TrialRow(f"u{i}", i < 6, rep=1)
                for i in range(8)
            ]
        )
        # Candidate gets 7/8 in rep 0 and 6/8 in rep 1 -> mean 0.8125, delta = 0.1875 <= 0.35355 -> REJECT_NOISE
        cand_rows = (
            [TrialRow(f"u{i}", i < 7, rep=0) for i in range(8)]
            + [TrialRow(f"u{i}", i < 6, rep=1) for i in range(8)]
        )
        res = evaluate_tournament(base_rows, {"cand": cand_rows})
        self.assertEqual(res.verdict, Verdict.REJECT_NOISE)

    def test_blind_holdout_leak_prevention_and_non_winner_guard(self) -> None:
        train_units = [f"train_{i}" for i in range(6)]
        holdout_ids = ["SECRET_HOLDOUT_ALPHA_991", "SECRET_HOLDOUT_BETA_992"]
        base_train = _make_rep_rows(train_units, {u: False for u in train_units}, reps=1)
        cand_train = _make_rep_rows(train_units, {u: True for u in train_units}, reps=1)
        loser_train = _make_rep_rows(train_units, {u: i == 0 for i, u in enumerate(train_units)}, reps=1)

        base_holdout = [TrialRow(uid, True) for uid in holdout_ids]
        cand_holdout = [TrialRow(uid, False) for uid in holdout_ids]
        requested: list[str] = []

        def load_holdout(name: str) -> tuple[list[TrialRow], list[TrialRow]]:
            requested.append(name)
            return base_holdout, cand_holdout

        res = evaluate_tournament(
            base_train,
            {"loser": loser_train, "cand": cand_train},
            holdout_loader=load_holdout,
        )
        self.assertEqual(requested, ["cand"])
        self.assertEqual(res.verdict, Verdict.REJECT_OVERFIT)
        self.assertIsNotNone(res.holdout_delta)
        self.assertLessEqual(res.holdout_delta, 0.0)

        rendered = res.render_report()
        serialized = repr(res)
        for secret in holdout_ids:
            self.assertNotIn(secret, rendered)
            self.assertNotIn(secret, serialized)

        # Passing holdout data for 2 candidates must raise NonWinnerHoldoutError (which is also ValueError)
        with self.assertRaises(NonWinnerHoldoutError):
            evaluate_tournament(
                base_train,
                {"cand": cand_train, "cand2": cand_train},
                holdout_loader={
                    "baseline": base_holdout,
                    "cand": cand_holdout,
                    "cand2": cand_holdout,
                },
            )


    def test_economy_holdout_rejects_any_unit_loss_even_on_mean_tie(self) -> None:
        train_units = ["t1", "t2", "t3", "t4"]
        base_train = _make_rep_rows(train_units, {u: True for u in train_units}, reps=1, tool_calls=20, tokens=2000)
        cand_train = _make_rep_rows(train_units, {u: True for u in train_units}, reps=1, tool_calls=10, tokens=1000)
        base_holdout = [TrialRow("h1", True, tool_calls=20), TrialRow("h2", False, tool_calls=20)]
        cand_holdout = [TrialRow("h1", False, tool_calls=10), TrialRow("h2", True, tool_calls=10)]
        res = evaluate_tournament(
            base_train,
            {"econ": cand_train},
            holdout_loader={"baseline": base_holdout, "econ": cand_holdout},
        )
        self.assertEqual(res.verdict, Verdict.REJECT_OVERFIT)

    def test_empty_holdout_raises_value_error_and_nonempty_economy_tie_promotes(self) -> None:
        train_units = ["t1", "t2"]
        base_train = _make_rep_rows(train_units, {u: True for u in train_units}, reps=1, tool_calls=20, tokens=2000)
        cand_train = _make_rep_rows(train_units, {u: True for u in train_units}, reps=1, tool_calls=10, tokens=1000)
        with self.assertRaises(ValueError):
            evaluate_tournament(base_train, {"econ": cand_train}, holdout_loader={"baseline": [], "econ": []})
        ok = evaluate_tournament(
            base_train,
            {"econ": cand_train},
            holdout_loader={"baseline": [TrialRow("h1", True, tool_calls=20)], "econ": [TrialRow("h1", True, tool_calls=10)]},
        )
        self.assertEqual(ok.verdict, Verdict.PROMOTE)

    def test_economy_rejects_omitted_cost_measurements(self) -> None:
        units = ["u1", "u2", "u3", "u4"]
        base = [{"unit_id": u, "passed": True, "tool_calls": 10, "tokens": 500} for u in units]
        cand = [{"unit_id": u, "passed": True, "tool_calls": 10} for u in units]
        res = evaluate_tournament(base, {"unmeasured": cand})
        self.assertEqual(res.verdict, Verdict.REJECT_NOISE)

    def test_planned_candidates_never_below_actual_candidate_count(self) -> None:
        units = ["u1", "u2", "u3", "u4", "u5"]
        base = _make_rep_rows(units, {u: False for u in units}, reps=1)
        cand_a = _make_rep_rows(units, {u: True for u in units}, reps=1)
        cand_b = _make_rep_rows(units, {u: False for u in units}, reps=1)
        res = evaluate_tournament(
            base,
            {"a": cand_a, "b": cand_b},
            planned_candidates=1,
            alpha=0.05,
        )
        self.assertEqual(res.planned_candidates, 2)
        self.assertEqual(res.candidates["a"].bonferroni_p, 0.0625)
        self.assertEqual(res.verdict, Verdict.REJECT_BONFERRONI)

    def test_mismatched_unit_ids_raise_value_error(self) -> None:
        base = [TrialRow("u1", True), TrialRow("u2", False)]
        partial_cand = [TrialRow("u1", True)]
        with self.assertRaises(ValueError):
            evaluate_tournament(base, {"partial": partial_cand})
        extra_cand = [TrialRow("u1", True), TrialRow("u2", True), TrialRow("u3", True)]
        with self.assertRaises(ValueError):
            evaluate_tournament(base, {"extra": extra_cand})


class TestSnapshotPinning(unittest.TestCase):
    def test_pin_rejects_symlink_writable_and_sha_mismatch(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            src = root / "eval.sh"
            payload = b"#!/bin/sh\nexit 0\n"
            src.write_bytes(payload)
            src.chmod(0o755)
            expected = hashlib.sha256(payload).hexdigest()

            dst_dir = root / "pinned"
            pinned = pin_executable_or_file(src, dst_dir, expected_sha256=expected, executable=True)
            self.assertTrue(pinned.path.exists())
            self.assertEqual(pinned.sha256, expected)
            self.assertEqual(stat.S_IMODE(pinned.path.stat().st_mode), 0o700)

            # Symlink refused via O_NOFOLLOW -> PermissionError (subclass of OSError)
            link = root / "link.sh"
            link.symlink_to(src)
            with self.assertRaises(PermissionError):
                pin_executable_or_file(link, dst_dir / "s1")

            # World-writable 0o666 refused
            ww = root / "ww.sh"
            ww.write_bytes(payload)
            ww.chmod(0o666)
            if (ww.stat().st_mode & 0o022) != 0:
                with self.assertRaises(PermissionError):
                    pin_executable_or_file(ww, dst_dir / "s2")

            # SHA-256 mismatch refused
            with self.assertRaises(ValueError):
                pin_executable_or_file(src, dst_dir / "s3", expected_sha256="0" * 64)

            # Symlink dst_dir refused without modifying target
            real_target = root / "real_target"
            real_target.mkdir()
            real_target.chmod(0o755)
            link_dir = root / "link_dir"
            link_dir.symlink_to(real_target)
            with self.assertRaises(PermissionError):
                pin_executable_or_file(src, link_dir)

            # Named pipe rejected immediately via O_NONBLOCK without hanging
            fifo = root / "pipe.sh"
            os.mkfifo(fifo)
            with self.assertRaises(PermissionError):
                pin_executable_or_file(fifo, dst_dir / "s4")

            # Existing non-writable directory keeps its mode; writable directory is refused
            existing_dir = root / "existing_0755"
            existing_dir.mkdir()
            existing_dir.chmod(0o755)
            pinned2 = pin_executable_or_file(src, existing_dir)
            self.assertEqual(stat.S_IMODE(existing_dir.stat().st_mode), 0o755)
            self.assertEqual(stat.S_IMODE(pinned2.path.stat().st_mode), 0o700)

            writable_dir = root / "writable_0777"
            writable_dir.mkdir()
            writable_dir.chmod(0o777)
            if (writable_dir.stat().st_mode & 0o022) != 0:
                with self.assertRaises(PermissionError):
                    pin_executable_or_file(src, writable_dir)

            # Failed write unlinks partial file so retry succeeds
            retry_dir = root / "retry_dir"
            real_write = os.write
            def fail_write(fd: int, buf: bytes) -> int:
                raise OSError(28, "No space left on device")
            with mock.patch("tools.hillclimb.snapshot.os.write", side_effect=fail_write):
                with self.assertRaises(OSError):
                    pin_executable_or_file(src, retry_dir)
            self.assertFalse((retry_dir / src.name).exists())
            pinned3 = pin_executable_or_file(src, retry_dir)
            self.assertTrue(pinned3.path.exists())


class TestGoDiffMining(unittest.TestCase):
    def test_extract_go_tests_filters_non_unit_tests(self) -> None:
        diff = "\n".join([
            "diff --git a/pkg/calc.go b/pkg/calc.go",
            "--- a/pkg/calc.go",
            "+++ b/pkg/calc.go",
            "@@ -1,1 +1,2 @@",
            "+func Add(a, b int) int { return a + b }",
            "diff --git a/pkg/calc_test.go b/pkg/calc_test.go",
            "--- a/pkg/calc_test.go",
            "+++ b/pkg/calc_test.go",
            "@@ -1,1 +1,10 @@",
            "+func TestMain(m *testing.M) {}",
            "+func testHelper(t *testing.T) {}",
            "+func BenchmarkAdd(b *testing.B) {}",
            "+func FuzzAdd(f *testing.F) {}",
            "+func TestAddPositive(t *testing.T) {}",
            "+func TestAddNegative(t *testing.T) {}",
            "+func TestAddZero(t *testing.T) {}",
        ])
        prod_files, test_files, added_tests = extract_go_tests_from_diff(diff)
        self.assertEqual(prod_files, ["pkg/calc.go"])
        self.assertEqual(test_files, ["pkg/calc_test.go"])
        self.assertEqual(added_tests, ["pkg:TestAddPositive", "pkg:TestAddNegative", "pkg:TestAddZero"])

    def test_extract_go_tests_ignores_deleted_files_and_moved_tests(self) -> None:
        diff = "\n".join([
            "diff --git a/pkg/old.go b/pkg/old.go",
            "deleted file mode 100644",
            "--- a/pkg/old.go",
            "+++ /dev/null",
            "@@ -1 +0,0 @@",
            "-package pkg",
            "diff --git a/pkg/old_test.go b/pkg/old_test.go",
            "deleted file mode 100644",
            "--- a/pkg/old_test.go",
            "+++ /dev/null",
            "@@ -1 +0,0 @@",
            "-func TestMoved(t *testing.T) {}",
            "diff --git a/pkg/new_test.go b/pkg/new_test.go",
            "new file mode 100644",
            "--- /dev/null",
            "+++ b/pkg/new_test.go",
            "@@ -0,0 +1,2 @@",
            "+func TestMoved(t *testing.T) {}",
        ])
        prod_files, test_files, added_tests = extract_go_tests_from_diff(diff)
        self.assertEqual((prod_files, test_files, added_tests), ([], ["pkg/new_test.go"], []))

    def test_extract_go_tests_excludes_cross_package_moved_tests(self) -> None:
        diff = "\n".join([
            "diff --git a/pkg_a/emit_test.go b/pkg_a/emit_test.go",
            "+++ b/pkg_a/emit_test.go",
            "-func TestMovedAcrossPkgs(t *testing.T) {}",
            "diff --git a/pkg_b/source_test.go b/pkg_b/source_test.go",
            "+++ b/pkg_b/source_test.go",
            "+func TestMovedAcrossPkgs(t *testing.T) {}",
        ])
        self.assertEqual(extract_go_tests_from_diff(diff)[2], [])

    def test_extract_go_tests_preserves_same_name_across_packages(self) -> None:
        diff = "\n".join([
            "diff --git a/a/foo.go b/a/foo.go",
            "+++ b/a/foo.go",
            "+package a",
            "diff --git a/a/foo_test.go b/a/foo_test.go",
            "+++ b/a/foo_test.go",
            "+func TestSharedName(t *testing.T) {}",
            "diff --git a/b/foo_test.go b/b/foo_test.go",
            "+++ b/b/foo_test.go",
            "+func TestSharedName(t *testing.T) {}",
        ])
        _, _, added_tests = extract_go_tests_from_diff(diff)
        self.assertEqual(added_tests, ["a:TestSharedName", "b:TestSharedName"])

    def test_mine_commits_skips_insufficient_and_assigns_deterministic_split(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            subprocess.run(["git", "init", "-q"], cwd=repo, check=True)
            subprocess.run(["git", "config", "user.email", "test@example.com"], cwd=repo, check=True)
            subprocess.run(["git", "config", "user.name", "Test"], cwd=repo, check=True)

            (repo / "lib.go").write_text("package p\n")
            (repo / "lib_test.go").write_text("package p\nimport \"testing\"\n")
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "init"], cwd=repo, check=True)

            # Commit A: only 1 added Test -> skipped
            (repo / "lib.go").write_text("package p\nfunc F() int { return 1 }\n")
            (repo / "lib_test.go").write_text("package p\nimport \"testing\"\nfunc TestOne(t *testing.T) {}\n")
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "one test only"], cwd=repo, check=True)

            # Commit B: test-only edit (no prod *.go edit) -> skipped
            (repo / "lib_test.go").write_text(
                "package p\nimport \"testing\"\n"
                "func TestOne(t *testing.T) {}\n"
                "func TestOnlyA(t *testing.T) {}\n"
                "func TestOnlyB(t *testing.T) {}\n"
            )
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "tests only"], cwd=repo, check=True)

            # Commit C: prod *.go edit + >= 2 added TestXxx(t *testing.T) -> mined!
            (repo / "lib.go").write_text("package p\nfunc F() int { return 2 }\nfunc G() int { return 3 }\n")
            (repo / "lib_test.go").write_text(
                "package p\nimport \"testing\"\n"
                "func TestOne(t *testing.T) {}\n"
                "func TestOnlyA(t *testing.T) {}\n"
                "func TestOnlyB(t *testing.T) {}\n"
                "func TestMain(m *testing.M) {}\n"
                "func testHelper(t *testing.T) {}\n"
                "func BenchmarkF(b *testing.B) {}\n"
                "func FuzzF(f *testing.F) {}\n"
                "func TestPublicCase(t *testing.T) {}\n"
                "func TestHoldoutCase1(t *testing.T) {}\n"
                "func TestHoldoutCase2(t *testing.T) {}\n"
            )
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "qualifying __COMMIT__ pr commit"], cwd=repo, check=True)

            tasks = mine_commits(repo, limit=10, seed="seed-42", holdout_fraction=0.3)
            self.assertEqual(len(tasks), 1)
            task = tasks[0]
            self.assertEqual(task["subject"], "qualifying __COMMIT__ pr commit")
            self.assertEqual(task["public_test"], ".:TestPublicCase")
            self.assertEqual(task["holdout_test"], [".:TestHoldoutCase1", ".:TestHoldoutCase2"])
            self.assertEqual(task["prod_files"], ["lib.go"])
            self.assertEqual(task["split"], assign_split(task["task_id"], seed="seed-42", holdout_fraction=0.3))
            self.assertIn(task["split"], ("train", "holdout"))

            # diff.noprefix=true and color.diff=always still mine identically
            subprocess.run(["git", "config", "diff.noprefix", "true"], cwd=repo, check=True)
            subprocess.run(["git", "config", "color.diff", "always"], cwd=repo, check=True)
            self.assertEqual(len(mine_commits(repo, limit=10, seed="seed-42")), 1)

            # Feature-branch unmerged commit is excluded by default integration-branch mining, included with ref=HEAD
            base_branch = subprocess.run(["git", "branch", "--show-current"], cwd=repo, capture_output=True, text=True, check=True).stdout.strip()
            subprocess.run(["git", "checkout", "-q", "-b", "feature-unmerged"], cwd=repo, check=True)
            (repo / "lib.go").write_text("package p\nfunc Unmerged() int { return 9 }\n")
            (repo / "unmerged_test.go").write_text("package p\nimport \"testing\"\nfunc TestUnmergedA(t *testing.T) {}\nfunc TestUnmergedB(t *testing.T) {}\n")
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "unmerged feature work"], cwd=repo, check=True)
            self.assertEqual(len(mine_commits(repo, limit=10)), 1)
            self.assertEqual(len(mine_commits(repo, limit=10, ref="HEAD")), 2)
            subprocess.run(["git", "checkout", "-q", base_branch], cwd=repo, check=True)

            # Verify CLI dry-run produces valid JSON
            proc = subprocess.run(
                ["python3", "-m", "tools.hillclimb.cli", "mine", "--repo", str(repo), "--limit", "10", "--dry-run"],
                capture_output=True,
                text=True,
                check=True,
            )
            parsed = json.loads(proc.stdout)
            self.assertEqual(len(parsed), 1)
            self.assertEqual(parsed[0]["public_test"], ".:TestPublicCase")

            # Cross-package pure rename does not count unchanged tests as newly added
            (repo / "oldpkg").mkdir()
            (repo / "oldpkg" / "mod.go").write_text("package oldpkg\nfunc M() {}\n")
            (repo / "oldpkg" / "mod_test.go").write_text("package oldpkg\nimport \"testing\"\nfunc TestKeepA(t *testing.T) {}\nfunc TestKeepB(t *testing.T) {}\n")
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "add oldpkg"], cwd=repo, check=True)
            count_before = len(mine_commits(repo, limit=20))
            (repo / "newpkg").mkdir()
            subprocess.run(["git", "mv", "oldpkg/mod.go", "newpkg/mod.go"], cwd=repo, check=True)
            subprocess.run(["git", "mv", "oldpkg/mod_test.go", "newpkg/mod_test.go"], cwd=repo, check=True)
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "rename oldpkg to newpkg"], cwd=repo, check=True)
            self.assertEqual(len(mine_commits(repo, limit=20)), count_before)

            # Test declarations inside raw string literals are ignored when mining full repo commits
            (repo / "strpkg").mkdir()
            (repo / "strpkg" / "s.go").write_text("package strpkg\nfunc S() {}\n")
            (repo / "strpkg" / "s_test.go").write_text(
                'package strpkg\nimport "testing"\n'
                'const fixture = `\n'
                'func TestFakeInStringA(t *testing.T) {}\n'
                'func TestFakeInStringB(t *testing.T) {}\n'
                '`\n'
                'func TestRealOnlyOne(t *testing.T) {}\n'
            )
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "raw string fixture with 1 real test"], cwd=repo, check=True)
            self.assertEqual(len(mine_commits(repo, limit=1)), 0)

            # Live opt-in guarded tests are excluded before assigning public/holdout selectors
            (repo / "livepkg").mkdir()
            (repo / "livepkg" / "l.go").write_text("package livepkg\nfunc L() {}\n")
            (repo / "livepkg" / "l_test.go").write_text(
                'package livepkg\nimport ("os"; "testing")\n'
                'func TestLiveSkipped(t *testing.T) { if os.Getenv("EVENER_LIVE_TESTS") != "1" { t.Skip() } }\n'
                'func TestOfflineA(t *testing.T) {}\n'
                'func TestOfflineB(t *testing.T) {}\n'
            )
            subprocess.run(["git", "add", "."], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "live plus two offline tests"], cwd=repo, check=True)
            live_tasks = mine_commits(repo, limit=1)
            self.assertEqual(len(live_tasks), 1)
            self.assertEqual(live_tasks[0]["public_test"], "livepkg:TestOfflineA")
            self.assertEqual(live_tasks[0]["holdout_test"], ["livepkg:TestOfflineB"])

    def test_cli_out_write_failure_preserves_existing_file(self) -> None:
        from tools.hillclimb import cli as hillclimb_cli

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            out_file = root / "manifest.json"
            out_file.write_text('{"sentinel": true}\n', encoding="utf-8")
            with mock.patch("tools.hillclimb.cli.mine_commits", return_value=[{"task_id": "t1"}]), mock.patch(
                "tools.hillclimb.cli.os.replace", side_effect=OSError(28, "No space left on device")
            ):
                with self.assertRaises(OSError):
                    hillclimb_cli.main(["mine", "--repo", ".", "--limit", "1", "--out", str(out_file)])
            self.assertEqual(out_file.read_text(encoding="utf-8"), '{"sentinel": true}\n')
            self.assertEqual([p.name for p in root.glob(".hillclimb.*")], [])


if __name__ == "__main__":
    unittest.main()
