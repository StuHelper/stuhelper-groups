package groups

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
)

const governancePolicyAction = "governance-policy.configure"

var (
	governanceBotID    = regexp.MustCompile(`^[1-9][0-9]{4,31}$`)
	governanceOneBotID = regexp.MustCompile(`^[1-9][0-9]{4,19}$`)
	governancePolicyID = regexp.MustCompile(`^[0-9a-f]{64}$`)
	governanceQQID     = regexp.MustCompile(`^[a-fA-F0-9]{32}$`)
)

type GovernanceTarget struct {
	Platform string `json:"platform"`
	Bot      string `json:"bot"`
	Group    string `json:"group"`
}

func (target GovernanceTarget) canonical() (GovernanceTarget, bool) {
	if !governanceBotID.MatchString(target.Bot) {
		return GovernanceTarget{}, false
	}
	switch target.Platform {
	case "qq", "official":
		if governanceQQID.MatchString(target.Group) {
			target.Platform = "qq"
			target.Group = strings.ToLower(target.Group)
			return target, true
		}
	case "onebot":
		if governanceOneBotID.MatchString(target.Group) {
			return target, true
		}
	}
	return GovernanceTarget{}, false
}

// UniqueGovernanceTarget assigns a physical room only when it has one business owner.
func UniqueGovernanceTarget(routes map[string]GovernanceTarget, group string) (GovernanceTarget, bool) {
	target, ok := routes[group].canonical()
	if !ok {
		return GovernanceTarget{}, false
	}
	for otherGroup, route := range routes {
		if otherGroup == group {
			continue
		}
		if other, valid := route.canonical(); valid && other == target {
			return GovernanceTarget{}, false
		}
	}
	return target, true
}

type GovernanceFlags struct {
	NicknameAds bool `json:"nickname_ads"`
	MessageAds  bool `json:"message_ads"`
	Recall      bool `json:"recall"`
	ClearCard   bool `json:"clear_card"`
}

type GovernancePolicy struct {
	GovernanceFlags
	Revision int64 `json:"revision"`
}

type GovernancePolicyInput struct {
	GovernanceFlags
	ExpectedRevision int64 `json:"expected_revision"`
}

type GovernancePolicyView struct {
	Configurable       bool              `json:"configurable"`
	ClearCardAvailable bool              `json:"clear_card_available"`
	Local              *GovernanceFlags  `json:"local"`
	Desired            *GovernancePolicy `json:"desired"`
	AppliedRevision    *int64            `json:"applied_revision"`
	State              string            `json:"state"`
}

type GovernanceWorkerSnapshot struct {
	PolicyID *string           `json:"policy_id"`
	Target   *GovernanceTarget `json:"target"`
	Desired  *GovernancePolicy `json:"desired"`
}

type GovernanceWorkerAck struct {
	PolicyID string           `json:"policy_id"`
	Revision int64            `json:"revision"`
	Local    *GovernanceFlags `json:"local,omitempty"`
}

type governanceRecord struct {
	Target GovernanceTarget `json:"target"`
	Policy GovernancePolicy `json:"policy"`
}

type governanceObservation struct {
	Target   GovernanceTarget `json:"target"`
	Revision int64            `json:"revision"`
	Local    *GovernanceFlags `json:"local,omitempty"`
	At       time.Time        `json:"at"`
}

func (s *Service) governanceTarget(group string) (GovernanceTarget, bool) {
	if s.GovernanceTarget == nil {
		return GovernanceTarget{}, false
	}
	target, mapped := s.GovernanceTarget(group)
	if !mapped {
		return GovernanceTarget{}, false
	}
	return target.canonical()
}

func readGovernanceRecord(tx ReadTx, group string) (governanceRecord, error) {
	var record governanceRecord
	err := tx.Get(bucket(group, "governance-policy"), "desired", &record)
	if errors.Is(err, ErrNotFound) {
		return governanceRecord{}, nil
	}
	if err == nil && (record.Policy.Revision < 1 || record.Policy.Revision > archivePolicyMaxRevision) {
		return governanceRecord{}, ErrUnavailable
	}
	return record, err
}

func (s *Service) authorizeGovernance(ctx context.Context, tx ReadTx, p account.Principal, group string) error {
	var scope GroupConfig
	if err := tx.Get("config", group, &scope); err != nil {
		return err
	}
	return s.auth(ctx, p, "groups.configure", scope)
}

func (s *Service) GovernancePolicy(ctx context.Context, caller account.Principal, group string) (GovernancePolicyView, error) {
	if !caller.Valid() {
		return GovernancePolicyView{}, ErrUnauthenticated
	}
	if !valid(group, 128) {
		return GovernancePolicyView{}, ErrInvalid
	}
	out := GovernancePolicyView{State: "local"}
	err := s.runRead(ctx, func(tx ReadTx) error {
		if err := s.authorizeGovernance(ctx, tx, caller, group); err != nil {
			return err
		}
		target, mapped := s.governanceTarget(group)
		if !mapped {
			return nil
		}
		out.Configurable = true
		out.ClearCardAvailable = target.Platform == "onebot"
		current, err := readGovernanceRecord(tx, group)
		if err != nil {
			return err
		}
		if current.Target == target {
			out.Desired = &current.Policy
			out.State = "pending"
		}
		var observation governanceObservation
		err = tx.Get(bucket(group, "governance-policy"), "worker", &observation)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil || observation.Target != target {
			return err
		}
		fresh := s.now().Before(observation.At.Add(archiveWorkerFreshness))
		if out.Desired == nil {
			if observation.Revision == 0 && fresh {
				out.Local = observation.Local
			}
			return nil
		}
		if observation.Revision != current.Policy.Revision {
			return nil
		}
		out.AppliedRevision = &observation.Revision
		if fresh {
			out.State = "applied"
		} else {
			out.State = "stale"
		}
		return nil
	})
	return out, err
}

func (s *Service) UpdateGovernancePolicy(ctx context.Context, caller account.Principal, group, key string, input GovernancePolicyInput) (GovernancePolicy, error) {
	if !caller.Valid() {
		return GovernancePolicy{}, ErrUnauthenticated
	}
	if !valid(group, 128) || !validKey(key) || input.ExpectedRevision < 0 || input.ExpectedRevision >= archivePolicyMaxRevision {
		return GovernancePolicy{}, ErrInvalid
	}
	var out GovernancePolicy
	err := s.runScoped(ctx, []string{group}, func(tx Tx) error {
		if err := s.authorizeGovernance(ctx, tx, caller, group); err != nil {
			return err
		}
		target, mapped := s.governanceTarget(group)
		if !mapped || input.ClearCard && target.Platform != "onebot" {
			return ErrUnprocessable
		}
		request := struct {
			GovernancePolicyInput
			Target GovernanceTarget
		}{input, target}
		replayed, err := s.replay(tx, caller.Key(), governancePolicyAction, group, key, request, &out)
		if err != nil || replayed {
			return err
		}
		current, err := readGovernanceRecord(tx, group)
		if err != nil {
			return err
		}
		expected := int64(0)
		if current.Target == target {
			expected = current.Policy.Revision
		}
		if expected != input.ExpectedRevision || current.Policy.Revision >= archivePolicyMaxRevision {
			return NewErrorDetail(ErrConflict, "revision_mismatch", "expected_revision", 0)
		}
		out = GovernancePolicy{GovernanceFlags: input.GovernanceFlags, Revision: current.Policy.Revision + 1}
		if err = tx.Put(bucket(group, "governance-policy"), "desired", governanceRecord{Target: target, Policy: out}); err != nil {
			return err
		}
		if err = s.audit(tx, caller, group, governancePolicyAction, group, fmt.Sprintf("revision %d", out.Revision)); err != nil {
			return err
		}
		if err = s.event(ctx, tx, group, "governance_policy.changed", map[string]int64{"revision": out.Revision}); err != nil {
			return err
		}
		return s.saveReceipt(tx, caller.Key(), governancePolicyAction, group, key, request, out)
	})
	if err != nil {
		return GovernancePolicy{}, err
	}
	return out, nil
}

// policyIdentity namespaces the worker's revision history for one registration.
func policyIdentity(group string, target GovernanceTarget) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(group+"\x00"+target.Platform+"\x00"+target.Bot+"\x00"+target.Group)))
}

// GovernancePolicyForWorker reads only the business group bound by the host.
func (s *Service) GovernancePolicyForWorker(ctx context.Context, group string) (GovernanceWorkerSnapshot, error) {
	var out GovernanceWorkerSnapshot
	target, mapped := s.governanceTarget(group)
	if !mapped {
		return out, nil
	}
	err := s.runRead(ctx, func(tx ReadTx) error {
		var registered GroupConfig
		err := tx.Get("config", group, &registered)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		identity := policyIdentity(group, target)
		out.Target = &target
		out.PolicyID = &identity
		current, err := readGovernanceRecord(tx, group)
		if err == nil && current.Target == target {
			out.Desired = &current.Policy
		}
		return err
	})
	return out, err
}

func (s *Service) AcknowledgeGovernanceWorker(ctx context.Context, group string, ack GovernanceWorkerAck) error {
	if !governancePolicyID.MatchString(ack.PolicyID) || ack.Revision < 0 || ack.Revision > archivePolicyMaxRevision || (ack.Revision == 0) != (ack.Local != nil) {
		return ErrInvalid
	}
	return s.runScoped(ctx, []string{group}, func(tx Tx) error {
		target, mapped := s.governanceTarget(group)
		if !mapped {
			return ErrUnprocessable
		}
		var registered GroupConfig
		if err := tx.Get("config", group, &registered); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrUnprocessable
			}
			return err
		}
		current, err := readGovernanceRecord(tx, group)
		if err != nil {
			return err
		}
		expected := int64(0)
		if current.Target == target {
			expected = current.Policy.Revision
		}
		if ack.PolicyID != policyIdentity(group, target) || expected != ack.Revision {
			return NewErrorDetail(ErrConflict, "revision_mismatch", "revision", 0)
		}
		observation := governanceObservation{Target: target, Revision: ack.Revision, At: s.now()}
		if ack.Local != nil {
			local := *ack.Local
			local.ClearCard = local.ClearCard && target.Platform == "onebot"
			observation.Local = &local
		}
		return tx.Put(bucket(group, "governance-policy"), "worker", observation)
	})
}
