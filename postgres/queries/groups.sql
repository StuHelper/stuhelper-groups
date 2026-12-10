-- name: LockModuleExclusive :exec
SELECT pg_advisory_xact_lock(7420719);

-- name: LockModuleShared :exec
SELECT pg_advisory_xact_lock_shared(7420719);

-- name: LockScopesOrdered :exec
SELECT pg_advisory_xact_lock(7420719, q.h)
FROM (SELECT DISTINCT hashtext(k) AS h FROM unnest($1::text[]) AS k ORDER BY h) AS q;

-- name: GetRecord :one
SELECT data, created_at FROM groups.records WHERE bucket = $1 AND id = $2;

-- name: PutRecord :exec
INSERT INTO groups.records(bucket, id, data, created_at, query_changed_at)
VALUES($1, $2, $3, COALESCE($4::timestamptz, clock_timestamp()), clock_timestamp())
ON CONFLICT(bucket, id) DO UPDATE SET
  data = EXCLUDED.data,
  query_changed_at = clock_timestamp();

-- name: DeleteRecord :exec
DELETE FROM groups.records WHERE bucket = $1 AND id = $2;

-- name: QueryListScoped :many
SELECT id, data, created_at
FROM groups.records
WHERE bucket = $1
  AND id COLLATE "C" > $2::text COLLATE "C"
  AND EXISTS (
    SELECT 1 FROM jsonb_to_recordset($3::jsonb) AS scope(school text, "group" text)
    WHERE (scope.school = '*' OR scope.school = data->>'school')
      AND (scope."group" = '*' OR scope."group" = id)
  )
  AND ($4::text = '' OR strpos(lower(data->>'name'), lower($4::text)) > 0 OR strpos(data->>'number', $4::text) > 0)
ORDER BY id COLLATE "C" ASC
LIMIT $5;

-- name: QueryListDesc :many
SELECT id, data, created_at
FROM groups.records
WHERE bucket = $1
  AND ($2::text = '' OR data->>'state' = $2)
  AND ($3::text = '' OR data->'command'->>'kind' = $3)
  AND (sqlc.narg('joined')::boolean IS NULL OR (data->>'joined' = 'true') = sqlc.narg('joined')::boolean)
  AND (sqlc.narg('exempt')::boolean IS NULL OR (data->>'exempt' = 'true') = sqlc.narg('exempt')::boolean)
  AND (sqlc.narg('recalled')::boolean IS NULL OR (data->>'recalled' = 'true') = sqlc.narg('recalled')::boolean)
  AND (sqlc.narg('cursor_time')::timestamptz IS NULL OR created_at < sqlc.narg('cursor_time')::timestamptz OR (created_at = sqlc.narg('cursor_time')::timestamptz AND id COLLATE "C" < $4::text COLLATE "C"))
ORDER BY created_at DESC, id COLLATE "C" DESC
LIMIT $5;

-- name: QueryListAsc :many
SELECT id, data, created_at
FROM groups.records
WHERE bucket = $1
  AND ($2::text = '' OR data->>'state' = $2)
  AND ($3::text = '' OR data->'command'->>'kind' = $3)
  AND (sqlc.narg('joined')::boolean IS NULL OR (data->>'joined' = 'true') = sqlc.narg('joined')::boolean)
  AND (sqlc.narg('exempt')::boolean IS NULL OR (data->>'exempt' = 'true') = sqlc.narg('exempt')::boolean)
  AND (sqlc.narg('recalled')::boolean IS NULL OR (data->>'recalled' = 'true') = sqlc.narg('recalled')::boolean)
  AND id COLLATE "C" > $4::text COLLATE "C"
ORDER BY id COLLATE "C" ASC
LIMIT $5;

-- name: NextGroupsRevision :one
INSERT INTO groups.revisions(source, subject, revision)
VALUES('groups', $1, 1)
ON CONFLICT(source, subject) DO UPDATE SET revision = groups.revisions.revision + 1
RETURNING revision;

-- name: GetInboxDigest :one
SELECT digest FROM groups.inbox_digests WHERE source = $1 AND id = $2;

-- name: InsertInboxDigest :exec
INSERT INTO groups.inbox_digests(source, id, digest) VALUES($1, $2, $3);

-- name: AdvanceInboxRevision :execrows
INSERT INTO groups.revisions(source, subject, revision)
VALUES($1, $2, $3)
ON CONFLICT(source, subject) DO UPDATE SET revision = EXCLUDED.revision
WHERE groups.revisions.revision < EXCLUDED.revision;

-- name: NotifyGroupsOutbox :exec
SELECT pg_notify('groups_outbox', '');

-- name: ListPendingOutbox :many
SELECT e.payload
FROM groups.outbox_events AS e
WHERE e.sent_at IS NULL
  AND e.status = 'pending'
  AND e.next_attempt_at <= clock_timestamp()
  AND NOT (e.aggregate_id = ANY(COALESCE($2::text[], ARRAY[]::text[])))
  AND NOT EXISTS (
    SELECT 1
    FROM groups.outbox_events AS prior
    WHERE prior.aggregate_id = e.aggregate_id
      AND prior.seq < e.seq
      AND (
        prior.status IN ('delivering', 'dead_letter')
        OR (prior.status = 'pending' AND prior.next_attempt_at > clock_timestamp())
      )
  )
ORDER BY (e.payload->>'subject') COLLATE "C", ((e.payload->>'revision')::bigint), (e.payload->>'id') COLLATE "C"
LIMIT $1;

-- name: ConfirmOutboxByEnvelopeID :execrows
WITH target AS (
  SELECT id, payload, aggregate_id, revision, attempts, first_failed_at, status
  FROM groups.outbox_events
  WHERE ((payload->>'id') = $1::text OR id::text = $1::text)
    AND (status <> 'delivering' OR lease_until IS NULL OR lease_until <= clock_timestamp())
  FOR UPDATE
), archived AS (
  INSERT INTO groups.outbox_dead_letter_archive(event_id, envelope_id, aggregate_id, revision, attempts, first_failed_at, confirmed_at, payload)
  SELECT id, COALESCE(payload->>'id', id::text), aggregate_id, revision, attempts, first_failed_at, $2::timestamptz, payload
  FROM target
  WHERE status = 'dead_letter'
  ON CONFLICT (event_id) DO NOTHING
)
UPDATE groups.outbox_events e
SET status = 'delivered',
    sent_at = COALESCE(e.sent_at, $2::timestamptz),
    lease_owner = NULL,
    lease_until = NULL
FROM target
WHERE e.id = target.id;

-- name: ListDeferredOutboxSubjects :many
SELECT DISTINCT aggregate_id
FROM groups.outbox_events
WHERE sent_at IS NULL
  AND (
    status = 'dead_letter'
    OR (status = 'pending' AND attempts > 0 AND next_attempt_at > $1::timestamptz)
    OR (status = 'delivering' AND lease_until IS NOT NULL AND lease_until > clock_timestamp())
  )
ORDER BY aggregate_id
LIMIT 1001;

-- name: MarkOutboxFailed :execrows
UPDATE groups.outbox_events
SET attempts = attempts + 1,
    next_attempt_at = $2::timestamptz + make_interval(secs => LEAST(3600, 5 * power(2, LEAST(attempts, 10)))::double precision),
    first_failed_at = COALESCE(first_failed_at, $2::timestamptz),
    status = CASE WHEN ($2::timestamptz - COALESCE(first_failed_at, $2::timestamptz) >= interval '24 hours') THEN 'dead_letter' ELSE 'pending' END,
    lease_owner = NULL,
    lease_until = NULL
WHERE ((payload->>'id') = $1::text OR id::text = $1::text)
  AND sent_at IS NULL
  AND (status <> 'delivering' OR lease_until IS NULL OR lease_until <= clock_timestamp());

-- name: RetryOutboxEvent :execrows
UPDATE groups.outbox_events
SET status = 'pending',
    attempts = 0,
    first_failed_at = NULL,
    next_attempt_at = $2::timestamptz,
    lease_owner = NULL,
    lease_until = NULL
WHERE ((payload->>'id') = $1::text OR id::text = $1::text)
  AND sent_at IS NULL
  AND (status <> 'delivering' OR lease_until IS NULL OR lease_until <= clock_timestamp());

-- name: NextOutboxAttemptAt :one
SELECT min(o.next_attempt_at)::timestamptz AS due
FROM groups.outbox_events o
WHERE o.sent_at IS NULL
  AND o.status = 'pending'
  AND NOT EXISTS (
    SELECT 1 FROM groups.outbox_events p
    WHERE p.sent_at IS NULL
      AND p.aggregate_id = o.aggregate_id
      AND p.seq < o.seq
  );

-- name: PruneDeliveredOutbox :one
SELECT groups.prune_delivered_outbox($1::timestamptz, $2::integer)::bigint AS pruned;

-- name: CountPendingActions :one
SELECT count(*)::bigint
FROM (
  SELECT 1 FROM groups.records
  WHERE bucket = $1 AND data->>'state' IN ('pending', 'executing', 'unknown')
  LIMIT 1000
) AS q;

-- name: GetGroupCounts :many
SELECT
  item.id::text AS id,
  count(*) FILTER (WHERE r.bucket = item.id || '/members' AND r.data->>'joined' = 'true')::bigint AS members,
  count(*) FILTER (
    WHERE (r.bucket = item.id || '/members' AND r.data->>'state' IN ('requested', 'awaiting_verification', 'grace', 'extended', 'removal_pending'))
       OR (r.bucket = item.id || '/actions' AND r.data->>'state' IN ('pending', 'executing', 'unknown'))
  )::bigint AS pending
FROM unnest($1::text[]) AS item(id)
LEFT JOIN groups.records r ON r.bucket IN (item.id || '/members', item.id || '/actions')
GROUP BY item.id;

-- name: HasPendingAdmissionKick :one
SELECT EXISTS (
  SELECT 1 FROM groups.records
  WHERE bucket = $1
    AND data->>'state' IN ('pending', 'executing', 'unknown')
    AND data->>'capability' = 'admission'
    AND data->'command'->>'kind' = 'kick'
    AND data->'command'->>'target' = $2::text
)::boolean AS pending;

-- name: ListOwnerGroupRecords :many
SELECT c.id, c.data AS config_data, m.data AS member_data
FROM groups.records m
JOIN groups.records c ON c.bucket = 'config' AND c.id = left(m.bucket, length(m.bucket) - 8)
WHERE right(m.bucket, 8) = '/members'
  AND m.id = $1
  AND m.data->>'owner' = $1::text
  AND m.data->>'state' <> 'removed'
  AND ($4::boolean OR m.data->>'joined' = 'true')
  AND c.id COLLATE "C" > $2::text COLLATE "C"
ORDER BY c.id COLLATE "C"
LIMIT $3;

-- name: GetDirectoryVersion :one
SELECT
  (SELECT revision FROM groups.directory_state WHERE singleton)::bigint AS revision,
  count(*) FILTER (
    WHERE right(bucket, 10) = '/blacklist'
      AND id = $1
      AND (data->>'permanent' = 'true' OR (data->>'until')::timestamptz > $2::timestamptz)
  )::bigint AS active_blocks
FROM groups.records
WHERE right(bucket, 10) = '/blacklist' AND id = $1;

-- name: CheckRuntimePrivs :one
SELECT (
  NOT r.rolsuper
  AND NOT r.rolcreatedb
  AND NOT r.rolcreaterole
  AND has_schema_privilege(current_user, 'groups', 'USAGE')
  AND NOT has_schema_privilege(current_user, 'groups', 'CREATE')
  AND has_table_privilege(current_user, 'groups.records', 'SELECT')
  AND has_table_privilege(current_user, 'groups.records', 'INSERT')
  AND has_table_privilege(current_user, 'groups.records', 'UPDATE')
  AND has_table_privilege(current_user, 'groups.records', 'DELETE')
  AND has_table_privilege(current_user, 'groups.revisions', 'SELECT')
  AND has_table_privilege(current_user, 'groups.revisions', 'INSERT')
  AND has_table_privilege(current_user, 'groups.revisions', 'UPDATE')
  AND has_table_privilege(current_user, 'groups.inbox_digests', 'SELECT')
  AND has_table_privilege(current_user, 'groups.inbox_digests', 'INSERT')
  AND has_table_privilege(current_user, 'groups.directory_state', 'SELECT')
  AND has_table_privilege(current_user, 'groups.outbox_dead_letter_archive', 'SELECT')
  AND has_table_privilege(current_user, 'groups.outbox_dead_letter_archive', 'INSERT')
  AND NOT has_table_privilege(current_user, 'groups.outbox_dead_letter_archive', 'UPDATE,DELETE,TRUNCATE')
  AND has_table_privilege(current_user, 'groups.outbox_events', 'SELECT')
  AND has_table_privilege(current_user, 'groups.outbox_events', 'INSERT')
  AND has_table_privilege(current_user, 'groups.outbox_events', 'UPDATE')
  AND NOT has_table_privilege(current_user, 'groups.outbox_events', 'DELETE,TRUNCATE')
  AND has_table_privilege(current_user, 'groups.inbox_receipts', 'SELECT')
  AND has_table_privilege(current_user, 'groups.inbox_receipts', 'INSERT')
  AND NOT has_table_privilege(current_user, 'groups.inbox_receipts', 'UPDATE,DELETE,TRUNCATE')
  AND has_table_privilege(current_user, 'groups.inbox_revisions', 'SELECT')
  AND has_table_privilege(current_user, 'groups.inbox_revisions', 'INSERT')
  AND has_table_privilege(current_user, 'groups.inbox_revisions', 'UPDATE')
  AND NOT has_table_privilege(current_user, 'groups.inbox_revisions', 'DELETE,TRUNCATE')
  AND has_function_privilege(current_user, 'groups.prune_delivered_outbox(timestamptz, integer)', 'EXECUTE')
)::boolean AS allowed
FROM pg_catalog.pg_roles r
WHERE r.rolname = current_user;

-- name: ListDirectoryStudentSchools :many
SELECT DISTINCT (c.data->>'school')::text AS school
FROM groups.records c
WHERE c.bucket = 'config'
  AND c.data->>'discoverable' = 'true'
  AND ($2::text = '' OR c.data->>'school' = $2)
  AND ($3::text = '' OR COALESCE(c.data->>'category', '') = $3)
  AND c.id COLLATE "C" > $4::text COLLATE "C"
  AND NOT EXISTS (
    SELECT 1 FROM groups.records b
    WHERE b.bucket = c.id || '/blacklist'
      AND b.id = $1
      AND (b.data->>'permanent' = 'true' OR (b.data->>'until')::timestamptz > $5::timestamptz)
  )
  AND c.data->>'require_student' = 'true'
ORDER BY school
LIMIT $6;

-- name: ListDirectoryGroups :many
SELECT c.id, c.data AS config_data, m.data AS member_data
FROM groups.records c
LEFT JOIN groups.records m
  ON m.bucket = c.id || '/members'
  AND m.id = $1
  AND m.data->>'owner' = $1::text
  AND m.data->>'state' <> 'removed'
WHERE c.bucket = 'config'
  AND c.data->>'discoverable' = 'true'
  AND ($2::text = '' OR c.data->>'school' = $2)
  AND ($3::text = '' OR COALESCE(c.data->>'category', '') = $3)
  AND c.id COLLATE "C" > $4::text COLLATE "C"
  AND NOT EXISTS (
    SELECT 1 FROM groups.records b
    WHERE b.bucket = c.id || '/blacklist'
      AND b.id = $1
      AND (b.data->>'permanent' = 'true' OR (b.data->>'until')::timestamptz > $5::timestamptz)
  )
  AND (c.data->>'require_student' IS DISTINCT FROM 'true' OR c.data->>'school' = ANY($6::text[]))
ORDER BY c.id COLLATE "C"
LIMIT $7;

-- name: ReadAccountRecords :many
SELECT
  ('groups:' || r.query_id::text)::text AS id,
  COALESCE(NULLIF(c.data->>'school', ''), '*')::text AS school,
  split_part(r.bucket, '/', 1)::text AS grp,
  r.query_changed_at AS changed,
  (CASE split_part(r.bucket, '/', 2)
    WHEN 'blacklist' THEN COALESCE((r.data->>'permanent')::boolean, false) OR COALESCE((r.data->>'until')::timestamptz > now(), false)
    WHEN 'watch' THEN COALESCE((r.data->>'enabled')::boolean, false)
    ELSE COALESCE(r.data->>'state', '') <> 'removed'
  END)::boolean AS current,
  jsonb_strip_nulls(jsonb_build_object(
    'kind', split_part(r.bucket, '/', 2),
    'state', r.data->>'state',
    'joined', r.data->>'joined',
    'deadline', r.data->>'deadline',
    'enabled', r.data->>'enabled',
    'exempt', r.data->>'exempt',
    'extended', r.data->>'extended',
    'count', r.data->>'count',
    'until', r.data->>'until',
    'permanent', r.data->>'permanent',
    'action', COALESCE(r.data->'command'->>'kind', r.data->>'action'),
    'result', r.data->>'result'
  ))::jsonb AS fields
FROM groups.records r
LEFT JOIN groups.records c ON c.bucket = 'config' AND c.id = split_part(r.bucket, '/', 1)
WHERE (c.id IS NOT NULL OR r.bucket IN ('*/blacklist', '*/audit'))
  AND (
    (split_part(r.bucket, '/', 2) IN ('members', 'blacklist', 'warnings', 'watch') AND r.id = $1)
    OR (split_part(r.bucket, '/', 2) = 'actions' AND r.data->'command'->>'target' = $1::text)
    OR (split_part(r.bucket, '/', 2) = 'audit' AND (r.data->>'target' = $1::text OR r.data->>'actor' = $1::text))
    OR (split_part(r.bucket, '/', 2) IN ('actions', 'audit') AND r.data->'actor'->>'issuer' = $7::text AND r.data->'actor'->>'subject' = $8::text)
  )
  AND ('groups:' || r.query_id::text) COLLATE "C" > $2::text COLLATE "C"
  AND EXISTS (
    SELECT 1 FROM jsonb_array_elements($3::jsonb) s
    WHERE (s->>'school' = '*' OR s->>'school' = COALESCE(NULLIF(c.data->>'school', ''), '*'))
      AND (s->>'group' = '*' OR s->>'group' = split_part(r.bucket, '/', 1))
  )
  AND $4::text = 'groups'
  AND $1::text <> ''
  AND $6::jsonb IS NOT NULL
ORDER BY ('groups:' || r.query_id::text) COLLATE "C"
LIMIT $5;
