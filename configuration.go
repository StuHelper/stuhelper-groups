package groups

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/policy"
)

type configRecord struct {
	GroupConfig
	PasswordDigest string `json:"password_digest"`
}

var groupNumber = regexp.MustCompile(`^[0-9]{5,20}$`)

func maskNumber(number string) string {
	return strings.Repeat("*", len(number)-4) + number[len(number)-4:]
}
func passwordDigest(password string) (string, error) {
	salt := make([]byte, 16)
	if _, e := rand.Read(salt); e != nil {
		return "", e
	}
	key, e := pbkdf2.Key(sha256.New, password, salt, 600000, 32)
	if e != nil {
		return "", e
	}
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(key), nil
}
func checkPassword(password, digest string) bool {
	saltText, keyText, ok := strings.Cut(digest, ":")
	if !ok {
		return false
	}
	salt, e := hex.DecodeString(saltText)
	if e != nil || len(salt) != 16 {
		return false
	}
	stored, e := hex.DecodeString(keyText)
	if e != nil || len(stored) != 32 {
		return false
	}
	key, e := pbkdf2.Key(sha256.New, password, salt, 600000, 32)
	return e == nil && subtle.ConstantTimeCompare(stored, key) == 1
}

func (s *Service) Configure(ctx context.Context, p account.Principal, key string, in GroupConfigInput) (GroupConfig, error) {
	var out GroupConfig
	if !p.Valid() {
		return out, ErrUnauthenticated
	}
	if !validKey(key) {
		return out, ErrInvalid
	}
	// Top-level API paths cannot double as group identifiers.
	if !valid(in.ID, 128) || in.ID == "*" || in.ID == "directory" || in.ID == "me" || in.ID == "operations" || in.ID == "blacklists" {
		return out, NewErrorDetail(ErrUnprocessable, "invalid_field", "id", 0)
	}
	if !policy.ValidSchool(in.School) {
		return out, NewErrorDetail(ErrUnprocessable, "invalid_field", "school", 0)
	}
	if in.ExpectedRevision < 0 {
		return out, NewErrorDetail(ErrUnprocessable, "invalid_field", "expected_revision", 0)
	}
	if in.Password != nil && !validText(*in.Password, 256) {
		return out, NewErrorDetail(ErrUnprocessable, "invalid_field", "password", 0)
	}
	if in.Number != nil && !groupNumber.MatchString(*in.Number) {
		return out, NewErrorDetail(ErrUnprocessable, "invalid_field", "number", 0)
	}
	if in.Keywords == nil {
		in.Keywords = []string{}
	}
	if in.AutoActions == nil {
		in.AutoActions = []string{}
	}
	effectiveGrace, err := s.effectiveGraceSeconds(ctx, GroupConfig{GroupSettings: in.GroupSettings})
	if err != nil {
		return out, err
	}
	e := s.runScoped(ctx, []string{"group:" + in.ID, "receipt:" + p.Key() + ":" + key}, func(tx Tx) error {
		c := GroupConfig{GroupSettings: in.GroupSettings}
		if e := s.auth(ctx, p, "groups.configure", c); e != nil {
			return e
		}
		var old configRecord
		e := tx.Get("config", c.ID, &old)
		if e != nil && !errors.Is(e, ErrNotFound) {
			return e
		}
		if e == nil && old.School != c.School {
			return NewErrorDetail(ErrConflict, "school_immutable", "school", 0)
		}
		// Authorize against current scope before replay, but replay before revision checks.
		ok, e := s.replay(tx, p.Key(), "configure", c.ID, key, in, &out)
		if e != nil || ok {
			return e
		}
		if old.Revision != in.ExpectedRevision {
			return NewErrorDetail(ErrConflict, "revision_mismatch", "expected_revision", 0)
		}
		// On creation the school supplies the grace period. Existing groups
		// must echo the current value so an ignored override cannot look saved.
		if old.Revision != 0 && c.GraceSeconds != effectiveGrace {
			return NewErrorDetail(ErrUnprocessable, "invalid_field", "grace_seconds", 0)
		}
		record := configRecord{GroupConfig: c, PasswordDigest: old.PasswordDigest}
		record.Number = old.Number
		record.PasswordEpoch = old.PasswordEpoch
		if in.Number != nil {
			record.Number = maskNumber(*in.Number)
		}
		if in.Password != nil {
			record.PasswordEpoch = old.PasswordEpoch + 1
			record.PasswordDigest = ""
			if *in.Password != "" {
				digest, e := passwordDigest(*in.Password)
				if e != nil {
					return e
				}
				record.PasswordDigest = digest
			}
		}
		record.PasswordSet = record.PasswordDigest != ""
		record.Revision = old.Revision + 1
		if e = validateConfig(record.GroupConfig); e != nil {
			var detail *ErrorDetail
			if errors.As(e, &detail) {
				return NewErrorDetail(ErrUnprocessable, detail.Reason, detail.Field, 0)
			}
			return ErrUnprocessable
		}
		record.GraceSeconds = effectiveGrace
		if e = tx.Put("config", c.ID, record); e != nil {
			return e
		}
		if e = s.audit(tx, p, c.ID, "configure", c.ID, "saved"); e != nil {
			return e
		}
		if e = s.event(ctx, tx, c.ID, "configured", map[string]string{"group": c.ID}); e != nil {
			return e
		}
		out = record.GroupConfig
		return s.saveReceipt(tx, p.Key(), "configure", c.ID, key, in, out)
	})
	if e != nil {
		return GroupConfig{}, e
	}
	// A receipt can predate a school policy change.
	out.GracePolicyManaged = s.Policies != nil
	if out.GracePolicyManaged {
		out.GraceSeconds = effectiveGrace
	}
	return out, nil
}
func (s *Service) Configuration(ctx context.Context, p account.Principal, g string) (GroupConfig, error) {
	var c GroupConfig
	if !p.Valid() {
		return c, ErrUnauthenticated
	}
	if !valid(g, 128) {
		return c, ErrInvalid
	}
	e := s.runRead(ctx, func(tx ReadTx) error {
		if e := tx.Get("config", g, &c); e != nil {
			return e
		}
		return s.auth(ctx, p, "groups.read", c)
	})
	if e != nil {
		return GroupConfig{}, e
	}
	c.GracePolicyManaged = s.Policies != nil
	c.GraceSeconds, e = s.effectiveGraceSeconds(ctx, c)
	if e != nil {
		return GroupConfig{}, e
	}
	return c, nil
}
