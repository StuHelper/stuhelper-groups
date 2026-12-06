package groups

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
)

const (
	archiveSettingsKey       = "archive-settings"
	archivePolicyMaxRevision = 9007199254740991
	archiveWorkerFreshness   = 20 * time.Second
)

type ArchiveEnrollmentSettings struct {
	Enabled   bool       `json:"enabled"`
	Platforms []string   `json:"platforms"`
	Until     *time.Time `json:"until"`
}

type ArchivePolicy struct {
	AutomaticEnrollment ArchiveEnrollmentSettings `json:"automatic_enrollment"`
	RetentionDays       *int                      `json:"retention_days"`
}

type ArchiveSettings struct {
	ArchivePolicy
	Revision int64 `json:"revision"`
}

type ArchiveSettingsInput struct {
	ArchivePolicy
	ExpectedRevision int64 `json:"expected_revision"`
}

type ArchiveSettingsRead struct {
	ArchiveSettings
	Worker ArchiveWorkerStatus `json:"worker"`
}

type ArchiveWorkerAck struct {
	Revision int64 `json:"revision"`
}

type ArchiveWorkerStatus struct {
	State            string     `json:"state"`
	ReportedRevision *int64     `json:"reported_revision"`
	ReportedAt       *time.Time `json:"reported_at"`
}

type archiveWorkerObservation struct {
	Revision int64     `json:"revision"`
	At       time.Time `json:"at"`
}

func (p ArchivePolicy) valid() bool {
	if p.RetentionDays != nil && (*p.RetentionDays < 1 || *p.RetentionDays > 365) {
		return false
	}
	e := p.AutomaticEnrollment
	if e.Platforms == nil || len(e.Platforms) > 2 || e.Enabled && (len(e.Platforms) == 0 || e.Until == nil) {
		return false
	}
	for i, value := range e.Platforms {
		if value != "qq" && value != "onebot" || slices.Contains(e.Platforms[:i], value) {
			return false
		}
	}
	return true
}

func archiveSettingsScope() GroupConfig {
	return GroupConfig{GroupSettings: GroupSettings{ID: "*", School: "*"}}
}

func readArchiveSettings(tx ReadTx) (ArchiveSettings, error) {
	var out ArchiveSettings
	err := tx.Get(archiveSettingsKey, "active", &out)
	if errors.Is(err, ErrNotFound) {
		out.AutomaticEnrollment.Platforms = []string{}
		return out, nil
	}
	if err == nil && (!out.ArchivePolicy.valid() || out.Revision < 1 || out.Revision > archivePolicyMaxRevision) {
		return ArchiveSettings{}, ErrUnavailable
	}
	return out, err
}

func (s *Service) ArchiveSettings(ctx context.Context, caller account.Principal) (ArchiveSettingsRead, error) {
	if err := s.auth(ctx, caller, "groups.configure", archiveSettingsScope()); err != nil {
		return ArchiveSettingsRead{}, err
	}
	var out ArchiveSettingsRead
	err := s.runRead(ctx, func(tx ReadTx) (err error) {
		out.ArchiveSettings, err = readArchiveSettings(tx)
		if err != nil {
			return err
		}
		var observed archiveWorkerObservation
		err = tx.Get(archiveSettingsKey, "worker", &observed)
		if errors.Is(err, ErrNotFound) {
			out.Worker.State = "unreported"
			return nil
		}
		if err != nil {
			return err
		}
		out.Worker.ReportedRevision = &observed.Revision
		out.Worker.ReportedAt = &observed.At
		switch {
		case !s.now().Before(observed.At.Add(archiveWorkerFreshness)):
			out.Worker.State = "stale"
		case observed.Revision != out.Revision:
			out.Worker.State = "behind"
		case out.Revision == 0:
			out.Worker.State = "awaiting_policy"
		default:
			out.Worker.State = "applied"
		}
		return nil
	})
	return out, err
}

// ArchiveSettingsForWorker is a host-only port. The host verifies the archive
// worker's dedicated read credential before invoking it.
func (s *Service) ArchiveSettingsForWorker(ctx context.Context) (ArchiveSettings, error) {
	var out ArchiveSettings
	err := s.runRead(ctx, func(tx ReadTx) (err error) {
		out, err = readArchiveSettings(tx)
		return err
	})
	return out, err
}

// AcknowledgeArchiveWorker saves only the observation for the current policy.
// The host verifies the worker credential before calling this port.
func (s *Service) AcknowledgeArchiveWorker(ctx context.Context, ack ArchiveWorkerAck) error {
	if ack.Revision < 0 || ack.Revision > archivePolicyMaxRevision {
		return ErrInvalid
	}
	return s.runScoped(ctx, []string{archiveSettingsKey}, func(tx Tx) error {
		current, err := readArchiveSettings(tx)
		if err != nil {
			return err
		}
		if current.Revision != ack.Revision {
			return NewErrorDetail(ErrConflict, "revision_mismatch", "revision", 0)
		}
		return tx.Put(archiveSettingsKey, "worker", archiveWorkerObservation{Revision: ack.Revision, At: s.now()})
	})
}

func (s *Service) UpdateArchiveSettings(ctx context.Context, caller account.Principal, key string, in ArchiveSettingsInput) (ArchiveSettings, error) {
	if err := s.auth(ctx, caller, "groups.configure", archiveSettingsScope()); err != nil {
		return ArchiveSettings{}, err
	}
	if !validKey(key) || !in.ArchivePolicy.valid() || in.ExpectedRevision < 0 || in.ExpectedRevision >= archivePolicyMaxRevision {
		return ArchiveSettings{}, ErrInvalid
	}
	var out ArchiveSettings
	err := s.runScoped(ctx, []string{archiveSettingsKey}, func(tx Tx) error {
		if err := s.auth(ctx, caller, "groups.configure", archiveSettingsScope()); err != nil {
			return err
		}
		replayed, err := s.replay(tx, caller.Key(), archiveSettingsKey, "*", key, in, &out)
		if err != nil || replayed {
			return err
		}
		current, err := readArchiveSettings(tx)
		if err != nil {
			return err
		}
		if current.Revision != in.ExpectedRevision {
			return NewErrorDetail(ErrConflict, "revision_mismatch", "expected_revision", 0)
		}
		if e := in.AutomaticEnrollment; e.Enabled && !e.Until.After(s.now()) {
			return ErrInvalid
		}
		out = ArchiveSettings{ArchivePolicy: in.ArchivePolicy, Revision: current.Revision + 1}
		if err = tx.Put(archiveSettingsKey, "active", out); err != nil {
			return err
		}
		if err = s.audit(tx, caller, "*", "archive-settings.configure", archiveSettingsKey, "saved"); err != nil {
			return err
		}
		if err = s.event(ctx, tx, "*", "archive_settings.changed", map[string]int64{"revision": out.Revision}); err != nil {
			return err
		}
		return s.saveReceipt(tx, caller.Key(), archiveSettingsKey, "*", key, in, out)
	})
	if err != nil {
		return ArchiveSettings{}, err
	}
	return out, nil
}
