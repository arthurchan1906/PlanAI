"""Run the frozen baseline/oracle prompt pairs against a local chat endpoint.

This is a small pilot harness, not a benchmark runner.  It only sends prompts
that already passed :mod:`oracle_pack` validation and deliberately randomizes
the baseline/oracle order into blinded A/B slots.

Typical AIPMC-only invocation::

  python3 -B oracle_run.py \\
    --manifest oracle_cases.json \\
    --db AIPMC=../../.pmai/data/pmai.db \\
    --project AIPMC \\
    --model /path/to/model.gguf \\
    --endpoint http://127.0.0.1:8080/v1/chat/completions \\
    --out /tmp/oracle-run-aipmc.jsonl
"""
import argparse
import json
import random
import time
import urllib.error
import urllib.request
from pathlib import Path

import context_eval as ce
import oracle_pack


def call_chat(endpoint, model, prompt, temperature, max_tokens, seed,
              timeout=180):
    payload = {
        "model": model,
        "messages": [{"role": "user", "content": prompt}],
        "temperature": temperature,
        "max_tokens": max_tokens,
        "seed": seed,
        "chat_template_kwargs": {"enable_thinking": False},
    }
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(
        endpoint, data=data, headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        raw = resp.read().decode("utf-8", "replace")
    obj = json.loads(raw)
    choice = (obj.get("choices") or [{}])[0]
    message = choice.get("message") or {}
    return dict(
        content=message.get("content") or "",
        reasoning_content=message.get("reasoning_content") or "",
        finish_reason=choice.get("finish_reason") or "",
        usage=obj.get("usage") or {},
        timings=obj.get("timings") or {},
        response_id=obj.get("id") or "",
    )


def build_cases(manifest_path, db_paths, projects, max_evidence_bytes=600,
                max_prev_chars=1000):
    cases = [
        c for c in oracle_pack.load_manifest(manifest_path)
        if not projects or c["project"] in projects
    ]
    needed = sorted({c["project"] for c in cases})
    missing = [p for p in needed if p not in db_paths]
    if missing:
        raise ValueError(f"missing --db for project(s): {missing}")
    conns = {}
    try:
        for project in needed:
            conns[project] = ce.open_ro(db_paths[project])
        return [
            oracle_pack.build_case(
                conns[c["project"]], c, max_evidence_bytes, max_prev_chars
            )
            for c in cases
        ]
    finally:
        for conn in conns.values():
            conn.close()


def parse_db_args(values):
    out = {}
    for value in values or []:
        if "=" not in value:
            raise ValueError(f"--db must be Project=path, got {value!r}")
        project, path = value.split("=", 1)
        out[project] = Path(path)
    return out


def run(cases, endpoint, model, repeats, temperature, max_tokens, seed):
    rng = random.Random(seed)
    out = []
    for case in cases:
        prompts = {
            "baseline": case["baseline_prompt"],
            "oracle": case["oracle_prompt"],
        }
        for rep in range(1, repeats + 1):
            conditions = ["baseline", "oracle"]
            rng.shuffle(conditions)
            for slot, condition in zip(("A", "B"), conditions):
                request_seed = rng.randrange(1, 2**31 - 1)
                started = time.time()
                result = call_chat(
                    endpoint, model, prompts[condition], temperature,
                    max_tokens, request_seed,
                )
                out.append(dict(
                    case_id=case["id"],
                    project=case["project"],
                    row=case["row"],
                    mode=case["mode"],
                    model=model,
                    endpoint=endpoint,
                    temperature=temperature,
                    max_tokens=max_tokens,
                    repeat=rep,
                    slot=slot,
                    condition=condition,
                    request_seed=request_seed,
                    prompt_chars=len(prompts[condition]),
                    prompt=prompts[condition],
                    elapsed_seconds=round(time.time() - started, 3),
                    response=result,
                    rubric=case["rubric"],
                ))
    return out


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--manifest", type=Path, required=True)
    p.add_argument("--db", action="append", default=[],
                   help="Project=/path/to/pmai.db")
    p.add_argument("--project", action="append", default=[],
                   help="limit to project (repeatable); omit for all projects")
    p.add_argument("--endpoint", default="http://127.0.0.1:8080/v1/chat/completions")
    p.add_argument("--model", required=True)
    p.add_argument("--repeats", type=int, default=1)
    p.add_argument("--temperature", type=float, default=0.3)
    p.add_argument("--max-tokens", type=int, default=512)
    p.add_argument("--seed", type=int, default=20261225)
    p.add_argument("--max-evidence-bytes", type=int, default=600)
    p.add_argument("--max-prev-chars", type=int, default=1000)
    p.add_argument("--out", type=Path, required=True)
    args = p.parse_args(argv)

    cases = build_cases(
        args.manifest, parse_db_args(args.db), set(args.project),
        args.max_evidence_bytes, args.max_prev_chars,
    )
    if not cases:
        raise SystemExit("no matching cases")
    rows = run(
        cases, args.endpoint, args.model, args.repeats, args.temperature,
        args.max_tokens, args.seed,
    )
    args.out.parent.mkdir(parents=True, exist_ok=True)
    with args.out.open("w", encoding="utf-8") as f:
        for row in rows:
            f.write(json.dumps(row, ensure_ascii=False, sort_keys=True) + "\n")
    print(json.dumps({
        "cases": len(cases),
        "requests": len(rows),
        "out": str(args.out),
        "projects": sorted({c["project"] for c in cases}),
    }, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
