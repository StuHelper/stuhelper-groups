package postgres

import (
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/postgres/internal/db"
)

// OwnerGroups and the personal page share one query, index and cursor policy.
func (t *transaction) OwnerGroups(owner, cursor string, limit int, includeApplicants bool) (g.Page[g.ManagedGroup], error) {
	out := g.Page[g.ManagedGroup]{Items: []g.ManagedGroup{}}
	records, e := t.OwnerGroupRecords(owner, cursor, limit, includeApplicants)
	if e != nil {
		return out, e
	}
	for _, record := range records.Items {
		out.Items = append(out.Items, g.ManagedGroup{ID: record.Config.ID, School: record.Config.School})
	}
	out.NextCursor = records.NextCursor
	return out, nil
}

func (t *transaction) OwnerGroupRecords(owner, cursor string, limit int, includeApplicants bool) (g.Page[g.OwnerGroupRecord], error) {
	out := g.Page[g.OwnerGroupRecord]{Items: []g.OwnerGroupRecord{}}
	if limit < 1 || limit > 100 || utf8.RuneCountInString(cursor) > 128 {
		return out, g.ErrInvalid
	}
	rows, e := t.q.ListOwnerGroupRecords(t.ctx, db.ListOwnerGroupRecordsParams{
		ID:      owner,
		Column2: cursor,
		Limit:   int32(limit + 1),
		Column4: includeApplicants,
	})
	if e != nil {
		return out, e
	}
	for _, row := range rows {
		if len(out.Items) == limit {
			out.NextCursor = out.Items[limit-1].Config.ID
			break
		}
		var item g.OwnerGroupRecord
		if e = json.Unmarshal(row.ConfigData, &item.Config); e != nil {
			return out, e
		}
		if e = json.Unmarshal(row.MemberData, &item.Member); e != nil {
			return out, e
		}
		item.Config.ID = row.ID
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (t *transaction) DirectoryVersion(owner string, now time.Time) (string, error) {
	row, err := t.q.GetDirectoryVersion(t.ctx, db.GetDirectoryVersionParams{
		ID:      owner,
		Column2: ts(now),
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d", row.Revision, row.ActiveBlocks), nil
}

func (t *transaction) DirectoryStudentSchools(owner string, q g.DirectoryQuery, now time.Time, limit int) ([]string, error) {
	return t.q.ListDirectoryStudentSchools(t.ctx, db.ListDirectoryStudentSchoolsParams{
		ID:      owner,
		Column2: q.School,
		Column3: q.Category,
		Column4: q.Cursor,
		Column5: ts(now),
		Limit:   int32(limit),
	})
}

func (t *transaction) DirectoryGroups(owner string, q g.DirectoryQuery, now time.Time, eligibleSchools []string) (g.Page[g.DirectoryRecord], error) {
	var page g.Page[g.DirectoryRecord]
	if q.Limit < 1 || q.Limit > 100 || utf8.RuneCountInString(q.Cursor) > 128 {
		return page, g.ErrInvalid
	}
	if eligibleSchools == nil {
		eligibleSchools = []string{}
	}
	rows, e := t.q.ListDirectoryGroups(t.ctx, db.ListDirectoryGroupsParams{
		ID:      owner,
		Column2: q.School,
		Column3: q.Category,
		Column4: q.Cursor,
		Column5: ts(now),
		Column6: eligibleSchools,
		Limit:   int32(q.Limit + 1),
	})
	if e != nil {
		return page, e
	}
	for _, row := range rows {
		if len(page.Items) == q.Limit {
			page.NextCursor = page.Items[q.Limit-1].Config.ID
			break
		}
		var item g.DirectoryRecord
		if e = json.Unmarshal(row.ConfigData, &item.Config); e != nil {
			return g.Page[g.DirectoryRecord]{}, e
		}
		item.Config.ID = row.ID
		if len(row.MemberData) > 0 {
			var m g.Member
			if e = json.Unmarshal(row.MemberData, &m); e != nil {
				return g.Page[g.DirectoryRecord]{}, e
			}
			item.Member = &m
		}
		page.Items = append(page.Items, item)
	}
	return page, nil
}
