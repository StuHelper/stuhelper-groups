package groups_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-platform/account"
)

func TestSweepEndsConfirmedClosedMembership(t *testing.T) {
	f := setup(t)
	if err := f.r.Transaction(ctx, func(tx g.Tx) error {
		state := g.Member{Owner: user.Key(), State: "exempt", Exempt: true, Joined: true}
		if err := tx.Put("g/members", user.Key(), state); err != nil {
			return err
		}
		return tx.Put("g/admissions", user.Key(), map[string]bool{"Admitted": true})
	}); err != nil {
		t.Fatal(err)
	}
	f.s.Facts = groupFactsFunc(func(context.Context, account.Principal, string, string) (g.Facts, error) {
		return g.Facts{AccountClosed: true}, nil
	})
	if _, err := f.s.Sweep(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	assertEndedMembership := func() {
		t.Helper()
		present, err := f.s.ContainsMember(ctx, "g", "school", user.Key())
		if err != nil || present {
			t.Fatalf("closed account is still visible to trusted membership consumers: present %v, err %v", present, err)
		}
		got := member(t, f, "g", user)
		if got.State != "removed" || got.Joined || got.Exempt {
			t.Fatalf("closed account retained an active relationship: %+v", got)
		}
		if count(t, f, "g/admissions") != 0 || count(t, f, "g/actions") != 0 || count(t, f, "g/audit") != 2 {
			t.Fatal("closed relationship retained admission facts, queued a bot action, or wrote an unexpected audit count")
		}
	}
	assertEndedMembership()

	// A second sweep and a later arrival from the bot do not reopen or re-audit it.
	if _, err := f.s.Sweep(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.s.MemberEvent(ctx, "g", event("late-join", "qq-bot", "g", "groups.member_joined", 1), user.Key()); err != nil {
		t.Fatal(err)
	}
	assertEndedMembership()
}

func TestSweepProgressesDespiteUnavailableMemberFacts(t *testing.T) {
	f := setup(t)
	owners := make([]account.Principal, 102)
	for i := range owners {
		owners[i] = account.Principal{Issuer: "test", Subject: fmt.Sprintf("fixture-%03d", i)}
	}
	slices.SortFunc(owners, func(a, b account.Principal) int { return strings.Compare(a.Key(), b.Key()) })
	delayed, healthy, later := owners[0], owners[1], owners[101]
	if err := f.r.Transaction(ctx, func(tx g.Tx) error {
		for i, owner := range owners {
			m := g.Member{Owner: owner.Key(), State: "removed"}
			if i < 2 || i == 101 {
				m.State, m.Joined = "grace", true
			}
			if err := tx.Put("g/members", owner.Key(), m); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		group, school string
		owner         account.Principal
		present       bool
	}{
		{"g", "school", healthy, true},
		{"g", "*", healthy, true},
		{"g", "different-school", healthy, false},
		{"other-group", "school", healthy, false},
		{"g", "school", owners[20], false},
	} {
		got, err := f.s.ContainsMember(ctx, tc.group, tc.school, tc.owner.Key())
		if err != nil || got != tc.present {
			t.Fatalf("ContainsMember(%q, %q) = %v, %v; want %v", tc.group, tc.school, got, err, tc.present)
		}
	}

	if got, err := f.s.ContainsMember(ctx, "*", "school", healthy.Key()); got || !errors.Is(err, g.ErrInvalid) {
		t.Fatalf("wildcard group was accepted: %v, %v", got, err)
	}

	dependencyUnavailable := true
	f.s.Facts = groupFactsFunc(func(_ context.Context, _ account.Principal, owner, _ string) (g.Facts, error) {
		if dependencyUnavailable && owner == delayed.Key() {
			return g.Facts{}, g.ErrUnavailable
		}
		return g.Facts{OneBotBound: true, Student: true, StudentKnown: true, StageKnown: true}, nil
	})

	next, err := f.s.Sweep(ctx, "g", "")
	if err != nil || next != owners[99].Key() {
		t.Fatalf("first page gave cursor %q, err %v", next, err)
	}
	if got := member(t, f, "g", healthy); got.State != "restored" {
		t.Fatalf("the healthy member on the same page was skipped: %+v", got)
	}
	if got := member(t, f, "g", delayed); got.State != "grace" {
		t.Fatalf("unavailable facts changed member state: %+v", got)
	}
	if next, err = f.s.Sweep(ctx, "g", next); err != nil || next != "" {
		t.Fatalf("last page gave cursor %q, err %v", next, err)
	}
	if got := member(t, f, "g", later); got.State != "restored" {
		t.Fatalf("the later page did not continue: %+v", got)
	}

	dependencyUnavailable = false
	if _, err := f.s.Sweep(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	if got := member(t, f, "g", delayed); got.State != "restored" {
		t.Fatalf("the next scan missed the recovered member: %+v", got)
	}
}
