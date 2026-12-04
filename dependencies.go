package groups

import (
	"context"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
)

// AccountLabels supplies current published names for already-authorized group records.
type AccountLabels interface {
	DisplayLabels(context.Context, []account.Principal) (map[account.Principal]string, error)
}

// GroupSearchScope supplies the caller's current groups.read scopes from Platform.
type GroupSearchScope interface {
	ReadableGroupScopes(context.Context, account.Principal) ([]admin.Scope, error)
}

// CardField separates disclosure permission from source availability. Only
// allowed and available fields may enter a group card; absence is not a violation.
type CardField struct {
	Allowed   bool
	Available bool
	Value     string
}

// Facts contains current eligibility, independent binding and card disclosure decisions.
type Facts struct {
	// AccountClosed is an explicit lifecycle decision from Profiles. The owner
	// no longer has an active account, so other fields are not applicable.
	AccountClosed bool
	StudentKnown  bool
	StageKnown    bool
	OneBotBound   bool
	ConnectBound  bool
	Student       bool
	Alumni        bool
	Temporary     bool
	Fields        map[string]CardField
}

// FactsProvider is owned by groups; backend implements all provider mappings.
// Unknown stages and provider failures must not be turned into valid eligibility.
type FactsProvider interface {
	GroupFacts(ctx context.Context, principal account.Principal, owner, school string) (Facts, error)
}

// BotScope identifies a registered adapter instance. Platform is onebot or
// official. For official QQ, use the cross-application OpenID to identify senders.
type BotScope struct {
	Platform string
	BotID    string
}

type BotIdentity struct {
	Bot         BotScope
	UserID      string
	UnionOpenID string
}

// IdentityResolver is the backend bot bridge's consumer-owned port. The provider
// must check the current service identity, bot scope and binding on every call.
// Errors use groups sentinels (errors.Is); unavailable is never a missing binding.
type IdentityResolver interface {
	ResolveOwner(ctx context.Context, principal account.Principal, identity BotIdentity) (string, error)
	ResolveBotIdentity(ctx context.Context, principal account.Principal, owner string, bot BotScope, groupOpenID string) (BotIdentity, error)
}
