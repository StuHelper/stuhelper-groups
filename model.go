// Package groups owns group admission, management and voluntary entertainment.
package groups

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/cache"
	"github.com/StuHelper/stuhelper-platform/policy"
	"github.com/StuHelper/stuhelper-platform/transport"
	"golang.org/x/sync/singleflight"
)

var (
	ErrUnprocessable   = errors.New("groups_unprocessable")
	ErrInvalid         = errors.New("groups_invalid_request")
	ErrUnauthenticated = errors.New("groups_unauthenticated")
	ErrForbidden       = errors.New("groups_forbidden")
	ErrNotFound        = errors.New("groups_not_found")
	ErrConflict        = errors.New("groups_conflict")
	ErrUnavailable     = errors.New("groups_unavailable")
	ErrDisabled        = errors.New("groups_disabled")
	ErrCooldown        = errors.New("groups_cooldown")
)

type ErrorDetail struct {
	Base              error
	Reason            string
	Field             string
	RetryAfterSeconds int64
}

func (e *ErrorDetail) Error() string { return e.Base.Error() }
func (e *ErrorDetail) Unwrap() error { return e.Base }

func NewErrorDetail(base error, reason, field string, retryAfter int64) error {
	return &ErrorDetail{Base: base, Reason: reason, Field: field, RetryAfterSeconds: retryAfter}
}

type GroupSettings struct {
	Name             string   `json:"name"`
	BotEnabled       bool     `json:"bot_enabled"`
	Discoverable     bool     `json:"discoverable"`
	Category         string   `json:"category"`
	Description      string   `json:"description"`
	PasswordHint     string   `json:"password_hint"`
	Welcome          string   `json:"welcome"`
	RulesTemplate    string   `json:"rules_template"`
	CheckCard        bool     `json:"check_card"`
	RemindCard       bool     `json:"remind_card"`
	BlockLinks       bool     `json:"block_links"`
	FrequencySeconds int64    `json:"frequency_seconds"`
	FrequencyLimit   int64    `json:"frequency_limit"`
	WarningLimit     int64    `json:"warning_limit"`
	ID               string   `json:"id"`
	School           string   `json:"school"`
	Mode             string   `json:"mode"`
	RequireQQConnect bool     `json:"require_qq_connect"`
	RequireStudent   bool     `json:"require_student"`
	AcceptAlumni     bool     `json:"accept_alumni"`
	AcceptTemporary  bool     `json:"accept_temporary"`
	GraceSeconds     int64    `json:"grace_seconds"`
	ReminderSeconds  int64    `json:"reminder_seconds"`
	RetentionSeconds int64    `json:"retention_seconds"`
	CardTemplate     string   `json:"card_template"`
	AutoCard         bool     `json:"auto_card"`
	DiceSides        int64    `json:"dice_sides"`
	MuteProbability  int64    `json:"mute_probability"`
	MuteSeconds      int64    `json:"mute_seconds"`
	CooldownSeconds  int64    `json:"cooldown_seconds"`
	Pity             int64    `json:"pity"`
	Keywords         []string `json:"keywords"`
	RepeatThreshold  int64    `json:"repeat_threshold"`
	AutoActions      []string `json:"auto_actions"`
}
type GroupConfig struct {
	GroupSettings
	GracePolicyManaged bool   `json:"grace_policy_managed"`
	Number             string `json:"number"`
	Revision           int64  `json:"revision"`
	PasswordSet        bool   `json:"password_set"`
	PasswordEpoch      int64  `json:"password_epoch,omitempty"`
}
type GroupConfigInput struct {
	GroupSettings
	Number           *string `json:"number,omitempty"`
	ExpectedRevision int64   `json:"expected_revision"`
	Password         *string `json:"password,omitempty"`
}
type GroupSummary struct {
	ID             string `json:"id"`
	School         string `json:"school"`
	Name           string `json:"name"`
	Number         string `json:"number"`
	MemberCount    int64  `json:"member_count"`
	BotEnabled     bool   `json:"bot_enabled"`
	RequireStudent bool   `json:"require_student"`
	PendingCount   int64  `json:"pending_count"`
	Revision       int64  `json:"revision"`
}
type GroupCounts struct{ Members, Pending int64 }
type Actor struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

func (a Actor) Principal() account.Principal {
	return account.Principal{Issuer: a.Issuer, Subject: a.Subject}
}
func (a Actor) Key() string { return a.Principal().Key() }

type Command struct {
	Kind     string `json:"kind"`
	Target   string `json:"target,omitempty"`
	Text     string `json:"text,omitempty"`
	Seconds  int64  `json:"seconds,omitempty"`
	Message  string `json:"message,omitempty"`
	Receiver string `json:"receiver,omitempty"`
	Enabled  bool   `json:"enabled,omitempty"`
}
type Result struct {
	ID            string   `json:"id"`
	State         string   `json:"state"`
	Action        string   `json:"action"`
	Value         int64    `json:"value"`
	Detail        string   `json:"detail"`
	MaxValue      *int64   `json:"max_value,omitempty"`
	Seconds       *int64   `json:"seconds,omitempty"`
	PityRemaining *int64   `json:"pity_remaining,omitempty"`
	MissingFields []string `json:"missing_fields,omitempty"`
}
type Member struct {
	ID            string    `json:"id"`
	DisplayLabel  string    `json:"display_label,omitempty"`
	Joined        bool      `json:"joined"`
	Owner         string    `json:"owner"`
	State         string    `json:"state"`
	Deadline      time.Time `json:"deadline"`
	Reminder      time.Time `json:"reminder"`
	Password      bool      `json:"password"`
	PasswordEpoch int64     `json:"password_epoch,omitempty"`
	Exempt        bool      `json:"exempt"`
	Extended      bool      `json:"extended"`
	Failures      int64     `json:"failures"`
	LastPlay      time.Time `json:"last_play"`
	MutedUntil    time.Time `json:"muted_until"`
}
type Authorizer interface {
	Evaluate(context.Context, account.Principal, string, admin.Scope) error
}
type Action struct {
	LeaseUntil         *time.Time `json:"lease_until,omitempty"`
	ID                 string     `json:"id"`
	Group              string     `json:"group"`
	Actor              Actor      `json:"actor"`
	ActorDisplayLabel  string     `json:"actor_display_label,omitempty"`
	TargetDisplayLabel string     `json:"target_display_label,omitempty"`
	Capability         string     `json:"capability"`
	Command            Command    `json:"command"`
	State              string     `json:"state"`
	Result             string     `json:"result"`
	Created            time.Time  `json:"created"`
}

// Bot must deduplicate by Action.ID and query actual outcomes after timeouts.
// Lookup returns found=false only when no execution took place. Never guess success.
type Outcome struct {
	Success bool
	Code    string
}
type Bot interface {
	Execute(context.Context, Action) (Outcome, error)
	Lookup(context.Context, string) (Outcome, bool, error)
}
type Analyzer interface {
	Analyze(context.Context, string) (string, []string, error)
}

// RevisionSubject selects the object stream while the inbox hashes the original envelope.
func (e Event) RevisionSubject() string {
	if e.revisionSubject != "" {
		return e.revisionSubject
	}
	return e.Subject
}

type Event struct {
	revisionSubject string
	SpecVersion     string          `json:"specversion"`
	ID              string          `json:"id"`
	Source          string          `json:"source"`
	Type            string          `json:"type"`
	Subject         string          `json:"subject"`
	TraceParent     string          `json:"traceparent,omitempty"`
	Time            time.Time       `json:"time"`
	Revision        int64           `json:"revision"`
	Data            json.RawMessage `json:"data"`
}

type traceParentKey struct{}

func validTraceParent(tp string) bool {
	if tp == "" || len(tp) > 256 {
		return false
	}
	for i := 0; i < len(tp); i++ {
		if tp[i] < 0x21 || tp[i] > 0x7E {
			return false
		}
	}
	return true
}

// WithTraceParent attaches a sanitized W3C traceparent token to ctx. Malformed,
// oversized or control-character headers are ignored so envelopes stay valid.
func WithTraceParent(ctx context.Context, tp string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	tp = strings.TrimSpace(tp)
	if !validTraceParent(tp) {
		return ctx
	}
	return context.WithValue(ctx, traceParentKey{}, tp)
}

// TraceParentFromContext returns the active traceparent attached to ctx, if any.
func TraceParentFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(traceParentKey{}).(string)
	return v
}

type Row struct {
	ID        string
	Data      json.RawMessage
	CreatedAt time.Time
}
type ListQuery struct {
	Cursor      string
	CursorTime  *time.Time
	Limit       int
	Desc        bool
	State       string
	Kind        string
	Joined      *bool
	Exempt      *bool
	Recalled    *bool
	GroupSearch string
	GroupScopes []admin.Scope
}
type ReadTx interface {
	Get(string, string, any) error
	List(string, string, int) ([]Row, error)
	QueryList(string, ListQuery) ([]Row, error)
	PendingActions(string) (int, error)
	PendingAdmissionKick(group, owner string) (bool, error)
	GroupCounts([]string) (map[string]GroupCounts, error)
	OwnerGroups(owner, cursor string, limit int, includeApplicants bool) (Page[ManagedGroup], error)
	OwnerGroupRecords(owner, cursor string, limit int, includeApplicants bool) (Page[OwnerGroupRecord], error)
	DirectoryStudentSchools(owner string, query DirectoryQuery, now time.Time, limit int) ([]string, error)
	DirectoryGroups(owner string, query DirectoryQuery, now time.Time, eligibleSchools []string) (Page[DirectoryRecord], error)
}
type Tx interface {
	ReadTx
	Put(string, string, any) error
	Delete(string, string) error
	DeleteSentOutboxBefore(cutoff time.Time, limit int) (int, error)
	Emit(Event) error
	Accept(Event) (bool, error)
}
type Repository interface {
	ReadOnly(context.Context, func(ReadTx) error) error
	ScopedTransaction(context.Context, []string, func(Tx) error) error
	Transaction(context.Context, func(Tx) error) error
}
type Service struct {
	consuming        singleflight.Group
	dirCacheOnce     sync.Once
	dirCache         *cache.ReadThroughCache[string, transport.EncodedPayload]
	PlatformIdentity admin.Identity
	Repo             Repository
	Auth             Authorizer
	Facts            FactsProvider
	Labels           AccountLabels
	SearchScope      GroupSearchScope
	FactsPrincipal   account.Principal
	Bot              Bot
	// BotPlatform uses the host's deployed group routes. An empty result means no route.
	BotPlatform func(groupID string) string
	// GovernanceTarget resolves a deployer-approved business group to one physical room.
	GovernanceTarget func(groupID string) (GovernanceTarget, bool)
	AI               Analyzer
	Now              func() time.Time
	Random           func(int64) (int64, error)
	Policies         *policy.Store
}
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}
