#!/usr/bin/env python3
"""eval.py --worker against a fake bff: it claims a queued run, runs the suite and posts the result (#6).
Run: python3 scripts/test_eval_worker.py   (no services needed)"""
import http.server, json, os, subprocess, sys, threading, time

CSV = "question,答案\n請假怎麼申請,填寫請假單 [請假單 | PDF]\n"
posted, claims = [], []


class FakeBFF(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
        assert self.headers["Authorization"] == "Bearer ak_test", "the worker must present EVAL_API_KEY"
        out, status = {}, 200
        if self.path == "/v1/admin/evals/claim":
            claims.append(1)
            if len(claims) == 1:
                out = {"id": "run-1", "suite": "leave", "kind": "retrieval", "baseline": False, "params": {"repeat": 1}, "csv": CSV}
            else:
                status = 204
        elif self.path == "/mcp":  # search_docs: the expected document comes second
            hits = [{"title": "加班辦法.pdf"}, {"title": "請假單.pdf"}]
            out = {"jsonrpc": "2.0", "id": 1, "result": {"content": [{"type": "text", "text": json.dumps({"status": "ok", "result": hits})}]}}
        elif self.path == "/v1/admin/evals/run-1/result":
            posted.append(body)
            status = 204
        else:
            status = 404
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        if status == 200:
            self.wfile.write(json.dumps(out).encode())


def main():
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), FakeBFF)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    env = dict(os.environ, BFF_URL=f"http://127.0.0.1:{srv.server_port}", EVAL_API_KEY="ak_test", EVAL_ALIASES="/nonexistent")
    script = os.path.join(os.path.dirname(os.path.abspath(__file__)), "eval.py")
    p = subprocess.Popen([sys.executable, script, "--worker", "--poll", "0.2"], env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    try:
        deadline = time.time() + 30
        while not posted and time.time() < deadline and p.poll() is None:
            time.sleep(0.1)
        time.sleep(0.5)  # it must go back to polling, not exit or claim the same run twice
        assert p.poll() is None, "worker exited"
    finally:
        p.kill()
        log = p.communicate()[0]
    assert len(posted) == 1, f"expected one result, got {len(posted)}\n{log}"
    r = posted[0]
    assert "error" not in r, r
    s = r["summary"]
    assert s["n"] == 1 and s["R@1"] == 0 and s["R@2"] == 1 and s["AE@10"] == 1, s
    assert r["results"][0]["ranks"] == {"請假單": 2}, r["results"]
    assert len(claims) >= 2, "worker did not poll again after the run"
    print("ok: worker claimed, ran and reported", s)


if __name__ == "__main__":
    main()
