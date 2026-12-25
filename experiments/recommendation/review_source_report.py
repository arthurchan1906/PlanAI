"""Reproduce source precision, answer-level coverage, and budget analysis.

Consumes a private review pack (review JSONL + labels JSONL, optionally key
JSONL for weak-target diagnostics) and reports:
  - precision by candidate source type;
  - direct answer-level precision separately from background relevance;
  - how many cases each source covers;
  - budget tradeoffs (e.g. 3 general + 2 discussion in 5 slots);
  - remaining missing-evidence cases and their relevant source types.
"""
import argparse
import json
from collections import Counter, defaultdict
from pathlib import Path


def read_jsonl(path):
    return [json.loads(line) for line in Path(path).read_text(encoding="utf-8").splitlines()
            if line.strip()]


def _index(rows, key, name):
    out = {}
    for r in rows:
        k = r.get(key)
        if not k:
            raise ValueError(f"{name}: missing {key}")
        if k in out:
            raise ValueError(f"{name}: duplicate {key} {k!r}")
        out[k] = r
    return out


def _num(cid):
    if len(cid) > 1 and cid[0] in ("c", "d") and cid[1:].isdigit():
        return int(cid[1:])
    return None


def _evidence_ids(cid, label, cand_ids, need):
    """Return (relevant, answers_need, background, missing_evidence)."""
    if "relevant_candidates" in label:
        relevant = label["relevant_candidates"]
        if not isinstance(relevant, list):
            raise ValueError(f"{cid}: relevant_candidates must be a list")
        unknown = sorted(set(relevant) - cand_ids)
        if unknown:
            raise ValueError(f"{cid}: unknown relevant candidate {unknown}")
    has_answer_field = "answers_need" in label
    answers = label.get("answers_need", label.get("relevant_candidates", []))
    background = label.get("background", [])
    for field, values in (("answers_need", answers), ("background", background)):
        if not isinstance(values, list):
            raise ValueError(f"{cid}: {field} must be a list")
        unknown = sorted(set(values) - cand_ids)
        if unknown:
            raise ValueError(f"{cid}: unknown {field} candidate {unknown}")
    answer_set = set(answers)
    bg_set = set(background)
    if answer_set & bg_set:
        raise ValueError(f"{cid}: answers_need and background overlap")
    union = answer_set | bg_set
    if has_answer_field and "relevant_candidates" in label:
        if set(label["relevant_candidates"]) != union:
            raise ValueError(
                f"{cid}: relevant_candidates must equal answers_need union background"
            )
    missing = bool(label.get("missing_evidence", False))
    if has_answer_field:
        expected = need in ("requested", "check") and not answer_set
        if "missing_evidence" in label and missing != expected:
            raise ValueError(f"{cid}: inconsistent missing_evidence")
        missing = expected
    relevant = set(label.get("relevant_candidates", union))
    return sorted(relevant), sorted(answer_set), sorted(bg_set), missing


def report(review_rows, label_rows, key_rows=None, budget=5):
    review = _index(review_rows, "case_id", "review")
    labels = _index(label_rows, "case_id", "labels")
    key = _index(key_rows or [], "case_id", "key")
    if not set(labels) <= set(review):
        raise ValueError("labels contain unknown case_id")
    if key and set(key) != set(review):
        raise ValueError("review/key case_id sets differ")

    shown = Counter()
    relevant = Counter()
    covered_cases = Counter()
    answers_need = Counter()
    background = Counter()
    answer_cases = Counter()
    by_case = {}
    per_case = []
    for cid, case in review.items():
        label = labels.get(cid)
        if label is None:
            continue
        cands = {c["candidate_id"]: c for c in case.get("candidates", [])}
        rel_ids, answer_ids, bg_ids, missing_evidence = _evidence_ids(
            cid, label, set(cands), label.get("need")
        )
        types = Counter()
        answer_types = Counter()
        for c in cands.values():
            shown[c.get("type", "other")] += 1
        for rid in rel_ids:
            typ = cands[rid].get("type", "other")
            relevant[typ] += 1
            types[typ] += 1
        for rid in answer_ids:
            typ = cands[rid].get("type", "other")
            answers_need[typ] += 1
            answer_types[typ] += 1
        for rid in bg_ids:
            typ = cands[rid].get("type", "other")
            background[typ] += 1
        for typ in types:
            covered_cases[typ] += 1
        for typ in answer_types:
            answer_cases[typ] += 1
        by_case[cid] = (cands, set(rel_ids), set(answer_ids), set(bg_ids))
        per_case.append(dict(
            case_id=cid,
            need=label.get("need"),
            missing_evidence=missing_evidence,
            missing_source=label.get("missing_source", ""),
            relevant_candidates=sorted(rel_ids),
            answers_need=sorted(answer_ids),
            background=sorted(bg_ids),
            relevant_types=sorted(types),
        ))

    max_c = max((n for c in review.values() for cid in
                 (x["candidate_id"] for x in c.get("candidates", []))
                 if (n := _num(cid)) is not None and cid.startswith("c")), default=0)
    max_d = max((n for c in review.values() for cid in
                 (x["candidate_id"] for x in c.get("candidates", []))
                 if (n := _num(cid)) is not None and cid.startswith("d")), default=0)

    budget_rows = []
    for c_cut in range(max_c + 1):
        d_cut = budget - c_cut
        if d_cut < 0 or d_cut > max_d:
            continue
        shown_total = rel_total = covered = weak_n = weak_hit = 0
        answers_total = background_total = answer_covered = 0
        for cid, (cands, rel_ids, answer_ids, bg_ids) in by_case.items():
            chosen = [x for x in cands
                      if (x.startswith("c") and _num(x) is not None and _num(x) <= c_cut)
                      or (x.startswith("d") and _num(x) is not None and _num(x) <= d_cut)]
            chosen_set = set(chosen)
            shown_total += len(chosen)
            hit = rel_ids & chosen_set
            answer_hit = answer_ids & chosen_set
            rel_total += len(hit)
            answers_total += len(answer_hit)
            background_total += len(bg_ids & chosen_set)
            covered += bool(answer_hit) if answer_ids else bool(hit)
            answer_covered += bool(answer_hit)
            if key and cid in key:
                weak = set(key[cid].get("weak_targets") or [])
                if weak:
                    weak_n += 1
                    ids = {cands[x]["entity_id"] for x in chosen}
                    weak_hit += bool(weak & ids)
        budget_rows.append(dict(
            c=c_cut, d=d_cut, shown=shown_total, covered=covered,
            answer_covered=answer_covered,
            total_cases=len(by_case), relevant=rel_total,
            answers_need=answers_total, background=background_total,
            precision=round(rel_total / shown_total, 4) if shown_total else None,
            answer_precision=round(answers_total / shown_total, 4) if shown_total else None,
            weak_n=weak_n, weak_hit=weak_hit,
        ))

    all_budget = dict(
        shown=sum(shown.values()),
        relevant=sum(relevant.values()),
        answers_need=sum(answers_need.values()),
        background=sum(background.values()),
        precision=round(sum(relevant.values()) / max(1, sum(shown.values())), 4),
        answer_precision=round(
            sum(answers_need.values()) / max(1, sum(shown.values())), 4
        ),
    )
    missing = [x for x in per_case if x["missing_evidence"]]
    return dict(
        cases=len(review),
        labelled=len(labels),
        missing_evidence=len(missing),
        source_summary={
            typ: dict(
                shown=shown[typ], relevant=relevant[typ],
                precision=round(relevant[typ] / shown[typ], 4) if shown[typ] else None,
                cases=covered_cases[typ],
            ) for typ in sorted(shown)
        },
        answer_source_summary={
            typ: dict(
                shown=shown[typ],
                answers_need=answers_need[typ],
                background=background[typ],
                answer_precision=round(answers_need[typ] / shown[typ], 4)
                if shown[typ] else None,
                answer_cases=answer_cases[typ],
            ) for typ in sorted(shown)
        },
        discussion_coverage=covered_cases.get("discussion", 0),
        discussion_answer_coverage=answer_cases.get("discussion", 0),
        budget=budget,
        budget_rows=budget_rows,
        all_candidates=all_budget,
        missing_cases=missing,
    )


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--review", type=Path, required=True)
    p.add_argument("--labels", type=Path, required=True)
    p.add_argument("--key", type=Path)
    p.add_argument("--budget", type=int, default=5)
    p.add_argument("--out", type=Path)
    args = p.parse_args(argv)
    result = report(
        read_jsonl(args.review),
        read_jsonl(args.labels),
        read_jsonl(args.key) if args.key else None,
        args.budget,
    )
    text = json.dumps(result, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
    if args.out:
        args.out.write_text(text, encoding="utf-8")
    print(text, end="")


if __name__ == "__main__":
    main()
