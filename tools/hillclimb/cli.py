"""CLI entrypoint for tools.hillclimb."""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path
from typing import Sequence

from tools.hillclimb.mine_prs import mine_commits
from tools.hillclimb.snapshot import pin_executable_or_file
from tools.hillclimb.stats import evaluate_tournament


def main(argv: Sequence[str] | None = None) -> int:
    p = argparse.ArgumentParser(prog="python3 -m tools.hillclimb.cli", description="PR-mined hillclimber tools.")
    sub = p.add_subparsers(dest="cmd", required=True)
    m = sub.add_parser("mine", help="Mine Go PR commits with >= 2 added Test* functions.")
    for f, k in [("--repo", {"default": "."}), ("--limit", {"type": int, "default": 50}), ("--seed", {"default": "0"}), ("--holdout-fraction", {"type": float, "default": 0.3}), ("--dry-run", {"action": "store_true"}), ("--out", {})]:
        m.add_argument(f, **k)
    e = sub.add_parser("evaluate", help="Evaluate candidate arms with clustered sign-test and gates.")
    for f, k in [("--input", {"required": True}), ("--alpha", {"type": float, "default": 0.05}), ("--planned-candidates", {"type": int})]:
        e.add_argument(f, **k)
    pin = sub.add_parser("pin", help="Pin an evaluator file or executable into an isolated directory.")
    for f, k in [("--src", {"required": True}), ("--dst-dir", {"required": True}), ("--sha256", {}), ("--executable", {"action": "store_true"})]:
        pin.add_argument(f, **k)
    args = p.parse_args(argv)
    if args.cmd == "mine":
        payload = json.dumps(mine_commits(args.repo, limit=args.limit, seed=args.seed, holdout_fraction=args.holdout_fraction), indent=2)
        if args.dry_run or not args.out:
            print(payload)
        else:
            Path(args.out).write_text(payload + "\n", encoding="utf-8")
    elif args.cmd == "evaluate":
        data = json.loads(Path(args.input).read_text(encoding="utf-8"))
        print(evaluate_tournament(data["baseline"], data["candidates"], data.get("holdout"), alpha=args.alpha, planned_candidates=args.planned_candidates).render_report())
    else:
        pinned = pin_executable_or_file(args.src, args.dst_dir, expected_sha256=args.sha256, executable=args.executable)
        print(json.dumps({"path": str(pinned.path), "sha256": pinned.sha256, "mode": oct(pinned.mode)}))
    return 0


if __name__ == "__main__":
    sys.exit(main())
