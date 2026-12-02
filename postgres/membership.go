package postgres

import (
	"encoding/json"
	"time"
	"unicode/utf8"

	g "github.com/StuHelper/stuhelper-groups"
)

const ownerGroupsQuery = `SELECT c.id,c.data,m.data FROM groups.records m
 JOIN groups.records c ON c.bucket='config' AND c.id=left(m.bucket,length(m.bucket)-8)
 WHERE right(m.bucket,8)='/members' AND m.id=$1 AND m.data->>'owner'=$1
 AND m.data->>'state'<>'removed' AND ($4::boolean OR m.data->>'joined'='true')
 AND c.id COLLATE "C">$2 COLLATE "C" ORDER BY c.id COLLATE "C" LIMIT $3`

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
	rows, e := t.tx.Query(t.ctx, ownerGroupsQuery, owner, cursor, limit+1, includeApplicants)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var config, member []byte
		if e = rows.Scan(&id, &config, &member); e != nil {
			return out, e
		}
		if len(out.Items) == limit {
			out.NextCursor = out.Items[limit-1].Config.ID
			break
		}
		var item g.OwnerGroupRecord
		if e = json.Unmarshal(config, &item.Config); e != nil {
			return out, e
		}
		if e = json.Unmarshal(member, &item.Member); e != nil {
			return out, e
		}
		item.Config.ID = id
		out.Items = append(out.Items, item)
	}
	if e = rows.Err(); e != nil {
		return g.Page[g.OwnerGroupRecord]{Items: []g.OwnerGroupRecord{}}, e
	}
	return out, nil
}

const directoryFilter = `
 WHERE c.bucket='config' AND c.data->>'discoverable'='true'
 AND ($2='' OR c.data->>'school'=$2)
 AND ($3='' OR COALESCE(c.data->>'category','')=$3)
 AND c.id COLLATE "C">$4 COLLATE "C"
 AND NOT EXISTS (
  SELECT 1 FROM groups.records b WHERE b.bucket=c.id||'/blacklist' AND b.id=$1
  AND (b.data->>'permanent'='true' OR (b.data->>'until')::timestamptz>$5)
 )`

func (t *transaction) DirectoryStudentSchools(owner string, q g.DirectoryQuery, now time.Time, limit int) ([]string, error) {
	rows, err := t.tx.Query(t.ctx, `SELECT DISTINCT c.data->>'school' AS school FROM groups.records c`+
		directoryFilter+` AND c.data->>'require_student'='true' ORDER BY school LIMIT $6`,
		owner, q.School, q.Category, q.Cursor, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var schools []string
	for rows.Next() {
		var school string
		if err := rows.Scan(&school); err != nil {
			return nil, err
		}
		schools = append(schools, school)
	}
	return schools, rows.Err()
}

const directoryGroupsQuery = `SELECT c.id,c.data,m.data FROM groups.records c
 LEFT JOIN groups.records m ON m.bucket=c.id||'/members' AND m.id=$1 AND m.data->>'owner'=$1 AND m.data->>'state'<>'removed'` +
	directoryFilter + `
 AND (c.data->>'require_student' IS DISTINCT FROM 'true' OR c.data->>'school'=ANY($6::text[]))
 ORDER BY c.id COLLATE "C" LIMIT $7`

func (t *transaction) DirectoryGroups(owner string, q g.DirectoryQuery, now time.Time, eligibleSchools []string) (g.Page[g.DirectoryRecord], error) {
	var page g.Page[g.DirectoryRecord]
	if q.Limit < 1 || q.Limit > 100 || utf8.RuneCountInString(q.Cursor) > 128 {
		return page, g.ErrInvalid
	}
	rows, e := t.tx.Query(t.ctx, directoryGroupsQuery, owner, q.School, q.Category, q.Cursor, now, eligibleSchools, q.Limit+1)
	if e != nil {
		return page, e
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Items) == q.Limit {
			page.NextCursor = page.Items[q.Limit-1].Config.ID
			break
		}
		var id string
		var config, member []byte
		if e = rows.Scan(&id, &config, &member); e != nil {
			return g.Page[g.DirectoryRecord]{}, e
		}
		var item g.DirectoryRecord
		if e = json.Unmarshal(config, &item.Config); e != nil {
			return g.Page[g.DirectoryRecord]{}, e
		}
		item.Config.ID = id
		if len(member) > 0 {
			var m g.Member
			if e = json.Unmarshal(member, &m); e != nil {
				return g.Page[g.DirectoryRecord]{}, e
			}
			item.Member = &m
		}
		page.Items = append(page.Items, item)
	}
	if e = rows.Err(); e != nil {
		return g.Page[g.DirectoryRecord]{}, e
	}
	return page, nil
}
