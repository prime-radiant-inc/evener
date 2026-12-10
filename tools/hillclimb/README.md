# Hillclimb Evaluation Toolkit

Stdlib-only Python 3.11+ toolkit for mining Go PR evaluation tasks, pinning evaluator artifacts against TOCTOU mutation, and gating prompt or harness candidates with case-clustered statistics.

## Statistical Invariants

- **Unit clustering before testing:** Repetitions and clone variants sharing a `unit_id` aggregate into one unit summary before paired testing, preventing pseudo-replication across repeated trials.
- **Exact log-space sign test + Bonferroni:** One-sided binomial tail probabilities are computed in `math.lgamma` log-space over discordant units (`wins`, `losses`) and scaled by `min(1.0, p * planned_candidates)`.
- **2-SE noise band:** Candidates must exceed `2.0 * sd * sqrt(2.0 / reps)` above baseline unless qualifying for economy promotion (exact tie on pass rate, zero unit losses, zero critical regressions, and fewer tool calls or tokens).
- **Lexicographic ranking:** Arms rank by `(critical_failures, critical_regressions, -pass_rate, tool_calls, tokens)`. Wall-clock seconds are excluded from ranking.
- **Winner-only blind holdout:** Holdout results are loaded only for the provisional train winner. Passing holdout data for multiple or non-winning candidates raises `NonWinnerHoldoutError`, and holdout task IDs never appear in tournament summaries or rendered reports.

## CLI Usage

```bash
python3 -m tools.hillclimb.cli --help
python3 -m tools.hillclimb.cli mine --repo . --limit 50 --dry-run   # defaults to origin/HEAD or main; pass --ref to override
python3 -m tools.hillclimb.cli evaluate --input results.json --alpha 0.05
python3 -m tools.hillclimb.cli pin --src eval.sh --dst-dir /tmp/pinned --executable
```

## Snapshot Pinning

`pin_executable_or_file` opens sources with `O_NOFOLLOW | O_NONBLOCK`, rejects non-regular files (including named pipes) and group/world-writable sources or destination directories (`st_mode & 0o022 != 0`), checks `fstat` identity before and after reading, verifies SHA-256 when provided, and writes a private `0700` or `0600` copy via `dir_fd` (preserving existing non-writable directory modes and unlinking partial files on write failure).

## Tests

```bash
python3 -m unittest discover -s tools/hillclimb -p 'test_*.py' -v
```
