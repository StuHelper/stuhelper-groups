package groups

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
)

// DirectoryRecord joins a discoverable group configuration with the caller's own
// non-removed membership/application record when one exists.
type DirectoryRecord struct {
	Config GroupConfig
	Member *Member
}

type DirectoryGroup struct {
	ID               string `json:"id"`
	School           string `json:"school"`
	Name             string `json:"name"`
	Number           string `json:"number"`
	Category         string `json:"category"`
	Description      string `json:"description"`
	Mode             string `json:"mode"`
	RequireStudent   bool   `json:"require_student"`
	AcceptAlumni     bool   `json:"accept_alumni"`
	AcceptTemporary  bool   `json:"accept_temporary"`
	StudentStage     string `json:"student_stage_status"`
	RequiresPassword bool   `json:"requires_password"`
	PasswordHint     string `json:"password_hint,omitempty"`
	Joined           bool   `json:"joined"`
	State            string `json:"state"`
}

type DirectoryQuery struct {
	School   string
	Category string
	Cursor   string
	Limit    int
}

// Directory returns student-facing public cards for discoverable groups. Groups
// requiring student verification are shown only when the caller holds valid campus
// eligibility in that school; groups without student requirement remain publicly
// discoverable to authenticated users unless restricted by blacklist.
func (s *Service) Directory(ctx context.Context, p account.Principal, q DirectoryQuery) (Page[DirectoryGroup], error) {
	out := Page[DirectoryGroup]{Items: []DirectoryGroup{}}
	if !p.Valid() {
		return out, ErrUnauthenticated
	}
	if q.Limit < 1 || q.Limit > 100 || (!validCursor(q.Cursor, 128) || strings.Contains(q.Cursor, "/")) {
		return out, ErrInvalid
	}
	if q.School != "" && (q.School == "*" || !valid(q.School, 128)) {
		return out, ErrInvalid
	}
	if q.Category != "" && !slices.Contains([]string{"school", "department", "grade", "course", "club"}, q.Category) {
		return out, ErrInvalid
	}
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if e := s.readDirectory(call, p.Key(), q, &out); e != nil {
		if !errors.Is(e, ErrForbidden) {
			e = ErrUnavailable
		}
		return Page[DirectoryGroup]{Items: []DirectoryGroup{}}, e
	}
	return out, nil
}

func (s *Service) readDirectory(ctx context.Context, owner string, q DirectoryQuery, out *Page[DirectoryGroup]) error {
	const maxSchools = 100
	var schools []string
	var generation string
	if err := s.runRead(ctx, func(tx ReadTx) error {
		var err error
		generation, err = s.directoryGeneration(tx, owner)
		if err != nil {
			return err
		}
		schools, err = tx.DirectoryStudentSchools(owner, q, s.now(), maxSchools+1)
		return err
	}); err != nil {
		return err
	}
	if len(schools) > maxSchools {
		return ErrUnavailable
	}

	// Resolve each candidate school once without holding a database connection.
	factsBySchool := make(map[string]Facts, len(schools))
	eligibleSchools := make([]string, 0, len(schools))
	for _, school := range schools {
		facts, err := s.currentFacts(ctx, owner, school)
		if err != nil {
			return ErrUnavailable
		}
		if facts.StudentKnown && facts.Student {
			eligibleSchools = append(eligibleSchools, school)
			factsBySchool[school] = facts
		}
	}

	return s.runRead(ctx, func(tx ReadTx) error {
		latest, err := s.directoryGeneration(tx, owner)
		if err != nil {
			return err
		}
		if generation != latest {
			return ErrUnavailable
		}
		page, err := tx.DirectoryGroups(owner, q, s.now(), eligibleSchools)
		if err != nil {
			return err
		}
		for _, record := range page.Items {
			item, err := directoryCard(owner, record, factsBySchool[record.Config.School])
			if err != nil {
				return err
			}
			out.Items = append(out.Items, item)
		}
		out.NextCursor = page.NextCursor
		return nil
	})
}

func (s *Service) directoryGeneration(tx ReadTx, owner string) (string, error) {
	var block Blacklist
	err := tx.Get(bucket("*", "blacklist"), owner, &block)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	if block.Permanent || s.now().Before(block.Until) {
		return "", ErrForbidden
	}
	return eligibilityGeneration(tx, owner)
}

func directoryCard(owner string, record DirectoryRecord, facts Facts) (DirectoryGroup, error) {
	c := record.Config
	number, err := publicGroupNumber(c.Number)
	if err != nil {
		return DirectoryGroup{}, err
	}
	item := DirectoryGroup{
		ID: c.ID, School: c.School, Name: c.Name, Number: number, Category: c.Category,
		Description: c.Description, Mode: c.Mode, RequireStudent: c.RequireStudent,
		AcceptAlumni: c.AcceptAlumni, AcceptTemporary: c.AcceptTemporary,
		StudentStage: studentStageStatus(c, facts), RequiresPassword: c.Mode == "password",
	}
	if item.RequiresPassword {
		item.PasswordHint = c.PasswordHint
	}
	if m := record.Member; m != nil {
		if m.Owner != owner || !slices.Contains([]string{"requested", "awaiting_verification", "grace", "extended", "exempt", "restored", "removal_pending"}, m.State) {
			return DirectoryGroup{}, ErrUnavailable
		}
		item.Joined, item.State = m.Joined, m.State
	}
	return item, nil
}
