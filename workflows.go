package groups

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
)

// Sweep is a bounded host job for qualification deadlines and reminders. Host
// persists its cursor and periodically starts at the beginning for new deadlines.
func (s *Service) Sweep(ctx context.Context, g, cursor string) (string, error) {
	next := ""
	unavailable := 0
	err := s.runPrepared(ctx, []string{"group:" + g}, func(tx *preparedTx) error {
		var c GroupConfig
		if err := tx.Get("config", g, &c); err != nil {
			return err
		}
		rows, err := tx.List(bucket(g, "members"), cursor, 100)
		if err != nil {
			return err
		}
		keys := make([]factKey, 0, len(rows))
		for _, row := range rows {
			var m Member
			if err := json.Unmarshal(row.Data, &m); err != nil {
				return err
			}
			if m.State != "removed" {
				keys = append(keys, factKey{m.Owner, c.School})
			}
		}
		if err := tx.prepareFacts(keys); err != nil {
			return err
		}
		unavailable = 0
		for _, key := range keys {
			// Leave this member unchanged. The next cycle will start from the
			// beginning and observe fresh facts for it, regardless of this cursor.
			if tx.cached[key].err != nil {
				unavailable++
				continue
			}
			if _, err := s.admission(ctx, tx, account.Principal{}, c, key.owner, checkAdmission); err != nil {
				return err
			}
		}
		next = ""
		if len(rows) == 100 {
			next = rows[len(rows)-1].ID
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if unavailable > 0 {
		slog.WarnContext(ctx, "group membership facts unavailable", "group", g, "members", unavailable)
	}
	return next, nil
}

// Fanout consumes committed disposition events, independently queuing each
// enabled recipient. Delivery state is the recipient action's actual state.
func (s *Service) Fanout(ctx context.Context, e Event) error {
	if e.Source != "groups" || e.Type != "groups.action.result" || (e.TraceParent != "" && !validTraceParent(e.TraceParent)) {
		return ErrInvalid
	}
	if e.TraceParent != "" {
		ctx = WithTraceParent(ctx, e.TraceParent)
	}
	return s.runPrepared(ctx, []string{"group:" + e.Subject}, func(tx *preparedTx) error {
		copy := e
		copy.Source = "groups-subscriptions"
		ok, err := tx.Accept(copy)
		if err != nil || !ok {
			return err
		}
		var data struct {
			ID string `json:"id"`
		}
		if err = json.Unmarshal(e.Data, &data); err != nil {
			return ErrInvalid
		}
		var origin Action
		if err = tx.Get(bucket(e.Subject, "actions"), data.ID, &origin); err != nil {
			return err
		}
		if !slices.Contains([]string{"warn", "mute", "unmute", "kick", "recall"}, origin.Command.Kind) {
			return nil
		}
		var sourceConfig GroupConfig
		if err = tx.Get("config", e.Subject, &sourceConfig); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		rows, err := tx.List(bucket(e.Subject, "subscriptions"), "", 100)
		if err != nil {
			return err
		}
		for _, r := range rows {
			var sub Subscription
			if err := json.Unmarshal(r.Data, &sub); err != nil {
				return err
			}
			if sub.Enabled {
				tx.requireScope("group:" + sub.Receiver)
			}
		}
		if len(tx.extra) > 0 {
			return errPrepareTransaction
		}
		for _, r := range rows {
			var sub Subscription
			if err = json.Unmarshal(r.Data, &sub); err != nil {
				return err
			}
			if !sub.Enabled {
				continue
			}
			delivery := Delivery{Receiver: sub.Receiver}
			result, err := s.queueDelivery(ctx, tx, sourceConfig, sub, origin)
			switch {
			case err == nil:
				delivery.Action = result.ID
			case errors.Is(err, ErrDisabled), errors.Is(err, ErrForbidden), errors.Is(err, ErrUnauthenticated):
				delivery.State = "cancelled"
			case errors.Is(err, ErrCooldown), errors.Is(err, ErrNotFound):
				delivery.State = "failed"
			default:
				return err
			}
			if err := tx.Put(bucket(e.Subject, "deliveries"), e.ID+"/"+r.ID, delivery); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *Service) queueDelivery(ctx context.Context, tx Tx, source GroupConfig, sub Subscription, origin Action) (Result, error) {
	var receiver GroupConfig
	if err := tx.Get("config", sub.Receiver, &receiver); err != nil {
		return Result{}, err
	}
	actor := sub.Actor.Principal()
	if err := s.auth(ctx, actor, "groups.read", source); err != nil {
		return Result{}, err
	}
	if err := s.auth(ctx, actor, "groups.messages.send", receiver); err != nil {
		return Result{}, err
	}
	return s.queue(ctx, tx, actor, receiver, Command{Kind: "send", Receiver: source.ID, Text: "group_event:" + origin.ID + ":" + origin.State}, "groups.messages.send")
}
func (s *Service) frequency(tx Tx, c GroupConfig, cmd Command, preview bool) (bool, error) {
	if c.FrequencyLimit == 0 || c.FrequencySeconds == 0 {
		return false, nil
	}
	var window struct {
		Start time.Time
		Count int64
	}
	e := tx.Get(bucket(c.ID, "frequency"), cmd.Target, &window)
	if e != nil && !errors.Is(e, ErrNotFound) {
		return false, e
	}
	if !s.now().Before(window.Start.Add(time.Duration(c.FrequencySeconds) * time.Second)) {
		window.Start = s.now()
		window.Count = 0
	}
	window.Count++
	if !preview {
		if e = tx.Put(bucket(c.ID, "frequency"), cmd.Target, window); e != nil {
			return false, e
		}
	}
	return window.Count > c.FrequencyLimit, nil
}

// MemberEvent receives verified group membership from the host bot adapter.
// A web application alone cannot claim that a QQ user has already joined.
func (s *Service) MemberEvent(ctx context.Context, g string, event Event, owner string) error {
	stream := g + "/members/" + owner
	if event.SpecVersion != "1.0" || event.ID == "" || event.Revision < 1 || event.Time.IsZero() || !valid(g, 128) || event.Source != "qq-bot" || (event.TraceParent != "" && !validTraceParent(event.TraceParent)) || (event.Subject != g && event.Subject != stream) || !valid(owner, 2048) || !slices.Contains([]string{"groups.member_joined", "groups.member_left"}, event.Type) {
		return ErrInvalid
	}
	if event.TraceParent != "" && TraceParentFromContext(ctx) == "" {
		ctx = WithTraceParent(ctx, event.TraceParent)
	}
	payload, e := json.Marshal(struct {
		Owner string
		Data  json.RawMessage
	}{owner, event.Data})
	if e != nil {
		return e
	}
	event.revisionSubject = stream
	event.Data = payload
	return s.runPrepared(ctx, []string{"group:" + g, "owner:" + owner}, func(tx *preparedTx) error {
		ok, e := tx.Accept(event)
		if e != nil || !ok {
			return e
		}
		var c GroupConfig
		if e = tx.Get("config", g, &c); e != nil {
			return e
		}
		if event.Type == "groups.member_joined" {
			_, e = s.admission(ctx, tx, account.Principal{}, c, owner, joinAdmission)
			return e
		}
		var m Member
		if e = tx.Get(bucket(g, "members"), owner, &m); e != nil {
			return e
		}
		m.Joined = event.Type == "groups.member_joined"
		m.State = "removed"
		if err := tx.Delete(bucket(g, "admissions"), owner); err != nil {
			return err
		}
		return tx.Put(bucket(g, "members"), owner, m)
	})
}
