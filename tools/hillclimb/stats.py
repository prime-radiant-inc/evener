"""Case-clustered tournament statistics, Bonferroni gate, noise band, and blind holdout."""

from __future__ import annotations

import math
import statistics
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


TrialRow = NamedTuple("TrialRow", [("unit_id", str), ("passed", bool), ("critical_failure", bool), ("tool_calls", int), ("tokens", int), ("rep", int), ("variant", str), ("wall_seconds", float)])
TrialRow.__new__.__defaults__ = (False, None, None, 0, "", 0.0)
UnitSummary = NamedTuple("UnitSummary", [("unit_id", str), ("pass_rate", Fraction), ("critical_failure", bool), ("tool_calls", Fraction), ("tokens", Fraction), ("count", int)])
CandidateResult = NamedTuple("CandidateResult", [("name", str), ("pass_rate", Fraction), ("train_delta", float), ("wins", int), ("losses", int), ("ties", int), ("n_units", int), ("raw_p", float), ("bonferroni_p", float), ("critical_failures", int), ("critical_regressions", int), ("tool_calls", Fraction), ("tokens", Fraction), ("holdout_delta", float | None), ("verdict", Verdict)])
CandidateResult.__new__.__defaults__ = (None, Verdict.REJECT_NOISE)


class TournamentResult(NamedTuple):
    winner: str | None
    verdict: Verdict; noise_band: float; alpha: float
    planned_candidates: int; baseline_pass_rate: Fraction; candidates: dict[str, CandidateResult]
    holdout_delta: float | None = None
    def render_report(self) -> str:
        return "\n".join([f"verdict={self.verdict.value} winner={self.winner or 'none'} baseline_pass={float(self.baseline_pass_rate):.4f} band={self.noise_band:.4f} alpha={self.alpha:.4f} planned={self.planned_candidates}"] + ([f"holdout_delta={self.holdout_delta:+.4f}"] if self.holdout_delta is not None else []) + [f"  {c.name}: pass={float(c.pass_rate):.4f} delta={c.train_delta:+.4f} W/L/T={c.wins}/{c.losses}/{c.ties} p={c.raw_p:.5g} bonf_p={c.bonferroni_p:.5g} crit_reg={c.critical_regressions} calls={f'{float(c.tool_calls):.2f}' if c.tool_calls is not None else 'n/a'} tokens={f'{float(c.tokens):.1f}' if c.tokens is not None else 'n/a'}" for c in self.candidates.values()])


def _row(r: TrialRow | Mapping[str, Any]) -> TrialRow:
    if isinstance(r, TrialRow):
        return r
    tc, tk = r.get("tool_calls"), r.get("tokens")
    return TrialRow(str(r["unit_id"]), bool(r["passed"]), bool(r.get("critical_failure", False)), None if tc is None else int(tc), None if tk is None else int(tk), int(r.get("rep", 0)), str(r.get("variant", "")), float(r.get("wall_seconds", 0.0)))


def cluster_by_unit(rows: Sequence[TrialRow | Mapping[str, Any]]) -> dict[str, UnitSummary]:
    grouped: dict[str, list[TrialRow]] = defaultdict(list)
    for r in rows:
        row = _row(r)
        grouped[row.unit_id].append(row)
    return {uid: UnitSummary(uid, Fraction(sum(x.passed for x in items), len(items)), any(x.critical_failure for x in items), Fraction(sum(x.tool_calls for x in items), len(items)) if all(x.tool_calls is not None for x in items) else None, Fraction(sum(x.tokens for x in items), len(items)) if all(x.tokens is not None for x in items) else None, len(items)) for uid, items in sorted(grouped.items())}


def paired_binomial_tail(wins: int, losses: int) -> float:
    n = wins + losses
    if wins <= 0 or n <= 0:
        return 1.0
    log_half_n, lg_n1 = n * math.log(0.5), math.lgamma(n + 1)
    return min(1.0, sum(math.exp(lg_n1 - math.lgamma(i + 1) - math.lgamma(n - i + 1) + log_half_n) for i in range(wins, n + 1)))


def noise_band(train_scores_by_rep: Sequence[float]) -> float:
    reps = len(train_scores_by_rep)
    return 0.0 if reps < 2 else 2.0 * statistics.stdev(train_scores_by_rep) * math.sqrt(2.0 / reps)


def _means(units: dict[str, UnitSummary]) -> tuple[Fraction, Fraction | None, Fraction | None, int]:
    n = len(units)
    if not n:
        return Fraction(0), None, None, 0
    vals = units.values()
    return Fraction(sum(u.pass_rate for u in vals), n), Fraction(sum(u.tool_calls for u in vals), n) if all(u.tool_calls is not None for u in vals) else None, Fraction(sum(u.tokens for u in vals), n) if all(u.tokens is not None for u in vals) else None, sum(u.critical_failure for u in vals)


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
    base_rows = [_row(r) for r in baseline]
    base_units = cluster_by_unit(base_rows)
    base_pass, base_calls, base_tokens, _ = _means(base_units)
    planned = max(len(candidates), planned_candidates or 0)
    if train_scores_by_rep is None:
        by_rep: dict[int, list[TrialRow]] = defaultdict(list)
        for row in base_rows:
            by_rep[row.rep].append(row)
        train_scores_by_rep = [float(_means(cluster_by_unit(v))[0]) for _, v in sorted(by_rep.items())] if len(by_rep) >= 2 else []
    band = noise_band(train_scores_by_rep)
    scored, rank_keys = {}, []
    for name, cand_rows in candidates.items():
        cu = cluster_by_unit(cand_rows)
        cp, cc, ct, cf = _means(cu)
        if cu.keys() != base_units.keys():
            raise ValueError(f"unit_id mismatch for {name!r}")
        wins = losses = creg = 0
        for u, b in base_units.items():
            c = cu[u]
            wins += c.pass_rate > b.pass_rate
            losses += c.pass_rate < b.pass_rate
            creg += int(c.critical_failure and not b.critical_failure)
        raw_p, nu = paired_binomial_tail(wins, losses), len(base_units)
        scored[name] = CandidateResult(name, cp, float(cp - base_pass), wins, losses, nu - wins - losses, nu, raw_p, min(1.0, raw_p * planned), cf, creg, cc, ct)
        rank_keys.append((cf, creg, -cp, cc is None, cc or Fraction(0), ct is None, ct or Fraction(0), name))  # wall-clock excluded
    winner = min(rank_keys)[-1]
    if isinstance(holdout_loader, Mapping):
        _check_holdout(holdout_loader, winner)
    w = scored[winner]
    calls_lt, calls_eq = w.tool_calls is not None and base_calls is not None and w.tool_calls < base_calls, w.tool_calls == base_calls
    toks_lt = w.tokens is not None and base_tokens is not None and w.tokens < base_tokens
    is_economy = w.pass_rate == base_pass and w.losses == 0 and w.critical_regressions == 0 and (calls_lt or (calls_eq and toks_lt))
    verdict = Verdict.PROMOTE
    if w.critical_regressions > 0: verdict = Verdict.REJECT_CRITICAL_REGRESSION
    elif not is_economy and (w.pass_rate <= base_pass or w.train_delta <= band): verdict = Verdict.REJECT_NOISE
    elif not is_economy and w.bonferroni_p > alpha: verdict = Verdict.REJECT_BONFERRONI
    h_delta: float | None = None
    if verdict == Verdict.PROMOTE and holdout_loader is not None:
        loaded = holdout_loader(winner) if callable(holdout_loader) else holdout_loader
        hb_rows, hc_rows = _check_holdout(loaded, winner) if isinstance(loaded, Mapping) else loaded
        hb, hc = cluster_by_unit(hb_rows), cluster_by_unit(hc_rows)
        if not hb or hc.keys() != hb.keys():
            raise ValueError(f"holdout missing or mismatched for {winner!r}")
        h_delta = float(_means(hc)[0] - _means(hb)[0])
        h_losses = any(hc[u].pass_rate < hb[u].pass_rate for u in hb)
        if any(hc[u].critical_failure and not hb[u].critical_failure for u in hb):
            verdict = Verdict.REJECT_CRITICAL_REGRESSION
        elif (not is_economy and h_delta <= 0.0) or (is_economy and (h_delta < 0.0 or h_losses)):
            verdict = Verdict.REJECT_OVERFIT
    scored[winner] = w._replace(holdout_delta=h_delta, verdict=verdict)
    return TournamentResult(winner, verdict, band, alpha, planned, base_pass, scored, h_delta)
