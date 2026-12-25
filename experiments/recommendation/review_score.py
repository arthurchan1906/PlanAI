"""Score an annotation file against a blind review pack.

The review pack (review.jsonl) is blind; key.jsonl holds weak labels/source.
Each label row must contain ``need``.  New labels distinguish direct
``answers_need`` from useful ``background``; ``relevant_candidates`` is the
union and ``missing_evidence`` is derived from ``answers_need`` for actionable
cases.  Legacy labels with only ``relevant_candidates`` remain supported.
"""
import argparse
import json
from collections import Counter, defaultdict
from pathlib import Path


NEEDS = ("requested", "check", "quiet", "unsure")
ACTIONABLE = ("requested", "check")


def read_jsonl(path):
    rows = []
    with Path(path).open(encoding="utf-8") as f:
        for lineno, line in enumerate(f, 1):
            line = line.strip()
            if not line:
                continue
            try:
                obj = json.loads(line)
            except json.JSONDecodeError as e:
                raise ValueError(f"{path}:{lineno}: invalid JSON: {e}") from e
            if not isinstance(obj, dict):
                raise ValueError(f"{path}:{lineno}: row must be an object")
            rows.append(obj)
    return rows


def _index_unique(rows, key, name):
    out = {}
    for row in rows:
        k = row.get(key)
        if not k:
            raise ValueError(f"{name}: missing {key}")
        if k in out:
            raise ValueError(f"{name}: duplicate {key} {k!r}")
        out[k] = row
    return out


def normalize_evidence(cid, label, cand_ids, need):
    """Validate answer/background labels and derive missing_evidence.

    New labels distinguish direct answer evidence (``answers_need``) from
    useful context (``background``).  Legacy labels without ``answers_need``
    are treated as all relevant candidates being answer-level.
    """
    if "relevant_candidates" in label:
        relevant = label["relevant_candidates"]
        if not isinstance(relevant, list):
            raise ValueError(f"{cid}: relevant_candidates must be a list")
        unknown = sorted(set(relevant) - cand_ids)
        if unknown:
            raise ValueError(f"{cid}: unknown candidate_id {unknown}")
    has_answer_field = "answers_need" in label
    answers = label.get("answers_need", label.get("relevant_candidates", []))
    background = label.get("background", [])
    if not isinstance(answers, list):
        raise ValueError(f"{cid}: answers_need must be a list")
    if not isinstance(background, list):
        raise ValueError(f"{cid}: background must be a list")
    for field, values in (("answers_need", answers), ("background", background)):
        unknown = sorted(set(values) - cand_ids)
        if unknown:
            raise ValueError(f"{cid}: unknown {field} candidate_id {unknown}")
    answer_set = set(answers)
    background_set = set(background)
    overlap = sorted(answer_set & background_set)
    if overlap:
        raise ValueError(f"{cid}: candidate in both answers_need and background: {overlap}")
    union = answer_set | background_set
    if has_answer_field and "relevant_candidates" in label:
        if set(label["relevant_candidates"]) != union:
            raise ValueError(
                f"{cid}: relevant_candidates must equal answers_need union background"
            )
    relevant = set(label.get("relevant_candidates", union))

    missing = bool(label.get("missing_evidence", False))
    if has_answer_field:
        expected = need in ACTIONABLE and not answer_set
        if "missing_evidence" in label and missing != expected:
            raise ValueError(
                f"{cid}: missing_evidence must equal "
                f"(need is actionable and answers_need is empty)"
            )
        missing = expected
    return sorted(relevant), sorted(answer_set), sorted(background_set), missing


def score(review_rows, key_rows, label_rows):
    review = _index_unique(review_rows, "case_id", "review")
    key = _index_unique(key_rows, "case_id", "key")
    labels = _index_unique(label_rows, "case_id", "labels")
    if set(review) != set(key):
        raise ValueError("review/key case_id sets differ")
    unknown = sorted(set(labels) - set(review))
    if unknown:
        raise ValueError(f"labels contain unknown case_id: {unknown[:5]}")

    needs = Counter()
    by_group = defaultdict(lambda: dict(
        n=0, needs=Counter(), actionable=0, actionable_with_relevant=0,
        relevant_total=0, shown_total=0, missing_evidence=0,
        answers_total=0, background_total=0, answer_cases=0,
        quiet=0, quiet_with_relevant=0, weak_n=0, weak_hit=0,
    ))
    unlabelled = []
    weak_n = weak_hit = 0
    actionable_n = actionable_with_relevant = 0
    actionable_missing = 0
    relevant_total = shown_total = 0
    answers_total = background_total = answer_cases = 0
    quiet_n = quiet_with_relevant = 0

    for cid, case in review.items():
        label = labels.get(cid)
        if label is None:
            unlabelled.append(cid)
            continue
        need = label.get("need")
        if need not in NEEDS:
            raise ValueError(f"{cid}: invalid need {need!r}, expected one of {NEEDS}")
        candidates = case.get("candidates") or []
        cand_ids = {c.get("candidate_id") for c in candidates}
        relevant, answers, background, missing_evidence = normalize_evidence(
            cid, label, cand_ids, need
        )
        n_relevant = len(relevant)
        has_relevant = n_relevant > 0
        has_answer = bool(answers)
        needs[need] += 1

        k = key[cid]
        group = k.get("group") or "unknown"
        g = by_group[group]
        g["n"] += 1
        g["needs"][need] += 1
        g["answers_total"] += len(answers)
        g["background_total"] += len(background)

        weak_targets = set(k.get("weak_targets") or [])
        if weak_targets:
            weak_n += 1
            g["weak_n"] += 1
            entity_ids = set(k.get("candidate_entity_ids") or
                             [c.get("entity_id") for c in candidates])
            if weak_targets & entity_ids:
                weak_hit += 1
                g["weak_hit"] += 1

        if need in ACTIONABLE:
            actionable_n += 1
            g["actionable"] += 1
            shown_total += len(candidates)
            g["shown_total"] += len(candidates)
            relevant_total += n_relevant
            g["relevant_total"] += n_relevant
            answers_total += len(answers)
            background_total += len(background)
            answer_cases += has_answer
            g["answer_cases"] += has_answer
            if has_relevant:
                actionable_with_relevant += 1
                g["actionable_with_relevant"] += 1
            if missing_evidence:
                actionable_missing += 1
                g["missing_evidence"] += 1
        elif need == "quiet":
            quiet_n += 1
            g["quiet"] += 1
            if has_relevant:
                quiet_with_relevant += 1
                g["quiet_with_relevant"] += 1

    result = {
        "cases": len(review),
        "labelled": len(labels),
        "unlabelled": len(unlabelled),
        "unlabelled_case_ids": unlabelled,
        "need_counts": {k: needs.get(k, 0) for k in NEEDS},
        "actionable": {
            "n": actionable_n,
            "cases_with_any_relevant": actionable_with_relevant,
            "cases_with_any_relevant_rate": round(
                actionable_with_relevant / actionable_n, 4
            ) if actionable_n else None,
            "relevant_total": relevant_total,
            "shown_total": shown_total,
            "precision_at_shown": round(
                relevant_total / shown_total, 4
            ) if shown_total else None,
            "answers_need_total": answers_total,
            "background_total": background_total,
            "cases_with_answer": answer_cases,
            "answer_coverage_rate": round(
                answer_cases / actionable_n, 4
            ) if actionable_n else None,
            "answer_precision_at_shown": round(
                answers_total / shown_total, 4
            ) if shown_total else None,
            "missing_evidence_cases": actionable_missing,
            "missing_evidence_rate": round(
                actionable_missing / actionable_n, 4
            ) if actionable_n else None,
        },
        "quiet": {
            "n": quiet_n,
            "cases_with_relevant": quiet_with_relevant,
            "false_alert_rate": round(
                quiet_with_relevant / quiet_n, 4
            ) if quiet_n else None,
        },
        "weak_targets": {
            "n": weak_n,
            "hit_at_5": weak_hit,
            "hit_rate": round(weak_hit / weak_n, 4) if weak_n else None,
        },
        "by_group": {},
    }
    for group, g in sorted(by_group.items()):
        result["by_group"][group] = {
            "n": g["n"],
            "needs": {k: g["needs"].get(k, 0) for k in NEEDS},
            "actionable": g["actionable"],
            "actionable_with_relevant": g["actionable_with_relevant"],
            "precision_at_shown": round(
                g["relevant_total"] / g["shown_total"], 4
            ) if g["shown_total"] else None,
            "answers_total": g["answers_total"],
            "background_total": g["background_total"],
            "answer_cases": g["answer_cases"],
            "missing_evidence": g["missing_evidence"],
            "quiet": g["quiet"],
            "quiet_with_relevant": g["quiet_with_relevant"],
            "weak_n": g["weak_n"],
            "weak_hit": g["weak_hit"],
        }
    return result


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--review", type=Path, required=True)
    p.add_argument("--key", type=Path, required=True)
    p.add_argument("--labels", type=Path, required=True)
    p.add_argument("--out", type=Path)
    args = p.parse_args(argv)
    result = score(
        read_jsonl(args.review),
        read_jsonl(args.key),
        read_jsonl(args.labels),
    )
    text = json.dumps(result, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
    if args.out:
        args.out.write_text(text, encoding="utf-8")
    print(text, end="")


if __name__ == "__main__":
    main()
