package groups_test

import (
	"errors"
	"testing"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
)

func TestGroupsCommandReceiptExpiresBeforeMaintenance(t *testing.T) {
	f := setup(t)
	cmd := g.Command{Kind: "warn", Target: user.Key()}
	first := command(t, f, manager, "rollover", cmd)
	f.now = f.now.Add(24*time.Hour - time.Second)
	if replayed := command(t, f, manager, "rollover", cmd); replayed.ID != first.ID {
		t.Fatal("current receipt did not replay")
	}
	cmd.Target = outsider.Key()
	if _, err := f.s.Command(ctx, manager, "g", "rollover", cmd); !errors.Is(err, g.ErrConflict) {
		t.Fatalf("changed command reused a current receipt: %v", err)
	}
	f.now = f.now.Add(time.Second)
	second, err := f.s.Command(ctx, manager, "g", "rollover", cmd)
	if err != nil || second.ID == first.ID || second.ID == "" || count(t, f, "g/actions") != 2 {
		t.Fatalf("expired receipt remained active: first=%+v second=%+v error=%v", first, second, err)
	}
}

func TestGroupsBatchReceiptWindowIncludesTargetResults(t *testing.T) {
	f := setup(t)
	putBatchMember(t, f, user.Key(), "restored", true)
	cmd := g.Bulk{Targets: []string{user.Key()}, Command: g.Command{Kind: "mute", Seconds: 30}}
	first, err := f.s.Batch(ctx, manager, "g", "rollover", cmd)
	if err != nil || len(first.Executed) != 1 {
		t.Fatal(first, err)
	}
	firstID := first.Executed[0].Result.ID

	// A partially finished batch can save a target after its batch header.
	// The target must still expire at the header's deadline.
	result, err := f.pool.Exec(ctx, `
UPDATE groups.records SET data=jsonb_set(data,'{created_at}',to_jsonb($2::timestamptz))
WHERE bucket='receipts' AND data->'Result'->>'id'=$1`, firstID, f.now.Add(time.Minute))
	if err != nil || result.RowsAffected() != 1 {
		t.Fatalf("target receipt fixture: count=%d, error=%v", result.RowsAffected(), err)
	}
	f.now = f.now.Add(24 * time.Hour)
	cmd.Command.Seconds = 60
	next, err := f.s.Batch(ctx, manager, "g", "rollover", cmd)
	if err != nil || len(next.Executed) != 1 || next.Executed[0].Result.ID == firstID || count(t, f, "g/actions") != 2 {
		t.Fatalf("expired batch retained a target result: batch=%+v error=%v", next, err)
	}
}

func TestGroupMigrationPersistsExistingAdmissionHistory(t *testing.T) {
	f := setup(t)
	putBatchMember(t, f, user.Key(), "restored", true)
	putBatchMember(t, f, outsider.Key(), "awaiting_verification", true)
	if _, err := f.pool.Exec(ctx, `DROP TABLE IF EXISTS groups.goose_db_version, groups.schema_migration_checksums`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.r.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.r.ReadOnly(ctx, func(tx g.ReadTx) error {
		var admitted map[string]bool
		err := tx.Get("g/admissions", user.Key(), &admitted)
		if err != nil || !admitted["Admitted"] {
			t.Fatalf("restored admission was not carried into the current format: %v %v", admitted, err)
		}
		if err := tx.Get("g/admissions", outsider.Key(), &admitted); !errors.Is(err, g.ErrNotFound) {
			t.Fatalf("unverified member was backfilled as admitted: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGroupRetentionNormalizesBatchRecordsAndPrunesUntimedReceipts(t *testing.T) {
	f := setup(t)
	expired := f.now.Add(-25 * time.Hour)
	_, err := f.pool.Exec(ctx, `
INSERT INTO groups.records(bucket,id,data,created_at) VALUES
 ('batch_inputs','legacy-batch',to_jsonb('fixture-digest'::text),$1),
 ('receipts','legacy-scoped-receipt','{"Digest":"fixture-digest","Result":{}}',$1)`, expired)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `DROP TABLE IF EXISTS groups.goose_db_version, groups.schema_migration_checksums`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.r.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.r.ReadOnly(ctx, func(tx g.ReadTx) error {
		var batch struct {
			Digest    string
			CreatedAt time.Time `json:"created_at"`
		}
		err := tx.Get("batch_inputs", "legacy-batch", &batch)
		if err != nil || batch.Digest != "fixture-digest" || !batch.CreatedAt.Equal(expired) {
			t.Fatalf("batch summary lost its digest or original insertion time: %+v, %v", batch, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, recordType := range []string{"batch_inputs", "receipts"} {
		if _, err := f.s.CleanupIdempotency(ctx, recordType, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	if count(t, f, "batch_inputs") != 0 || count(t, f, "receipts") != 1 {
		t.Fatal("retention did not clear the historical records and keep the current receipt")
	}
}
