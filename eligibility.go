package groups

import (
	"context"
	"errors"
	"slices"
)

const (
	eligible   = "eligible"
	ineligible = "ineligible"
	unknown    = "unknown"
	closed     = "account_closed"
)

type factKey struct{ owner, school string }
type eligibilityAssessment struct {
	state                     string
	missing, unknown, actions []string
}

func assessment() eligibilityAssessment {
	return eligibilityAssessment{state: eligible, missing: []string{}, unknown: []string{}, actions: []string{}}
}
func (a *eligibilityAssessment) action(value string) {
	if !slices.Contains(a.actions, value) {
		a.actions = append(a.actions, value)
	}
}

// assessEligibility is the single prerequisite decision used by admission,
// execution-time checks and the user's read-only progress view. No write occurs.
func (s *Service) assessEligibility(ctx context.Context, tx ReadTx, c GroupConfig, m Member, cache map[factKey]Facts) (eligibilityAssessment, error) {
	out := assessment()
	key := factKey{m.Owner, c.School}
	facts, found := cache[key]
	if !found {
		var e error
		facts, e = s.transactionFacts(ctx, tx, key)
		if e != nil {
			return assessment(), e
		}
		if cache != nil {
			cache[key] = facts
		}
	}
	if facts.AccountClosed {
		out.state = closed
		return out, nil
	}
	restricted, err := s.restricted(tx, c.ID, m.Owner)
	if err != nil {
		return out, err
	}
	if restricted {
		out.state = ineligible
		out.missing = append(out.missing, "restricted")
		out.action("contact_group_admin")
		return out, nil
	}
	switch s.botPlatform(c.ID) {
	case "onebot":
		if !facts.OneBotBound {
			out.missing = append(out.missing, "qq_onebot")
			out.action("bind_qq_onebot")
		}
	case "official":
		if !facts.OfficialBound {
			out.missing = append(out.missing, "qq_official")
			out.action("bind_qq_official")
		}
	default:
		if c.BotEnabled {
			out.unknown = append(out.unknown, "bot_channel")
			out.action("refresh")
		}
	}
	if c.RequireQQConnect && !facts.ConnectBound {
		out.missing = append(out.missing, "qq_connect")
		out.action("bind_qq_connect")
	}
	if c.RequireStudent {
		switch {
		case !facts.StudentKnown:
			out.unknown = append(out.unknown, "student_eligibility")
			out.action("refresh")
		case !facts.Student:
			out.missing = append(out.missing, "student_verification")
			out.action("verify_student")
		default:
			switch stage := studentStageStatus(c, facts); stage {
			case unknown:
				out.unknown = append(out.unknown, "student_stage")
				out.action("refresh")
			case "alumni_not_accepted", "temporary_not_accepted":
				out.missing = append(out.missing, stage)
				out.action("contact_group_admin")
			}
		}
	}
	needsPassword := c.Mode == "password" && (!m.Password || m.PasswordEpoch < c.PasswordEpoch)
	if needsPassword && m.Joined {
		var history admissionHistory
		err := tx.Get(bucket(c.ID, "admissions"), m.Owner, &history)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return out, err
		}
		needsPassword = !history.Admitted && m.State != "restored"
	}
	if needsPassword {
		out.missing = append(out.missing, "password")
		if c.PasswordSet {
			out.action("submit_password")
		} else {
			out.action("contact_group_admin")
		}
	}
	if len(out.unknown) > 0 {
		out.state = unknown
	} else if len(out.missing) > 0 {
		out.state = ineligible
	}
	return out, nil
}

func (s *Service) botPlatform(group string) string {
	if s.BotPlatform != nil {
		switch platform := s.BotPlatform(group); platform {
		case "onebot", "official":
			return platform
		}
	}
	return ""
}

// studentStageStatus annotates discoverable groups with the same rules that admission uses.
func studentStageStatus(c GroupConfig, facts Facts) string {
	switch {
	case !c.RequireStudent:
		return "not_required"
	case !facts.StageKnown:
		return unknown
	case facts.Alumni && !c.AcceptAlumni:
		return "alumni_not_accepted"
	case facts.Temporary && !c.AcceptTemporary:
		return "temporary_not_accepted"
	default:
		return eligible
	}
}

func (s *Service) restricted(tx ReadTx, id, owner string) (bool, error) {
	for _, group := range []string{id, "*"} {
		var block Blacklist
		e := tx.Get(bucket(group, "blacklist"), owner, &block)
		if e == nil && (block.Permanent || s.now().Before(block.Until)) {
			return true, nil
		}
		if e != nil && !errors.Is(e, ErrNotFound) {
			return false, e
		}
	}
	return false, nil
}

func (s *Service) canPlay(ctx context.Context, tx Tx, c GroupConfig, m Member) (bool, error) {
	if !m.Joined || m.State == "removed" {
		return false, nil
	}
	result, err := s.assessEligibility(ctx, tx, c, m, nil)
	if err != nil {
		return false, err
	}
	return result.state == eligible || m.Exempt && result.state != closed && !slices.Contains(result.missing, "restricted"), nil
}
