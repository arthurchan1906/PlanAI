#!/usr/bin/env python3
"""Watch local AIPMC discussion_log for new Claude Code review messages.

The built-in automations connector is cloud-backed and may be unavailable.
This local daemon reads the project SQLite database read-only, keeps a rowid
cursor in a gitignored cache directory, and reports only new assistant
messages that look like a review, correction, or challenge.

It never writes to the AIPM database and never invokes a model.
"""
import argparse
import json
import os
import re
import signal
import sqlite3
import subprocess
import sys
import time
from datetime import datetime
from pathlib import Path


USER_REVIEW_RE = re.compile(
    r"(?:审核|审查|复核|评审).{0,24}"
    r"(?:codex|工作|研究|进展|结果|修改|代码|方案|意见|反馈)"
    r"|查看.{0,24}(?:codex|工作|进展|结果|修改|意见|反馈|审核|challenge)"
    r"|(?:研究|分析|评估).{0,24}(?:codex|工作|进展|结果|审核|反馈|意见)"
    r"|challenge|给出.{0,12}(?:意见|看法|建议)"
    r"|有没有.{0,10}(?:问题|遗漏|风险)",
    re.I,
)
ASSISTANT_REVIEW_RE = re.compile(
    r"审核报告|复核|challenge|审计|逐项核|逐条核|复跑|复现|审查结论|"
    r"核对结果|检查结果|我的意见|要挑战|需要挑战",
    re.I,
)
VERDICT_RE = re.compile(
    r"结论|问题|错误|风险|遗漏|修正|验证|实测|证据|属实|不成立|建议",
    re.I,
)
TOOL_PREFIXES = ("🔧", "📡", "👁", "📝", "🔍", "🆕", "🛠", "📋", "📂",
                 "🗑", "💭", "🌐", "❓", "🤖")


def now_iso():
    return datetime.now().astimezone().isoformat(timespec="seconds")


def open_ro(path):
    path = Path(path).resolve(strict=True)
    db = sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)
    db.text_factory = lambda b: b.decode("utf-8", "replace")
    return db


def load_state(path):
    if not path.exists():
        return {}
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return {}


def save_state(path, state):
    tmp = path.with_suffix(path.suffix + ".tmp")
    tmp.write_text(json.dumps(state, ensure_ascii=False, indent=2) + "\n",
                   encoding="utf-8")
    tmp.replace(path)


def fetch_new(db, after_rowid, limit=200):
    """Fetch new non-tool Claude Code rows with context-aware review flags."""
    rows = []
    seen_max = after_rowid
    for row in db.execute(
        """SELECT rowid,id,session_id,role,content,created_at
           FROM discussion_log
           WHERE source = 'claude-code' AND rowid > ? AND content <> ''
           ORDER BY rowid LIMIT ?""",
        (after_rowid, limit),
    ):
        rowid, mid, sid, role, content, ts = row
        if rowid > seen_max:
            seen_max = rowid
        if role == "tool":
            continue
        text = " ".join((content or "").split())
        if not text or text.startswith(TOOL_PREFIXES):
            continue
        user_prompt = ""
        if role == "assistant":
            prompt_row = db.execute(
                """SELECT content FROM discussion_log
                   WHERE session_id = ? AND rowid < ? AND role = 'user'
                     AND content <> ''
                   ORDER BY rowid DESC LIMIT 1""",
                (sid, rowid),
            ).fetchone()
            if prompt_row:
                user_prompt = " ".join((prompt_row[0] or "").split())
        rows.append(dict(
            rowid=rowid, id=mid, session_id=sid, role=role,
            created_at=ts, content=text, user_prompt=user_prompt,
            review_like=is_review_like(role, text, user_prompt),
        ))
    return rows, seen_max


def max_rowid(db):
    row = db.execute(
        "SELECT COALESCE(MAX(rowid),0) FROM discussion_log WHERE source='claude-code'"
    ).fetchone()
    return int(row[0] or 0)


def send_notification(title, message):
    try:
        safe_title = title.replace('"', '\\"')
        safe_message = message.replace('"', '\\"')
        subprocess.run(
            ["osascript", "-e",
             f'display notification "{safe_message}" with title "{safe_title}"'],
            check=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            timeout=5,
        )
    except Exception:
        pass


def is_review_like(role, content, user_prompt=""):
    """Return True only for assistant replies that are plausibly a review.

    A review request in the preceding user prompt is the strongest signal.
    Without it, require both an explicit review marker and a verdict/evidence
    marker, so broad words such as "问题", "数据", "研究" cannot classify an
    ordinary implementation report as a review.
    """
    if role != "assistant":
        return False
    text = content or ""
    if not text.strip() or text.lstrip().startswith(TOOL_PREFIXES):
        return False
    if USER_REVIEW_RE.search(user_prompt or ""):
        return True
    return bool(
        ASSISTANT_REVIEW_RE.search(text) and VERDICT_RE.search(text)
    )


def check_once(args):
    state_dir = Path(args.state_dir)
    state_dir.mkdir(parents=True, exist_ok=True)
    state_path = state_dir / "state.json"
    db_path = Path(args.db).resolve()
    state = load_state(state_path)
    db = open_ro(db_path)
    try:
        current_max = max_rowid(db)
        if "last_rowid" not in state:
            state.update(
                db=str(db_path), last_rowid=current_max,
                initialized_at=now_iso(), last_check=now_iso(),
            )
            save_state(state_path, state)
            (state_dir / "heartbeat").write_text(now_iso() + "\n", encoding="utf-8")
            print(f"[{now_iso()}] initialized cursor at rowid={current_max}",
                  flush=True)
            return 0
        last = int(state.get("last_rowid") or 0)
        if current_max < last:
            last = current_max
        rows, new_last = fetch_new(db, last)
        if new_last < last:
            new_last = current_max
    finally:
        db.close()

    now = now_iso()
    state.update(
        db=str(db_path), last_rowid=new_last, last_check=now,
        last_new=max([r["rowid"] for r in rows], default=last),
    )
    save_state(state_path, state)
    (state_dir / "heartbeat").write_text(now + "\n", encoding="utf-8")

    review_rows = [r for r in rows if r["review_like"]]
    latest = dict(
        checked_at=now,
        db=str(db_path),
        new_messages=len(rows),
        review_like=len(review_rows),
        items=[
            dict(
                rowid=r["rowid"], id=r["id"], session_id=r["session_id"],
                role=r["role"], created_at=r["created_at"],
                review_like=r["review_like"], preview=r["content"][:600],
            )
            for r in rows
        ],
    )
    (state_dir / "latest.json").write_text(
        json.dumps(latest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
    )
    if rows:
        with (state_dir / "events.jsonl").open("a", encoding="utf-8") as f:
            for r in rows:
                f.write(json.dumps(dict(
                    rowid=r["rowid"], id=r["id"], session_id=r["session_id"],
                    role=r["role"], created_at=r["created_at"],
                    review_like=r["review_like"], preview=r["content"][:600]
                ), ensure_ascii=False) + "\n")

    if review_rows:
        reviews_dir = state_dir / "reviews"
        reviews_dir.mkdir(parents=True, exist_ok=True)
        lines = [
            f"# Claude 审核巡检 — {now}", "",
            f"新增 Claude Code 消息 {len(rows)} 条，其中疑似审核/修正 {len(review_rows)} 条。", "",
        ]
        for r in review_rows:
            safe_id = re.sub(r"[^A-Za-z0-9_.-]", "_", r["id"] or str(r["rowid"]))
            review_path = reviews_dir / f"{safe_id}.md"
            review_path.write_text(
                f"# Claude review {r['id']}\n\n"
                f"- time: {r['created_at']}\n"
                f"- session: {r['session_id']}\n"
                f"- user prompt: {r['user_prompt']}\n\n"
                f"{r['content']}\n",
                encoding="utf-8",
            )
            lines.append(
                f"- [{r['created_at']}] {r['id']}: {r['content'][:300]} "
                f"(full: `{review_path}`)"
            )
        (state_dir / "attention.md").write_text("\n".join(lines) + "\n",
                                                encoding="utf-8")
        message = f"发现 {len(review_rows)} 条新的 Claude 审核/修正消息"
        if args.notify:
            send_notification("Claude 审核巡检", message)
        print(f"[{now}] ALERT: {message} ({state_dir / 'attention.md'})",
              flush=True)
    else:
        print(f"[{now}] checked: new={len(rows)} review_like=0", flush=True)
    return 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db", default=".pmai/data/pmai.db")
    parser.add_argument("--state-dir", default=".pmai/cache/claude-review-watch")
    parser.add_argument("--interval", type=int, default=1800,
                        help="seconds between checks (default 1800)")
    parser.add_argument("--once", action="store_true")
    parser.add_argument("--notify", action="store_true",
                        help="send a macOS notification on review-like messages")
    args = parser.parse_args(argv)

    state_dir = Path(args.state_dir)
    state_dir.mkdir(parents=True, exist_ok=True)
    if not args.once:
        (state_dir / "daemon.pid").write_text(str(os.getpid()) + "\n",
                                              encoding="utf-8")
    running = True

    def stop(_signum, _frame):
        nonlocal running
        running = False

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    if args.once:
        return check_once(args)
    while running:
        try:
            check_once(args)
        except Exception as exc:  # keep daemon alive across transient DB locks
            print(f"[{now_iso()}] error: {exc}", file=sys.stderr, flush=True)
        time.sleep(max(1, args.interval))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
