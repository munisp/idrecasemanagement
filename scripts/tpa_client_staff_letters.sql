-- ============================================================
-- A staff authorization letter per client (2026-12-30; tpa_staff_letter.go)
--
-- tpa_staff_letters.client_id: NULL = the TPA's own letter (every letter before
-- this change, unchanged); set = the letter for disputes the TPA files for that
-- client, which takes the place of the TPA's own on them. One current letter
-- for the TPA, and one per client; a replaced one stays as history.
-- Additive and safe to repeat. Apply BEFORE the case-api that reads the column.
-- ============================================================
ALTER TABLE public.tpa_staff_letters ADD COLUMN IF NOT EXISTS client_id uuid REFERENCES public.tpa_clients(id);

DROP INDEX IF EXISTS public.tpa_staff_letters_current;
CREATE UNIQUE INDEX IF NOT EXISTS tpa_staff_letters_current_tpa ON public.tpa_staff_letters (tenant, tpa_id)
  WHERE ended_at IS NULL AND client_id IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS tpa_staff_letters_current_client ON public.tpa_staff_letters (tenant, tpa_id, client_id)
  WHERE ended_at IS NULL AND client_id IS NOT NULL;

-- A client's letter must be for a client of the same TPA, whatever writes the row.
CREATE OR REPLACE FUNCTION public.tpa_staff_letters_client_in_tpa() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.client_id IS NOT NULL AND NOT EXISTS (
       SELECT 1 FROM public.tpa_clients c WHERE c.id = NEW.client_id AND c.tenant = NEW.tenant AND c.tpa_id = NEW.tpa_id) THEN
    RAISE EXCEPTION 'tpa_staff_letters.client_id % is not a client of TPA %', NEW.client_id, NEW.tpa_id;
  END IF;
  RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS tpa_staff_letters_client_in_tpa ON public.tpa_staff_letters;
CREATE TRIGGER tpa_staff_letters_client_in_tpa BEFORE INSERT OR UPDATE OF client_id, tpa_id ON public.tpa_staff_letters
  FOR EACH ROW EXECUTE FUNCTION public.tpa_staff_letters_client_in_tpa();
