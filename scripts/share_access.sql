-- Document sharing controls for secure links (TPAs and health plans, Dec 2026).
-- Additive and safe to re-run. Every existing link keeps today's behaviour:
-- access 'public', download allowed, no watermark, not revoked.
--
-- access:       public      -- anyone holding the link
--               identified  -- anyone who gives their name and e-mail first (recorded)
--               restricted  -- only signed-in office staff, and signed-in users of the
--                              TPAs / health plans named in share_link_orgs
-- can_view / can_download: for public and identified links. Restricted links take
--               them per organization from share_link_orgs (staff may always do both).
-- watermark:    stamp who it was shared with, the case number and the date on every copy.
ALTER TABLE public.share_links
    ADD COLUMN IF NOT EXISTS id           uuid NOT NULL DEFAULT gen_random_uuid(),
    ADD COLUMN IF NOT EXISTS access       text NOT NULL DEFAULT 'public',
    ADD COLUMN IF NOT EXISTS can_view     boolean NOT NULL DEFAULT true,
    ADD COLUMN IF NOT EXISTS can_download boolean NOT NULL DEFAULT true,
    ADD COLUMN IF NOT EXISTS watermark    boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS label        text,
    ADD COLUMN IF NOT EXISTS revoked_at   timestamptz,
    ADD COLUMN IF NOT EXISTS revoked_by   text,
    ADD COLUMN IF NOT EXISTS views        int NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX IF NOT EXISTS share_links_id ON public.share_links (id);
CREATE INDEX IF NOT EXISTS share_links_case ON public.share_links (tenant, case_id, created_at DESC);
DO $$ BEGIN
    ALTER TABLE public.share_links ADD CONSTRAINT share_links_access_chk
        CHECK (access IN ('public','identified','restricted'));
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

-- Who may use a restricted link: an organization on the case, with its own view / download rights.
CREATE TABLE IF NOT EXISTS public.share_link_orgs (
    token        text NOT NULL REFERENCES public.share_links(token) ON DELETE CASCADE,
    org_kind     text NOT NULL CHECK (org_kind IN ('tpa','plan')),
    org_id       uuid NOT NULL,
    org_name     text NOT NULL DEFAULT '',
    can_view     boolean NOT NULL DEFAULT true,
    can_download boolean NOT NULL DEFAULT false,
    PRIMARY KEY (token, org_kind, org_id)
);

-- Everyone who opened a link: the name and e-mail an identified link asked for, or the signed-in account.
CREATE TABLE IF NOT EXISTS public.share_link_visits (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token      text NOT NULL REFERENCES public.share_links(token) ON DELETE CASCADE,
    tenant     text NOT NULL,
    case_id    text NOT NULL,
    action     text NOT NULL,          -- identify | view | download
    name       text,
    email      text,
    user_sub   text,
    org        text,                   -- tpa:<id> | plan:<id> | staff
    ip         text,
    user_agent text,
    created_at timestamptz NOT NULL DEFAULT now()
);
-- An identified visitor's cookie holds <visit id>.<secret>; only the secret's sha256 is kept.
ALTER TABLE public.share_link_visits ADD COLUMN IF NOT EXISTS secret_hash text;
CREATE INDEX IF NOT EXISTS share_link_visits_token ON public.share_link_visits (token, created_at DESC);
