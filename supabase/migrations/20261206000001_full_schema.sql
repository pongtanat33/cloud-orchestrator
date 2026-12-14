-- Full schema of the cloud orchestrator (SaaS + widget), in one file.
--
-- It is the end state of these three migrations together:
--   20261202000001_init.sql          tenants, agents, knowledge base, chat
--   20261204000001_widget.sql        embeddable website widget
--   20261205000001_keycloak_saas.sql Keycloak users, uploads, storage bucket
--
-- Every statement is idempotent, so this file is safe to run:
--   * on an empty Supabase project, to build everything from scratch, or
--   * on a project where some or all of the migrations above already ran
--     (then it only adds what is missing; supabase db push runs it last).
--
--   go run ./cmd/migrate supabase/migrations/20261206000001_full_schema.sql
--
-- Every table has row level security. The orchestrator runs user requests as
-- the role "authenticated" with the user's id in request.jwt.claims (set by
-- store.asUser), so these policies apply to it as well as to the browser.
-- User ids are Keycloak user ids (the token's "sub", a UUID), not rows of
-- auth.users: there are no foreign keys to auth.users.

create extension if not exists vector with schema extensions;

-- ---------------------------------------------------------------------------
-- Tenants and members
-- ---------------------------------------------------------------------------

create table if not exists public.tenants (
  id         uuid primary key default gen_random_uuid(),
  name       text not null,
  created_at timestamptz not null default now()
);

create table if not exists public.tenant_members (
  tenant_id uuid not null references public.tenants on delete cascade,
  user_id   uuid not null, -- Keycloak user id
  primary key (tenant_id, user_id)
);
alter table public.tenant_members drop constraint if exists tenant_members_user_id_fkey;
create index if not exists tenant_members_user_id_idx on public.tenant_members (user_id);

-- ---------------------------------------------------------------------------
-- Local Go Agents. Only the SHA-256 of a token is stored.
-- ---------------------------------------------------------------------------

create table if not exists public.agents (
  id         uuid primary key default gen_random_uuid(),
  tenant_id  uuid not null references public.tenants on delete cascade,
  agent_id   text not null, -- agent.id in the agent's config.yaml
  token_hash bytea not null unique,
  revoked_at timestamptz,
  created_at timestamptz not null default now(),
  unique (tenant_id, agent_id)
);

-- ---------------------------------------------------------------------------
-- Knowledge base: uploaded files and their embedded chunks
-- ---------------------------------------------------------------------------

-- The original file is in Supabase Storage at storage_path, its text in
-- document_chunks once status is 'ready'.
create table if not exists public.documents (
  id           uuid primary key default gen_random_uuid(),
  tenant_id    uuid not null references public.tenants on delete cascade,
  name         text not null,
  created_at   timestamptz not null default now(),
  storage_path text,
  content_type text,
  size_bytes   bigint,
  status       text not null default 'ready' check (status in ('processing', 'ready', 'failed')),
  error        text,
  chunk_count  int not null default 0,
  unique (tenant_id, id)
);
-- For a database where documents came from 20261202000001_init.sql only.
alter table public.documents
  add column if not exists storage_path text,
  add column if not exists content_type text,
  add column if not exists size_bytes   bigint,
  add column if not exists status       text not null default 'ready' check (status in ('processing', 'ready', 'failed')),
  add column if not exists error        text,
  add column if not exists chunk_count  int not null default 0;
create index if not exists documents_tenant_id_created_at_idx on public.documents (tenant_id, created_at);

-- There is deliberately no HNSW/IVFFlat index: those are searched before the
-- tenant filter, so a small tenant could get few or no results. Scanning one
-- tenant's chunks is exact, and fast up to tens of thousands of chunks.
create table if not exists public.document_chunks (
  id          bigint generated always as identity primary key,
  tenant_id   uuid not null,
  document_id uuid not null,
  page        int,
  content     text not null,
  embedding   vector(1536) not null, -- openai/text-embedding-3-small
  foreign key (tenant_id, document_id) references public.documents (tenant_id, id) on delete cascade
);
create index if not exists document_chunks_tenant_id_document_id_idx on public.document_chunks (tenant_id, document_id);

-- ---------------------------------------------------------------------------
-- Dashboard chat (signed-in members)
-- ---------------------------------------------------------------------------

create table if not exists public.conversations (
  id         uuid primary key default gen_random_uuid(),
  tenant_id  uuid not null references public.tenants on delete cascade,
  user_id    uuid not null, -- Keycloak user id
  created_at timestamptz not null default now()
);
alter table public.conversations drop constraint if exists conversations_user_id_fkey;
create index if not exists conversations_user_id_created_at_idx on public.conversations (user_id, created_at);

create table if not exists public.messages (
  id              bigint generated always as identity primary key,
  conversation_id uuid not null references public.conversations on delete cascade,
  role            text not null check (role in ('user', 'assistant')),
  content         text not null,
  created_at      timestamptz not null default now()
);
create index if not exists messages_conversation_id_id_idx on public.messages (conversation_id, id);

-- ---------------------------------------------------------------------------
-- Embeddable website widget (anonymous visitors)
-- ---------------------------------------------------------------------------
-- Visitors are not users. The orchestrator issues them its own short-lived
-- tokens and reads and writes these tables with its own role, filtering by
-- tenant in every query.

-- A tenant's widget is off until a row here enables it.
create table if not exists public.widget_settings (
  tenant_id       uuid primary key references public.tenants on delete cascade,
  enabled         boolean not null default true,
  -- Website origins that may embed the widget, such as https://shop.example.
  -- '*' allows any origin: for development only.
  allowed_origins text[] not null default '{}',
  -- Whether visitors may use the tools of the tenant's Local Go Agents
  -- (its private databases and files). The knowledge base is always offered.
  agent_tools     boolean not null default false,
  updated_at      timestamptz not null default now()
);

create table if not exists public.widget_conversations (
  id         uuid primary key default gen_random_uuid(),
  tenant_id  uuid not null references public.tenants on delete cascade,
  visitor_id uuid not null,
  origin     text not null,
  created_at timestamptz not null default now()
);
create index if not exists widget_conversations_tenant_id_created_at_idx on public.widget_conversations (tenant_id, created_at);

create table if not exists public.widget_messages (
  id              bigint generated always as identity primary key,
  conversation_id uuid not null references public.widget_conversations on delete cascade,
  role            text not null check (role in ('user', 'assistant')),
  content         text not null,
  created_at      timestamptz not null default now()
);
create index if not exists widget_messages_conversation_id_id_idx on public.widget_messages (conversation_id, id);

-- ---------------------------------------------------------------------------
-- Row level security and grants
-- ---------------------------------------------------------------------------

alter table public.tenants              enable row level security;
alter table public.tenant_members       enable row level security;
alter table public.agents               enable row level security;
alter table public.documents            enable row level security;
alter table public.document_chunks      enable row level security;
alter table public.conversations        enable row level security;
alter table public.messages             enable row level security;
alter table public.widget_settings      enable row level security;
alter table public.widget_conversations enable row level security;
alter table public.widget_messages      enable row level security;

-- Supabase grants everything on new tables to these roles by default.
revoke all on public.tenants, public.tenant_members, public.agents, public.documents,
  public.document_chunks, public.conversations, public.messages,
  public.widget_settings, public.widget_conversations, public.widget_messages
  from anon, authenticated;
grant select on public.tenants, public.tenant_members, public.documents, public.document_chunks
  to authenticated;
grant select, insert on public.conversations, public.messages to authenticated;
-- Members may read their tenant's widget settings and visitor conversations,
-- for an admin page. Only the orchestrator's own role writes.
grant select on public.widget_settings, public.widget_conversations, public.widget_messages
  to authenticated;
-- public.agents: no grant and no policy. Only the orchestrator's own role reads it.

-- Policies have no "if not exists": drop and recreate them.
drop policy if exists "own memberships" on public.tenant_members;
create policy "own memberships" on public.tenant_members for select to authenticated
  using (user_id = (select auth.uid()));

drop policy if exists "member reads" on public.tenants;
create policy "member reads" on public.tenants for select to authenticated
  using (id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));

drop policy if exists "member reads" on public.documents;
create policy "member reads" on public.documents for select to authenticated
  using (tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));

drop policy if exists "member reads" on public.document_chunks;
create policy "member reads" on public.document_chunks for select to authenticated
  using (tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));

-- Conversations are private to the user who started them.
drop policy if exists "owner reads" on public.conversations;
create policy "owner reads" on public.conversations for select to authenticated
  using (user_id = (select auth.uid())
    and tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));
drop policy if exists "owner creates" on public.conversations;
create policy "owner creates" on public.conversations for insert to authenticated
  with check (user_id = (select auth.uid())
    and tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));

-- The subquery is itself limited by the policies on conversations.
drop policy if exists "owner reads" on public.messages;
create policy "owner reads" on public.messages for select to authenticated
  using (conversation_id in (select id from public.conversations));
drop policy if exists "owner adds" on public.messages;
create policy "owner adds" on public.messages for insert to authenticated
  with check (conversation_id in (select id from public.conversations));

drop policy if exists "member reads" on public.widget_settings;
create policy "member reads" on public.widget_settings for select to authenticated
  using (tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));
drop policy if exists "member reads" on public.widget_conversations;
create policy "member reads" on public.widget_conversations for select to authenticated
  using (tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));
drop policy if exists "member reads" on public.widget_messages;
create policy "member reads" on public.widget_messages for select to authenticated
  using (conversation_id in (select id from public.widget_conversations));

-- ---------------------------------------------------------------------------
-- Storage
-- ---------------------------------------------------------------------------

-- Private bucket for knowledge files, at knowledge-base/<tenant_id>/<document_id>/<name>.
-- Only the orchestrator (secret key) reads and writes it: no storage policies.
-- 20 MiB per file.
insert into storage.buckets (id, name, public, file_size_limit)
values ('knowledge-base', 'knowledge-base', false, 20971520)
on conflict (id) do nothing;
