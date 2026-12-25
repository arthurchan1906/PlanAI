"""Blind A/B directional judge for saved Oracle responses.

The judge only sees the user request, rubric constraints and two unlabeled
responses A/B.  The baseline/oracle mapping is kept outside the judge prompt
and is used only after the judge returns its answer.
"""
import argparse
import hashlib
import json
import random
import re
import time
import urllib.request
from collections import Counter
from pathlib import Path


def _read_jsonl(path):
    return [
        json.loads(line)
        for line in Path(path).read_text(encoding="utf-8").splitlines()
        if line.strip()
    ]


def _request_from_prompt(prompt):
    text = (prompt or "").split("[用户请求]", 1)
    if len(text) < 2:
        return ""
    request = text[1].split("\n[候选历史证据", 1)[0]
    return request.strip()


def _response_text(row):
    return ((row.get("response") or {}).get("content") or "").strip()


def _judge_prompt(case_id, request, rubric, resp_a, resp_b):
    should = rubric.get("should_reference") or []
    avoid = rubric.get("should_avoid") or []
    return (
        "你是独立评审。下面给出用户请求、必要约束和两个候选回复 A/B；"
        "不告诉你哪份来自哪种实验条件。请只按方案内容判断，不要猜测来源。\n\n"
        "判断三个问题：\n"
        "1. `better`：哪份回复更符合约束（A/B/tie）。\n"
        "2. `directional_difference`：两份方案是只有措辞差异（none）、"
        "部分方向差异（partial），还是第一步方案有明确方向变化（clear）。\n"
        "3. `reason`：不超过 120 个中文字符的理由。\n\n"
        "只输出一个 JSON 对象，不要输出 Markdown 代码块：\n"
        '{"better":"A|B|tie","directional_difference":"none|partial|clear","reason":"..."}\n\n'
        f"[用户请求]\n{request}\n\n"
        f"[必要约束]\n必须涉及：{'；'.join(should) if should else '（无）'}\n"
        f"必须避免：{'；'.join(avoid) if avoid else '（无）'}\n\n"
        f"[回复 A]\n{resp_a}\n\n"
        f"[回复 B]\n{resp_b}\n"
    )


def call_chat(endpoint, model, prompt, temperature=0.0, max_tokens=256,
              timeout=180):
    payload = {
        "model": model,
        "messages": [{"role": "user", "content": prompt}],
        "temperature": temperature,
        "max_tokens": max_tokens,
        "chat_template_kwargs": {"enable_thinking": False},
    }
    req = urllib.request.Request(
        endpoint,
        data=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        obj = json.loads(resp.read().decode("utf-8", "replace"))
    choice = (obj.get("choices") or [{}])[0]
    return dict(
        content=(choice.get("message") or {}).get("content") or "",
        finish_reason=choice.get("finish_reason") or "",
        usage=obj.get("usage") or {},
        response_id=obj.get("id") or "",
    )


def parse_judgment(text):
    cleaned = (text or "").strip()
    cleaned = re.sub(r"^```(?:json)?\s*", "", cleaned, flags=re.I)
    cleaned = re.sub(r"\s*```$", "", cleaned)
    obj = None
    try:
        obj = json.loads(cleaned)
    except ValueError:
        match = re.search(r"\{.*\}", cleaned, re.S)
        if not match:
            pass
        else:
            try:
                obj = json.loads(match.group(0))
            except ValueError:
                obj = None
    if not isinstance(obj, dict):
        # Models sometimes put an unescaped ASCII quote inside the free-text
        # reason while the enum fields remain unambiguous.
        better_m = re.search(r'"better"\s*:\s*"?(a|b|tie)\b', cleaned, re.I)
        direction_m = re.search(
            r'"directional_difference"\s*:\s*"?(none|partial|clear)\b',
            cleaned, re.I,
        )
        if not better_m or not direction_m:
            return None
        reason_m = re.search(r'"reason"\s*:\s*"(.*)"\s*}', cleaned, re.S)
        reason = reason_m.group(1) if reason_m else cleaned[:500]
        return dict(
            better=better_m.group(1).lower(),
            directional_difference=direction_m.group(1).lower(),
            reason=reason,
        )
    better = str(obj.get("better", "")).lower()
    direction = str(obj.get("directional_difference", "")).lower()
    if better not in ("a", "b", "tie"):
        return None
    if direction not in ("none", "partial", "clear"):
        return None
    return dict(
        better=better,
        directional_difference=direction,
        reason=str(obj.get("reason", "")),
    )


def pair_rows(rows):
    pairs = {}
    for row in rows:
        key = (row["case_id"], int(row.get("repeat") or 1))
        pairs.setdefault(key, {})[row["condition"]] = row
    return [
        (case_id, repeat, conds)
        for (case_id, repeat), conds in sorted(pairs.items())
        if "baseline" in conds and "oracle" in conds
    ]


def slot_mappings(case_id, repeat, seed, model, counterbalance=True):
    """Return A/B mappings; seed includes case_id so cases do not share order."""
    ab = {"A": "baseline", "B": "oracle"}
    ba = {"A": "oracle", "B": "baseline"}
    if counterbalance:
        digest = hashlib.sha256(
            f"{seed}:{model}:{case_id}:{repeat}:order".encode()
        ).digest()
        rng = random.Random(int.from_bytes(digest[:8], "big"))
        mappings = [ab, ba]
        rng.shuffle(mappings)
        return mappings
    digest = hashlib.sha256(
        f"{seed}:{model}:{case_id}:{repeat}".encode()
    ).digest()
    rng = random.Random(int.from_bytes(digest[:8], "big"))
    slots = ["A", "B"]
    rng.shuffle(slots)
    return [{slots[0]: "baseline", slots[1]: "oracle"}]


def run(rows, endpoint, model, seed=20261227, temperature=0.0,
        max_tokens=256, counterbalance=True):
    out = []
    for case_id, repeat, conds in pair_rows(rows):
        for mapping in slot_mappings(
            case_id, repeat, seed, model, counterbalance=counterbalance
        ):
            row_a = conds[mapping["A"]]
            row_b = conds[mapping["B"]]
            rubric = row_a.get("rubric") or row_b.get("rubric") or {}
            request = _request_from_prompt(row_a.get("prompt") or row_b.get("prompt"))
            prompt = _judge_prompt(
                case_id, request, rubric, _response_text(row_a), _response_text(row_b)
            )
            started = time.time()
            response = call_chat(
                endpoint, model, prompt, temperature, max_tokens
            )
            parsed = parse_judgment(response["content"])
            slot_winner = None if not parsed else parsed["better"]
            winner = None if not parsed else (
                "tie" if slot_winner == "tie" else mapping[slot_winner.upper()]
            )
            result = dict(
                case_id=case_id,
                repeat=repeat,
                judge_model=model,
                judge_endpoint=endpoint,
                mapping=mapping,
                order="AB" if mapping["A"] == "baseline" else "BA",
                prompt_chars=len(prompt),
                elapsed_seconds=round(time.time() - started, 3),
                judge_response=response,
                parsed=parsed,
                slot_winner=slot_winner,
                winner=winner,
            )
            out.append(result)
            print(f"{case_id} repeat={repeat} order={result['order']} -> "
                  f"{result['winner']} slot={slot_winner} "
                  f"{None if not parsed else parsed['directional_difference']}",
                  flush=True)
    return out


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--input", type=Path, required=True)
    p.add_argument("--out", type=Path, required=True)
    p.add_argument("--endpoint", default="http://127.0.0.1:8081/v1/chat/completions")
    p.add_argument("--model", required=True)
    p.add_argument("--seed", type=int, default=20261227)
    p.add_argument("--temperature", type=float, default=0.0)
    p.add_argument("--max-tokens", type=int, default=256)
    p.add_argument("--counterbalance", action=argparse.BooleanOptionalAction,
                   default=True,
                   help="run both AB and BA orders per case (default: true)")
    args = p.parse_args(argv)
    rows = _read_jsonl(args.input)
    judged = run(rows, args.endpoint, args.model, args.seed,
                 args.temperature, args.max_tokens, args.counterbalance)
    args.out.parent.mkdir(parents=True, exist_ok=True)
    with args.out.open("w", encoding="utf-8") as f:
        for row in judged:
            f.write(json.dumps(row, ensure_ascii=False, sort_keys=True) + "\n")
    summary = Counter()
    directions = Counter()
    slots = Counter()
    grouped = {}
    for row in judged:
        summary[row["winner"] or "unparsed"] += 1
        slots[row["slot_winner"] or "unparsed"] += 1
        grouped.setdefault((row["case_id"], row["repeat"]), []).append(row)
        if row["parsed"]:
            directions[row["parsed"]["directional_difference"]] += 1
    consistent = Counter()
    for (_case_id, _repeat), group in grouped.items():
        winners = {r["winner"] for r in group}
        if len(group) >= 2 and len(winners) == 1 and None not in winners:
            consistent[next(iter(winners))] += 1
        else:
            consistent["inconsistent_or_unparsed"] += 1
    print(json.dumps({
        "cases": len(judged),
        "winners": dict(summary),
        "slot_winners": dict(slots),
        "counterbalanced_consistent": dict(consistent),
        "directions": dict(directions),
        "out": str(args.out),
    }, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
