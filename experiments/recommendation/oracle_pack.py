"""Build frozen baseline/oracle prompt pairs for the short-evidence pilot.

The manifest contains human-curated evidence and rubrics, but no full user
messages.  This script fetches the frozen question and previous assistant turn
from the project DB, verifies that all referenced records existed before the
question, and writes a private JSONL prompt pack for model runs.
"""
import argparse
import json
from datetime import datetime
from pathlib import Path

import context_eval as ce
import cold


def _date_from_id(entity_id):
    parts = entity_id.split("-")
    if len(parts) < 3:
        return ""
    try:
        return datetime.strptime(parts[1], "%Y%m%d").date().isoformat()
    except ValueError:
        return ""


def _record_date(db, entity_id):
    """Return (available_day, status) for a decision/task, or raise."""
    if entity_id.startswith("decision-"):
        row = db.execute(
            "SELECT date, status FROM decisions WHERE id = ?", (entity_id,)
        ).fetchone()
        if not row:
            raise ValueError(f"decision not found: {entity_id}")
        dates = [d for d in (_date_from_id(entity_id), (row[0] or "")[:10]) if d]
        return max(dates), row[1]
    if entity_id.startswith("task-"):
        row = db.execute(
            "SELECT created_at FROM tasks WHERE id = ?", (entity_id,)
        ).fetchone()
        if not row:
            raise ValueError(f"task not found: {entity_id}")
        dates = [d for d in (_date_from_id(entity_id), (row[0] or "")[:10]) if d]
        return max(dates), "task"
    raise ValueError(f"unsupported evidence entity: {entity_id}")


def _entry_is_tool(meta):
    try:
        m = json.loads(meta or "{}")
    except ValueError:
        return False
    return isinstance(m, dict) and bool(m.get("tool_name"))


def previous_assistant(db, session_id, before_rowid):
    """Last assistant prose in the same session strictly before the user row."""
    last = ""
    for _rid, _sid, _src, _ts, role, msg, meta in db.execute(
        """SELECT rowid,session_id,source,created_at,role,content,metadata
           FROM discussion_log
           WHERE session_id = ? AND rowid < ? ORDER BY rowid""",
        (session_id, before_rowid),
    ):
        if role != "assistant" or not (msg or ""):
            continue
        if (msg or "").lstrip().startswith(cold.TOOL_PREF) or _entry_is_tool(meta):
            continue
        last = msg
    return last


def _user_row(db, rowid):
    row = db.execute(
        """SELECT rowid,session_id,source,created_at,role,content,metadata
           FROM discussion_log WHERE rowid = ?""",
        (rowid,),
    ).fetchone()
    if not row:
        raise ValueError(f"discussion row not found: {rowid}")
    if row[4] != "user":
        raise ValueError(f"discussion row {rowid} is not a user message")
    return row


def build_case(db, spec, max_evidence_bytes=600, max_prev_chars=1000):
    if max_prev_chars < 0:
        raise ValueError("max_prev_chars must be >= 0")
    row = _user_row(db, spec["row"])
    rid, session_id, _source, ts, _role, question, _meta = row
    prefix = spec.get("question_prefix", "")
    if prefix and not question.startswith(prefix):
        raise ValueError(f"{spec['id']}: question prefix mismatch")
    question_day = ts[:10]

    target_ids = list(spec.get("target_ids") or [])
    mode = spec.get("mode", "oracle")
    if mode == "oracle" and not target_ids:
        raise ValueError(f"{spec['id']}: oracle case needs target_ids")
    if mode == "distractor" and target_ids:
        raise ValueError(f"{spec['id']}: distractor case must not name target_ids")
    if mode not in ("oracle", "distractor"):
        raise ValueError(f"{spec['id']}: unknown mode {mode}")

    for tid in target_ids:
        available, _status = _record_date(db, tid)
        if available >= question_day:
            raise ValueError(
                f"{spec['id']}: target {tid} available {available} >= question day {question_day}"
            )

    evidence = spec.get("evidence", "")
    evidence_bytes = len(evidence.encode("utf-8"))
    if not evidence:
        raise ValueError(f"{spec['id']}: empty evidence")
    if evidence_bytes > max_evidence_bytes:
        raise ValueError(
            f"{spec['id']}: evidence {evidence_bytes} bytes exceeds {max_evidence_bytes}"
        )
    evidence_ids = sorted(set(ce.ANY_ID.findall(evidence)))
    if not evidence_ids:
        raise ValueError(f"{spec['id']}: evidence has no entity ID")
    for eid in evidence_ids:
        available, _status = _record_date(db, eid)
        if available >= question_day:
            raise ValueError(
                f"{spec['id']}: evidence {eid} available {available} >= question day {question_day}"
            )
    if mode == "oracle" and not (set(evidence_ids) & set(target_ids)):
        raise ValueError(f"{spec['id']}: evidence does not cite any target_id")

    prev_full = previous_assistant(db, session_id, rid)
    prev = prev_full[-max_prev_chars:] if prev_full and max_prev_chars > 0 else ""
    work_context = spec.get("work_context", "")
    baseline = (
        f"你是 {spec['project']} 项目的开发 Agent。"
        "请只根据下面冻结时刻的信息，先给出 3-6 条初步方案；"
        "不要调用工具，不要假设未给出的上下文。\n\n"
        f"[上一轮助手回复]\n{prev or '（无）'}\n\n"
        f"[冻结时刻的工作上下文]\n{work_context or '（无额外上下文）'}\n\n"
        f"[用户请求]\n{question}\n"
    )
    oracle = (
        baseline
        + "\n[候选历史证据（可能适用，也可能不适用；请自行判断，不适用就忽略）]\n"
        + evidence
        + "\n"
    )
    return dict(
        id=spec["id"],
        project=spec["project"],
        row=rid,
        mode=mode,
        question_day=question_day,
        target_ids=target_ids,
        evidence_ids=evidence_ids,
        evidence_chars=len(evidence),
        evidence_bytes=evidence_bytes,
        previous_assistant_chars=len(prev),
        previous_assistant_truncated=len(prev_full) > len(prev),
        baseline_has_evidence=evidence in baseline,
        oracle_has_evidence=evidence in oracle,
        baseline_prompt=baseline,
        oracle_prompt=oracle,
        rubric=spec.get("rubric") or {},
    )


def load_manifest(path):
    data = json.loads(Path(path).read_text(encoding="utf-8"))
    cases = data.get("cases")
    if not isinstance(cases, list) or not cases:
        raise ValueError("manifest must contain a non-empty cases list")
    return cases


def _parse_dbs(values):
    out = {}
    for value in values or []:
        if "=" not in value:
            raise ValueError(f"--db must be Project=path, got {value!r}")
        project, path = value.split("=", 1)
        out[project] = Path(path)
    return out


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--manifest", type=Path, required=True)
    p.add_argument("--db", action="append", default=[], help="Project=/path/to/pmai.db")
    p.add_argument("--out", type=Path, help="private JSONL output; omit to print a summary")
    p.add_argument("--max-evidence-bytes", type=int, default=600)
    p.add_argument("--max-prev-chars", type=int, default=1000)
    args = p.parse_args(argv)

    cases = load_manifest(args.manifest)
    dbs = _parse_dbs(args.db)
    by_project = {}
    for spec in cases:
        project = spec["project"]
        if project not in dbs:
            raise ValueError(f"missing --db for project {project}")
        if project not in by_project:
            by_project[project] = ce.open_ro(dbs[project])
    try:
        built = [
            build_case(
                by_project[spec["project"]], spec,
                args.max_evidence_bytes, args.max_prev_chars,
            )
            for spec in cases
        ]
    finally:
        for db in by_project.values():
            db.close()

    ids = [x["id"] for x in built]
    if len(ids) != len(set(ids)):
        raise ValueError("duplicate case id in manifest")

    if args.out:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        with args.out.open("w", encoding="utf-8") as f:
            for item in built:
                f.write(json.dumps(item, ensure_ascii=False, sort_keys=True) + "\n")
    summary = [
        {
            k: item[k]
            for k in (
                "id", "project", "row", "mode", "question_day", "target_ids",
                "evidence_ids", "evidence_bytes", "previous_assistant_chars",
                "previous_assistant_truncated",
                "baseline_has_evidence", "oracle_has_evidence",
            )
        }
        for item in built
    ]
    print(json.dumps({"cases": len(built), "summary": summary}, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
