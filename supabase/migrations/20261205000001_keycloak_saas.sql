-- SaaS layer: users sign in with Keycloak instead of Supabase Auth, tenants
-- sign themselves up, and upload knowledge files from the dashboard.
--
-- User ids are now Keycloak user ids (the token's "sub", a UUID). They are not
-- rows of auth.users, so the foreign keys to it go. auth.uid() still works: the
-- orchestrator sets request.jwt.claims itself (store.asUser).

alter table public.tenant_members drop constraint if exists tenant_members_user_id_fkey;
alter table public.conversations  drop constraint if exists conversations_user_id_fkey;

-- Uploaded files. The original is in Supabase Storage at storage_path, its
-- text in document_chunks once status is 'ready'.
alter table public.documents
  add column storage_path text,
  add column content_type text,
  add column size_bytes   bigint,
  add column status       text not null default 'ready' check (status in ('processing', 'ready', 'failed')),
  add column error        text,
  add column chunk_count  int not null default 0;
create index on public.documents (tenant_id, created_at);

-- Private bucket for knowledge files, at knowledge-base/<tenant_id>/<document_id>/<name>.
-- Only the orchestrator (secret key) reads and writes it: no storage policies.
insert into storage.buckets (id, name, public, file_size_limit)
values ('knowledge-base', 'knowledge-base', false, 20971520)
on conflict (id) do nothing;
