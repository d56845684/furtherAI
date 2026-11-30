#!/bin/sh
# Company-wide knowledge base (local dev): an SFTPGo user whose uploads land under
# {tenant}/dept/company/ and every provisioned subject joins dept `company`, so
# onboarding documents are readable by everyone. Then import the HR ontology.
# Usage: scripts/seed-kb.sh   (compose stack up, scripts/seed-local.sh and seed-docs.sh done)
set -eu
SG=${SFTPGO_URL:-http://localhost:20083}
KC=${KC_URL:-http://localhost:20180}
BFF=${BFF_URL:-http://localhost:20080}
ADMIN_PW=${SFTPGO_ADMIN_PASSWORD:-sftpgoadmin}
MINIO_PW=${MINIO_ROOT_PASSWORD:-miniosecret}
ONTOLOGY=${1:?usage: scripts/seed-kb.sh <ontology.yaml>}

TOKEN=$(curl -sf -u "admin:$ADMIN_PW" "$SG/api/v2/token" | python3 -c 'import json,sys;print(json.load(sys.stdin)["access_token"])')
curl -s -o /dev/null -w "sftpgo user hrkb -> %{http_code}\n" -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' "$SG/api/v2/users" -d @- <<JSON
{"username":"hrkb","password":"hrkb","status":1,"permissions":{"/":["*"]},
 "filesystem":{"provider":1,"s3config":{"bucket":"docs","region":"us-east-1","access_key":"minio","access_secret":{"status":"Plain","payload":"$MINIO_PW"},
   "endpoint":"http://minio:9000","force_path_style":true,"key_prefix":"t1/dept/company/"}}}
JSON

ADMIN=$(curl -sf -X POST "$KC/realms/agent-platform/protocol/openid-connect/token" \
  -d grant_type=password -d client_id=bff -d client_secret=bff-local-secret -d username=admin -d password=admin | python3 -c 'import json,sys;print(json.load(sys.stdin)["access_token"])')
auth="Authorization: Bearer $ADMIN"

# every subject joins dept `company` (audited, reason required)
curl -sf -H "$auth" "$BFF/v1/admin/subjects?limit=500" | python3 -c '
import json,sys
for s in json.load(sys.stdin)["items"]:
    print(s["id"], json.dumps(sorted(set(s["dept_ids"]) | {"company"})))' | while read -r ID DEPTS; do
  curl -s -o /dev/null -w "dept $ID $DEPTS -> %{http_code}\n" -X PATCH -H "$auth" -H 'Content-Type: application/json' \
    -d "{\"dept_ids\":$DEPTS,\"reason\":\"KB-1 全體員工加入 company 部門以讀取 onboarding 知識庫\"}" "$BFF/v1/admin/subjects/$ID"
done

# ontology
curl -s -w "\nontology import -> %{http_code}\n" -X PUT -H "$auth" -H 'Content-Type: application/yaml' -H 'X-Change-Reason: KB-1 匯入 HR onboarding ontology' \
  --data-binary "@$ONTOLOGY" "$BFF/v1/admin/ontology/import"
