"""Independent blind annotation check for a small review-pack sample.

The model sees the question, previous-assistant tail and candidate list, but
not the assistant's labels.  It returns answers_need / background /
missing_evidence, which are then compared with the saved strict labels.
"""
import argparse
import json
import random
import re
import time
import urllib.request
from pathlib import Path


def _read_jsonl(path):
    return [
        json.loads(line)
        for line in Path(path).read_text(encoding="utf-8").splitlines()
        if line.strip()
    ]


def _candidate_block(case):
    lines = []
    for c in case.get("candidates") or []:
        lines.append(
            f"- [{c.get('candidate_id')}] {c.get('type')} / {c.get('date')} / "
            f"{c.get('status')}\n"
            f"  title: {c.get('title', '')}\n"
            f"  snippet: {c.get('snippet', '')}"
        )
    return "\n".join(lines)


def make_prompt(case, question_time=""):
    prev = (case.get("previous_assistant") or "").strip()[-500:]
    return (
        "你是独立标注复核员。只根据下面给出的问题和候选做判断，不要猜测来源。\n"
        "硬规则：\n"
        "1) 来源匹配：问题点名 Claude 时，只有 claude-code 的直接消息可作为 answers_need；"
        "codex-cli 等其他来源只能是 background。点名 Codex 时同理。二手转述默认 background，"
        "除非问题明确要求摘要/转述/意见。\n"
        "2) 时间匹配：问题说“最新/刚刚/最近/昨天”时，应取提问前该来源最近的相关消息；"
        "旧 commit、旧 session summary、更早轮次默认 background。候选日期必须早于提问时间。\n"
        "3) answers_need 只放直接完成请求所必需的候选；只有相关背景时必须留空，并令"
        "missing_evidence=true。宁可少标，不要把“相关”当“答案级”。\n"
        "只输出一个 JSON 对象，不要 Markdown，不要解释：\n"
        '{"answers_need":["c1"],"background":["c2"],'
        '"missing_evidence":false}\n\n'
        f"[提问时间]\n{question_time or '（未提供）'}\n\n"
        f"[用户问题]\n{case.get('question', '')}\n\n"
        f"[上一轮助手]\n{prev or '（无）'}\n\n"
        f"[候选]\n{_candidate_block(case)}\n"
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
    )


def parse_label(text, valid_ids):
    cleaned = (text or "").strip()
    cleaned = re.sub(r"^```(?:json)?\s*", "", cleaned, flags=re.I)
    cleaned = re.sub(r"\s*```$", "", cleaned)
    obj = None
    try:
        obj = json.loads(cleaned)
    except ValueError:
        m = re.search(r"\{.*\}", cleaned, re.S)
        if m:
            try:
                obj = json.loads(m.group(0))
            except ValueError:
                obj = None
    if not isinstance(obj, dict):
        return None
    answers = obj.get("answers_need")
    background = obj.get("background")
    if not isinstance(answers, list) or not isinstance(background, list):
        return None
    answers = sorted({str(x) for x in answers if str(x) in valid_ids})
    background = sorted(
        {str(x) for x in background if str(x) in valid_ids and str(x) not in answers}
    )
    missing = not bool(answers)
    return dict(
        answers_need=answers,
        background=background,
        relevant_candidates=sorted(set(answers) | set(background)),
        missing_evidence=missing,
    )


def compare(pred, gold):
    if not pred or not gold:
        return None
    a, ga = set(pred["answers_need"]), set(gold.get("answers_need") or [])
    b, gb = set(pred["background"]), set(gold.get("background") or [])
    tp = len(a & ga)
    precision = tp / len(a) if a else (1.0 if not ga else 0.0)
    recall = tp / len(ga) if ga else (1.0 if not a else 0.0)
    return dict(
        exact_answers=bool(a == ga),
        exact_background=bool(b == gb),
        answers_f1=round(
            2 * precision * recall / (precision + recall), 4
        ) if precision + recall else 0.0,
        missing_agree=bool(pred["missing_evidence"] == bool(gold.get("missing_evidence"))),
    )


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--review", type=Path, required=True)
    p.add_argument("--labels", type=Path)
    p.add_argument("--question-times", type=Path,
                   help="optional JSON map case_id -> question timestamp")
    p.add_argument("--sample", type=int, default=10)
    p.add_argument("--seed", type=int, default=20261228)
    p.add_argument("--endpoint", default="http://127.0.0.1:8081/v1/chat/completions")
    p.add_argument("--model", required=True)
    p.add_argument("--temperature", type=float, default=0.0)
    p.add_argument("--max-tokens", type=int, default=256)
    p.add_argument("--out", type=Path, required=True)
    args = p.parse_args(argv)

    review = {r["case_id"]: r for r in _read_jsonl(args.review)}
    labels = (
        {r["case_id"]: r for r in _read_jsonl(args.labels)}
        if args.labels else {}
    )
    question_times = (
        json.loads(args.question_times.read_text(encoding="utf-8"))
        if args.question_times else {}
    )
    ids = sorted(review)
    rng = random.Random(args.seed)
    chosen = rng.sample(ids, min(args.sample, len(ids)))

    out = []
    for cid in sorted(chosen):
        case = review[cid]
        prompt = make_prompt(case, question_times.get(cid, ""))
        started = time.time()
        resp = call_chat(
            args.endpoint, args.model, prompt, args.temperature, args.max_tokens
        )
        valid = {c["candidate_id"] for c in case.get("candidates") or []}
        pred = parse_label(resp["content"], valid)
        gold = labels.get(cid)
        cmp = compare(pred, gold)
        out.append(dict(
            case_id=cid,
            model=args.model,
            question_time=question_times.get(cid, ""),
            prompt_chars=len(prompt),
            elapsed_seconds=round(time.time() - started, 3),
            response=resp,
            prediction=pred,
            gold=gold,
            comparison=cmp,
        ))
        print(f"{cid}: pred={None if not pred else pred['answers_need']} "
              f"gold={None if not gold else gold.get('answers_need')} "
              f"agree={None if not cmp else cmp['missing_agree']}", flush=True)

    args.out.parent.mkdir(parents=True, exist_ok=True)
    with args.out.open("w", encoding="utf-8") as f:
        for row in out:
            f.write(json.dumps(row, ensure_ascii=False, sort_keys=True) + "\n")
    comparable = [r for r in out if r["comparison"]]
    summary = dict(
        sampled=len(out),
        parsed=sum(r["prediction"] is not None for r in out),
        comparable=len(comparable),
        missing_agree=sum(r["comparison"]["missing_agree"] for r in comparable),
        exact_answers=sum(r["comparison"]["exact_answers"] for r in comparable),
        mean_answers_f1=round(
            sum(r["comparison"]["answers_f1"] for r in comparable) / len(comparable),
            4,
        ) if comparable else None,
        out=str(args.out),
    )
    print(json.dumps(summary, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
