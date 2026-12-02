-- Schema of the cloud orchestrator. Every table has row level security. The
-- orchestrator runs user requests as the role "authenticated" with the user's
-- id in request.jwt.claims, so these policies apply to it as well as to
-- supabase-js in the browser.

create extension if not exists vector with schema extensions;

create table public.tenants (
  id         uuid primary key default gen_random_uuid(),
  name       text not null,
  created_at timestamptz not null default now()
);

create table public.tenant_members (
  tenant_id uuid not null references public.tenants on delete cascade,
  user_id   uuid not null references auth.users on delete cascade,
  primary key (tenant_id, user_id)
);
create index on public.tenant_members (user_id);

-- Credentials of Local Go Agents. Only the SHA-256 of a token is stored.
create table public.agents (
  id         uuid primary key default gen_random_uuid(),
  tenant_id  uuid not null references public.tenants on delete cascade,
  agent_id   text not null, -- agent.id in the agent's config.yaml
  token_hash bytea not null unique,
  revoked_at timestamptz,
  created_at timestamptz not null default now(),
  unique (tenant_id, agent_id)
);

create table public.documents (
  id         uuid primary key default gen_random_uuid(),
  tenant_id  uuid not null references public.tenants on delete cascade,
  name       text not null,
  created_at timestamptz not null default now(),
  unique (tenant_id, id)
);

-- There is deliberately no HNSW/IVFFlat index: those are searched before the
-- tenant filter, so a small tenant could get few or no results. Scanning one
-- tenant's chunks is exact, and fast up to tens of thousands of chunks.
create table public.document_chunks (
  id          bigint generated always as identity primary key,
  tenant_id   uuid not null,
  document_id uuid not null,
  page        int,
  content     text not null,
  embedding   vector(1536) not null, -- openai/text-embedding-3-small
  foreign key (tenant_id, document_id) references public.documents (tenant_id, id) on delete cascade
);
create index on public.document_chunks (tenant_id, document_id);

create table public.conversations (
  id         uuid primary key default gen_random_uuid(),
  tenant_id  uuid not null references public.tenants on delete cascade,
  user_id    uuid not null references auth.users on delete cascade,
  created_at timestamptz not null default now()
);
create index on public.conversations (user_id, created_at);

create table public.messages (
  id              bigint generated always as identity primary key,
  conversation_id uuid not null references public.conversations on delete cascade,
  role            text not null check (role in ('user', 'assistant')),
  content         text not null,
  created_at      timestamptz not null default now()
);
create index on public.messages (conversation_id, id);

alter table public.tenants         enable row level security;
alter table public.tenant_members  enable row level security;
alter table public.agents          enable row level security;
alter table public.documents       enable row level security;
alter table public.document_chunks enable row level security;
alter table public.conversations   enable row level security;
alter table public.messages        enable row level security;

-- Supabase grants everything on new tables to these roles by default.
revoke all on public.tenants, public.tenant_members, public.agents, public.documents,
  public.document_chunks, public.conversations, public.messages from anon, authenticated;
grant select on public.tenants, public.tenant_members, public.documents, public.document_chunks to authenticated;
grant select, insert on public.conversations, public.messages to authenticated;
-- public.agents: no grant and no policy. Only the orchestrator's own role reads it.

create policy "own memberships" on public.tenant_members for select to authenticated
  using (user_id = (select auth.uid()));

create policy "member reads" on public.tenants for select to authenticated
  using (id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));

create policy "member reads" on public.documents for select to authenticated
  using (tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));

create policy "member reads" on public.document_chunks for select to authenticated
  using (tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));

-- Conversations are private to the user who started them.
create policy "owner reads" on public.conversations for select to authenticated
  using (user_id = (select auth.uid())
    and tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));
create policy "owner creates" on public.conversations for insert to authenticated
  with check (user_id = (select auth.uid())
    and tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));

-- The subquery is itself limited by the policies on conversations.
create policy "owner reads" on public.messages for select to authenticated
  using (conversation_id in (select id from public.conversations));
create policy "owner adds" on public.messages for insert to authenticated
  with check (conversation_id in (select id from public.conversations));
