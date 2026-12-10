package postgres

import (
	"context"
	"encoding/json"
	"sort"

	aq "github.com/StuHelper/stuhelper-groups/accountquery"
	"github.com/StuHelper/stuhelper-groups/postgres/internal/db"
)

// ReadAccount filters authoritative module facts before the stable exclusive page.
func (r *Repository) ReadAccount(ctx context.Context, s aq.Selection) ([]aq.Record, error) {
	scopes, _ := json.Marshal(s.Scopes)
	sensitive, _ := json.Marshal(s.SensitiveScopes)
	p, err := aq.Parse(s.Query.Value)
	if err != nil {
		return nil, aq.ErrInvalid
	}
	rows, err := db.New(r.Pool).ReadAccountRecords(ctx, db.ReadAccountRecordsParams{
		ID:      s.Query.Value,
		Column2: s.Query.After,
		Column3: scopes,
		Column4: aq.Domain,
		Limit:   int32(s.Query.Limit),
		Column6: sensitive,
		Column7: p.Issuer,
		Column8: p.Subject,
	})
	if err != nil {
		return nil, aq.ErrUnavailable
	}
	out := make([]aq.Record, 0, len(rows))
	for _, row := range rows {
		v := aq.Record{
			ID:        row.ID,
			Subject:   s.Query.Value,
			Source:    aq.Domain,
			ChangedAt: row.Changed.Time,
			Current:   row.Current,
			Scope: aq.Scope{
				School: row.School,
				Group:  row.Grp,
				Module: aq.Domain,
			},
		}
		var values map[string]*string
		if json.Unmarshal(row.Fields, &values) != nil {
			return nil, aq.ErrUnavailable
		}
		names := make([]string, 0, len(values))
		for name := range values {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if values[name] != nil {
				v.Fields = append(v.Fields, aq.Field{Name: name, Category: "business", Value: *values[name]})
			}
		}
		out = append(out, v)
	}
	return out, nil
}
