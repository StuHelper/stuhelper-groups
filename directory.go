package groups

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/cache"
	"github.com/StuHelper/stuhelper-platform/transport"
)

type DirectoryVersionTx interface {
	DirectoryVersion(owner string, now time.Time) (string, error)
}

type staleDirectoryPayload struct {
	payload transport.EncodedPayload
}

func (e *staleDirectoryPayload) Error() string { return "stale directory snapshot" }

func (s *Service) directoryPayloadCache() *cache.ReadThroughCache[string, transport.EncodedPayload] {
	s.dirCacheOnce.Do(func() {
		s.dirCache = cache.New[string, transport.EncodedPayload](1024, 30*time.Second, func() time.Time { return s.now() })
	})
	return s.dirCache
}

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

// DirectoryEncoded returns a pre-encoded JSON payload and ETag revision after
// live authentication, blacklist/eligibility checks, and L3 singleflight+LRU
// caching so HTTP handlers serve 304/200 with zero duplicate JSON marshaling.
func (s *Service) DirectoryEncoded(ctx context.Context, p account.Principal, q DirectoryQuery) (transport.EncodedPayload, error) {
	if !p.Valid() {
		return transport.EncodedPayload{}, ErrUnauthenticated
	}
	if q.Limit < 1 || q.Limit > 100 || (!validCursor(q.Cursor, 128) || strings.Contains(q.Cursor, "/")) {
		return transport.EncodedPayload{}, ErrInvalid
	}
	if q.School != "" && (q.School == "*" || !valid(q.School, 128)) {
		return transport.EncodedPayload{}, ErrInvalid
	}
	if q.Category != "" && !slices.Contains([]string{"school", "department", "grade", "course", "club"}, q.Category) {
		return transport.EncodedPayload{}, ErrInvalid
	}
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	owner := p.Key()
	const maxSchools = 100
	var schools []string
	var generation string
	var version string
	hasVersion := false
	now := s.now()
	if err := s.runRead(call, func(tx ReadTx) error {
		var err error
		generation, err = s.directoryGeneration(tx, owner)
		if err != nil {
			return err
		}
		if vt, ok := tx.(DirectoryVersionTx); ok {
			version, err = vt.DirectoryVersion(owner, now)
			if err != nil {
				return err
			}
			hasVersion = true
		}
		schools, err = tx.DirectoryStudentSchools(owner, q, now, maxSchools+1)
		return err
	}); err != nil {
		if !errors.Is(err, ErrForbidden) {
			err = ErrUnavailable
		}
		return transport.EncodedPayload{}, err
	}
	if len(schools) > maxSchools {
		return transport.EncodedPayload{}, ErrUnavailable
	}
	factsBySchool := make(map[string]Facts, len(schools))
	eligibleSchools := make([]string, 0, len(schools))
	for _, school := range schools {
		facts, err := s.currentFacts(call, owner, school)
		if err != nil {
			return transport.EncodedPayload{}, ErrUnavailable
		}
		if facts.StudentKnown && facts.Student {
			eligibleSchools = append(eligibleSchools, school)
			factsBySchool[school] = facts
		}
	}
	loadPayload := func(loadCtx context.Context) (transport.EncodedPayload, error) {
		out := Page[DirectoryGroup]{Items: []DirectoryGroup{}}
		var latestVersion string
		if err := s.runRead(loadCtx, func(tx ReadTx) error {
			latestGen, err := s.directoryGeneration(tx, owner)
			if err != nil {
				return err
			}
			if generation != latestGen {
				return ErrUnavailable
			}
			if hasVersion {
				if vt, ok := tx.(DirectoryVersionTx); ok {
					latestVersion, err = vt.DirectoryVersion(owner, s.now())
					if err != nil {
						return err
					}
				}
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
		}); err != nil {
			if !errors.Is(err, ErrForbidden) {
				err = ErrUnavailable
			}
			return transport.EncodedPayload{}, err
		}
		payload, err := transport.EncodeJSONPayload("pending", out)
		if err != nil {
			return transport.EncodedPayload{}, ErrUnavailable
		}
		sum := sha256.Sum256(payload.RawJSON)
		payload.ETagRevision = hex.EncodeToString(sum[:16])
		if hasVersion && latestVersion != version {
			return transport.EncodedPayload{}, &staleDirectoryPayload{payload: payload}
		}
		return payload, nil
	}
	if !hasVersion {
		return loadPayload(call)
	}
	cacheKey := hash([]any{owner, q.School, q.Category, q.Cursor, q.Limit, generation, version, eligibleSchools, factsBySchool})
	payload, err := s.directoryPayloadCache().Get(call, cacheKey, loadPayload)
	if err != nil {
		var stale *staleDirectoryPayload
		if errors.As(err, &stale) {
			return stale.payload, nil
		}
		return transport.EncodedPayload{}, err
	}
	return payload, nil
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
