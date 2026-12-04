# Cloud Orchestrator

The SaaS backend. Local Go Agents connect to it from customers' networks, and it
answers users' questions by letting a model (through OpenRouter) choose among the
tenant's data sources. Spec: `../mcp-local-agent/agents.md`.

```
Next.js ──REST / WebSocket──► api ──► planner ──► OpenRouter
                                        ├── search_knowledge_base ──► Supabase pgvector
                                        └── the agent's MCP tools ──► agents registry ══wss══ Local Go Agent
```

| Package | Does |
|---|---|
| `internal/agents` | Accepts agent WebSockets, sends MCP `initialize`, keeps the per-tenant registry |
| `internal/planner` | Collects the tenant's tools, runs the model's calls, returns the answer |
| `internal/openrouter` | Chat completions and embeddings |
| `internal/store` | Supabase Postgres, with row level security |
| `internal/auth` | Verifies Supabase access tokens |
| `internal/api` | REST and WebSocket endpoints |

## Run

1. Apply `supabase/migrations/` to the Supabase project (`supabase db push`, or
   the SQL editor).
2. Add a row to `tenants`, and one to `tenant_members` for each user.
3. Copy `.env.example` to `.env`, fill it in, then:

```bash
go run ./cmd/newagent -tenant <tenant uuid> -id <agent.id of config.yaml>   # prints the agent's token once
go run ./cmd/orchestrator
```

Both commands read `.env` from the folder they are run in, so run them from this
one. Variables that are already set take precedence over the file.

The server speaks plain HTTP. Put a TLS proxy in front of it that allows
WebSockets and requests of up to 5 minutes; agents refuse `ws://` unless
`allow_insecure` is set. The agent's `cloud_endpoint` is
`wss://<host>/v1/agent/connect`.

`newagent -rotate` replaces a token. To revoke an agent, set
`agents.revoked_at`; its connection is closed within a minute.

To try it without a frontend: `python3 dev/chat.py you@example.com`, with a
Supabase user who is in `tenant_members`.

## API

Users authenticate with their Supabase access token. `tenant_id` is only needed
by users who belong to several tenants.

| Endpoint | |
|---|---|
| `POST /v1/chat` | `{"message", "conversation_id"?, "tenant_id"?}` → `{"conversation_id", "answer", "steps"}` |
| `GET /v1/chat/ws` | The same over a WebSocket, with each tool call reported as it happens |
| `GET /v1/agents?tenant_id=` | The tenant's connected agents |
| `GET /v1/agent/connect` | For Local Go Agents |
| `POST /v1/widget/session` | Embeddable widget, no login: `{"tenant_id", "previous_token"?}` → `{"token", "visitor_id", "expires_at"}` |
| `POST /v1/widget/chat` | With the visitor token: `{"message", "conversation_id"?}` → `{"conversation_id", "answer"}` |
| `GET /healthz` | |

Errors are `{"error": {"code", "message"}}`.

WebSocket frames from the browser: first `{"type":"auth","token":"..."}`, within
10 seconds, then `{"type":"chat","message":"...","conversation_id":"..."}`. Send
`auth` again with the new token when Supabase refreshes it. From the server:
`{"type":"ready"}`, `{"type":"step","step":{...}}`,
`{"type":"answer","result":{...}}` and `{"type":"error","error":{...}}`.

## Embeddable widget

`../widget/widget.js` puts a chat on any website. Visitors do not log in: the
widget gets a visitor token from `/v1/widget/session`, signed by the
orchestrator with `WIDGET_TOKEN_SECRET` (24 hours, renewed with the same
visitor id). A tenant's widget is off until it has a row in `widget_settings`:

```sql
insert into public.widget_settings (tenant_id, allowed_origins)
values ('<tenant uuid>', '{https://www.customer.com}');   -- '{*}' for development only
```

- The page's `Origin` must be in `allowed_origins`, for every question. A token
  works only from the origin it was issued to. CORS for `/v1/widget/*` answers
  any origin; the check is in the handlers.
- Visitors get the knowledge base only. Set `agent_tools = true` to also give
  them the Local Go Agents' tools, that is the customer's private databases.
- Visitor conversations are in `widget_conversations` and `widget_messages`;
  tenant members can read them.
- Limits (in memory): 20 new sessions per IP and minute, 10 questions per
  visitor and minute, 120 per tenant and minute, 2000 characters per question.
  Behind a proxy all visitors share the proxy's IP for the session limit.
- `Origin` is only trustworthy from browsers. A script can send any origin, so
  `allowed_origins` stops other websites from embedding the chat, not someone
  from calling the API directly; the rate limits are what bound that.

## Tenant isolation

- The tenant comes from `tenant_members` (users) or the token's row in `agents`
  (agents), never from the model. It is checked again for every question.
- Queries for a user run as the role `authenticated` with the user's id, so the
  RLS policies apply to the backend too.
- Only hashes of agent tokens are stored. Questions, tool arguments and results
  are not logged.
- OpenRouter requests set `data_collection: deny`, which excludes providers that
  store or train on prompts.

## Adding a data source

Implement `planner.Source` and add it to the list in `cmd/orchestrator`. The
model sees its tools next to the others.

## Not done yet

- Document ingestion: parsing, chunking, PII redaction and embedding of uploads.
  Until then `document_chunks` is empty and the knowledge base finds nothing.
- Cloud SaaS connectors (Google Sheets, Notion).
- Token-by-token streaming of answers, rate limits and usage quotas.
- More than one instance: the registry is in memory, so an agent can only be
  reached from the instance it is connected to.

## Tests

```bash
go test -race ./...
# optional, against an EMPTY, DISPOSABLE plain PostgreSQL (not Supabase):
ORCH_TEST_DSN='postgres://postgres:pw@localhost:5432/postgres?sslmode=disable' go test -v ./internal/store
```

The second one uses pgvector if it is installed there, and otherwise a slow
stand-in (`dev/fake_vector.sql`).
