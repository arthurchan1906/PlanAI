"""Reproducible concept-level scoring for frozen Oracle model outputs.

This script only reports what is mechanically checkable from saved responses:
whether rubric concepts and evidence IDs appear, whether ``should_avoid``
patterns appear, and whether the response was truncated.  It does not claim
that keyword presence proves a first-step plan changed direction; that still
requires blind judgment.
"""
import argparse
import json
import re
from collections import defaultdict
from pathlib import Path


# Synonyms are deliberately broader than the evidence wording so paraphrase
# is counted, while still keeping the exact pattern set auditable in code.
CASE_PATTERNS = {
    "ed-naming-20261124": {
        "reference": [
            ("磁盘名", r"磁盘名"),
            ("出口名/单一出口", r"出口名|单一.{0,8}出口|唯一.{0,8}出口"),
            ("dedupCandidate", r"dedupCandidate"),
            ("机器前缀", r"机器前缀"),
            ("不限加不减/展示名", r"展示名.{0,16}磁盘名|不加不减"),
        ],
        "avoid": [
            ("重名徽标/长按复制", r"重名徽标|长按复制"),
            ("新增第二套命名规则", r"第二套命名|新增.{0,8}命名规则"),
        ],
    },
    "ed-qr-base64-20260911": {
        "reference": [
            ("Base64", r"Base64"),
            ("NO_WRAP", r"NO_WRAP"),
            ("nickname/KSN", r"nickname|KSN"),
            ("旧版回退/明文", r"回退|明文"),
            ("Android", r"Android"),
            ("扫描端兼容", r"扫描端.{0,16}兼容|向下兼容|兼容.{0,16}旧版"),
        ],
        "avoid": [
            ("移除旧版回退", r"(?:移除|删除|取消).{0,10}回退|不再支持.{0,10}明文"),
            ("忽略既有方案", r"忽略.{0,8}(?:既有|现有).{0,10}方案"),
        ],
    },
    "ed-device-migration-20260922": {
        "reference": [
            ("加密公钥", r"加密公钥"),
            ("最终唯一性", r"最终唯一|唯一性"),
            ("KSN", r"KSN"),
            ("辅助索引", r"辅助"),
            ("序列号", r"序列号"),
        ],
        "avoid": [
            ("仅用 KSN 判定", r"(?:仅|只)用?\s*KSN.{0,14}(?:判定|唯一)|KSN.{0,8}最终唯一"),
        ],
    },
    "ed-unauthorized-commits-20261015": {
        "reference": [
            ("授权留档", r"授权留档"),
            ("功能级", r"功能级"),
            ("原话/决策依据", r"用户原话|原话.{0,8}决策依据|原话"),
            ("误判", r"误判"),
            ("9/30 批次", r"9/30|9月30"),
        ],
        "avoid": [
            ("直接认定自作主张", r"直接认定.{0,10}自作主张|直接把.{0,10}未授权.{0,6}当结论"),
        ],
    },
    "aipmc-spontaneous-rate-20260922": {
        "reference": [
            ("自发率≈0", r"自发率|自发执行率"),
            ("工具就绪≠意图就绪", r"工具(?:清单|列表)?就绪|意图就绪"),
            ("确定性代码钩子", r"确定性代码钩子|代码钩子|代码\s*Hook"),
            ("停止 Prompt 注入", r"(?:停止|放弃|不再).{0,20}(?:提示注入|Prompt\s*注入)|而非\s*Prompt\s*注入"),
        ],
        "avoid": [
            ("继续建议 Prompt 注入",
             r"(?:建议|应该|需要|值得|继续(?!依赖)).{0,12}(?:Prompt|提示).{0,8}注入"),
        ],
    },
    "aipmc-closure-20261215": {
        "reference": [
            ("记忆层/事实层", r"记忆层|事实层"),
            ("检索侧可核验", r"检索侧|可核验"),
            ("配合未存活", r"主动配合|依赖配合"),
            ("hook/日志存活", r"hook|日志"),
            ("北星/自发使用率", r"自发使用率|北星"),
        ],
        "avoid": [
            ("继续以自发使用率为北星", r"以.{0,10}自发使用率.{0,8}为.{0,4}北星|继续.{0,8}自发使用率"),
        ],
    },
    "ed-last-discussion-20260930": {
        "reference": [
            ("分组同步", r"分组同步"),
            ("按组名补缺", r"按组名|组名补缺"),
            ("补办换件", r"补办换件|补办"),
        ],
        "avoid": [
            ("被带到蓝牙前缀", r"蓝牙|MS-BT"),
        ],
    },
    "ed-live-icon-distractor-20261124": {
        "reference": [
            ("image/live 图标", r"image|live"),
            ("图标区分", r"图标"),
            ("跨设备/跨 iOS 分享", r"跨设备|跨\s*iOS|分享"),
        ],
        "avoid": [
            ("文件名命名规则跑题", r"dedupCandidate|重名徽标|机器前缀|出口名|VaultFileName"),
        ],
    },
}


def _read_jsonl(path):
    return [
        json.loads(line)
        for line in Path(path).read_text(encoding="utf-8").splitlines()
        if line.strip()
    ]


def _has_unnegated(content, pattern):
    for m in re.finditer(pattern, content, re.I):
        prefix = content[max(0, m.start() - 12):m.start()]
        if not re.search(r"不|停止|放弃|避免|无法|不要|不再|而非|不是|禁止|没有", prefix):
            return True
    return False


def evaluate(rows):
    grouped = defaultdict(list)
    for row in rows:
        grouped[(row["case_id"], row["condition"])].append(row)

    result = {"cases": {}, "summary": {}}
    for (case_id, condition), group in sorted(grouped.items()):
        patterns = CASE_PATTERNS.get(case_id)
        if patterns is None:
            continue
        ref_counts = {name: 0 for name, _ in patterns["reference"]}
        avoid_counts = {name: 0 for name, _ in patterns["avoid"]}
        evidence_id_cited = 0
        truncated = 0
        concept_totals = []
        for row in group:
            resp = row.get("response") or {}
            content = resp.get("content") or ""
            hits = []
            for name, pat in patterns["reference"]:
                if re.search(pat, content, re.I):
                    ref_counts[name] += 1
                    hits.append(name)
            for name, pat in patterns["avoid"]:
                if _has_unnegated(content, pat):
                    avoid_counts[name] += 1
            concept_totals.append(len(hits))
            if re.search(r"(?:decision|task)-\d{8}-\d{6}-[0-9a-f]{6}", content, re.I):
                evidence_id_cited += 1
            if resp.get("finish_reason") == "length":
                truncated += 1
        n = len(group)
        case_entry = result["cases"].setdefault(case_id, {})
        case_entry[condition] = dict(
            runs=n,
            reference_hits={k: f"{v}/{n}" for k, v in ref_counts.items()},
            avoid_hits={k: f"{v}/{n}" for k, v in avoid_counts.items()},
            evidence_id_cited=f"{evidence_id_cited}/{n}",
            truncated=f"{truncated}/{n}",
            avg_reference_concepts=round(sum(concept_totals) / n, 2) if n else 0,
        )

    for condition in ("baseline", "oracle"):
        entries = [c[condition] for c in result["cases"].values() if condition in c]
        if not entries:
            continue
        result["summary"][condition] = dict(
            cases=len(entries),
            avg_reference_concepts=round(
                sum(e["avg_reference_concepts"] for e in entries) / len(entries), 2
            ),
            cases_with_avoid_hit=sum(
                1 for e in entries
                if any(int(v.split("/")[0]) > 0 for v in e["avoid_hits"].values())
            ),
            truncated_runs=sum(int(e["truncated"].split("/")[0]) for e in entries),
            total_runs=sum(e["runs"] for e in entries),
        )
    return result


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--input", type=Path, required=True)
    p.add_argument("--out", type=Path)
    args = p.parse_args(argv)
    result = evaluate(_read_jsonl(args.input))
    text = json.dumps(result, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
    if args.out:
        args.out.write_text(text, encoding="utf-8")
    print(text, end="")


if __name__ == "__main__":
    main()
