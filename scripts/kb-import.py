#!/usr/bin/env python3
"""Bulk-load a knowledge base: upload files through SFTPGo (→ ingest), wait for
them to land in authz.document_acl, then apply ontology labels through the
admin API. Idempotent: re-running re-uploads (ingest skips unchanged etags)
and re-applies labels.

  scripts/kb-import.py --manifest deploy/ontology/<kb>-manifest.csv --sftp-user hrkb
  manifest CSV columns: path,labels   (labels = space-separated concept ids)

Env: SFTPGO_URL (http://localhost:20083), BFF_URL (http://localhost:20080),
KC_URL (http://localhost:20180), ADMIN_USER/ADMIN_PASS (admin/admin),
SFTP_PASS (= sftp user name), DATABASE_URL for the wait step (psql via docker compose).
"""
import argparse, csv, json, os, subprocess, sys, time, urllib.parse, urllib.request

SG = os.environ.get('SFTPGO_URL', 'http://localhost:20083')
BFF = os.environ.get('BFF_URL', 'http://localhost:20080')
KC = os.environ.get('KC_URL', 'http://localhost:20180')


def http(method, url, body=None, headers=None, form=None, timeout=120):
    h = dict(headers or {})
    data = None
    if form is not None:
        boundary = 'kbimport' + str(int(time.time() * 1000))
        name, path = form
        fname = os.path.basename(path).encode('utf-8')
        data = (b'--' + boundary.encode() + b'\r\nContent-Disposition: form-data; name="' + name.encode() + b'"; filename="' + fname + b'"\r\n'
                b'Content-Type: application/octet-stream\r\n\r\n' + open(path, 'rb').read() + b'\r\n--' + boundary.encode() + b'--\r\n')
        h['Content-Type'] = 'multipart/form-data; boundary=' + boundary
    elif body is not None:
        if isinstance(body, (dict, list)):
            data = json.dumps(body).encode(); h.setdefault('Content-Type', 'application/json')
        else:
            data = body.encode() if isinstance(body, str) else body
    req = urllib.request.Request(url, data=data, method=method, headers=h)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
            return r.status, (json.loads(raw) if raw and r.headers.get_content_type() == 'application/json' else raw)
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, json.loads(raw)
        except Exception:
            return e.code, raw


def kc_token(user, pw):
    body = urllib.parse.urlencode({'grant_type': 'password', 'client_id': 'bff', 'client_secret': 'bff-local-secret', 'username': user, 'password': pw})
    st, out = http('POST', f'{KC}/realms/agent-platform/protocol/openid-connect/token', body, {'Content-Type': 'application/x-www-form-urlencoded'})
    assert st == 200, out
    return out['access_token']


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('--manifest', required=True)
    ap.add_argument('--sftp-user', required=True)
    ap.add_argument('--skip-upload', action='store_true')
    ap.add_argument('--wait', type=int, default=900, help='seconds to wait for ingest')
    a = ap.parse_args()
    rows = list(csv.DictReader(open(a.manifest, encoding='utf-8')))
    want = {os.path.basename(r['path']): r['labels'].split() for r in rows}

    if not a.skip_upload:
        pw = os.environ.get('SFTP_PASS', a.sftp_user)
        st, out = http('GET', f'{SG}/api/v2/user/token', headers={'Authorization': 'Basic ' + __import__('base64').b64encode(f'{a.sftp_user}:{pw}'.encode()).decode()})
        assert st == 200, out
        ut = out['access_token']
        ok = 0
        for i, r in enumerate(rows, 1):
            st, out = http('POST', f'{SG}/api/v2/user/files?path=/', headers={'Authorization': 'Bearer ' + ut}, form=('filenames', r['path']))
            ok += st == 201
            if st != 201:
                print(f'  upload failed {st}: {r["path"]}: {out}')
            if i % 20 == 0:
                print(f'  uploaded {i}/{len(rows)}')
        print(f'uploaded {ok}/{len(rows)}')

    # wait for ingest: every uploaded file name must appear in document_acl (or ingest_failures).
    # The admin token lives 5 minutes, so it is fetched per poll.
    admin_token = lambda: {'Authorization': 'Bearer ' + kc_token(os.environ.get('ADMIN_USER', 'admin'), os.environ.get('ADMIN_PASS', 'admin'))}
    deadline = time.time() + a.wait
    docs = {}
    retried = set()
    while True:
        H = admin_token()
        # retry open ingest failures once (transient: timeouts, LLM hiccups); permanent ones (no text layer) fail again and stay listed
        IN, IT = os.environ.get('INGEST_URL', 'http://localhost:20084'), os.environ.get('INGEST_TOKEN', 'local-ingest-token')
        st, fails = http('GET', f'{IN}/v1/failures', headers={'X-Ingest-Token': IT})
        PERMANENT = ('no extractable text', 'unsupported document type', 'incorrect format', 'object not found')
        for f in (fails.get('failures', fails.get('items', [])) if isinstance(fails, dict) else fails) if st == 200 else []:
            # retry each key once; a failed retry writes a new row, so key (not id) is the memory
            if f['s3_key'] not in retried and not f.get('resolved_at') and not any(p in f['error'] for p in PERMANENT):
                retried.add(f['s3_key'])
                try:  # retry runs the ingest synchronously; a timeout here only means it is still working
                    http('POST', f'{IN}/v1/failures/{f["id"]}/retry', headers={'X-Ingest-Token': IT}, timeout=20)
                except Exception:
                    pass
        st, out = http('GET', f'{BFF}/v1/me/documents', headers=H)
        if st != 200:  # bff redeploy / transient 5xx: try again next poll
            print(f'  documents list {st}, retrying'); time.sleep(15); continue
        docs = {d['s3_key'].rsplit('/', 1)[-1]: d for d in out['items']}
        missing = [n for n in want if n not in docs]
        failed = subprocess.run(['docker', 'compose', 'exec', '-T', 'postgres', 'psql', '-U', 'postgres', '-At', '-c',
                                 "SELECT count(*) FROM kb.ingest_failures WHERE resolved_at IS NULL"], capture_output=True, text=True).stdout.strip()
        print(f'  ingested {len(want) - len(missing)}/{len(want)}; open ingest failures: {failed}')
        if not missing or time.time() > deadline:
            break
        time.sleep(15)
    if missing:
        print(f'not ingested ({len(missing)}):'); [print('  ', m) for m in missing[:40]]

    # labels: set-replace per document (admin may label anything)
    H = admin_token()
    st, out = http('GET', f'{BFF}/v1/concepts', headers=H)
    known = {c['id'] for c in out['items']}
    n = 0
    for name, labels in want.items():
        d = docs.get(name)
        if not d:
            continue
        ids = [l for l in labels if l in known]
        unknown = [l for l in labels if l not in known]
        if unknown:
            print(f'  unknown concept {unknown} on {name}')
        st, out = http('PUT', f'{BFF}/v1/me/documents/{d["doc_id"]}/labels', {'concept_ids': ids}, H)
        if st != 200:
            print(f'  label failed {st} {name}: {out}')
        else:
            n += 1
    print(f'labelled {n} documents')


if __name__ == '__main__':
    main()
