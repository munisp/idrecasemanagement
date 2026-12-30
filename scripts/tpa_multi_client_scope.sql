-- ============================================================
-- A TPA's logins limited to several chosen clients (tpa_client_scope.go)
--
-- tpa_users.client_ids: NULL = not limited to a list (every login before this
-- change, unchanged); set = the login sees and acts on exactly these clients
-- of its own TPA, two or more (one client stays in client_id). At most one of
-- client_id, group_id and client_ids is set.
-- Additive and safe to repeat. Apply BEFORE the case-api that reads the column.
-- ============================================================

ALTER TABLE public.tpa_users ADD COLUMN IF NOT EXISTS client_ids uuid[];

ALTER TABLE public.tpa_users DROP CONSTRAINT IF EXISTS tpa_users_one_scope;
ALTER TABLE public.tpa_users ADD CONSTRAINT tpa_users_one_scope CHECK (num_nonnulls(client_id, group_id, client_ids) <= 1);

ALTER TABLE public.tpa_users DROP CONSTRAINT IF EXISTS tpa_users_client_ids_two;
ALTER TABLE public.tpa_users ADD CONSTRAINT tpa_users_client_ids_two CHECK (client_ids IS NULL OR cardinality(client_ids) >= 2);

-- Every client in the list must be a client of the login's own TPA, whatever writes the row.
CREATE OR REPLACE FUNCTION public.tpa_users_clients_in_tpa() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.client_ids IS NOT NULL AND EXISTS (
       SELECT 1 FROM unnest(NEW.client_ids) AS x(id)
       WHERE NOT EXISTS (SELECT 1 FROM public.tpa_clients c WHERE c.id = x.id AND c.tenant = NEW.tenant AND c.tpa_id = NEW.tpa_id)) THEN
    RAISE EXCEPTION 'tpa_users.client_ids has a client that is not one of TPA %', NEW.tpa_id;
  END IF;
  RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS tpa_users_clients_in_tpa ON public.tpa_users;
CREATE TRIGGER tpa_users_clients_in_tpa BEFORE INSERT OR UPDATE OF client_ids, tpa_id ON public.tpa_users
  FOR EACH ROW EXECUTE FUNCTION public.tpa_users_clients_in_tpa();
