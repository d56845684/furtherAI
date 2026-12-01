---
name: agent-platform
description: Query the company Agent Platform (documents, ontology, orders, metrics) through its HTTP API or MCP server with a personal API key. Use when the user asks about internal policies, documents, orders or metrics that live in the Agent Platform, or wants an answer from one of its agents.
---

# Agent Platform

Every call runs as the key's owner: results only contain data that person may see, and every call is audited.
High-risk actions (e.g. `refund_order`) cannot be completed from here — they return `confirmation_required` and the user must confirm in the web UI.

## Setup

1. In the web UI open **API 與整合** and create a key. It is shown once: `ak_<id>_<secret>`.
2. Export it: `export AGENT_PLATFORM_KEY=ak_...` and `export AGENT_PLATFORM_URL=https://<host>`.

## Option A — MCP (preferred for Claude Code / Cursor)

```sh
claude mcp add --transport http agent-platform "$AGENT_PLATFORM_URL/mcp" --header "Authorization: Bearer $AGENT_PLATFORM_KEY"
```

Tools exposed: the caller's allowed platform tools (`search_docs`, `search_terms`, `run_metric`, `query_orders`, …) and `ask_agent` (one full agent turn: `{agent_id, text, chat_id?}` → answer + citations + `chat_id` to continue).

## Option B — HTTP

```sh
H="Authorization: Bearer $AGENT_PLATFORM_KEY"
# who am I
curl -s -H "$H" $AGENT_PLATFORM_URL/v1/me
# ask an agent (SSE stream: message.delta / tool.call / tool.result / citation / message.done)
CHAT=$(curl -s -H "$H" -H 'Content-Type: application/json' -d '{"agent_id":"doc_assistant"}' $AGENT_PLATFORM_URL/v1/chats | jq -r .chat_id)
curl -s -N -H "$H" -H 'Content-Type: application/json' -d '{"text":"計程車單趟超過多少錢需要附事由？"}' $AGENT_PLATFORM_URL/v1/chats/$CHAT/messages
# the ontology (certified concepts) and my documents with labels
curl -s -H "$H" $AGENT_PLATFORM_URL/v1/concepts
curl -s -H "$H" $AGENT_PLATFORM_URL/v1/me/documents
# a document download link (60 s, only if the key's owner may read it)
curl -s -H "$H" $AGENT_PLATFORM_URL/v1/documents/<doc_id>/url
```

Agents: `doc_assistant` (internal documents, uses the ontology to narrow search), `ops_assistant` (orders, certified metrics).

## Rules

- Never paste the key into prompts, files or logs; pass it only as the `Authorization` header.
- Prefer `search_terms` → `search_docs` with `concepts` for policy questions; prefer `run_metric` over summing rows yourself.
- A `denied` tool result means the key's owner lacks that permission — say so, do not retry with other arguments.
