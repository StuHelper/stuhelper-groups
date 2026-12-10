package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/postgres/internal/db"
	"github.com/StuHelper/stuhelper-platform/outbox"
)

// Relay owns one LISTEN connection and delegates event claiming, leasing,
// delivery backoff, dead-lettering, and acknowledgement to the shared
// stuhelper-platform/outbox queue.
func (r *Repository) Relay(ctx context.Context, deliver func(context.Context, g.Event) error) error {
	if deliver == nil {
		return g.ErrInvalid
	}
	oq, e := r.OutboxQueue()
	if e != nil {
		return e
	}
	conn, e := r.Pool.Acquire(ctx)
	if e != nil {
		return e
	}
	defer conn.Release()
	if _, e = conn.Exec(ctx, "LISTEN stuhelper_outbox"); e != nil {
		return e
	}
	if _, e = conn.Exec(ctx, "LISTEN groups_outbox"); e != nil {
		return e
	}
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_, _ = conn.Exec(c, "UNLISTEN stuhelper_outbox")
		_, _ = conn.Exec(c, "UNLISTEN groups_outbox")
	}()
	for {
		if e = ctx.Err(); e != nil {
			return e
		}
		batchCtx := context.WithoutCancel(ctx)
		n, e := oq.RelayBatch(batchCtx, r.Pool, 1, func(attemptCtx context.Context, ev outbox.Event) error {
			var event g.Event
			if err := json.Unmarshal(ev.Payload, &event); err != nil {
				return err
			}
			call, cancel := context.WithTimeout(g.WithTraceParent(ctx, event.TraceParent), 10*time.Second)
			defer cancel()
			if deadline, ok := attemptCtx.Deadline(); ok {
				if rem := time.Until(deadline); rem < 10*time.Second {
					var innerCancel context.CancelFunc
					call, innerCancel = context.WithTimeout(g.WithTraceParent(ctx, event.TraceParent), max(rem, time.Millisecond))
					defer innerCancel()
				}
			}
			return deliver(call, event)
		})
		if e != nil {
			return e
		}
		if n > 0 {
			continue
		}
		delay := 60 * time.Second
		due, e := db.New(r.Pool).NextOutboxAttemptAt(ctx)
		if e != nil {
			return e
		}
		if due.Valid {
			d := due.Time.Sub(r.now())
			if d < time.Millisecond {
				d = time.Millisecond
			}
			if d < delay {
				delay = d
			}
		}
		wait, cancel := context.WithTimeout(ctx, delay)
		_, e = conn.Conn().WaitForNotification(wait)
		cancel()
		if e != nil && !errors.Is(e, context.DeadlineExceeded) {
			return e
		}
	}
}

func (r *Repository) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}
