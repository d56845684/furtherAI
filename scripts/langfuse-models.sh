#!/bin/sh
# Teach Langfuse what our LiteLLM aliases cost, so traces carry cost (P24).
# The agent's spans name the model "litellm/<alias>" or "<alias>", which Langfuse's built-in
# price list cannot match; this copies each alias's per-token price from
# LiteLLM /model/info into a Langfuse model definition. Re-run after changing
# deploy/litellm/config.yaml. Only traces ingested afterwards are priced.
# Usage: scripts/langfuse-models.sh   (compose stack with --profile observability up)
set -eu
LITELLM=${LITELLM_URL:-http://localhost:20400}; KEY=${LITELLM_API_KEY:-sk-local-master}
LF=${LANGFUSE_URL:-http://localhost:20300}; AUTH=${LANGFUSE_PUBLIC_KEY:-pk-lf-local}:${LANGFUSE_SECRET_KEY:-sk-lf-local}
have=$(curl -sf -u "$AUTH" "$LF/api/public/models?limit=100&page=1" | python3 -c 'import json,sys; print(" ".join(m["modelName"] for m in json.load(sys.stdin)["data"] if not m.get("isLangfuseManaged")))')
curl -sf -H "Authorization: Bearer $KEY" "$LITELLM/model/info" | python3 -c '
import json, sys
for m in json.load(sys.stdin)["data"]:
    i = m["model_info"]
    if i.get("input_cost_per_token") is None: continue
    # two names per alias: ADK v1 spans say "litellm/<alias>"; ADK v2 spans also carry the alias LiteLLM answered with, which Langfuse prefers
    for name in ("litellm/" + m["model_name"], m["model_name"]):
        print(json.dumps({"modelName": name, "matchPattern": "(?i)^" + name + "$", "unit": "TOKENS",
                          "inputPrice": i["input_cost_per_token"], "outputPrice": i.get("output_cost_per_token") or 0}))' |
while read -r body; do
  name=$(printf '%s' "$body" | python3 -c 'import json,sys; print(json.load(sys.stdin)["modelName"])')
  case " $have " in *" $name "*) echo "exists  $name (delete it in Langfuse → Settings → Models to change the price)"; continue ;; esac
  curl -sf -u "$AUTH" -H 'Content-Type: application/json' -d "$body" "$LF/api/public/models" >/dev/null && echo "created $name"
done
