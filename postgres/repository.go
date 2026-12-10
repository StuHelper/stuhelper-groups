// Package postgres owns all groups SQL. Use a dedicated groups database role.
package postgres

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/postgres/internal/db"
	"github.com/StuHelper/stuhelper-platform/migrate"
	"github.com/StuHelper/stuhelper-platform/outbox"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

type Repository struct {
	Pool *pgxpool.Pool
	Now  func() time.Time
}

func (r *Repository) Migrate(ctx context.Context) error {
	return migrate.Up(ctx, r.Pool, migrate.Options{
		Schema: "groups",
		FS:     migrationsFS,
		Dir:    "migrations",
	})
}

func (r *Repository) Ready(ctx context.Context) error { return r.Pool.Ping(ctx) }

// CheckRuntime verifies that the database role has least-privilege runtime access
// to the groups schema and outbox/inbox tables without DDL or raw outbox DELETE rights.
func (r *Repository) CheckRuntime(ctx context.Context) error {
	allowed, err := db.New(r.Pool).CheckRuntimePrivs(ctx)
	if err != nil || !allowed {
		return g.ErrForbidden
	}
	return nil
}

// OutboxQueue returns the shared platform outbox/inbox queue bound to groups.
func (r *Repository) OutboxQueue() (*outbox.Queue, error) {
	return outbox.New("groups")
}

func ts(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}

func tsPtr(t *time.Time) pgtype.Timestamptz {
	if t == nil || t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}

func boolPtr(b *bool) pgtype.Bool {
	if b == nil {
		return pgtype.Bool{}
	}
	return pgtype.Bool{Bool: *b, Valid: true}
}

func inboxUUID(source, id string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("%d:%s:%s", len(source), source, id))).String()
}

func inboxAggregateKey(source, subject string) string {
	key := source + ":" + subject
	if len(key) <= 512 {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "h:" + hex.EncodeToString(sum[:])
}

type transaction struct {
	ctx context.Context
	tx  pgx.Tx
	q   *db.Queries
}

func (r *Repository) ReadOnly(ctx context.Context, fn func(g.ReadTx) error) error {
	tx, e := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return e
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if e = fn(&transaction{ctx: ctx, tx: tx, q: db.New(tx)}); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func (r *Repository) ScopedTransaction(ctx context.Context, scopes []string, fn func(g.Tx) error) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)
	if len(scopes) == 0 {
		if e = q.LockModuleExclusive(ctx); e != nil {
			return e
		}
	} else {
		// Legacy transactions take the exclusive module lock. Scoped writers may coexist.
		if e = q.LockModuleShared(ctx); e != nil {
			return e
		}
		// Acquire hash locks in strict ascending int32 order so multi-group operations never deadlock.
		if e = q.LockScopesOrdered(ctx, scopes); e != nil {
			return e
		}
	}
	if e = fn(&transaction{ctx: ctx, tx: tx, q: q}); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func (r *Repository) Transaction(ctx context.Context, fn func(g.Tx) error) error {
	return r.ScopedTransaction(ctx, nil, fn)
}

func (t *transaction) Get(bucket, id string, v any) error {
	row, e := t.q.GetRecord(t.ctx, db.GetRecordParams{Bucket: bucket, ID: id})
	if errors.Is(e, pgx.ErrNoRows) {
		return g.ErrNotFound
	}
	if e != nil {
		return e
	}
	if e = json.Unmarshal(row.Data, v); e != nil {
		return e
	}
	if msg, ok := v.(*g.Message); ok && (msg.Created == nil || msg.Created.IsZero()) && row.CreatedAt.Valid && !row.CreatedAt.Time.IsZero() {
		created := row.CreatedAt.Time.UTC()
		msg.Created = &created
	}
	return nil
}

func (t *transaction) Put(bucket, id string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	var meta struct {
		Created *time.Time `json:"created"`
	}
	var createdAt *time.Time
	if json.Unmarshal(b, &meta) == nil && meta.Created != nil && !meta.Created.IsZero() {
		created := meta.Created.UTC().Truncate(time.Microsecond)
		createdAt = &created
	}
	return t.q.PutRecord(t.ctx, db.PutRecordParams{
		Bucket:  bucket,
		ID:      id,
		Data:    b,
		Column4: tsPtr(createdAt),
	})
}

func (t *transaction) Delete(bucket, id string) error {
	return t.q.DeleteRecord(t.ctx, db.DeleteRecordParams{Bucket: bucket, ID: id})
}

func (t *transaction) List(bucket, cursor string, limit int) ([]g.Row, error) {
	return t.QueryList(bucket, g.ListQuery{Cursor: cursor, Limit: limit})
}

func (t *transaction) QueryList(bucket string, q g.ListQuery) ([]g.Row, error) {
	if q.Limit < 1 || q.Limit > 100 {
		return nil, g.ErrInvalid
	}
	if len(q.GroupScopes) > 0 {
		scopes, err := json.Marshal(q.GroupScopes)
		if err != nil {
			return nil, err
		}
		rows, e := t.q.QueryListScoped(t.ctx, db.QueryListScopedParams{
			Bucket:  bucket,
			Column2: q.Cursor,
			Column3: scopes,
			Column4: q.GroupSearch,
			Limit:   int32(q.Limit),
		})
		if e != nil {
			return nil, e
		}
		out := make([]g.Row, len(rows))
		for i, row := range rows {
			out[i] = g.Row{ID: row.ID, Data: row.Data, CreatedAt: row.CreatedAt.Time}
		}
		return out, nil
	}
	if q.Desc {
		rows, e := t.q.QueryListDesc(t.ctx, db.QueryListDescParams{
			Bucket:     bucket,
			Column2:    q.State,
			Column3:    q.Kind,
			Column4:    q.Cursor,
			Limit:      int32(q.Limit),
			Joined:     boolPtr(q.Joined),
			Exempt:     boolPtr(q.Exempt),
			Recalled:   boolPtr(q.Recalled),
			CursorTime: tsPtr(q.CursorTime),
		})
		if e != nil {
			return nil, e
		}
		out := make([]g.Row, len(rows))
		for i, row := range rows {
			out[i] = g.Row{ID: row.ID, Data: row.Data, CreatedAt: row.CreatedAt.Time}
		}
		return out, nil
	}
	rows, e := t.q.QueryListAsc(t.ctx, db.QueryListAscParams{
		Bucket:   bucket,
		Column2:  q.State,
		Column3:  q.Kind,
		Column4:  q.Cursor,
		Limit:    int32(q.Limit),
		Joined:   boolPtr(q.Joined),
		Exempt:   boolPtr(q.Exempt),
		Recalled: boolPtr(q.Recalled),
	})
	if e != nil {
		return nil, e
	}
	out := make([]g.Row, len(rows))
	for i, row := range rows {
		out[i] = g.Row{ID: row.ID, Data: row.Data, CreatedAt: row.CreatedAt.Time}
	}
	return out, nil
}

func (t *transaction) Emit(event g.Event) error {
	revision, e := t.q.NextGroupsRevision(t.ctx, event.Subject)
	if e != nil {
		return e
	}
	event.Revision = revision
	b, e := json.Marshal(event)
	if e != nil {
		return e
	}
	oq, e := outbox.New("groups")
	if e != nil {
		return e
	}
	topic := event.Type
	if topic == "" {
		topic = "groups.event"
	}
	if _, e = oq.Enqueue(t.ctx, t.tx, outbox.Event{
		Topic:       topic,
		AggregateID: event.Subject,
		Revision:    revision,
		Payload:     b,
	}); e != nil {
		return e
	}
	return t.q.NotifyGroupsOutbox(t.ctx)
}

func (t *transaction) Accept(event g.Event) (bool, error) {
	if event.SpecVersion != "1.0" || event.ID == "" || event.Source == "" || event.Subject == "" || event.Revision < 1 || event.Time.IsZero() || len(event.TraceParent) > 256 {
		return false, g.ErrInvalid
	}
	b, e := json.Marshal(event)
	if e != nil {
		return false, e
	}
	sum := sha256.Sum256(b)
	digest := hex.EncodeToString(sum[:])
	old, e := t.q.GetInboxDigest(t.ctx, db.GetInboxDigestParams{
		Source: event.Source,
		ID:     event.ID,
	})
	if e == nil {
		if old != digest {
			return false, g.ErrConflict
		}
		return false, nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return false, e
	}
	if e = t.q.InsertInboxDigest(t.ctx, db.InsertInboxDigestParams{
		Source: event.Source,
		ID:     event.ID,
		Digest: digest,
	}); e != nil {
		return false, e
	}
	oq, e := outbox.New("groups")
	if e != nil {
		return false, e
	}
	dup, e := oq.RecordInbox(t.ctx, t.tx, inboxUUID(event.Source, event.ID), inboxAggregateKey(event.Source, event.RevisionSubject()), event.Revision)
	if errors.Is(e, outbox.ErrStaleRevision) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if dup {
		return false, nil
	}
	affected, e := t.q.AdvanceInboxRevision(t.ctx, db.AdvanceInboxRevisionParams{
		Source:   event.Source,
		Subject:  event.RevisionSubject(),
		Revision: event.Revision,
	})
	return affected == 1, e
}

func (r *Repository) Failed(ctx context.Context, id string, now time.Time) error {
	affected, err := db.New(r.Pool).MarkOutboxFailed(ctx, db.MarkOutboxFailedParams{
		Column1: id,
		Column2: ts(now),
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return g.ErrConflict
	}
	return nil
}

// Retry is a host-only administrative boundary; host must authorize and audit.
func (r *Repository) Retry(ctx context.Context, id string, now time.Time) error {
	affected, err := db.New(r.Pool).RetryOutboxEvent(ctx, db.RetryOutboxEventParams{
		Column1: id,
		Column2: ts(now),
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return g.ErrConflict
	}
	return nil
}

func (t *transaction) PendingActions(group string) (int, error) {
	n, e := t.q.CountPendingActions(t.ctx, group+"/actions")
	return int(n), e
}

func (t *transaction) DeleteSentOutboxBefore(cutoff time.Time, limit int) (int, error) {
	if limit < 1 || limit > 100 {
		return 0, g.ErrInvalid
	}
	n, e := t.q.PruneDeliveredOutbox(t.ctx, db.PruneDeliveredOutboxParams{
		Column1: ts(cutoff),
		Column2: int32(limit),
	})
	return int(n), e
}

// GroupCounts computes the requested page's counts in one query. Bucket indexes
// constrain the scan to these groups; no per-item service query is needed.
func (t *transaction) GroupCounts(ids []string) (map[string]g.GroupCounts, error) {
	out := map[string]g.GroupCounts{}
	if len(ids) == 0 {
		return out, nil
	}
	if len(ids) > 100 {
		return nil, g.ErrInvalid
	}
	rows, e := t.q.GetGroupCounts(t.ctx, ids)
	if e != nil {
		return nil, e
	}
	for _, row := range rows {
		out[row.ID] = g.GroupCounts{
			Members: row.Members,
			Pending: row.Pending,
		}
	}
	return out, nil
}

// PendingAdmissionKick includes legacy actions that predate admission history.
func (t *transaction) PendingAdmissionKick(group, owner string) (bool, error) {
	return t.q.HasPendingAdmissionKick(t.ctx, db.HasPendingAdmissionKickParams{
		Bucket:  group + "/actions",
		Column2: owner,
	})
}
