-- Embeddable chat widget: anonymous visitors of a tenant's website chat with
-- the tenant's assistant. Visitors are not Supabase users. The orchestrator
-- issues them its own short-lived tokens and reads and writes these tables with
-- its own role, filtering by tenant in every query.

-- A tenant's widget is off until a row here enables it.
create table public.widget_settings (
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

create table public.widget_conversations (
  id         uuid primary key default gen_random_uuid(),
  tenant_id  uuid not null references public.tenants on delete cascade,
  visitor_id uuid not null,
  origin     text not null,
  created_at timestamptz not null default now()
);
create index on public.widget_conversations (tenant_id, created_at);

create table public.widget_messages (
  id              bigint generated always as identity primary key,
  conversation_id uuid not null references public.widget_conversations on delete cascade,
  role            text not null check (role in ('user', 'assistant')),
  content         text not null,
  created_at      timestamptz not null default now()
);
create index on public.widget_messages (conversation_id, id);

alter table public.widget_settings      enable row level security;
alter table public.widget_conversations enable row level security;
alter table public.widget_messages      enable row level security;

revoke all on public.widget_settings, public.widget_conversations, public.widget_messages from anon, authenticated;
-- Members may read their tenant's widget settings and visitor conversations,
-- for an admin page. Only the orchestrator's own role writes.
grant select on public.widget_settings, public.widget_conversations, public.widget_messages to authenticated;

create policy "member reads" on public.widget_settings for select to authenticated
  using (tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));
create policy "member reads" on public.widget_conversations for select to authenticated
  using (tenant_id in (select tenant_id from public.tenant_members where user_id = (select auth.uid())));
create policy "member reads" on public.widget_messages for select to authenticated
  using (conversation_id in (select id from public.widget_conversations));
