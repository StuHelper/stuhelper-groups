package groups

import (
	"context"

	"github.com/StuHelper/stuhelper-platform/account"
)

// fillAccountLabels queries only principals present in the authorized list.
func fillAccountLabels[T any](ctx context.Context, reader AccountLabels, items []T) (bool, error) {
	if reader == nil {
		return false, nil
	}
	owners := make([]account.Principal, 0, len(items))
	fields := make(map[account.Principal][]*string, len(items))
	add := func(key string, label *string) {
		p, err := account.Parse(key)
		if err != nil {
			return
		}
		if len(fields[p]) == 0 {
			owners = append(owners, p)
		}
		fields[p] = append(fields[p], label)
	}
	for i := range items {
		switch item := any(&items[i]).(type) {
		case *Member:
			add(item.Owner, &item.DisplayLabel)
		case *Blacklist:
			add(item.ID, &item.DisplayLabel)
		case *Watch:
			add(item.ID, &item.DisplayLabel)
		case *Hit:
			add(item.Owner, &item.DisplayLabel)
		case *Report:
			add(item.Reporter, &item.ReporterDisplayLabel)
			add(item.Target, &item.TargetDisplayLabel)
		case *Action:
			add(item.Actor.Key(), &item.ActorDisplayLabel)
			add(item.Command.Target, &item.TargetDisplayLabel)
		}
	}
	if len(owners) == 0 {
		return false, nil
	}
	labels, err := reader.DisplayLabels(ctx, owners)
	if err != nil {
		return false, err
	}
	for owner, targets := range fields {
		for _, field := range targets {
			*field = labels[owner]
		}
	}
	return true, nil
}
