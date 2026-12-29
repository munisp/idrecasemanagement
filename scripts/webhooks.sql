-- ============================================================
-- Partner webhooks (webhooks.go)
--
-- A TPA or health plan registers an https address; when something happens on its disputes the case-api POSTs a
-- small signed JSON event there (ids only, no patient details) and retries until the partner answers 2xx.
--   org_webhooks        the addresses, the events each wants, its signing secret
--   webhook_deliveries  one row per event per webhook: what was sent, attempts, the last answer
--   webhook_watch       what the watcher last saw of a dispute (status, stage), so it can tell a change
--   webhook_cursors     how far the watcher has read (cases updated, invoices issued, letters sent)
-- Additive and safe to repeat. Apply BEFORE the case-api that reads it.
-- ============================================================

CREATE TABLE IF NOT EXISTS public.org_webhooks (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant          text NOT NULL,
  org             text NOT NULL,                    -- 'tpa:<id>' | 'plan:<id>'
  url             text NOT NULL,
  events          text[] NOT NULL DEFAULT '{}',     -- empty = every event
  description     text NOT NULL DEFAULT '',
  secret          text NOT NULL,                    -- the HMAC key; shown to the partner once
  active          boolean NOT NULL DEFAULT true,
  disabled_reason text NOT NULL DEFAULT '',
  failing_since   timestamptz,
  last_success_at timestamptz,
  created_by      text NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS org_webhooks_org ON public.org_webhooks (tenant, org);

CREATE TABLE IF NOT EXISTS public.webhook_deliveries (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant       text NOT NULL,
  webhook_id   uuid NOT NULL REFERENCES public.org_webhooks(id) ON DELETE CASCADE,
  event_id     text NOT NULL,
  event_type   text NOT NULL,
  payload      jsonb NOT NULL,
  status       text NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'DELIVERED', 'FAILED')),
  attempts     int NOT NULL DEFAULT 0,
  next_at      timestamptz NOT NULL DEFAULT now(),
  last_status  int,
  last_error   text NOT NULL DEFAULT '',
  delivered_at timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now(),
  UNIQUE (webhook_id, event_id)
);
CREATE INDEX IF NOT EXISTS webhook_deliveries_due ON public.webhook_deliveries (next_at) WHERE status = 'PENDING';
CREATE INDEX IF NOT EXISTS webhook_deliveries_hook ON public.webhook_deliveries (webhook_id, created_at DESC);

CREATE TABLE IF NOT EXISTS public.webhook_watch (
  tenant   text NOT NULL,
  case_id  text NOT NULL,
  status   text NOT NULL DEFAULT '',
  stage    text NOT NULL DEFAULT '',
  seen_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant, case_id)
);

CREATE TABLE IF NOT EXISTS public.webhook_cursors (
  tenant text NOT NULL,
  name   text NOT NULL,
  at     timestamptz NOT NULL,
  PRIMARY KEY (tenant, name)
);
