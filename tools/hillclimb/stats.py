"""Case-clustered tournament statistics, Bonferroni gate, noise band, and blind holdout."""

from __future__ import annotations

import math
from collections import defaultdict
from enum import Enum
from fractions import Fraction
from typing import Any, Callable, Mapping, NamedTuple, Sequence


class Verdict(str, Enum):
    PROMOTE = "PROMOTE"
    REJECT_NOISE = "REJECT_NOISE"
    REJECT_CRITICAL_REGRESSION = "REJECT_CRITICAL_REGRESSION"
    REJECT_OVERFIT = "REJECT_OVERFIT"
    REJECT_BONFERRONI = "REJECT_BONFERRONI"


class NonWinnerHoldoutError(ValueError):
    """Raised when holdout data is supplied for a non-winning or extra candidate."""


class TrialRow(NamedTuple):
    unit_id: str
    passed: bool
    critical_failure: bool = False
    tool_calls: int = 0
    tokens: int = 0
    rep: int = 0
    variant: str = ""
    wall_seconds: float = 0.0


class UnitSummary(NamedTuple):
    unit_id: str
    pass_rate: Fraction
    critical_failure: bool
    tool_calls: Fraction
    tokens: Fraction
    count: int


class CandidateResult(NamedTuple):
    name: str
    pass_rate: Fraction
    train_delta: float
    wins: int
    losses: int
    ties: int
    n_units: int
    raw_p: float
    bonferroni_p: float
    critical_failures: int
    critical_regressions: int
    tool_calls: Fraction
    tokens: Fraction
    holdout_delta: float | None = None
    verdict: Verdict = Verdict.REJECT_NOISE


class TournamentResult(NamedTuple):
    winner: str | None
    verdict: Verdict
    noise_band: float
    alpha: float
    planned_candidates: int
    baseline_pass_rate: Fraction
    candidates: dict[str, CandidateResult]
    holdout_delta: float | None = None

    def render_report(self) -> str:
        lines = [f"verdict={self.verdict.value} winner={self.winner or 'none'} baseline_pass={float(self.baseline_pass_rate):.4f} band={self.noise_band:.4f} alpha={self.alpha:.4f} planned={self.planned_candidates}"]
        if self.holdout_delta is not None:
            lines.append(f"holdout_delta={self.holdout_delta:+.4f}")
        for c in self.candidates.values():
            lines.append(f"  {c.name}: pass={float(c.pass_rate):.4f} delta={c.train_delta:+.4f} W/L/T={c.wins}/{c.losses}/{c.ties} p={c.raw_p:.5g} bonf_p={c.bonferroni_p:.5g} crit_reg={c.critical_regressions} calls={float(c.tool_calls):.2f} tokens={float(c.tokens):.1f}")
        return "\n".join(lines)


def _row(r: TrialRow | Mapping[str, Any]) -> TrialRow:
    if isinstance(r, TrialRow):
        return r
    return TrialRow(str(r["unit_id"]), bool(r["passed"]), bool(r.get("critical_failure", False)), int(r.get("tool_calls", 0)), int(r.get("tokens", 0)), int(r.get("rep", 0)), str(r.get("variant", "")), float(r.get("wall_seconds", 0.0)))


def cluster_by_unit(rows: Sequence[TrialRow | Mapping[str, Any]]) -> dict[str, UnitSummary]:
    grouped: dict[str, list[TrialRow]] = defaultdict(list)
    for r in rows:
        row = _row(r)
        grouped[row.unit_id].append(row)
    return {uid: UnitSummary(uid, Fraction(sum(x.passed for x in items), len(items)), any(x.critical_failure for x in items), Fraction(sum(x.tool_calls for x in items), len(items)), Fraction(sum(x.tokens for x in items), len(items)), len(items)) for uid, items in sorted(grouped.items())}


def paired_binomial_tail(wins: int, losses: int) -> float:
    n = wins + losses
    if wins <= 0 or n <= 0:
        return 1.0
    log_half_n, lg_n1 = n * math.log(0.5), math.lgamma(n + 1)
    return min(1.0, sum(math.exp(lg_n1 - math.lgamma(i + 1) - math.lgamma(n - i + 1) + log_half_n) for i in range(wins, n + 1)))


def noise_band(train_scores_by_rep: Sequence[float]) -> float:
    reps = len(train_scores_by_rep)
    if reps < 2:
        return 0.0
    mean = sum(train_scores_by_rep) / reps
    return 2.0 * math.sqrt(sum((x - mean) ** 2 for x in train_scores_by_rep) / (reps - 1)) * math.sqrt(2.0 / reps)


def _means(units: dict[str, UnitSummary]) -> tuple[Fraction, Fraction, Fraction, int]:
    n = len(units)
    if not n:
        return Fraction(0), Fraction(0), Fraction(0), 0
    return Fraction(sum(u.pass_rate for u in units.values()), n), Fraction(sum(u.tool_calls for u in units.values()), n), Fraction(sum(u.tokens for u in units.values()), n), sum(u.critical_failure for u in units.values())


def _check_holdout(m: Mapping[str, Any], winner: str) -> tuple[Sequence, Sequence]:
    cands = [k for k in m if k != "baseline"]
    if len(cands) != 1 or "baseline" not in m or cands[0] != winner:
        raise NonWinnerHoldoutError(f"holdout must contain only 'baseline' and winner {winner!r}, got {sorted(cands)}")
    return m["baseline"], m[winner]


def evaluate_tournament(
    baseline: Sequence[TrialRow | Mapping[str, Any]],
    candidates: Mapping[str, Sequence[TrialRow | Mapping[str, Any]]],
    holdout_loader: Callable[[str], Any] | Mapping[str, Sequence[Any]] | None = None,
    *, alpha: float = 0.05, planned_candidates: int | None = None, train_scores_by_rep: Sequence[float] | None = None,
) -> TournamentResult:
    if not candidates:
        raise ValueError("at least one candidate is required")
    if isinstance(holdout_loader, Mapping) and len([k for k in holdout_loader if k != "baseline"]) > 1:
        raise NonWinnerHoldoutError("holdout supplied for multiple candidates")
    base_units = cluster_by_unit(baseline)
    base_pass, base_calls, base_tokens, _ = _means(base_units)
    planned = max(1, planned_candidates if planned_candidates is not None else len(candidates))
    if train_scores_by_rep is None:
        by_rep: dict[int, list[TrialRow]] = defaultdict(list)
        for r in baseline:
            row = _row(r)
            by_rep[row.rep].append(row)
        train_scores_by_rep = [float(_means(cluster_by_unit(v))[0]) for _, v in sorted(by_rep.items())] if len(by_rep) >= 2 else []
    band = noise_band(train_scores_by_rep)
    scored, rank_keys = {}, []
    for name, cand_rows in candidates.items():
        cu = cluster_by_unit(cand_rows)
        cp, cc, ct, cf = _means(cu)
        shared = sorted(set(base_units) & set(cu))
        wins = sum(cu[u].pass_rate > base_units[u].pass_rate for u in shared)
        losses = sum(cu[u].pass_rate < base_units[u].pass_rate for u in shared)
        creg = sum(cu[u].critical_failure and not base_units[u].critical_failure for u in shared)
        raw_p = paired_binomial_tail(wins, losses)
        scored[name] = CandidateResult(name, cp, float(cp - base_pass), wins, losses, len(shared) - wins - losses, len(shared), raw_p, min(1.0, raw_p * planned), cf, creg, cc, ct)
        rank_keys.append((cf, creg, -cp, cc, ct, name))  # wall-clock excluded
    winner = min(rank_keys)[-1]
    if isinstance(holdout_loader, Mapping):
        _check_holdout(holdout_loader, winner)
    w = scored[winner]
    is_economy = w.pass_rate == base_pass and w.losses == 0 and w.critical_regressions == 0 and (w.tool_calls < base_calls or (w.tool_calls == base_calls and w.tokens < base_tokens))
    if w.critical_regressions > 0:
        verdict = Verdict.REJECT_CRITICAL_REGRESSION
    elif is_economy:
        verdict = Verdict.PROMOTE
    elif w.pass_rate <= base_pass or w.train_delta <= band:
        verdict = Verdict.REJECT_NOISE
    elif w.bonferroni_p > alpha:
        verdict = Verdict.REJECT_BONFERRONI
    else:
        verdict = Verdict.PROMOTE
    h_delta: float | None = None
    if verdict == Verdict.PROMOTE and holdout_loader is not None:
        loaded = holdout_loader(winner) if callable(holdout_loader) else holdout_loader
        hb_rows, hc_rows = _check_holdout(loaded, winner) if isinstance(loaded, Mapping) else loaded
        hb, hc = cluster_by_unit(hb_rows), cluster_by_unit(hc_rows)
        h_delta = float(_means(hc)[0] - _means(hb)[0])
        if sum(hc[u].critical_failure and not hb[u].critical_failure for u in set(hb) & set(hc)) > 0:
            verdict = Verdict.REJECT_CRITICAL_REGRESSION
        elif (not is_economy and h_delta <= 0.0) or (is_economy and h_delta < 0.0):
            verdict = Verdict.REJECT_OVERFIT
    scored[winner] = w._replace(holdout_delta=h_delta, verdict=verdict)
    return TournamentResult(winner, verdict, band, alpha, planned, base_pass, scored, h_delta)
