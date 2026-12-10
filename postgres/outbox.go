package postgres

import (
	"context"
	"encoding/json"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/postgres/internal/db"
)

var _ g.OutboxReader = (*Repository)(nil)

// PendingOutbox is a non-claiming compatibility read that respects active
// platform/outbox leases, retry backoff, and per-aggregate head-of-line order.
func (r *Repository) PendingOutbox(ctx context.Context, limit int, excludeSubjects []string) ([]g.Event, error) {
	if limit < 1 || limit > 100 || len(excludeSubjects) > 1000 {
		return nil, g.ErrInvalid
	}
	if excludeSubjects == nil {
		excludeSubjects = []string{}
	}
	rows, e := db.New(r.Pool).ListPendingOutbox(ctx, db.ListPendingOutboxParams{
		Limit:   int32(limit),
		Column2: excludeSubjects,
	})
	if e != nil {
		return nil, e
	}
	out := make([]g.Event, 0, len(rows))
	for _, data := range rows {
		var event g.Event
		if e = json.Unmarshal(data, &event); e != nil {
			return nil, e
		}
		out = append(out, event)
	}
	return out, nil
}

func (r *Repository) ConfirmOutbox(ctx context.Context, id string) error {
	affected, e := db.New(r.Pool).ConfirmOutboxByEnvelopeID(ctx, db.ConfirmOutboxByEnvelopeIDParams{
		Column1: id,
		Column2: ts(r.now()),
	})
	if e != nil {
		return e
	}
	if affected == 0 {
		return g.ErrNotFound
	}
	return nil
}
