"""Mine merged Go commits with >= 2 added TestXxx(t *testing.T) functions into train/holdout specs."""

from __future__ import annotations

import hashlib
import re
import subprocess
from pathlib import Path, PurePosixPath
from typing import Any

_DIFF_HDR_RE = re.compile(r"^diff --git a/(.+?) b/(.+)$")
_GO_TEST_FN_RE = re.compile(r"^([+-])func\s+(Test(?:[^a-z\s(][A-Za-z0-9_]*)?)\s*\(\s*[A-Za-z_][A-Za-z0-9_]*\s+\*testing\.T\s*\)")
_GO_LEX_RE = re.compile(r"//[^\n]*|/\*[\s\S]*?\*/|`[^`]*`|\"(?:\\.|[^\"\\])*\"|'(?:\\.|[^'\\])*'|([{}])|^func\s+(Test(?:[^a-z\s(][A-Za-z0-9_]*)?)\s*\(\s*[A-Za-z_][A-Za-z0-9_]*\s+\*testing\.T\s*\)", re.M)
_LIVE_OPT_IN_RE = re.compile(r"\b(?:EVENER_LIVE_TESTS|EVENER_[A-Z0-9_]*_E2E|liveeval\.(?:Enabled|OptInEnv))\b")


def assign_split(task_id: str, seed: str = "0", holdout_fraction: float = 0.3) -> str:
    digest = hashlib.sha256(f"{seed}:{task_id}".encode("utf-8")).digest()
    return "holdout" if (int.from_bytes(digest[:8], "big") / (1 << 64)) < holdout_fraction else "train"


def extract_go_tests_from_diff(diff_text: str) -> tuple[list[str], list[str], list[str]]:
    prod_files, test_files, added, removed, cur_pkg, in_test = [], [], [], set(), ".", False
    for line in diff_text.splitlines():
        if m := _DIFF_HDR_RE.match(line):
            p = m.group(2)
            in_test, cur_pkg = m.group(1).endswith("_test.go") or p.endswith("_test.go"), PurePosixPath(p).parent.as_posix()
        elif line.startswith("+++ b/"):
            cur = line[6:]
            if cur.endswith("_test.go") and cur not in test_files:
                test_files.append(cur)
            elif cur.endswith(".go") and not cur.endswith("_test.go") and cur not in prod_files:
                prod_files.append(cur)
        elif in_test and (m := _GO_TEST_FN_RE.match(line)) and m.group(2) != "TestMain":
            sel = f"{cur_pkg}:{m.group(2)}"
            if m.group(1) == "+" and sel not in added:
                added.append(sel)
            elif m.group(1) == "-":
                removed.add(m.group(2))
    return prod_files, test_files, [s for s in added if s.partition(":")[2] not in removed]


def _top_level_tests(src: str) -> set[str]:
    out, depth, cur, start = set(), 0, "", 0
    for m in _GO_LEX_RE.finditer(src):
        if m.group(1):
            depth += 1 if m.group(1) == "{" else -1
            if depth == 0 and cur:
                if not _LIVE_OPT_IN_RE.search(src[start:m.start()]): out.add(cur)
                cur = ""
        elif m.group(2) and depth == 0 and m.group(2) != "TestMain":
            cur, start = m.group(2), m.end()
    return out


def _default_ref(repo: str | Path) -> str:
    return next((c for c in ("origin/HEAD", "refs/heads/main", "refs/heads/master") if subprocess.run(["git", "-C", str(repo), "rev-parse", "--verify", "--quiet", c], capture_output=True).returncode == 0), "HEAD")


def mine_commits(repo: str | Path, *, limit: int = 50, seed: str = "0", holdout_fraction: float = 0.3, ref: str | None = None) -> list[dict[str, Any]]:
    target = ref or _default_ref(repo)
    cmd = ["git", "-C", str(repo), "log", "--first-parent", "-m", f"-n{limit}", "-M", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--unified=0", "--format=%x00%H\t%s", "-p", target]
    out = subprocess.run(cmd, capture_output=True, text=True, encoding="utf-8", errors="replace", check=True).stdout
    tasks: list[dict[str, Any]] = []
    for block in out.split("\x00"):
        if not block.strip():
            continue
        header, _, diff_text = block.partition("\n")
        sha, _, subject = header.partition("\t")
        prod_files, test_files, added = extract_go_tests_from_diff(diff_text)
        if not prod_files or len(added) < 2:
            continue
        verified = set()
        for tf in test_files:
            res = subprocess.run(["git", "-C", str(repo), "show", f"{sha}:{tf}"], capture_output=True, text=True, encoding="utf-8", errors="replace")
            if res.returncode == 0: verified.update(f"{PurePosixPath(tf).parent.as_posix()}:{n}" for n in _top_level_tests(res.stdout))
        added = [s for s in added if s in verified]
        if len(added) >= 2:
            tid = sha[:12]
            tasks.append({"task_id": tid, "commit": sha, "subject": subject, "split": assign_split(tid, seed=seed, holdout_fraction=holdout_fraction), "prod_files": prod_files, "test_files": test_files, "public_test": added[0], "holdout_test": added[1:]})
    return tasks
