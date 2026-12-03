package groups_test

import (
	g "github.com/StuHelper/stuhelper-groups"
	"testing"
	"time"
)

func TestMutedAdmissionWaitsForDefiniteEligibility(t *testing.T) {
	f := setup(t)
	c := config()
	c.Mode = "muted"
	if _, err := configureCurrent(t, f, manager, "muted", c); err != nil {
		t.Fatal(err)
	}
	setEligibility := func(known, student bool) {
		f.facts.mu.Lock()
		defer f.facts.mu.Unlock()
		f.facts.value.StudentKnown = known
		f.facts.value.Student = student
	}
	recheck := func() g.Member {
		t.Helper()
		if _, err := f.s.Sweep(ctx, "g", ""); err != nil {
			t.Fatal(err)
		}
		m, err := f.s.Progress(ctx, user, "g")
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	count := func(kind string) int {
		t.Helper()
		n := 0
		for _, a := range actions(t, f) {
			if a.Command.Kind == kind {
				n++
			}
		}
		return n
	}
	setEligibility(false, false)
	if err := f.s.MemberEvent(ctx, "g", event("join", "qq-bot", "g", "groups.member_joined", 1), user.Key()); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Hour)
	if m := recheck(); !m.Joined || !m.Deadline.IsZero() || len(actions(t, f)) != 0 {
		t.Fatalf("unknown eligibility started grace or queued an action: member=%+v actions=%+v", m, actions(t, f))
	}

	setEligibility(true, false)
	if m := recheck(); m.State != "grace" || !m.Deadline.Equal(f.now.Add(time.Duration(c.GraceSeconds)*time.Second)) ||
		count("mute") != 1 || count("remind") != 1 {
		t.Fatalf("known ineligibility did not start initial admission: member=%+v actions=%+v", m, actions(t, f))
	}
	if m := recheck(); m.State != "grace" || count("mute") != 1 {
		t.Fatalf("repeated check queued another mute: member=%+v actions=%+v", m, actions(t, f))
	}
	setEligibility(true, true)
	if m := recheck(); m.State != "restored" || count("unmute") != 1 {
		t.Fatalf("restoration did not clear the initial mute: member=%+v actions=%+v", m, actions(t, f))
	}
	setEligibility(true, false)
	if m := recheck(); m.State != "grace" || count("mute") != 1 {
		t.Fatalf("previously admitted member was muted again: member=%+v actions=%+v", m, actions(t, f))
	}
}

func TestJoinedAdmissionTransitions(t *testing.T) {
	f := setup(t)
	c := config()
	c.Mode = "muted"
	c.Welcome = "welcome"
	if _, err := configureCurrent(t, f, manager, "muted", c); err != nil {
		t.Fatal(err)
	}
	f.facts.set(false)
	command(t, f, user, "apply", g.Command{Kind: "apply"})
	m, err := f.s.Progress(ctx, user, "g")
	if err != nil || !m.Deadline.IsZero() || len(actions(t, f)) != 0 {
		t.Fatalf("actions before join: %+v %v", m, err)
	}
	if err = f.s.MemberEvent(ctx, "g", event("join", "qq-bot", "g", "groups.member_joined", 1), user.Key()); err != nil {
		t.Fatal(err)
	}
	n := func(kind string) int {
		i := 0
		for _, a := range actions(t, f) {
			if a.Command.Kind == kind {
				i++
			}
		}
		return i
	}
	if n("mute") != 1 || n("remind") != 1 {
		t.Fatal(actions(t, f))
	}
	f.facts.set(true)
	command(t, f, manager, "qualified", g.Command{Kind: "recheck", Target: user.Key()})
	c.Mode = "password"
	c.Password = strptr("fixture")
	if _, err = configureCurrent(t, f, manager, "password", c); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Sweep(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	m, err = f.s.Progress(ctx, user, "g")
	if err != nil || m.State != "restored" || n("welcome") != 1 {
		t.Fatal(m, err)
	}
	f.facts.set(false)
	command(t, f, manager, "lost", g.Command{Kind: "recheck", Target: user.Key()})
	f.now = f.now.Add(2 * time.Hour)
	r := command(t, f, manager, "expired", g.Command{Kind: "recheck", Target: user.Key()})
	f.bot.failure = true
	if a, e := f.s.Execute(ctx, "g", r.ID); e != nil || a.State != "failed" {
		t.Fatal(a, e)
	}
	if _, err = f.s.Sweep(ctx, "g", ""); err != nil || n("kick") != 2 {
		t.Fatal(actions(t, f), err)
	}
}

func TestPasswordJoinWelcomeAndManualRemoval(t *testing.T) {
	f := setup(t)
	c := config()
	c.Mode = "password"
	c.Password = strptr("sample")
	c.Welcome = "welcome"
	if _, err := configureCurrent(t, f, manager, "pass-mode", c); err != nil {
		t.Fatal(err)
	}
	if err := f.s.MemberEvent(ctx, "g", event("join", "qq-bot", "g", "groups.member_joined", 1), user.Key()); err != nil {
		t.Fatal(err)
	}
	command(t, f, user, "password", g.Command{Kind: "password", Text: "sample"})
	if _, err := f.s.Sweep(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	welcomes := 0
	for _, a := range actions(t, f) {
		if a.Command.Kind == "welcome" {
			welcomes++
		}
	}
	if welcomes != 1 {
		t.Fatal(welcomes)
	}
	r := command(t, f, manager, "manual", g.Command{Kind: "kick", Target: user.Key()})
	if _, err := f.s.Execute(ctx, "g", r.ID); err != nil {
		t.Fatal(err)
	}
	m, err := f.s.Progress(ctx, user, "g")
	if err != nil || m.Joined || m.State != "removed" {
		t.Fatal(m, err)
	}
}
