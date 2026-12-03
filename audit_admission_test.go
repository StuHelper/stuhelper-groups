package groups_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-platform/account"
)

func TestUnknownStagePausesAdmissionSanctions(t *testing.T) {
	f := setup(t)
	putBatchMember(t, f, user.Key(), "restored", true)
	f.facts.value.StageKnown = false

	if _, err := f.s.Sweep(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	got := member(t, f, "g", user)
	if got.State != "restored" || !got.Deadline.IsZero() || count(t, f, "g/actions") != 0 {
		t.Fatalf("unknown stage started sanctions: %+v", got)
	}
	applicant := command(t, f, outsider, "apply-unknown", g.Command{Kind: "apply"})
	if applicant.State != "awaiting_verification" || count(t, f, "g/actions") != 0 {
		t.Fatalf("unknown stage passed admission: %+v", applicant)
	}

	// A confirmed disqualification starts normal handling and eventually queues a kick.
	f.facts.value.StageKnown = true
	f.facts.value.Student = false
	if _, err := f.s.Sweep(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	grace := member(t, f, "g", user)
	if grace.State != "grace" || !grace.Deadline.After(f.now) {
		t.Fatalf("confirmed disqualification did not start grace: %+v", grace)
	}
	f.now = grace.Deadline.Add(time.Second)
	if _, err := f.s.Sweep(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	var kick g.Action
	if err := f.r.ReadOnly(ctx, func(tx g.ReadTx) error {
		rows, err := tx.QueryList("g/actions", g.ListQuery{Kind: "kick", Limit: 10})
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			t.Fatalf("expected one queued kick, got %d", len(rows))
		}
		return json.Unmarshal(rows[0].Data, &kick)
	}); err != nil {
		t.Fatal(err)
	}

	// The fact can become unknown between enqueue and execution.
	f.facts.value.Student = true
	f.facts.value.StageKnown = false
	outcome, err := f.s.Execute(ctx, "g", kick.ID)
	paused := member(t, f, "g", user)
	if err != nil || outcome.State != "cancelled" || f.bot.calls != 0 || !paused.Deadline.Equal(grace.Deadline) {
		t.Fatalf("kick executed while stage was unknown: action=%+v member=%+v calls=%d err=%v", outcome, paused, f.bot.calls, err)
	}
}

func TestMessageCommandsRequireExecutorBeforeEnqueue(t *testing.T) {
	f := setup(t)
	if err := f.s.Ingest(ctx, "g", event("executor-check", "qq-bot", "g", "groups.message", 1), g.Message{ID: "example", Owner: user.Key(), Body: "fixture"}); err != nil {
		t.Fatal(err)
	}
	bot, platform := f.s.Bot, f.s.BotPlatform
	for _, tc := range []struct {
		name     string
		bot      g.Bot
		platform func(string) string
	}{
		{"missing-executor", nil, platform},
		{"missing-group-route", bot, func(string) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.s.Bot, f.s.BotPlatform = tc.bot, tc.platform
			before := databaseDigest(t, f)
			for _, cmd := range []g.Command{{Kind: "send", Text: "test"}, {Kind: "forward", Message: "example"}, {Kind: "recall", Message: "example"}} {
				w := api(t, f, manager, "POST", "/api/v1/groups/g/commands", tc.name+"-"+cmd.Kind, cmd)
				problem(t, w, 422, "groups_disabled")
			}
			if after := databaseDigest(t, f); before != after {
				t.Fatal("unavailable message delivery wrote a receipt, queued an action or changed the database")
			}
		})
	}
}

func TestAdmissionUsesDeployedChannelAndOptionalConnect(t *testing.T) {
	f := setup(t)
	administrator := account.Principal{Issuer: "test", Subject: "root"}
	f.s.BotPlatform = func(id string) string {
		switch id {
		case "g", "extra":
			return "onebot"
		case "official":
			return "official"
		}
		return ""
	}
	for _, id := range []string{"extra", "official", "unrouted"} {
		cfg := config()
		cfg.ID = id
		cfg.RequireQQConnect = id == "extra"
		w := api(t, f, administrator, "PUT", "/api/v1/groups/"+id, "configure-"+id, cfg)
		if w.Code != 200 {
			t.Fatalf("configure %s: %d %s", id, w.Code, w.Body.String())
		}
	}
	f.facts.value.OneBotBound = true
	f.facts.value.ConnectBound = false

	for _, item := range []struct{ group, state string }{
		{"g", "restored"}, {"extra", "awaiting_verification"}, {"official", "awaiting_verification"}, {"unrouted", "awaiting_verification"},
	} {
		result, err := f.s.Command(ctx, user, item.group, "apply-"+item.group, g.Command{Kind: "apply"})
		if err != nil || result.State != item.state {
			t.Fatalf("unexpected admission for %s: %+v %v", item.group, result, err)
		}
	}
	for _, item := range personalPage(t, f, user, "").Items {
		if item.ID == "official" || item.ID == "extra" {
			if !slices.Equal(item.MissingConditions, []string{"qq_connect"}) || !slices.Equal(item.NextActions, []string{"bind_qq_connect"}) {
				t.Fatalf("QQ Connect requirement not reported: %+v", item)
			}
		}
	}
	// Complete OneBot membership, then add QQ Connect, which is the identity prerequisite for the official route.
	if err := f.s.MemberEvent(ctx, "g", event("join-onebot", "qq-bot", "g", "groups.member_joined", 1), user.Key()); err != nil {
		t.Fatal(err)
	}
	before := count(t, f, "g/actions")
	f.facts.value.ConnectBound = true
	if err := f.s.Consume(ctx, qqBindingEnvelope(t)); err != nil {
		t.Fatal(err)
	}
	if m := member(t, f, "g", user); !m.Joined || m.State != "restored" || !m.Deadline.IsZero() || count(t, f, "g/actions") != before {
		t.Fatalf("unrelated binding changed OneBot membership: %+v", m)
	}

	page := personalPage(t, f, user, "")
	for _, item := range page.Items {
		switch item.ID {
		case "g":
			if item.Eligibility != "eligible" || len(item.MissingConditions) != 0 {
				t.Fatalf("unrelated binding required for OneBot: %+v", item)
			}
		case "official":
			if item.Eligibility != "eligible" || len(item.MissingConditions) != 0 {
				t.Fatalf("official group did not accept QQ Connect: %+v", item)
			}
		case "extra":
			if item.Eligibility != "eligible" || len(item.MissingConditions) != 0 {
				t.Fatalf("optional QQ Connect requirement was not satisfied: %+v", item)
			}
		case "unrouted":
			if item.Eligibility != "unknown" || !slices.Equal(item.UnknownConditions, []string{"bot_channel"}) {
				t.Fatalf("unrouted bot had a known eligibility: %+v", item)
			}
		}
	}
	if len(page.Items) != 4 {
		t.Fatalf("expected four independent application states, got %+v", page)
	}
}
