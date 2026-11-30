#!/bin/sh
# Configure SFTPGo (S3 users + ingest webhook) and upload the sample documents.
# Usage: scripts/seed-docs.sh   (docker compose --profile docs up -d first)
set -eu
SG=${SFTPGO_URL:-http://localhost:20083}
ADMIN_PW=${SFTPGO_ADMIN_PASSWORD:-sftpgoadmin}
INGEST_TOKEN=${INGEST_TOKEN:-local-ingest-token}
MINIO_PW=${MINIO_ROOT_PASSWORD:-miniosecret}

TOKEN=$(curl -sf -u "admin:$ADMIN_PW" "$SG/api/v2/token" | python3 -c 'import json,sys;print(json.load(sys.stdin)["access_token"])')
auth="Authorization: Bearer $TOKEN"

# 1. HTTP action → ingest webhook (body uses SFTPGo placeholders; FsPath = S3 object key)
curl -sf -o /dev/null -X POST -H "$auth" -H 'Content-Type: application/json' "$SG/api/v2/eventactions" -d @- <<JSON || curl -sf -o /dev/null -X PUT -H "$auth" -H 'Content-Type: application/json' "$SG/api/v2/eventactions/ingest-webhook" -d @- <<JSON
{"name":"ingest-webhook","type":1,"options":{"http_config":{"endpoint":"http://ingest:8080/v1/sftpgo/events","method":"POST","timeout":170,
  "headers":[{"key":"Content-Type","value":"application/json"},{"key":"X-Ingest-Token","value":"$INGEST_TOKEN"}],
  "body":"{\"event\":\"{{.Event}}\",\"username\":\"{{.Name}}\",\"virtual_path\":\"{{.VirtualPath}}\",\"fs_path\":\"{{.FsPath}}\",\"fs_target_path\":\"{{.FsTargetPath}}\",\"file_size\":{{.FileSize}},\"status\":{{.Status}}}"}}}
JSON
{"name":"ingest-webhook","type":1,"options":{"http_config":{"endpoint":"http://ingest:8080/v1/sftpgo/events","method":"POST","timeout":170,
  "headers":[{"key":"Content-Type","value":"application/json"},{"key":"X-Ingest-Token","value":"$INGEST_TOKEN"}],
  "body":"{\"event\":\"{{.Event}}\",\"username\":\"{{.Name}}\",\"virtual_path\":\"{{.VirtualPath}}\",\"fs_path\":\"{{.FsPath}}\",\"fs_target_path\":\"{{.FsTargetPath}}\",\"file_size\":{{.FileSize}},\"status\":{{.Status}}}"}}}
JSON

# 2. rule: fs events upload/delete/rename → action
curl -sf -o /dev/null -X POST -H "$auth" -H 'Content-Type: application/json' "$SG/api/v2/eventrules" -d @- <<JSON || true
{"name":"docs-ingest","status":1,"trigger":1,"conditions":{"fs_events":["upload","delete","rename"]},"actions":[{"name":"ingest-webhook","order":1,"relation_options":{"execute_sync":false}}]}
JSON

# 3. users with an S3 (MinIO) home under the folder convention {tenant}/dept/{dept}/
mkuser() {
  curl -s -o /dev/null -w "user $1 -> %{http_code}\n" -X POST -H "$auth" -H 'Content-Type: application/json' "$SG/api/v2/users" -d @- <<JSON
{"username":"$1","password":"$1","status":1,"permissions":{"/":["*"]},
 "filesystem":{"provider":1,"s3config":{"bucket":"docs","region":"us-east-1","access_key":"minio","access_secret":{"status":"Plain","payload":"$MINIO_PW"},
   "endpoint":"http://minio:9000","force_path_style":true,"key_prefix":"$2"}}}
JSON
}
mkuser alice "t1/dept/sales/"
mkuser bob   "t1/dept/hr/"

# 4. upload samples through SFTPGo's web API (fires the upload event → ingest)
upload() {
  UT=$(curl -sf -u "$1:$1" "$SG/api/v2/user/token" | python3 -c 'import json,sys;print(json.load(sys.stdin)["access_token"])')
  curl -s -o /dev/null -w "upload $2 as $1 -> %{http_code}\n" -X POST -H "Authorization: Bearer $UT" -F "filenames=@$2" "$SG/api/v2/user/files?path=/"
}
upload alice deploy/sample-docs/sales-travel-policy.md
upload bob   deploy/sample-docs/hr-leave-policy.md
upload alice deploy/sample-docs/sales-travel-policy.pdf     # PDF (text layer)
upload bob   deploy/sample-docs/hr-leave-policy.docx         # DOCX
