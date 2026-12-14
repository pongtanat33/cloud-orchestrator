# SaaS layer: Keycloak sign-in, onboarding, dashboard

Users sign in with **Keycloak** (no longer Supabase Auth). A new user signs up,
creates an organization (tenant) in the onboarding wizard, gets the widget
snippet and an `AGENT_BEARER_TOKEN`, and manages knowledge files in the
dashboard. The widget still uses anonymous visitor tokens.

```
Browser ──OIDC──► Keycloak
   │  access token (Bearer)
   ▼
Next.js (NextAuth) ──► orchestrator /v1/admin/* ──► Postgres (tenants, documents, chunks)
                                       └──────────► Supabase Storage (knowledge-base/<tenant>/<doc>.<ext>)
```

## Set up

1. **Keycloak** (26.1 or later, for the "Create account" link). Dev:
   `docker run -p 8081:8080 -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e KC_BOOTSTRAP_ADMIN_PASSWORD=admin quay.io/keycloak/keycloak:26.4 start-dev`
   - Realm `chat-widget` (already exists at http://localhost:8081). Realm settings > Login: turn on **User registration**
     (and Verify email in production).
   - Clients > Create client `aiwidget-web`: OpenID Connect, **Client authentication on**,
     Standard flow on. Valid redirect URIs `http://localhost:3000/api/auth/callback/keycloak`,
     Valid post logout redirect URIs `http://localhost:3000/*`, Web origins `http://localhost:3000`.
     Copy the client secret from the Credentials tab into the frontend's `.env.local`.
2. **Database**: apply `supabase/migrations/20261205000001_keycloak_saas.sql`
   (`go run ./cmd/migrate supabase/migrations/20261205000001_keycloak_saas.sql`).
   It drops the foreign keys from `tenant_members.user_id` and
   `conversations.user_id` to `auth.users` (Keycloak user ids are not Supabase
   users), adds file columns to `documents`, and creates the private bucket
   `knowledge-base`.
   - Existing rows in `tenant_members` hold Supabase user ids, which no Keycloak
     user has. Either sign up again and use onboarding, or update `user_id` to
     the Keycloak user's id (Users > the user > ID).
3. **Orchestrator `.env`**: `KEYCLOAK_ISSUER`, `KEYCLOAK_CLIENT_ID`,
   `SUPABASE_URL`, `SUPABASE_SERVICE_KEY` (see `.env.example`). Remove
   `SUPABASE_JWT_SECRET`: it is refused now.
4. **Frontend `.env.local`**: see `../frontend/.env.example`, then
   `npm install && npm run dev`.

## Dashboard API

All need `Authorization: Bearer <Keycloak access token>`. Accepted tokens: issued
by `KEYCLOAK_ISSUER`, unexpired, `typ` Bearer, `azp` = `KEYCLOAK_CLIENT_ID` (or
`aud` containing `KEYCLOAK_AUDIENCE`), `sub` a UUID.

| Endpoint | |
|---|---|
| `POST /v1/admin/tenants` | `{"name", "allowed_origins"?: [..]}` → 201 `{"tenant", "agent_id": "default", "agent_token"}`. One organization per user: 409 `tenant_exists` |
| `GET /v1/admin/tenant` | `{"tenant": {"id","name","created_at"}, "widget": {"enabled","allowed_origins","agent_tools"}}`; 404 `no_tenant` before onboarding |
| `PUT /v1/admin/widget` | `{"allowed_origins": [..]}`: websites that may embed the widget |
| `POST /v1/admin/agent-token` | New token for agent `default`; the old one stops working within a minute |
| `GET /v1/admin/usage` | Questions this calendar month (UTC): `{"since","widget_messages","app_messages","total"}` |
| `GET /v1/admin/knowledge` | `{"documents": [{"id","name","size_bytes","status","error"?,"chunk_count","created_at",..}]}` |
| `POST /v1/admin/knowledge` | multipart field `file`: .txt, .md or .pdf, ≤ 20 MB → 202, `status: "processing"` |
| `DELETE /v1/admin/knowledge/{id}` | 204; removes its passages and the stored file |

## Knowledge files

The orchestrator indexes uploads itself, so the local agent is not involved:
the file goes to Supabase Storage, then in the background its text is
extracted (PDFs need a text layer; scans fail with a clear message), split
into ~1,500-character passages, embedded with `EMBEDDING_MODEL`, and stored in
`document_chunks`. `search_knowledge_base` then finds them, for website
visitors too. Status goes `processing` → `ready` or `failed`.

Limits: 20 MB and 500 passages per file, 2 files indexed at once. A file being
indexed when the orchestrator is killed (not stopped) stays `processing`:
delete and upload it again.

## Not done (out of scope for now)

Billing, several members per organization and roles, detailed analytics, PII
redaction of uploaded text, OCR, .docx/.xlsx uploads. `dev/chat.py` still signs
in with Supabase and no longer works.
