-- ============================================================
-- A TPA's logins limited to one provider group (tpa_client_scope.go)
--
-- tpa_users.group_id: NULL = not limited to a group (every login before this
-- change, unchanged); set = the login sees and acts on every client in that
-- group, as the group is now and as it grows. At most one of client_id and
-- group_id is set.
-- Additive and safe to repeat. Apply BEFORE the case-api that reads the column.
-- ============================================================

ALTER TABLE public.tpa_users ADD COLUMN IF NOT EXISTS group_id uuid REFERENCES public.tpa_provider_groups(id);
CREATE INDEX IF NOT EXISTS tpa_users_group ON public.tpa_users (tenant, group_id) WHERE group_id IS NOT NULL;

ALTER TABLE public.tpa_users DROP CONSTRAINT IF EXISTS tpa_users_one_scope;
ALTER TABLE public.tpa_users ADD CONSTRAINT tpa_users_one_scope CHECK (client_id IS NULL OR group_id IS NULL);

-- A login's group must be a group of its own TPA, whatever writes the row.
CREATE OR REPLACE FUNCTION public.tpa_users_group_in_tpa() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.group_id IS NOT NULL AND NOT EXISTS (
       SELECT 1 FROM public.tpa_provider_groups g WHERE g.id = NEW.group_id AND g.tenant = NEW.tenant AND g.tpa_id = NEW.tpa_id) THEN
    RAISE EXCEPTION 'tpa_users.group_id % is not a provider group of TPA %', NEW.group_id, NEW.tpa_id;
  END IF;
  RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS tpa_users_group_in_tpa ON public.tpa_users;
CREATE TRIGGER tpa_users_group_in_tpa BEFORE INSERT OR UPDATE OF group_id, tpa_id ON public.tpa_users
  FOR EACH ROW EXECUTE FUNCTION public.tpa_users_group_in_tpa();
