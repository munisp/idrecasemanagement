-- eligibility_override_requests: an Admin's override of an INELIGIBLE result to ELIGIBLE, waiting for the Attorney's
-- (Legal) and the PM's (Operations) approval. Client feedback 2026-12-19 #1; feature override_approval
-- (services/case-api-go/cmd/server/eligibility_override.go). Idempotent.
CREATE TABLE IF NOT EXISTS public.eligibility_override_requests (
  id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant           text NOT NULL,
  case_id          text NOT NULL,
  requested_by_sub text NOT NULL,
  requested_by     text NOT NULL,
  reason           text NOT NULL,
  notes            text,
  input            jsonb NOT NULL,
  computed_reason  text,
  computed_reasons text[],
  legal_sub        text, legal_by text, legal_at timestamptz,
  ops_sub          text, ops_by   text, ops_at   timestamptz,
  decision         text NOT NULL DEFAULT 'PENDING' CHECK (decision IN ('PENDING', 'APPROVED', 'DECLINED')),
  declined_by      text, declined_reason text,
  review_id        text,
  created_at       timestamptz NOT NULL DEFAULT now(),
  decided_at       timestamptz,
  CHECK (legal_sub IS NULL OR ops_sub IS NULL OR legal_sub <> ops_sub),
  CHECK (legal_sub IS NULL OR legal_sub <> requested_by_sub),
  CHECK (ops_sub IS NULL OR ops_sub <> requested_by_sub)
);
CREATE INDEX IF NOT EXISTS eligibility_override_requests_case ON public.eligibility_override_requests (tenant, case_id, created_at DESC);
-- One waiting request per case.
CREATE UNIQUE INDEX IF NOT EXISTS eligibility_override_requests_one_pending ON public.eligibility_override_requests (tenant, case_id) WHERE decision = 'PENDING';
-- Owned by whoever owns the platform's tables (as decision_reports.sql), so that deployment's case-api can use it.
DO $own$
DECLARE app text;
BEGIN
  SELECT tableowner INTO app FROM pg_tables WHERE schemaname = 'public' AND tablename = 'invoices';
  IF app IS NOT NULL THEN
    EXECUTE format('ALTER TABLE public.eligibility_override_requests OWNER TO %I', app);
  END IF;
END
$own$;
