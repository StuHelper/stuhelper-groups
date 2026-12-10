package groups_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-platform/outbox"
)

func readPendingOutbox(t *testing.T, f *fixture, limit int, excludeSubjects []string) []g.Event {
	t.Helper()
	if excludeSubjects == nil {
		excludeSubjects = []string{}
	}
	rows, err := f.pool.Query(ctx, `SELECT e.payload
		FROM groups.outbox_events AS e
		WHERE e.sent_at IS NULL
		  AND e.status = 'pending'
		  AND e.next_attempt_at <= clock_timestamp()
		  AND NOT (e.aggregate_id = ANY($2::text[]))
		  AND NOT EXISTS (
		    SELECT 1 FROM groups.outbox_events AS prior
		    WHERE prior.aggregate_id = e.aggregate_id
		      AND prior.seq < e.seq
		      AND (prior.status IN ('delivering', 'dead_letter')
		        OR (prior.status = 'pending' AND prior.next_attempt_at > clock_timestamp()))
		  )
		ORDER BY e.seq
		LIMIT $1`, limit, excludeSubjects)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []g.Event{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var ev g.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func confirmOutboxByEnvelopeID(t *testing.T, f *fixture, envelopeID string, at time.Time) {
	t.Helper()
	if at.IsZero() {
		at = f.now
	}
	tag, err := f.pool.Exec(ctx, `WITH target AS (
		SELECT id, payload, aggregate_id, revision, attempts, first_failed_at, status
		FROM groups.outbox_events
		WHERE (payload->>'id') = $1::text OR id::text = $1::text
		FOR UPDATE
	), archived AS (
		INSERT INTO groups.outbox_dead_letter_archive(event_id, envelope_id, aggregate_id, revision, attempts, first_failed_at, confirmed_at, payload)
		SELECT id, COALESCE(payload->>'id', id::text), aggregate_id, revision, attempts, first_failed_at, $2::timestamptz, payload
		FROM target WHERE status = 'dead_letter'
		ON CONFLICT (event_id) DO NOTHING
	)
	UPDATE groups.outbox_events e
	SET status = 'delivered', sent_at = COALESCE(e.sent_at, $2::timestamptz), lease_owner = NULL, lease_until = NULL
	FROM target WHERE e.id = target.id`, envelopeID, at.UTC())
	if err != nil || tag.RowsAffected() == 0 {
		t.Fatalf("confirmOutboxByEnvelopeID(%s): rows=%d err=%v", envelopeID, tag.RowsAffected(), err)
	}
}

func relayOneBatch(t *testing.T, f *fixture, limit int) []g.Event {
	t.Helper()
	oq, err := f.r.OutboxQueue()
	if err != nil {
		t.Fatal(err)
	}
	var out []g.Event
	_, err = oq.RelayBatch(ctx, f.pool, limit, func(_ context.Context, ev outbox.Event) error {
		var ge g.Event
		if err := json.Unmarshal(ev.Payload, &ge); err != nil {
			return err
		}
		out = append(out, ge)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
