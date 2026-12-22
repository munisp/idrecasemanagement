-- Secure links, second round (Dec 2026): verified viewers, link passwords, approvals, capture
-- protection with trace codes, access alerts, and document version history.
-- Additive and safe to re-run. Existing links keep working; a name-and-email visitor now confirms
-- their e-mail with a one-time code before anything opens.

-- A link may carry a password (bcrypt; never stored in clear) and may ask its recipients to approve.
ALTER TABLE public.share_links
    ADD COLUMN IF NOT EXISTS password_hash text,
    ADD COLUMN IF NOT EXISTS ask_approval  boolean NOT NULL DEFAULT false;

-- A name-and-email visitor's one-time code (sha256 only), and when the e-mail was confirmed.
-- trace_code: the code hidden in the pictures one view produced (to trace a leaked screenshot).
-- detail: what a capture event was (print screen key, print, ...).
ALTER TABLE public.share_link_visits
    ADD COLUMN IF NOT EXISTS code_hash     text,
    ADD COLUMN IF NOT EXISTS code_expires  timestamptz,
    ADD COLUMN IF NOT EXISTS code_attempts int NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS verified_at   timestamptz,
    ADD COLUMN IF NOT EXISTS trace_code    text,
    ADD COLUMN IF NOT EXISTS detail        text;
CREATE UNIQUE INDEX IF NOT EXISTS share_link_visits_trace ON public.share_link_visits (trace_code) WHERE trace_code IS NOT NULL AND action = 'view';

-- A recipient's approval, or request for changes, through a link.
CREATE TABLE IF NOT EXISTS public.share_link_decisions (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token      text NOT NULL REFERENCES public.share_links(token) ON DELETE CASCADE,
    tenant     text NOT NULL,
    case_id    text NOT NULL,
    decision   text NOT NULL CHECK (decision IN ('APPROVED','CHANGES_REQUESTED')),
    comment    text,
    doc_name   text,
    name       text,
    email      text,
    user_sub   text,
    org        text,
    ip         text,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS share_link_decisions_token ON public.share_link_decisions (token, created_at DESC);

-- Earlier versions of a case document. The documents row always holds the newest version, so every
-- list, bundle and link shows it; the copies it replaced are kept here.
CREATE TABLE IF NOT EXISTS public.document_versions (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant       text NOT NULL,
    doc_id       uuid NOT NULL,
    case_id      text NOT NULL,
    version      int  NOT NULL,
    object_key   text NOT NULL,
    parts        jsonb,
    filename     text,
    size_bytes   bigint,
    content_type text,
    uploaded_by  text,
    uploaded_at  timestamptz,
    replaced_by  text,
    replaced_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant, doc_id, version)
);
CREATE INDEX IF NOT EXISTS document_versions_key ON public.document_versions (object_key);
