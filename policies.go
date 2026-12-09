package groups

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/StuHelper/stuhelper-platform/policy"
)

const (
	PolicyRecalledMessageViewTTLSeconds = "groups.recalled_message_view_ttl_seconds"
	PolicyGracePeriodDays               = "groups.grace_period_days"

	defaultRecalledMessageViewTTLSeconds = 86400
	minRecalledMessageViewTTLSeconds     = 60
	maxRecalledMessageViewTTLSeconds     = 2592000

	defaultGracePeriodDays = 7
	minGracePeriodDays     = 1
	maxGracePeriodDays     = 365
)

// PolicyDescriptors returns the dynamic groups policies managed through the
// platform policy center.
func PolicyDescriptors() []policy.Descriptor {
	minRecallTTL := int64(minRecalledMessageViewTTLSeconds)
	maxRecallTTL := int64(maxRecalledMessageViewTTLSeconds)
	minGraceDays := int64(minGracePeriodDays)
	maxGraceDays := int64(maxGracePeriodDays)
	return []policy.Descriptor{
		{
			Key:            PolicyRecalledMessageViewTTLSeconds,
			Module:         "groups",
			Scope:          policy.SchoolOverridable,
			ValueType:      policy.DurationSeconds,
			Unit:           "seconds",
			Default:        json.RawMessage(strconv.Itoa(defaultRecalledMessageViewTTLSeconds)),
			Min:            &minRecallTTL,
			Max:            &maxRecallTTL,
			TitleKey:       "policy.groups.recalled_message_view_ttl_seconds.title",
			DescriptionKey: "policy.groups.recalled_message_view_ttl_seconds.description",
		},
		{
			Key:            PolicyGracePeriodDays,
			Module:         "groups",
			Scope:          policy.SchoolOverridable,
			ValueType:      policy.Int,
			Unit:           "days",
			Default:        json.RawMessage(strconv.Itoa(defaultGracePeriodDays)),
			Min:            &minGraceDays,
			Max:            &maxGraceDays,
			TitleKey:       "policy.groups.grace_period_days.title",
			DescriptionKey: "policy.groups.grace_period_days.description",
		},
	}
}

func (s *Service) policyGraceSeconds(ctx context.Context, school string) (int64, error) {
	days, err := (policy.Getter[int]{Store: s.Policies, Key: PolicyGracePeriodDays}).Get(ctx, school)
	if err != nil || days < minGracePeriodDays || days > maxGracePeriodDays {
		return 0, ErrUnavailable
	}
	return int64(days) * 86400, nil
}

func (s *Service) effectiveGraceSeconds(ctx context.Context, c GroupConfig) (int64, error) {
	if s.Policies == nil {
		return c.GraceSeconds, nil
	}
	return s.policyGraceSeconds(ctx, c.School)
}

func (s *Service) effectiveGraceSecondsTx(ctx context.Context, tx ReadTx, c GroupConfig) (int64, error) {
	if s.Policies == nil {
		return c.GraceSeconds, nil
	}
	if t, ok := tx.(*preparedTx); ok {
		if obs, seen := t.cachedGrace[c.School]; seen {
			return obs.value, obs.err
		}
		t.neededGrace[c.School] = true
		return 0, errPrepareTransaction
	}
	return s.policyGraceSeconds(ctx, c.School)
}

func (s *Service) recalledMessageViewTTL(ctx context.Context, school string) (time.Duration, bool, error) {
	if s.Policies == nil {
		return 0, false, nil
	}
	secs, err := (policy.Getter[int]{Store: s.Policies, Key: PolicyRecalledMessageViewTTLSeconds}).Get(ctx, school)
	if err != nil || secs < minRecalledMessageViewTTLSeconds || secs > maxRecalledMessageViewTTLSeconds {
		return 0, true, ErrUnavailable
	}
	return time.Duration(secs) * time.Second, true, nil
}

func (s *Service) recalledMessageViewTTLTx(ctx context.Context, tx ReadTx, school string) (time.Duration, bool, error) {
	if s.Policies == nil {
		return 0, false, nil
	}
	if t, ok := tx.(*preparedTx); ok {
		if obs, seen := t.cachedRecalledTTL[school]; seen {
			return obs.value, obs.has, obs.err
		}
		t.neededRecalledTTL[school] = true
		return 0, true, errPrepareTransaction
	}
	return s.recalledMessageViewTTL(ctx, school)
}

func (s *Service) messageVisibleAt(c GroupConfig, m Message, now time.Time, recalledTTL time.Duration, hasRecalledTTL bool) bool {
	if c.RetentionSeconds == 0 || !now.Before(m.Expires) {
		return false
	}
	if m.Recalled && hasRecalledTTL {
		ref := m.RecalledAt
		if ref == nil || ref.IsZero() {
			ref = m.Created
		}
		if ref != nil && !ref.IsZero() && !now.Before(ref.Add(recalledTTL)) {
			return false
		}
	}
	return true
}

func (s *Service) checkMessageReadableTx(ctx context.Context, tx ReadTx, c GroupConfig, m Message) error {
	now := s.now()
	if c.RetentionSeconds == 0 || !now.Before(m.Expires) {
		return ErrNotFound
	}
	if !m.Recalled {
		return nil
	}
	ttl, has, err := s.recalledMessageViewTTLTx(ctx, tx, c.School)
	if err != nil {
		return err
	}
	if !s.messageVisibleAt(c, m, now, ttl, has) {
		return ErrNotFound
	}
	return nil
}
