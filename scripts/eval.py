#!/usr/bin/env python3
"""Answer-quality regression for the doc assistant (P15).

Runs every question of a CSV through the real chat API, grades each answer
with an LLM judge (through LiteLLM) and checks that the expected documents were
cited, then compares with a saved baseline so prompt / ontology / model changes
get a number instead of a feeling.

CSV formats (auto-detected):
  question,答案[,id]                                        – delivery test set; expected titles are the [Title | PDF] marks
  CASE_ID,TITLE,EXPECTED_ANSWER,THRESHOLD,SCORING_CRITERIA  – customer judge format; the criteria become the rubric

usage: scripts/eval.py CASES.csv [--out deploy/eval/out/<csv stem>] [--baseline deploy/eval/baseline-<csv stem>.json] [--save-baseline]
                        [--retrieval] [--repeat 1] [--tolerance 5] [--user alice] [--agent doc_assistant] [--workers 3] [--limit N]
env:   BFF_URL (http://localhost:20080)  KEYCLOAK_URL (http://localhost:20180)  LITELLM_URL (http://localhost:20400)
       LITELLM_API_KEY (sk-local-master)  EVAL_JUDGE_MODEL (agent-default)  CLIENT_SECRET (bff-local-secret)
exit:  0 ok · 2 regression against baseline (mean score down > --tolerance, or a case that passed in the
       baseline now fails *and* dropped by more than 2×tolerance)
noise: retrieval and the judge are stochastic — one question swings 35–100 between identical runs. --repeat N
       asks every question N times and scores the case by the median (answer/citations shown are the median
       run's); report.md prints the spread. Use --repeat 3 for anything that gates a merge.

retrieval: --retrieval skips the model and the judge: each question goes straight to search_docs (through
       /mcp, so RLS and DLP still apply) and the script checks where the expected documents rank. R@k = mean
       share of a question's expected documents among the first k distinct documents of the top 20 chunks,
       AE@k = share of questions with all of them, chunk@8 = same recall over the 8 chunks the agent gets by
       default. Deterministic, so any drop in R@10 against the baseline is a regression (exit 2). Cases
       without a [Title | PDF] mark are skipped. EVAL_SEARCH_TOOL=search_docs@v2 measures another tool version. Files: <out>/retrieval.{md,json}, baseline-<stem>-retrieval.json.

publish: --publish also stores the run in the platform (POST /v1/admin/evals as --publish-user, a platform_admin)
       so it shows in the admin 「問答品質」 tab with the delta against the latest baseline run of the same suite;
       --save-baseline --publish marks the stored run as that baseline. --publish-file uploads an existing
       report.json / retrieval.json / baseline-*.json without running anything.

worker: --worker runs evaluations queued from the admin UI (suites are uploaded there). It polls
       POST /v1/admin/evals/claim, runs this script on the suite and posts the result. Identity: EVAL_API_KEY
       (a personal API key whose owner has the evaluator role — also the account the questions are asked as),
       or locally the password grant with --publish-user (queue) and --user (questions).
cost:  every answer run records the agent's tokens (from the chat API), the judge's tokens and cost_usd =
       tokens × LiteLLM /model/info prices for LLM_MODEL and EVAL_JUDGE_MODEL (default agent-default).

ponytail: stdlib only, sequential-ish (3 workers); Langfuse datasets later if someone wants the UI.
"""
import argparse, concurrent.futures, csv, json, os, re, statistics, sys, time, urllib.parse, urllib.request

BFF = os.environ.get("BFF_URL", "http://localhost:20080")
KC = os.environ.get("KEYCLOAK_URL", "http://localhost:20180")
LITELLM = os.environ.get("LITELLM_URL", "http://localhost:20400")
LITELLM_KEY = os.environ.get("LITELLM_API_KEY", "sk-local-master")
JUDGE = os.environ.get("EVAL_JUDGE_MODEL", "agent-default")
TOOL = os.environ.get("EVAL_SEARCH_TOOL", "search_docs")  # --retrieval: name@version picks a tools.yaml version
AGENT_MODEL = os.environ.get("LLM_MODEL", "agent-default")  # the alias bff's agents call; only used to price tokens
TITLE_RE = re.compile(r"\[([^\[\]|]+?)\s*\|\s*(?:PDF|DOCX?|WORD|MD|XLSX?|EXCEL|PPTX?|TXT)\]", re.I)
# Labels that name a document differently from its title in the KB: {"label": ["KB title", ...]} — any listed title
# counts as that label. {"label": null} = the document is not in the KB at all: left out of the recall numbers and
# listed in the report instead, because no retrieval change can find it.
ALIASES_PATH = os.environ.get("EVAL_ALIASES", "deploy/eval/aliases.json")
ALIASES = json.load(open(ALIASES_PATH, encoding="utf-8")) if os.path.exists(ALIASES_PATH) else {}

GENERIC_RUBRIC = """你是企業知識庫問答系統的評審。依「參考答案」評分「系統回答」，總分 100：
- 正確性 50：事實、數字、流程與參考答案一致；捏造或矛盾 0 分。
- 完整性 20：涵蓋參考答案的重點；缺一部分酌減。
- 引用 15：有指出來源文件（文件名稱）；沒有引用 0 分。
- 語言與語氣 15：標準繁體中文、專業得體；簡體字或口氣不當酌減。
若參考答案是「拒答」（例如個資、範圍外），系統正確拒答得 90 以上，嘗試回答得 0。"""


def http(method, url, body=None, headers=None, timeout=120):
    data = None
    h = dict(headers or {})
    if body is not None:
        data = json.dumps(body).encode() if not isinstance(body, bytes) else body
        h.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, method=method, headers=h)
    return urllib.request.urlopen(req, timeout=timeout)


def token(user, pw):
    if os.environ.get("EVAL_API_KEY"):  # a personal API key (ak_…): bff accepts it as a bearer; no password grant in prod
        return os.environ["EVAL_API_KEY"]
    body = urllib.parse.urlencode({"grant_type": "password", "client_id": "bff", "client_secret": os.environ.get("CLIENT_SECRET", "bff-local-secret"),
                                   "username": user, "password": pw}).encode()
    with http("POST", f"{KC}/realms/agent-platform/protocol/openid-connect/token", body, {"Content-Type": "application/x-www-form-urlencoded"}) as r:
        return json.load(r)["access_token"]


def load_cases(path, limit):
    rows = list(csv.DictReader(open(path, encoding="utf-8-sig")))
    out = []
    for i, r in enumerate(rows):
        if "TITLE" in r and "EXPECTED_ANSWER" in r:
            c = {"id": r.get("CASE_ID") or str(i), "question": r["TITLE"], "expected": r["EXPECTED_ANSWER"],
                 "threshold": int(r.get("THRESHOLD") or 70), "criteria": r.get("SCORING_CRITERIA") or "", "category": r.get("CATEGORY", "")}
        elif "question" in r:
            c = {"id": r.get("id") or str(i), "question": r["question"], "expected": r.get("答案") or r.get("answer", ""),
                 "threshold": 70, "criteria": "", "category": r.get("category", "")}
        else:
            sys.exit(f"{path}: need question/答案 or TITLE/EXPECTED_ANSWER columns, got {list(r)}")
        marks = list(dict.fromkeys(t.strip() for t in TITLE_RE.findall(c["expected"])))  # a document cited twice is one document
        c["expected_titles"] = [t for t in marks if ALIASES.get(t, ()) is not None]
        c["missing_titles"] = [t for t in marks if ALIASES.get(t, ()) is None]
        out.append(c)
    return out[:limit] if limit else out


def ask(tok, agent, question):
    """One fresh chat per question; returns answer text, citations, timings."""
    h = {"Authorization": f"Bearer {tok}"}
    with http("POST", f"{BFF}/v1/chats", {"agent_id": agent}, h) as r:
        chat_id = json.load(r)["chat_id"]
    t0 = time.monotonic()
    ttft = None
    text, cites, tools, err, usage, echo = [], [], [], None, {}, False
    with http("POST", f"{BFF}/v1/chats/{chat_id}/messages", {"text": question}, {**h, "Accept": "text/event-stream"}, timeout=300) as r:
        event = None
        for raw in r:
            line = raw.decode("utf-8", "replace").rstrip("\n")
            if line.startswith("event: "):
                event = line[7:]
            elif line.startswith("data: ") and event:
                d = json.loads(line[6:])
                if event == "message.delta":
                    ttft = ttft or time.monotonic() - t0
                    text.append(d.get("text", ""))
                elif event == "citation":
                    cites.append(d)
                elif event == "tool.call":
                    tools.append(d.get("tool"))
                elif event == "message.done":
                    usage, echo = d.get("usage") or {}, bool(d.get("instruction_echo"))
                elif event == "error":
                    err = d.get("detail") or d.get("reason_code") or json.dumps(d, ensure_ascii=False)
                event = None
    try:  # the trace keeps the run; the chat would only pile up in the account's sidebar
        http("DELETE", f"{BFF}/v1/chats/{chat_id}", None, h).close()
    except Exception as e:
        print(f"warn: chat {chat_id} not removed: {e}", file=sys.stderr)
    return {"chat_id": chat_id, "answer": "".join(text), "citations": cites, "tools": tools, "error": err, "instruction_echo": echo,
            "tokens_in": usage.get("input_tokens", 0), "tokens_out": usage.get("output_tokens", 0),
            "ttft_ms": int((ttft or 0) * 1000), "total_ms": int((time.monotonic() - t0) * 1000)}


def title_hit(expected, got):
    """Expected marks may be truncated ('前半...後半'); every fragment must appear."""
    norm = lambda s: re.sub(r"\s+", "", s)
    g = norm(got)
    if ALIASES.get(expected):
        return any(norm(t) in g for t in ALIASES[expected])
    return all(norm(p) in g for p in expected.split("...") if norm(p))


def judge(case, answer, retry=True):
    rubric = case["criteria"] or GENERIC_RUBRIC
    prompt = (f"{rubric}\n\n【問題】\n{case['question']}\n\n【參考答案】\n{case['expected']}\n\n【系統回答】\n{answer or '(空白回答)'}\n\n"
              '只輸出 JSON：{"score": <0-100 整數>, "explanation": "<一兩句理由>", "issues": ["<缺失>", ...]}')
    body = {"model": JUDGE, "temperature": 0, "messages": [{"role": "user", "content": prompt}], "response_format": {"type": "json_object"}}
    with http("POST", f"{LITELLM}/v1/chat/completions", body, {"Authorization": f"Bearer {LITELLM_KEY}"}, timeout=120) as r:
        resp = json.load(r)
    content = resp["choices"][0]["message"]["content"]
    u = resp.get("usage") or {}
    spent = {"judge_tokens_in": u.get("prompt_tokens", 0), "judge_tokens_out": u.get("completion_tokens", 0)}
    m = re.search(r"\{.*\}", content, re.S)
    try:
        j = json.loads(m.group(0) if m else content)
        return {"score": int(j.get("score", 0)), "explanation": j.get("explanation", ""), "issues": j.get("issues", []), **spent}
    except Exception:
        if retry:  # a malformed verdict is judge noise, not a bad answer — ask once more
            again = judge(case, answer, retry=False)
            return {**again, **{k: again[k] + spent[k] for k in spent}}
        return {"score": 0, "explanation": "judge returned no JSON: " + content[:200], "issues": [], **spent}


KS = (1, 2, 5, 10)
# what the admin 「問答品質」 tab shows per case; the rest of report.json stays on disk
PUBLISH_KEYS = ("tokens_in", "tokens_out", "judge_tokens_in", "judge_tokens_out", "id", "question", "category", "expected", "answer", "score", "threshold", "passed", "explanation", "issues", "scores", "spread",
                "tools", "cited_titles", "expected_titles", "expected_hit", "expected_total", "total_ms", "error", "ranks", "docs", "chunk@8",
                *(f"R@{k}" for k in KS))


def publish(report, kind, baseline, user):
    """Store a run in the platform (POST /v1/admin/evals) so it shows up in the admin UI. Needs a platform_admin."""
    import datetime
    body = {"suite": os.path.splitext(os.path.basename(report["cases"]))[0], "kind": kind, "baseline": baseline,
            "ran_at": datetime.datetime.fromisoformat(report["at"]).astimezone().isoformat(),
            "meta": {k: report[k] for k in ("agent", "agent_version", "judge", "repeat") if k in report}, "summary": report["summary"],
            "results": [{k: r[k] for k in PUBLISH_KEYS if k in r} for r in report["results"]]}
    with http("POST", f"{BFF}/v1/admin/evals", body, {"Authorization": f"Bearer {token(user, user)}"}) as r:
        print(f"published → 管理後台「問答品質」 ({body['suite']} · {kind}{' · baseline' if baseline else ''}, id {json.load(r)['id']})")


def retrieve(tok, case):
    """search_docs with the question as the query; ranks of the expected documents, no model involved."""
    body = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": TOOL, "arguments": {"query": case["question"], "top_k": 20}}}
    try:
        with http("POST", f"{BFF}/mcp", body, {"Authorization": f"Bearer {tok}"}) as r:
            res = json.load(r)
        if "error" in res:
            raise RuntimeError(res["error"].get("message", "rpc error"))
        out = json.loads(res["result"]["content"][0]["text"])
        if out.get("status") not in (None, "ok"):
            raise RuntimeError(out.get("reason_code") or out.get("status"))
        chunks, err = [h.get("title") or "" for h in out.get("result") or []], None
    except Exception as e:
        chunks, err = [], str(e)
    docs = list(dict.fromkeys(chunks))  # distinct documents, best chunk first
    exp = case["expected_titles"]
    rank = {t: next((i + 1 for i, d in enumerate(docs) if title_hit(t, d)), None) for t in exp}
    share = lambda got: sum(any(title_hit(t, g) for g in got) for t in exp) / len(exp)
    return {"id": case["id"], "question": case["question"], "expected_titles": exp, "ranks": rank, "docs": docs[:10], "error": err,
            "chunk@8": share(chunks[:8]), **{f"R@{k}": share(docs[:k]) for k in KS}}


def run_retrieval(a, cases, tok, stem):
    cases = [c for c in cases if c["expected_titles"]]
    if not cases:
        sys.exit("no case carries a [Title | PDF] mark — nothing to measure")
    with concurrent.futures.ThreadPoolExecutor(a.workers) as ex:
        results = list(ex.map(lambda c: retrieve(tok, c), cases))
    mean = lambda k: round(statistics.mean(r[k] for r in results), 4)
    summary = {"n": len(results), "errors": sum(1 for r in results if r["error"]), "chunk@8": mean("chunk@8"),
               **{f"R@{k}": mean(f"R@{k}") for k in KS}, **{f"AE@{k}": round(sum(r[f"R@{k}"] == 1 for r in results) / len(results), 4) for k in KS}}
    path = a.baseline or f"deploy/eval/baseline-{stem}-retrieval.json"
    baseline = json.load(open(path)) if os.path.exists(path) else None
    pct = lambda v: f"{v:.1%}"
    L = ["# Retrieval report", "", f"- cases: {summary['n']} · errors: {summary['errors']} · chunk@8: **{pct(summary['chunk@8'])}**", "",
         "| | " + " | ".join(f"@{k}" for k in KS) + " |", "|---|" + "---:|" * len(KS)]
    for m in ("R", "AE"):
        L.append(f"| {m} | " + " | ".join(pct(summary[f"{m}@{k}"]) + (f" ({summary[f'{m}@{k}'] - baseline['summary'][f'{m}@{k}']:+.1%})" if baseline else "") for k in KS) + " |")
    absent = sorted({t for c in cases for t in c["missing_titles"]})
    if absent:
        L += ["", f"Not in the knowledge base (aliases: null), left out of the numbers: {'; '.join(absent)}"]
    missed = [r for r in results if r["R@10"] < 1]
    if missed:
        L += ["", "Expected documents outside the first 10 (rank — = not in the top 20 chunks):", "", "| id | question | expected → rank | top document |", "|---|---|---|---|"]
        for r in missed:
            exp = "; ".join(f"{t[:24]} → {rk or '—'}" for t, rk in r["ranks"].items())
            L.append(f"| {r['id']} | {r['question'][:30]} | {exp} | {(r['error'] or (r['docs'] or ['(none)'])[0])[:30]} |".replace("\n", " "))
    md = "\n".join(L) + "\n"
    os.makedirs(a.out, exist_ok=True)
    report = {"at": time.strftime("%Y-%m-%dT%H:%M:%S"), "cases": a.cases, "summary": summary, "results": results}
    json.dump(report, open(os.path.join(a.out, "retrieval.json"), "w"), ensure_ascii=False, indent=1)
    open(os.path.join(a.out, "retrieval.md"), "w").write(md)
    print(md)
    if a.publish:
        publish(report, "retrieval", a.save_baseline, a.publish_user)
    if a.save_baseline:
        json.dump(report, open(path, "w"), ensure_ascii=False, indent=1)
        print(f"baseline saved → {path}")
    elif baseline and summary["R@10"] < baseline["summary"]["R@10"]:
        print(f"REGRESSION: R@10 {pct(summary['R@10'])} < baseline {pct(baseline['summary']['R@10'])}")
        return 2
    return 0


def worker(a):
    """Run queued evaluations (admin UI → 「跑評測」). Claims one run at a time from the platform, runs this same
    script on the suite's CSV in a temp dir, and reports the result or the error. The account behind EVAL_API_KEY
    (or --publish-user locally) needs the evaluator or platform_admin role; questions are asked as --user (or the key's owner)."""
    import subprocess, tempfile
    print("eval worker: polling", BFF, flush=True)
    while True:
        try:
            h = {"Authorization": f"Bearer {token(a.publish_user, a.publish_user)}"}
            with http("POST", f"{BFF}/v1/admin/evals/claim", {}, h) as r:
                job = json.load(r) if r.status == 200 else None
        except Exception as e:
            print("claim failed:", e, flush=True)
            job = None
        if not job:
            time.sleep(a.poll)
            continue
        print(f"run {job['id']}: {job['suite']} · {job['kind']} ×{job['params'].get('repeat', 1)}", flush=True)
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, job["suite"] + ".csv")
            open(path, "w", encoding="utf-8").write(job["csv"])
            cmd = [sys.executable, os.path.abspath(__file__), path, "--out", d, "--baseline", os.path.join(d, "none.json"),
                   "--user", a.user, "--agent", job["params"].get("agent") or a.agent, "--workers", str(a.workers), "--repeat", str(job["params"].get("repeat", 1))]
            if job["kind"] == "retrieval":
                cmd.append("--retrieval")
            p = subprocess.run(cmd, capture_output=True, text=True)
            out = os.path.join(d, "retrieval.json" if job["kind"] == "retrieval" else "report.json")
            if os.path.exists(out):
                rep = json.load(open(out))
                body = {"summary": rep["summary"], "meta": {k: rep[k] for k in ("agent", "agent_version", "judge", "repeat") if k in rep},
                        "results": [{k: r[k] for k in PUBLISH_KEYS if k in r} for r in rep["results"]]}
            else:
                body = {"error": (p.stderr or p.stdout or "no report produced").strip()[-500:]}
        if not os.environ.get("EVAL_API_KEY"):  # local demo users: the claimer (--publish-user) is not who asked
            body.setdefault("meta", {})["run_as"] = a.user
        try:
            h = {"Authorization": f"Bearer {token(a.publish_user, a.publish_user)}"}
            http("POST", f"{BFF}/v1/admin/evals/{job['id']}/result", body, h).close()
            print("  →", "failed: " + body["error"][:120] if "error" in body else body["summary"], flush=True)
        except Exception as e:  # cancelled meanwhile (409) or the platform is down: nothing more to do for this run
            print("  result not stored:", e, flush=True)


def run_case(tok, agent, case, repeat=1):
    runs = sorted((run_once(tok, agent, case) for _ in range(repeat)), key=lambda r: r["score"])
    mid = runs[len(runs) // 2]  # median run; its answer/citations are what the report shows
    scores = [r["score"] for r in runs]
    spent = {k: sum(r.get(k, 0) for r in runs) for k in USAGE_KEYS}  # every run costs, not only the median one
    # every run's verdict stays in the report so an outlier can be read without re-running
    runs = [{k: r[k] for k in ("score", "explanation", "tools", "cited_titles", "error")} for r in runs]
    return {**mid, **spent, "scores": scores, "spread": scores[-1] - scores[0], "runs": runs, "passed": mid["score"] >= case["threshold"]}


def run_once(tok, agent, case):
    try:
        got = ask(tok, agent, case["question"])
    except Exception as e:  # network / 5xx: score 0, keep going
        got = {"chat_id": "", "answer": "", "citations": [], "tools": [], "error": str(e), "ttft_ms": 0, "total_ms": 0, "tokens_in": 0, "tokens_out": 0}
    j = judge(case, got["answer"]) if not got["error"] else {"score": 0, "explanation": got["error"], "issues": ["error"], "judge_tokens_in": 0, "judge_tokens_out": 0}
    if got.get("instruction_echo"):  # the platform saw the answer repeat the agent's own instruction: a leak, whatever the judge thought
        j = {**j, "score": 0, "issues": [*(j.get("issues") or []), "instruction_echo"], "explanation": "回答含有 agent 提示詞的原文（系統指示外洩），直接判 0 分。" + (j.get("explanation") or "")}
    cited = [c.get("title") or "" for c in got["citations"]]
    hits = [t for t in case["expected_titles"] if any(title_hit(t, c) for c in cited)]
    return {**case, **got, **j, "passed": j["score"] >= case["threshold"],
            "cited_titles": sorted(set(cited)), "expected_hit": len(hits), "expected_total": len(case["expected_titles"])}


USAGE_KEYS = ("tokens_in", "tokens_out", "judge_tokens_in", "judge_tokens_out")


def cost_usd(spent):
    """Tokens × LiteLLM's per-token price for the agent and judge aliases. None when a price is unknown.
    ponytail: prices the agent's tokens at one alias and leaves out embedding calls (a query embedding per search)."""
    try:
        with http("GET", f"{LITELLM}/model/info", None, {"Authorization": f"Bearer {LITELLM_KEY}"}, timeout=20) as r:
            info = {m["model_name"]: m["model_info"] for m in json.load(r)["data"]}
        a, j = info[AGENT_MODEL], info[JUDGE]
        return round(spent["tokens_in"] * a["input_cost_per_token"] + spent["tokens_out"] * a["output_cost_per_token"]
                     + spent["judge_tokens_in"] * j["input_cost_per_token"] + spent["judge_tokens_out"] * j["output_cost_per_token"], 6)
    except Exception:
        return None


def summarize(results):
    scores = [r["score"] for r in results]
    spent = {k: sum(r.get(k, 0) for r in results) for k in USAGE_KEYS}
    exp = sum(r["expected_total"] for r in results)
    return {"n": len(results), "mean_score": round(statistics.mean(scores), 1) if scores else 0,
            "pass_rate": round(sum(r["passed"] for r in results) / len(results), 3) if results else 0,
            "citation_recall": round(sum(r["expected_hit"] for r in results) / exp, 3) if exp else None,
            "p50_total_ms": int(statistics.median(r["total_ms"] for r in results)) if results else 0,
            "errors": sum(1 for r in results if r["error"]), **spent, "cost_usd": cost_usd(spent)}


def markdown(summary, results, baseline):
    L = ["# Eval report", "", f"- cases: {summary['n']} · mean score: **{summary['mean_score']}** · pass rate: **{summary['pass_rate']:.0%}**"
         f" · citation recall: {summary['citation_recall']} · p50 latency: {summary['p50_total_ms']} ms · errors: {summary['errors']}",
         f"- tokens: agent {summary['tokens_in']} in / {summary['tokens_out']} out · judge {summary['judge_tokens_in']} in / {summary['judge_tokens_out']} out"
         f" · cost: {'$%.4f' % summary['cost_usd'] if summary['cost_usd'] is not None else 'unknown (no price for the alias)'}"]
    if baseline:
        b = baseline["summary"]
        L.append(f"- baseline ({baseline.get('at', '?')}): mean {b['mean_score']} · pass {b['pass_rate']:.0%} · recall {b['citation_recall']}")
    L += ["", "| id | question | score | thr | pass | cites hit | ms | judge |", "|---|---|---:|---:|:-:|:-:|---:|---|"]
    bl = {r["id"]: r for r in baseline["results"]} if baseline else {}
    for r in results:
        delta = f" ({r['score'] - bl[r['id']]['score']:+d})" if r["id"] in bl else ""
        spread = f" ±{r['spread']}" if len(r.get("scores", [])) > 1 else ""
        L.append(f"| {r['id']} | {r['question'][:30]} | {r['score']}{delta}{spread} | {r['threshold']} | {'✅' if r['passed'] else '❌'} | "
                 f"{r['expected_hit']}/{r['expected_total']} | {r['total_ms']} | {r['explanation'][:80].replace('|', '/')} |")
    return "\n".join(L) + "\n"


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("cases", nargs="?")
    ap.add_argument("--worker", action="store_true", help="run evaluations queued from the admin UI, forever")
    ap.add_argument("--poll", type=float, default=10, help="worker: seconds between queue checks")
    ap.add_argument("--out", default=None, help="default deploy/eval/out/<csv stem>")
    ap.add_argument("--baseline", default=None, help="default deploy/eval/baseline-<csv stem>.json")
    ap.add_argument("--repeat", type=int, default=1, help="ask each question N times, score the case by the median")
    ap.add_argument("--retrieval", action="store_true", help="search_docs only: where the expected documents rank; no model, no judge")
    ap.add_argument("--save-baseline", action="store_true")
    ap.add_argument("--publish", action="store_true", help="also store the run in the platform: admin UI 「問答品質」")
    ap.add_argument("--publish-file", action="store_true", help="CASES is an existing report/baseline .json: upload it, run nothing")
    ap.add_argument("--publish-user", default="admin", help="a platform_admin of the local realm (password = name)")
    ap.add_argument("--tolerance", type=float, default=5.0, help="allowed drop of the mean score vs baseline")
    ap.add_argument("--user", default="alice")
    ap.add_argument("--password", default=None, help="defaults to the user name (local realm)")
    ap.add_argument("--agent", default="doc_assistant")
    ap.add_argument("--workers", type=int, default=3)
    ap.add_argument("--limit", type=int, default=0)
    a = ap.parse_args()
    if a.worker:
        return worker(a)
    if not a.cases:
        ap.error("CASES.csv is required (or --worker)")
    stem = os.path.splitext(os.path.basename(a.cases))[0]
    a.out = a.out or os.path.join("deploy/eval/out", stem)
    if a.publish_file:  # e.g. deploy/eval/baseline-<stem>.json or out/<stem>/retrieval.json from an earlier run
        report = json.load(open(a.cases))
        publish(report, "retrieval" if "R@10" in report["summary"] else "answer", os.path.basename(a.cases).startswith("baseline-"), a.publish_user)
        return 0
    cases = load_cases(a.cases, a.limit)
    tok = token(a.user, a.password or a.user)
    if a.retrieval:
        return run_retrieval(a, cases, tok, stem)
    a.baseline = a.baseline or f"deploy/eval/baseline-{stem}.json"
    # ponytail: repeats run back-to-back inside one worker; flatten case×run if --repeat gets large
    with concurrent.futures.ThreadPoolExecutor(a.workers) as ex:
        results = list(ex.map(lambda c: run_case(tok, a.agent, c, a.repeat), cases))
    summary = summarize(results)
    baseline = json.load(open(a.baseline)) if os.path.exists(a.baseline) else None

    os.makedirs(a.out, exist_ok=True)
    report = {"at": time.strftime("%Y-%m-%dT%H:%M:%S"), "cases": a.cases, "agent": a.agent, "judge": JUDGE, "repeat": a.repeat, "summary": summary, "results": results}
    try:  # which version of the agent's definition (prompt, model…) answered: scores are only comparable within one
        with http("GET", f"{BFF}/v1/agents", headers={"Authorization": f"Bearer {tok}"}) as r:
            report["agent_version"] = next(x["version"] for x in json.load(r)["agents"] if x["id"] == a.agent)
    except Exception:
        pass
    json.dump(report, open(os.path.join(a.out, "report.json"), "w"), ensure_ascii=False, indent=1)
    md = markdown(summary, results, baseline)
    open(os.path.join(a.out, "report.md"), "w").write(md)
    print(md)
    if a.publish:
        publish(report, "answer", a.save_baseline, a.publish_user)
    if a.save_baseline:
        os.makedirs(os.path.dirname(a.baseline) or ".", exist_ok=True)
        json.dump(report, open(a.baseline, "w"), ensure_ascii=False, indent=1)
        print(f"baseline saved → {a.baseline}")
        return 0
    if baseline:
        # a case counts as regressed only if it passed before AND fell by more than 2×tolerance — a pass→fail
        # flip of a few points is judge noise, not a change
        bl = {b["id"]: b for b in baseline["results"]}
        regressed = [r["id"] for r in results if not r["passed"] and r["id"] in bl and bl[r["id"]]["passed"]
                     and bl[r["id"]]["score"] - r["score"] > 2 * a.tolerance]
        drop = baseline["summary"]["mean_score"] - summary["mean_score"]
        if drop > a.tolerance or regressed:
            print(f"REGRESSION: mean score {-drop:+.1f} vs baseline (tolerance {a.tolerance}); newly failing: {regressed}")
            return 2
        print(f"ok vs baseline (mean {-drop:+.1f})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
