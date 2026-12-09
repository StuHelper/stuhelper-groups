// Package postgres owns all groups SQL. Use a dedicated groups database role.
package postgres

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	g "github.com/StuHelper/stuhelper-groups"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"time"
)

//go:embed schema.sql
var Schema string

type Repository struct {
	Pool *pgxpool.Pool
	Now  func() time.Time
}

func (r *Repository) Migrate(ctx context.Context) error { _, e := r.Pool.Exec(ctx, Schema); return e }
func (r *Repository) Ready(ctx context.Context) error   { return r.Pool.Ping(ctx) }

type transaction struct {
	ctx context.Context
	tx  pgx.Tx
}

func (r *Repository) ReadOnly(ctx context.Context, fn func(g.ReadTx) error) error {
	tx, e := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return e
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if e = fn(&transaction{ctx, tx}); e != nil {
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
	if len(scopes) == 0 {
		if _, e = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7420719)"); e != nil {
			return e
		}
	} else {
		// Legacy transactions take the exclusive module lock. Scoped writers may coexist.
		if _, e = tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(7420719)"); e != nil {
			return e
		}
		// Acquire hash locks in strict ascending int32 order so multi-group operations never deadlock.
		if _, e = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7420719, h) FROM (SELECT DISTINCT hashtext(k) AS h FROM unnest($1::text[]) AS k ORDER BY h) q", scopes); e != nil {
			return e
		}
	}
	if e = fn(&transaction{ctx, tx}); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func (r *Repository) Transaction(ctx context.Context, fn func(g.Tx) error) error {
	return r.ScopedTransaction(ctx, nil, fn)
}
func (t *transaction) Get(bucket, id string, v any) error {
	var b []byte
	var createdAt time.Time
	e := t.tx.QueryRow(t.ctx, "SELECT data,created_at FROM groups.records WHERE bucket=$1 AND id=$2", bucket, id).Scan(&b, &createdAt)
	if errors.Is(e, pgx.ErrNoRows) {
		return g.ErrNotFound
	}
	if e != nil {
		return e
	}
	if e = json.Unmarshal(b, v); e != nil {
		return e
	}
	if msg, ok := v.(*g.Message); ok && (msg.Created == nil || msg.Created.IsZero()) && !createdAt.IsZero() {
		ts := createdAt.UTC()
		msg.Created = &ts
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
		ts := meta.Created.UTC().Truncate(time.Microsecond)
		createdAt = &ts
	}
	_, e = t.tx.Exec(t.ctx, "INSERT INTO groups.records(bucket,id,data,created_at,query_changed_at) VALUES($1,$2,$3,COALESCE($4::timestamptz,clock_timestamp()),clock_timestamp()) ON CONFLICT(bucket,id) DO UPDATE SET data=EXCLUDED.data,query_changed_at=clock_timestamp()", bucket, id, b, createdAt)
	return e
}
func (t *transaction) Delete(bucket, id string) error {
	_, e := t.tx.Exec(t.ctx, "DELETE FROM groups.records WHERE bucket=$1 AND id=$2", bucket, id)
	return e
}
func (t *transaction) List(bucket, cursor string, limit int) ([]g.Row, error) {
	return t.QueryList(bucket, g.ListQuery{Cursor: cursor, Limit: limit})
}
func (t *transaction) QueryList(bucket string, q g.ListQuery) ([]g.Row, error) {
	if q.Limit < 1 || q.Limit > 100 {
		return nil, g.ErrInvalid
	}
	var rows pgx.Rows
	var e error
	if len(q.GroupScopes) > 0 {
		scopes, err := json.Marshal(q.GroupScopes)
		if err != nil {
			return nil, err
		}
		rows, e = t.tx.Query(t.ctx, `SELECT id,data,created_at FROM groups.records
 WHERE bucket=$1 AND id COLLATE "C">$2 COLLATE "C"
 AND EXISTS (
     SELECT 1 FROM jsonb_to_recordset($3::jsonb) AS scope(school text, "group" text)
     WHERE (scope.school='*' OR scope.school=data->>'school')
       AND (scope."group"='*' OR scope."group"=id)
 )
 AND ($4::text='' OR strpos(lower(data->>'name'),lower($4::text))>0 OR strpos(data->>'number',$4::text)>0)
 ORDER BY id COLLATE "C" ASC LIMIT $5`, bucket, q.Cursor, scopes, q.GroupSearch, q.Limit)
	} else if q.Desc {
		rows, e = t.tx.Query(t.ctx, `SELECT id,data,created_at FROM groups.records
 WHERE bucket=$1
 AND ($2='' OR data->>'state'=$2)
 AND ($3='' OR data->'command'->>'kind'=$3)
 AND ($4::boolean IS NULL OR (data->>'joined'='true')=$4)
 AND ($5::boolean IS NULL OR (data->>'exempt'='true')=$5)
 AND ($6::boolean IS NULL OR (data->>'recalled'='true')=$6)
 AND ($7::timestamptz IS NULL OR created_at<$7 OR (created_at=$7 AND id COLLATE "C"<$8 COLLATE "C"))
 ORDER BY created_at DESC,id COLLATE "C" DESC LIMIT $9`,
			bucket, q.State, q.Kind, q.Joined, q.Exempt, q.Recalled, q.CursorTime, q.Cursor, q.Limit)
	} else {
		rows, e = t.tx.Query(t.ctx, `SELECT id,data,created_at FROM groups.records
 WHERE bucket=$1
 AND ($2='' OR data->>'state'=$2)
 AND ($3='' OR data->'command'->>'kind'=$3)
 AND ($4::boolean IS NULL OR (data->>'joined'='true')=$4)
 AND ($5::boolean IS NULL OR (data->>'exempt'='true')=$5)
 AND ($6::boolean IS NULL OR (data->>'recalled'='true')=$6)
 AND id COLLATE "C">$7 COLLATE "C"
 ORDER BY id COLLATE "C" ASC LIMIT $8`,
			bucket, q.State, q.Kind, q.Joined, q.Exempt, q.Recalled, q.Cursor, q.Limit)
	}
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []g.Row{}
	for rows.Next() {
		var r g.Row
		if e = rows.Scan(&r.ID, &r.Data, &r.CreatedAt); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (t *transaction) Emit(event g.Event) error {
	var revision int64
	e := t.tx.QueryRow(t.ctx, "INSERT INTO groups.revisions(source,subject,revision) VALUES('groups',$1,1) ON CONFLICT(source,subject) DO UPDATE SET revision=groups.revisions.revision+1 RETURNING revision", event.Subject).Scan(&revision)
	if e != nil {
		return e
	}
	event.Revision = revision
	b, e := json.Marshal(event)
	if e != nil {
		return e
	}
	_, e = t.tx.Exec(t.ctx, "INSERT INTO groups.outbox(id,source,subject,envelope,created_at,next_attempt) VALUES($1,$2,$3,$4,$5,$5)", event.ID, event.Source, event.Subject, b, event.Time)
	if e != nil {
		return e
	}
	_, e = t.tx.Exec(t.ctx, "SELECT pg_notify('groups_outbox','')")
	return e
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
	var old string
	e = t.tx.QueryRow(t.ctx, "SELECT digest FROM groups.inbox WHERE source=$1 AND id=$2", event.Source, event.ID).Scan(&old)
	if e == nil {
		if old != digest {
			return false, g.ErrConflict
		}
		return false, nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return false, e
	}
	_, e = t.tx.Exec(t.ctx, "INSERT INTO groups.inbox(source,id,digest) VALUES($1,$2,$3)", event.Source, event.ID, digest)
	if e != nil {
		return false, e
	}
	tag, e := t.tx.Exec(t.ctx, "INSERT INTO groups.revisions(source,subject,revision) VALUES($1,$2,$3) ON CONFLICT(source,subject) DO UPDATE SET revision=EXCLUDED.revision WHERE groups.revisions.revision<EXCLUDED.revision", event.Source, event.RevisionSubject(), event.Revision)
	return tag.RowsAffected() == 1, e
}

func (r *Repository) Failed(ctx context.Context, id string, now time.Time) error {
	_, e := r.Pool.Exec(ctx, `UPDATE groups.outbox SET attempts=attempts+1,next_attempt=$2::timestamptz+make_interval(secs=>LEAST(3600,5*power(2,LEAST(attempts,10)))::double precision),first_failed_at=COALESCE(first_failed_at,$2),held=($2::timestamptz-COALESCE(first_failed_at,$2)>=interval '24 hours') WHERE id=$1 AND sent_at IS NULL`, id, now)
	return e
}

// Retry is a host-only administrative boundary; host must authorize and audit.
func (r *Repository) Retry(ctx context.Context, id string, now time.Time) error {
	_, e := r.Pool.Exec(ctx, "UPDATE groups.outbox SET held=false,attempts=0,first_failed_at=NULL,next_attempt=$2 WHERE id=$1 AND sent_at IS NULL", id, now)
	return e
}

func (t *transaction) PendingActions(group string) (int, error) {
	var n int
	e := t.tx.QueryRow(t.ctx, "SELECT count(*) FROM (SELECT 1 FROM groups.records WHERE bucket=$1 AND data->>'state' IN ('pending','executing','unknown') LIMIT 1000) q", group+"/actions").Scan(&n)
	return n, e
}

func (t *transaction) DeleteSentOutboxBefore(cutoff time.Time, limit int) (int, error) {
	if limit < 1 || limit > 100 {
		return 0, g.ErrInvalid
	}
	tag, e := t.tx.Exec(t.ctx, `DELETE FROM groups.outbox WHERE sequence IN (SELECT sequence FROM groups.outbox WHERE NOT held AND sent_at IS NOT NULL AND sent_at<=$1 ORDER BY sent_at,sequence LIMIT $2 FOR UPDATE SKIP LOCKED)`, cutoff, limit)
	return int(tag.RowsAffected()), e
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
	rows, e := t.tx.Query(t.ctx, `SELECT item.id,
 count(*) FILTER (WHERE r.bucket=item.id||'/members' AND r.data->>'joined'='true'),
 count(*) FILTER (WHERE (r.bucket=item.id||'/members' AND r.data->>'state' IN ('requested','awaiting_verification','grace','extended','removal_pending')) OR (r.bucket=item.id||'/actions' AND r.data->>'state' IN ('pending','executing','unknown')))
 FROM unnest($1::text[]) AS item(id) LEFT JOIN groups.records r ON r.bucket IN (item.id||'/members',item.id||'/actions') GROUP BY item.id`, ids)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n g.GroupCounts
		if e = rows.Scan(&id, &n.Members, &n.Pending); e != nil {
			return nil, e
		}
		out[id] = n
	}
	return out, rows.Err()
}

// PendingAdmissionKick includes legacy actions that predate admission history.
func (t *transaction) PendingAdmissionKick(group, owner string) (bool, error) {
	var pending bool
	err := t.tx.QueryRow(t.ctx, `SELECT EXISTS (
 SELECT 1 FROM groups.records WHERE bucket=$1 AND data->>'state' IN ('pending','executing','unknown')
 AND data->>'capability'='admission' AND data->'command'->>'kind'='kick' AND data->'command'->>'target'=$2
 )`, group+"/actions", owner).Scan(&pending)
	return pending, err
}
