"""Mine merged Go commits with >= 2 added TestXxx(t *testing.T) functions into train/holdout specs."""

from __future__ import annotations

import hashlib
import re
import subprocess
from pathlib import Path
from typing import Any

_DIFF_HDR_RE = re.compile(r"^diff --git a/(.+?) b/(.+)$")
_GO_TEST_FN_RE = re.compile(r"^([+-])func\s+(Test(?:[^a-z\s(][A-Za-z0-9_]*)?)\s*\(\s*[A-Za-z_][A-Za-z0-9_]*\s+\*testing\.T\s*\)")


def assign_split(task_id: str, seed: str = "0", holdout_fraction: float = 0.3) -> str:
    digest = hashlib.sha256(f"{seed}:{task_id}".encode("utf-8")).digest()
    return "holdout" if (int.from_bytes(digest[:8], "big") / (1 << 64)) < holdout_fraction else "train"


def extract_go_tests_from_diff(diff_text: str) -> tuple[list[str], list[str], list[str]]:
    prod_files, test_files, added, removed, cur = [], [], [], set(), ""
    for line in diff_text.splitlines():
        if m := _DIFF_HDR_RE.match(line):
            cur = m.group(2)
            if cur.endswith("_test.go") and cur not in test_files:
                test_files.append(cur)
            elif cur.endswith(".go") and not cur.endswith("_test.go") and cur not in prod_files:
                prod_files.append(cur)
        elif line == "+++ /dev/null":
            cur = ""
        elif cur.endswith("_test.go") and (m := _GO_TEST_FN_RE.match(line)) and m.group(2) != "TestMain":
            if m.group(1) == "+" and m.group(2) not in added:
                added.append(m.group(2))
            elif m.group(1) == "-":
                removed.add(m.group(2))
    return prod_files, test_files, [n for n in added if n not in removed]


def mine_commits(repo: str | Path, *, limit: int = 50, seed: str = "0", holdout_fraction: float = 0.3) -> list[dict[str, Any]]:
    cmd = ["git", "-C", str(repo), "log", "--first-parent", "-m", f"-n{limit}", "--no-renames", "--unified=0", "--format=__COMMIT__%H\t%s", "-p"]
    out = subprocess.run(cmd, capture_output=True, text=True, check=True).stdout
    tasks: list[dict[str, Any]] = []
    for block in out.split("__COMMIT__"):
        if not block.strip():
            continue
        header, _, diff_text = block.partition("\n")
        sha, _, subject = header.partition("\t")
        prod_files, test_files, added = extract_go_tests_from_diff(diff_text)
        if prod_files and len(added) >= 2:
            tid = sha[:12]
            tasks.append({
                "task_id": tid, "commit": sha, "subject": subject,
                "split": assign_split(tid, seed=seed, holdout_fraction=holdout_fraction),
                "prod_files": prod_files, "test_files": test_files,
                "public_test": added[0], "holdout_test": added[1:],
            })
    return tasks
