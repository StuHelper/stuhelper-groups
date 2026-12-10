-- +goose Up
CREATE TABLE IF NOT EXISTS groups.outbox_events (
  seq bigint GENERATED ALWAYS AS IDENTITY UNIQUE NOT NULL,
  id uuid PRIMARY KEY DEFAULT pg_catalog.uuidv7(),
  topic text NOT NULL,
  aggregate_id text NOT NULL,
  revision bigint NOT NULL CHECK (revision > 0),
  payload jsonb NOT NULL,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivering', 'delivered', 'dead_letter')),
  attempts integer NOT NULL DEFAULT 0,
  first_failed_at timestamptz,
  next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  lease_owner text,
  lease_until timestamptz,
  sent_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS outbox_ready
  ON groups.outbox_events(next_attempt_at, seq)
  WHERE status IN ('pending', 'delivering');
CREATE INDEX IF NOT EXISTS outbox_aggregate_order
  ON groups.outbox_events(aggregate_id, seq)
  WHERE status IN ('pending', 'delivering', 'dead_letter');
CREATE INDEX IF NOT EXISTS groups_outbox_events_dead_letter
  ON groups.outbox_events(created_at, seq)
  WHERE status = 'dead_letter';
CREATE INDEX IF NOT EXISTS groups_outbox_events_delivered_sent_at
  ON groups.outbox_events(sent_at, seq)
  WHERE status = 'delivered' AND sent_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS groups_outbox_events_delivery_pending
  ON groups.outbox_events((payload->>'subject') COLLATE "C", ((payload->>'revision')::bigint), (payload->>'id') COLLATE "C")
  WHERE sent_at IS NULL AND status IN ('pending', 'delivering');

CREATE TABLE IF NOT EXISTS groups.inbox_receipts (
  event_id uuid PRIMARY KEY,
  aggregate_key text NOT NULL,
  revision bigint NOT NULL CHECK (revision > 0),
  recorded_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS groups.inbox_revisions (
  aggregate_key text PRIMARY KEY,
  revision bigint NOT NULL CHECK (revision > 0)
);

CREATE TABLE IF NOT EXISTS groups.outbox_dead_letter_archive (
  event_id uuid PRIMARY KEY,
  envelope_id text NOT NULL,
  aggregate_id text NOT NULL,
  revision bigint NOT NULL CHECK (revision > 0),
  attempts integer NOT NULL DEFAULT 0,
  first_failed_at timestamptz,
  confirmed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  payload jsonb NOT NULL
);

-- +goose StatementBegin
DO $$ BEGIN
  IF to_regclass('groups.outbox') IS NOT NULL THEN
    INSERT INTO groups.outbox_dead_letter_archive(event_id, envelope_id, aggregate_id, revision, attempts, first_failed_at, confirmed_at, payload)
    SELECT
      pg_catalog.uuidv7(),
      o.id,
      o.subject,
      GREATEST(COALESCE((o.envelope->>'revision')::bigint, 1), 1),
      GREATEST(o.attempts, 0),
      o.first_failed_at,
      o.sent_at,
      o.envelope
    FROM groups.outbox o
    WHERE o.held AND o.sent_at IS NOT NULL
    ORDER BY o.sequence ASC;

    INSERT INTO groups.outbox_events(topic, aggregate_id, revision, payload, status, attempts, next_attempt_at, first_failed_at, created_at, sent_at)
    SELECT
      COALESCE(NULLIF(o.envelope->>'type', ''), 'groups.event'),
      o.subject,
      GREATEST(COALESCE((o.envelope->>'revision')::bigint, 1), 1),
      o.envelope,
      CASE
        WHEN o.sent_at IS NOT NULL THEN 'delivered'
        WHEN o.held THEN 'dead_letter'
        ELSE 'pending'
      END,
      GREATEST(o.attempts, 0),
      o.next_attempt,
      o.first_failed_at,
      o.created_at,
      o.sent_at
    FROM groups.outbox o
    WHERE o.sent_at IS NULL
    ORDER BY o.sequence ASC;
    DROP TABLE groups.outbox;
  END IF;

  IF to_regclass('groups.inbox') IS NOT NULL THEN
    INSERT INTO groups.inbox_digests(source, id, digest)
    SELECT source, id, digest FROM groups.inbox
    ON CONFLICT(source, id) DO NOTHING;
    DROP TABLE groups.inbox;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION groups.prune_delivered_outbox(p_before timestamptz, p_limit integer)
RETURNS bigint
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
  WITH doomed AS (
    SELECT id
    FROM groups.outbox_events
    WHERE status = 'delivered'
      AND sent_at IS NOT NULL
      AND sent_at <= p_before
    ORDER BY sent_at, seq
    LIMIT LEAST(GREATEST(p_limit, 0), 1000)
    FOR UPDATE SKIP LOCKED
  ),
  deleted AS (
    DELETE FROM groups.outbox_events e
    USING doomed
    WHERE e.id = doomed.id
    RETURNING 1
  )
  SELECT count(*)::bigint FROM deleted;
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION groups.prune_delivered_outbox(timestamptz, integer) FROM PUBLIC;
REVOKE ALL ON ALL TABLES IN SCHEMA groups FROM PUBLIC;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA groups FROM PUBLIC;
