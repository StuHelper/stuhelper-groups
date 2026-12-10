package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-platform/migrate"
	"github.com/StuHelper/stuhelper-platform/outbox"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func openGroupsTestPool(t *testing.T, prefix string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("STUHELPER_GROUPS_TEST_DSN")
	if dsn == "" {
		t.Fatal("isolated PostgreSQL required")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		_, _ = admin.Exec(ctx, `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Close()
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		_, _ = admin.Exec(ctx, `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Close()
	})
	return pool
}

func TestGroupsGooseMigrationUpgradeAndTamperRejection(t *testing.T) {
	ctx := context.Background()
	pool := openGroupsTestPool(t, "grp_mig")

	legacyDDL, err := os.ReadFile("testdata/legacy_v0140_schema.ddl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(legacyDDL)); err != nil {
		t.Fatalf("apply legacy DDL: %v", err)
	}
	// Seed business config row, legacy confirmed dead-letter row, pending successor, and legacy inbox row.
	if _, err := pool.Exec(ctx, `
INSERT INTO groups.records(bucket, id, data) VALUES('config', 'legacy-g-1', '{"id":"legacy-g-1","school":"school-a","discoverable":true}'::jsonb);
INSERT INTO groups.inbox(source, id, digest) VALUES('verification', 'legacy-evt-1', 'abc123');
INSERT INTO groups.outbox(id, source, subject, envelope, created_at, sent_at, attempts, held, first_failed_at)
VALUES('legacy-held-confirmed', 'groups', 'g-1', '{"id":"legacy-held-confirmed","type":"groups.member.changed","subject":"g-1","revision":2}'::jsonb, now() - interval '26 hours', now() - interval '1 hour', 5, true, now() - interval '25 hours');
INSERT INTO groups.outbox(id, source, subject, envelope, created_at)
VALUES('legacy-out-1', 'groups', 'g-1', '{"id":"legacy-out-1","type":"groups.member.changed","subject":"g-1","revision":3}'::jsonb, now());
`); err != nil {
		t.Fatal(err)
	}

	repo := &Repository{Pool: pool}
	for range 2 {
		if err := repo.Migrate(ctx); err != nil {
			t.Fatalf("Migrate failed: %v", err)
		}
	}

	var legacySchool string
	if err := pool.QueryRow(ctx, `SELECT data->>'school' FROM groups.records WHERE bucket='config' AND id='legacy-g-1'`).Scan(&legacySchool); err != nil || legacySchool != "school-a" {
		t.Fatalf("legacy business record did not survive upgrade: school=%q err=%v", legacySchool, err)
	}
	var archivedHeld, heldInQueue int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM groups.outbox_dead_letter_archive WHERE envelope_id='legacy-held-confirmed' AND aggregate_id='g-1' AND revision=2 AND attempts=5`).Scan(&archivedHeld); err != nil || archivedHeld != 1 {
		t.Fatalf("expected legacy confirmed dead-letter archived, got %d err=%v", archivedHeld, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM groups.outbox_events WHERE payload->>'id'='legacy-held-confirmed'`).Scan(&heldInQueue); err != nil || heldInQueue != 0 {
		t.Fatalf("confirmed dead-letter must not re-enter pending queue, got %d err=%v", heldInQueue, err)
	}
	var migratedOutbox, migratedInbox int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM groups.outbox_events WHERE payload->>'id'='legacy-out-1' AND revision=3`).Scan(&migratedOutbox); err != nil || migratedOutbox != 1 {
		t.Fatalf("expected migrated outbox row, got %d err=%v", migratedOutbox, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM groups.inbox_digests WHERE source='verification' AND id='legacy-evt-1'`).Scan(&migratedInbox); err != nil || migratedInbox != 1 {
		t.Fatalf("expected migrated inbox digest, got %d err=%v", migratedInbox, err)
	}
	// Successor revision 3 on g-1 must be immediately deliverable after confirmed dead-letter revision 2 was archived.
	q, err := repo.OutboxQueue()
	if err != nil {
		t.Fatal(err)
	}
	var deliveredRev int64
	if n, err := q.RelayBatch(ctx, pool, 1, func(_ context.Context, ev outbox.Event) error {
		deliveredRev = ev.Revision
		return nil
	}); err != nil || n != 1 || deliveredRev != 3 {
		t.Fatalf("expected successor revision 3 delivered, got n=%d rev=%d err=%v", n, deliveredRev, err)
	}

	// Real SQL file-byte tamper rejection via fstest.MapFS.
	tamperedFS := fstest.MapFS{}
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("migrations", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if entry.Name() == "00001_initial_schema.sql" {
			raw = append(raw, []byte("\n-- tampered\n")...)
		}
		tamperedFS["migrations/"+entry.Name()] = &fstest.MapFile{Data: raw}
	}
	if err := migrate.Up(ctx, pool, migrate.Options{
		Schema: "groups",
		FS:     tamperedFS,
		Dir:    "migrations",
	}); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch after SQL file tamper, got %v", err)
	}
}

func TestGroupsOutboxLeaseTakeoverDeadLetterAndAggregateOrder(t *testing.T) {
	ctx := context.Background()
	pool := openGroupsTestPool(t, "grp_outbox")
	repo := &Repository{Pool: pool}
	if err := repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	q, err := repo.OutboxQueue()
	if err != nil {
		t.Fatal(err)
	}
	q.LeaseDuration = 2 * time.Second

	var id1, id2 string
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var e error
		id1, e = q.Enqueue(ctx, tx, outbox.Event{
			Topic:       "groups.member.changed",
			AggregateID: "g-1",
			Revision:    1,
			Payload:     json.RawMessage(`{"id":"e1","source":"groups","subject":"g-1","revision":1}`),
		})
		if e != nil {
			return e
		}
		id2, e = q.Enqueue(ctx, tx, outbox.Event{
			Topic:       "groups.member.changed",
			AggregateID: "g-1",
			Revision:    2,
			Payload:     json.RawMessage(`{"id":"e2","source":"groups","subject":"g-1","revision":2}`),
		})
		return e
	})
	if err != nil || id1 == "" || id2 == "" {
		t.Fatalf("Enqueue failed: %q %q %v", id1, id2, err)
	}

	// Active lease on rev 1 must block compatibility PendingOutbox from returning rev 2 AND block ConfirmOutbox, Failed, and Retry on rev 1.
	if _, err := pool.Exec(ctx, `UPDATE groups.outbox_events SET status='delivering', lease_owner='worker-a', lease_until=clock_timestamp() + interval '30 seconds' WHERE id=$1`, id1); err != nil {
		t.Fatal(err)
	}
	pending, err := repo.PendingOutbox(ctx, 10, nil)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected rev 2 blocked behind active lease on rev 1, got %+v err=%v", pending, err)
	}
	if err := repo.ConfirmOutbox(ctx, "e1"); err == nil {
		t.Fatal("ConfirmOutbox unexpectedly cleared active lease")
	}
	if err := repo.Failed(ctx, "e1", time.Now().UTC()); !errors.Is(err, g.ErrConflict) {
		t.Fatalf("Failed unexpectedly modified active lease: %v", err)
	}
	if err := repo.Retry(ctx, "e1", time.Now().UTC()); !errors.Is(err, g.ErrConflict) {
		t.Fatalf("Retry unexpectedly cleared active lease: %v", err)
	}
	// A second worker calling RelayBatch while worker-a holds the active lease must claim 0 rows (no parallel duplicate delivery).
	q2, err := repo.OutboxQueue()
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := q2.RelayBatch(ctx, pool, 10, func(context.Context, outbox.Event) error { return nil }); err != nil || claimed != 0 {
		t.Fatalf("expected 0 claims while worker-a holds live lease after Retry attempt, got claimed=%d err=%v", claimed, err)
	}

	// Expired delivering head must ALSO remain excluded from non-claiming PendingOutbox (leaving takeover solely to RelayBatch).
	if _, err := pool.Exec(ctx, `UPDATE groups.outbox_events SET lease_until=clock_timestamp() - interval '5 seconds' WHERE id=$1`, id1); err != nil {
		t.Fatal(err)
	}
	pendingExpired, err := repo.PendingOutbox(ctx, 10, nil)
	if err != nil || len(pendingExpired) != 0 {
		t.Fatalf("expected expired delivering head and successor excluded from PendingOutbox, got %+v err=%v", pendingExpired, err)
	}

	var delivered atomic.Int32
	n, err := q.RelayBatch(ctx, pool, 10, func(cbCtx context.Context, ev outbox.Event) error {
		var lockCount int
		if e := pool.QueryRow(cbCtx, `SELECT count(*) FROM pg_locks WHERE relation = 'groups.outbox_events'::regclass AND mode LIKE '%Exclusive%'`).Scan(&lockCount); e != nil {
			return e
		}
		if lockCount != 0 {
			return fmt.Errorf("unexpected exclusive lock during deliver: %d", lockCount)
		}
		delivered.Add(1)
		return nil
	})
	if err != nil || n != 1 || delivered.Load() != 1 {
		t.Fatalf("RelayBatch expected 1 head delivery, got n=%d delivered=%d err=%v", n, delivered.Load(), err)
	}
	// Dead-letter and requeue rev 2.
	if _, err := pool.Exec(ctx, `UPDATE groups.outbox_events SET first_failed_at=clock_timestamp() - interval '25 hours' WHERE id=$1`, id2); err != nil {
		t.Fatal(err)
	}
	n, err = q.RelayBatch(ctx, pool, 10, func(context.Context, outbox.Event) error { return errors.New("should dead-letter") })
	if err != nil || n != 1 {
		t.Fatalf("expected dead-letter transition for id2, got n=%d err=%v", n, err)
	}
	if err := q.RequeueDeadLetter(ctx, pool, id2); err != nil {
		t.Fatal(err)
	}
	n, err = q.RelayBatch(ctx, pool, 10, func(context.Context, outbox.Event) error { return nil })
	if err != nil || n != 1 {
		t.Fatalf("expected redelivery of id2, got n=%d err=%v", n, err)
	}

	// Confirming a dead-letter head must archive failure evidence, transition status to 'delivered',
	// and immediately unblock successor revisions on the same aggregate in both PendingOutbox and RelayBatch.
	var dlHead, dlNext string
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var e error
		dlHead, e = q.Enqueue(ctx, tx, outbox.Event{
			Topic:       "groups.member.changed",
			AggregateID: "g-dl-confirm",
			Revision:    1,
			Payload:     json.RawMessage(`{"id":"dl-1","source":"groups","subject":"g-dl-confirm","revision":1}`),
		})
		if e != nil {
			return e
		}
		dlNext, e = q.Enqueue(ctx, tx, outbox.Event{
			Topic:       "groups.member.changed",
			AggregateID: "g-dl-confirm",
			Revision:    2,
			Payload:     json.RawMessage(`{"id":"dl-2","source":"groups","subject":"g-dl-confirm","revision":2}`),
		})
		return e
	})
	if err != nil || dlHead == "" || dlNext == "" {
		t.Fatalf("Enqueue dead-letter pair failed: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE groups.outbox_events SET status='dead_letter', attempts=5, first_failed_at=clock_timestamp() - interval '25 hours' WHERE id=$1`, dlHead); err != nil {
		t.Fatal(err)
	}
	if err := repo.ConfirmOutbox(ctx, "dl-1"); err != nil {
		t.Fatalf("ConfirmOutbox on dead-letter head failed: %v", err)
	}
	var archived int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM groups.outbox_dead_letter_archive WHERE event_id=$1 AND envelope_id='dl-1'`, dlHead).Scan(&archived); err != nil || archived != 1 {
		t.Fatalf("expected dead-letter evidence archived, got %d err=%v", archived, err)
	}
	unblocked, err := repo.PendingOutbox(ctx, 10, nil)
	if err != nil || len(unblocked) != 1 || unblocked[0].ID != "dl-2" {
		t.Fatalf("expected dl-2 unblocked in PendingOutbox after dead-letter confirm, got %+v err=%v", unblocked, err)
	}
	var nextDelivered string
	n, err = q.RelayBatch(ctx, pool, 10, func(_ context.Context, ev outbox.Event) error {
		nextDelivered = ev.ID
		return nil
	})
	if err != nil || n != 1 || nextDelivered != dlNext {
		t.Fatalf("expected RelayBatch to deliver successor %s after dead-letter confirm, got n=%d id=%s err=%v", dlNext, n, nextDelivered, err)
	}
}

func TestGroupsInboxCrossSourceUUIDIsolation(t *testing.T) {
	ctx := context.Background()
	pool := openGroupsTestPool(t, "grp_inbox")
	repo := &Repository{Pool: pool}
	if err := repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	sharedUUID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	accept := func(source string) (bool, error) {
		var ok bool
		err := repo.Transaction(ctx, func(tx g.Tx) error {
			var e error
			ok, e = tx.Accept(g.Event{
				SpecVersion: "1.0",
				ID:          sharedUUID,
				Source:      source,
				Subject:     "user-1",
				Type:        source + ".changed",
				Revision:    1,
				Time:        now,
			})
			return e
		})
		return ok, err
	}

	ok1, err := accept("verification")
	if err != nil || !ok1 {
		t.Fatalf("expected verification event accepted, got ok=%v err=%v", ok1, err)
	}
	// Identical UUID from a different source must NOT collide in shared inbox_receipts.
	ok2, err := accept("qq-binding")
	if err != nil || !ok2 {
		t.Fatalf("expected qq-binding event with same UUID accepted, got ok=%v err=%v", ok2, err)
	}
	// Same-source retry must be deduplicated cleanly.
	ok3, err := accept("qq-binding")
	if err != nil || ok3 {
		t.Fatalf("expected same-source retry deduplicated, got ok=%v err=%v", ok3, err)
	}
}

func TestGroupsDirectoryVersionMonotonicUnderConcurrentCommits(t *testing.T) {
	ctx := context.Background()
	pool := openGroupsTestPool(t, "grp_dirver")
	repo := &Repository{Pool: pool}
	if err := repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO groups.records(bucket, id, data) VALUES
  ('config', 'g-a', '{"id":"g-a","school":"s1","discoverable":true}'::jsonb),
  ('config', 'g-b', '{"id":"g-b","school":"s1","discoverable":true}'::jsonb);
`); err != nil {
		t.Fatal(err)
	}

	readVersion := func() string {
		var v string
		if err := repo.ReadOnly(ctx, func(tx g.ReadTx) error {
			var e error
			v, e = tx.(g.DirectoryVersionTx).DirectoryVersion("owner-1", time.Now().UTC())
			return e
		}); err != nil {
			t.Fatal(err)
		}
		return v
	}

	v0 := readVersion()

	// Tx A hides g-a and stays uncommitted while Tx B attempts to update g-b.
	txA, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txA.Rollback(ctx) }()
	if _, err := txA.Exec(ctx, `UPDATE groups.records SET data = jsonb_set(data, '{discoverable}', 'false'::jsonb) WHERE bucket='config' AND id='g-a'`); err != nil {
		t.Fatal(err)
	}

	// While Tx A is uncommitted, directory version stays v0.
	if vDuring := readVersion(); vDuring != v0 {
		t.Fatalf("uncommitted tx mutated visible version: %s -> %s", v0, vDuring)
	}

	// Tx B tries to update g-b concurrently; directory_state row lock serializes commit order.
	txBDone := make(chan error, 1)
	go func() {
		txB, err := pool.Begin(ctx)
		if err != nil {
			txBDone <- err
			return
		}
		defer func() { _ = txB.Rollback(ctx) }()
		if _, err := txB.Exec(ctx, `UPDATE groups.records SET data = jsonb_set(data, '{name}', '"updated"'::jsonb) WHERE bucket='config' AND id='g-b'`); err != nil {
			txBDone <- err
			return
		}
		txBDone <- txB.Commit(ctx)
	}()

	// Commit Tx A first; version MUST advance immediately and never match v0 or Tx B's version.
	if err := txA.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	vAfterA := readVersion()
	if err := <-txBDone; err != nil {
		t.Fatal(err)
	}
	vAfterB := readVersion()
	if vAfterA == v0 || vAfterB == v0 || vAfterB == vAfterA {
		t.Fatalf("directory versions were not strictly monotonic: v0=%s afterA=%s afterB=%s", v0, vAfterA, vAfterB)
	}
}

func TestGroupsCheckRuntimeLeastPrivilege(t *testing.T) {
	ctx := context.Background()
	pool := openGroupsTestPool(t, "grp_acl")
	adminRepo := &Repository{Pool: pool}
	if err := adminRepo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := adminRepo.CheckRuntime(ctx); !errors.Is(err, g.ErrForbidden) {
		t.Fatalf("expected superuser CheckRuntime to fail, got %v", err)
	}

	role := "grp_rt_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	qRole := pgx.Identifier{role}.Sanitize()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
CREATE ROLE %[1]s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE;
GRANT USAGE ON SCHEMA groups TO %[1]s;
GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA groups TO %[1]s;
GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA groups TO %[1]s;
REVOKE DELETE,TRUNCATE ON groups.outbox_events, groups.inbox_revisions FROM %[1]s;
REVOKE UPDATE,DELETE,TRUNCATE ON groups.inbox_receipts, groups.outbox_dead_letter_archive FROM %[1]s;
GRANT EXECUTE ON FUNCTION groups.prune_delivered_outbox(timestamptz, integer) TO %[1]s;
`, qRole)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP OWNED BY "+qRole)
		_, _ = pool.Exec(context.Background(), "DROP ROLE IF EXISTS "+qRole)
	})

	cfg := pool.Config().Copy()
	cfg.ConnConfig.User = role
	rtPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer rtPool.Close()
	rtRepo := &Repository{Pool: rtPool}
	if err := rtRepo.CheckRuntime(ctx); err != nil {
		t.Fatalf("expected least-privilege runtime role to pass CheckRuntime, got %v", err)
	}

	// Verify pruning works under least-privilege role via SECURITY DEFINER function.
	if err := rtRepo.Transaction(ctx, func(tx g.Tx) error {
		_, err := tx.DeleteSentOutboxBefore(time.Now().UTC(), 10)
		return err
	}); err != nil {
		t.Fatalf("prune under runtime role failed: %v", err)
	}

	// Granting DELETE on outbox_events or UPDATE/DELETE on outbox_dead_letter_archive must fail CheckRuntime.
	if _, err := pool.Exec(ctx, "GRANT UPDATE ON groups.outbox_dead_letter_archive TO "+qRole); err != nil {
		t.Fatal(err)
	}
	if err := rtRepo.CheckRuntime(ctx); !errors.Is(err, g.ErrForbidden) {
		t.Fatalf("expected UPDATE on outbox_dead_letter_archive to fail CheckRuntime, got %v", err)
	}
	if _, err := pool.Exec(ctx, "REVOKE UPDATE ON groups.outbox_dead_letter_archive FROM "+qRole); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "GRANT DELETE ON groups.outbox_dead_letter_archive TO "+qRole); err != nil {
		t.Fatal(err)
	}
	if err := rtRepo.CheckRuntime(ctx); !errors.Is(err, g.ErrForbidden) {
		t.Fatalf("expected DELETE on outbox_dead_letter_archive to fail CheckRuntime, got %v", err)
	}
	if _, err := pool.Exec(ctx, "REVOKE DELETE ON groups.outbox_dead_letter_archive FROM "+qRole); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "GRANT DELETE ON groups.outbox_events TO "+qRole); err != nil {
		t.Fatal(err)
	}
	if err := rtRepo.CheckRuntime(ctx); !errors.Is(err, g.ErrForbidden) {
		t.Fatalf("expected DELETE on outbox_events to fail CheckRuntime, got %v", err)
	}
}
