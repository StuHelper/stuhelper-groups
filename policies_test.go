package groups_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/httpapi"
	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/policy"
)

type stubGroupsPolicyRepo struct {
	policy.Repository
	values map[policy.Target]json.RawMessage
	err    error
}

func (r *stubGroupsPolicyRepo) Effective(_ context.Context, target policy.Target) (policy.Persisted, error) {
	if r.err != nil {
		return policy.Persisted{}, r.err
	}
	if v, ok := r.values[target]; ok {
		return policy.Persisted{Target: target, Revision: policy.Revision{Revision: 1, Value: v}}, nil
	}
	return policy.Persisted{}, policy.ErrNotFound
}

func TestGroupsDynamicPoliciesAndDirectoryConditionalETag(t *testing.T) {
	reg := policy.NewPlatformRegistry()
	for _, d := range g.PolicyDescriptors() {
		if err := reg.Register(d); err != nil {
			t.Fatalf("register %s: %v", d.Key, err)
		}
	}
	policyRepo := &stubGroupsPolicyRepo{values: map[policy.Target]json.RawMessage{}}
	store := policy.NewStore(reg, policyRepo, time.Minute)

	// Reject out-of-range values at write time.
	for _, bad := range []struct {
		key string
		val string
	}{
		{g.PolicyGracePeriodDays, `0`},
		{g.PolicyGracePeriodDays, `366`},
		{g.PolicyRecalledMessageViewTTLSeconds, `59`},
		{g.PolicyRecalledMessageViewTTLSeconds, `2592001`},
	} {
		if _, err := store.Update(context.Background(), policy.Change{
			Target:         policy.Target{Key: bad.key},
			Actor:          "admin",
			IdempotencyKey: "bad-" + bad.key + "-" + bad.val,
			Reason:         "range check",
		}, json.RawMessage(bad.val)); !errors.Is(err, policy.ErrInvalid) {
			t.Fatalf("expected policy.ErrInvalid for %s=%s, got %v", bad.key, bad.val, err)
		}
	}

	f := setup(t)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	f.s.Now = func() time.Time { return now }
	f.s.Policies = store

	root := account.Principal{Issuer: "test", Subject: "root"}
	cfg := config()
	cfg.ID = "school-a-course"
	cfg.School = "school-a"
	cfg.Name = "课程交流群"
	cfg.Discoverable = true
	cfg.Category = "course"
	cfg.GraceSeconds = 3600 // Legacy per-group value overridden by school policy.
	cfg.RetentionSeconds = 7 * 86400
	if _, err := f.s.Configure(ctx, root, "cfg-policy-group", cfg); err != nil {
		t.Fatal(err)
	}

	// 1. School-overridable grace_period_days (14 days for school-a).
	policyRepo.values[policy.Target{Key: g.PolicyGracePeriodDays, SchoolID: "school-a"}] = json.RawMessage(`14`)
	store.Invalidate(g.PolicyGracePeriodDays)

	f.facts.value.Student = false
	memberOwner := user.Key()
	if err := f.r.Transaction(ctx, func(tx g.Tx) error {
		return tx.Put(cfg.ID+"/members", memberOwner, g.Member{Owner: memberOwner, Joined: true, Exempt: true, State: "exempt"})
	}); err != nil {
		t.Fatal(err)
	}
	res, err := f.s.Command(ctx, root, cfg.ID, "unexempt-policy-grace", g.Command{Kind: "unexempt", Target: memberOwner})
	f.facts.value.Student = true
	if err != nil {
		t.Fatalf("unexempt: %v", err)
	}
	if res.State != "grace" {
		t.Fatalf("expected grace state, got %+v", res)
	}
	var updated g.Member
	if err := f.r.ReadOnly(ctx, func(tx g.ReadTx) error {
		return tx.Get(cfg.ID+"/members", memberOwner, &updated)
	}); err != nil {
		t.Fatal(err)
	}
	wantDeadline := now.Add(14 * 24 * time.Hour)
	if !updated.Deadline.Equal(wantDeadline) {
		t.Fatalf("expected 14-day grace deadline %v, got %v", wantDeadline, updated.Deadline)
	}

	// 2. School-overridable recalled_message_view_ttl_seconds (120s for school-a).
	policyRepo.values[policy.Target{Key: g.PolicyRecalledMessageViewTTLSeconds, SchoolID: "school-a"}] = json.RawMessage(`120`)
	store.Invalidate(g.PolicyRecalledMessageViewTTLSeconds)

	if err := f.s.Ingest(ctx, cfg.ID, event("ev-msg-normal", "qq-bot", cfg.ID, "groups.message", 1), g.Message{ID: "msg-normal", Owner: memberOwner, Body: "normal message"}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Ingest(ctx, cfg.ID, event("ev-msg-recalled", "qq-bot", cfg.ID, "groups.message", 2), g.Message{ID: "msg-recalled", Owner: memberOwner, Body: "recalled message", Recalled: true}); err != nil {
		t.Fatal(err)
	}

	// At +60s, recalled message is still visible.
	now = now.Add(60 * time.Second)
	pageBefore, err := f.s.QueryMessages(ctx, root, cfg.ID, g.MessageQuery{Limit: 10})
	if err != nil || len(pageBefore.Items) != 2 {
		t.Fatalf("expected 2 messages within recalled TTL, got %+v err=%v", pageBefore.Items, err)
	}
	// At +125s, recalled message is hidden while normal message remains visible.
	now = now.Add(65 * time.Second)
	pageAfter, err := f.s.QueryMessages(ctx, root, cfg.ID, g.MessageQuery{Limit: 10})
	if err != nil || len(pageAfter.Items) != 1 || pageAfter.Items[0].ID != "msg-normal" {
		t.Fatalf("expected only normal message after recalled TTL expired, got %+v err=%v", pageAfter.Items, err)
	}

	// 3. Conditional ETag / 304 on GET /api/v1/groups/directory and live auth check before If-None-Match.
	unauthenticated := false
	h := httpapi.Handler(f.s, func(r *http.Request) (account.Principal, error) {
		if unauthenticated {
			return account.Principal{}, g.ErrUnauthenticated
		}
		return user, nil
	})
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/api/v1/groups/directory?school=school-a", nil))
	if w1.Code != http.StatusOK || w1.Header().Get("Cache-Control") != "private, no-cache" || w1.Header().Get("ETag") == "" {
		t.Fatalf("directory GET expected 200 private,no-cache + ETag, got %d cc=%q etag=%q", w1.Code, w1.Header().Get("Cache-Control"), w1.Header().Get("ETag"))
	}
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/groups/directory?school=school-a", nil)
	req2.Header.Set("If-None-Match", w1.Header().Get("ETag"))
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusNotModified || w2.Body.Len() != 0 {
		t.Fatalf("directory conditional GET expected 304 empty body, got %d len=%d", w2.Code, w2.Body.Len())
	}
	unauthenticated = true
	req3 := httptest.NewRequest(http.MethodGet, "/api/v1/groups/directory?school=school-a", nil)
	req3.Header.Set("If-None-Match", w1.Header().Get("ETag"))
	w3 := httptest.NewRecorder()
	h.ServeHTTP(w3, req3)
	unauthenticated = false
	if w3.Code != http.StatusUnauthorized || w3.Header().Get("Cache-Control") != "no-store" || w3.Header().Get("ETag") != "" {
		t.Fatalf("revoked directory GET expected 401 no-store no-etag, got %d cc=%q etag=%q", w3.Code, w3.Header().Get("Cache-Control"), w3.Header().Get("ETag"))
	}
	// /api/v1/groups/me remains strictly no-store without ETag.
	wMe := httptest.NewRecorder()
	h.ServeHTTP(wMe, httptest.NewRequest(http.MethodGet, "/api/v1/groups/me", nil))
	if wMe.Code != http.StatusOK || wMe.Header().Get("Cache-Control") != "no-store" || wMe.Header().Get("ETag") != "" {
		t.Fatalf("/groups/me expected 200 no-store no-etag, got %d cc=%q etag=%q", wMe.Code, wMe.Header().Get("Cache-Control"), wMe.Header().Get("ETag"))
	}

	// 4. Policy store outage fails closed.
	policyRepo.err = errors.New("policy db down")
	store.Invalidate(g.PolicyRecalledMessageViewTTLSeconds)
	if _, err := f.s.QueryMessages(ctx, root, cfg.ID, g.MessageQuery{Limit: 10}); !errors.Is(err, g.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on policy outage, got %v", err)
	}
}

func TestGroupGracePeriodRejectsSchoolPolicyOverride(t *testing.T) {
	f := setup(t)
	reg := policy.NewPlatformRegistry()
	for _, d := range g.PolicyDescriptors() {
		if err := reg.Register(d); err != nil {
			t.Fatal(err)
		}
	}
	target := policy.Target{Key: g.PolicyGracePeriodDays, SchoolID: "school"}
	repo := &stubGroupsPolicyRepo{values: map[policy.Target]json.RawMessage{target: json.RawMessage("7")}}
	f.s.Policies = policy.NewStore(reg, repo, time.Minute)
	const path = "/api/v1/groups/g"
	const week = 7 * 86400
	read := func(tag string) (g.GroupConfig, string) {
		t.Helper()
		h := httpapi.Handler(f.s, func(*http.Request) (account.Principal, error) { return manager, nil })
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var saved g.GroupConfig
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &saved) != nil || w.Header().Get("ETag") == tag {
			t.Fatal(w.Code, w.Header(), w.Body)
		}
		return saved, w.Header().Get("ETag")
	}
	initial, _ := read("")
	if initial.GraceSeconds != week || !initial.GracePolicyManaged {
		t.Fatal(initial)
	}
	audits, events := count(t, f, "g/audit"), pendingOutboxCount(t, f)
	in := config()
	in.ExpectedRevision = initial.Revision
	in.GraceSeconds = 48 * 3600
	refused := api(t, f, manager, http.MethodPut, path, "change-grace", in)
	p := decodeProblem(t, refused, 422, "groups_unprocessable")
	if p.Reason != "invalid_field" || p.Field != "grace_seconds" {
		t.Fatal(p)
	}
	if current, _ := read(""); current.Revision != initial.Revision || count(t, f, "g/audit") != audits || pendingOutboxCount(t, f) != events {
		t.Fatal("rejected grace override changed group state")
	}
	in.GraceSeconds = initial.GraceSeconds
	in.Name = "Updated group"
	invalid := struct {
		g.GroupConfigInput
		Managed bool `json:"grace_policy_managed"`
	}{GroupConfigInput: in}
	problem(t, api(t, f, manager, http.MethodPut, path, "force-edit", invalid), 422, "groups_unprocessable")
	accepted := api(t, f, manager, http.MethodPut, path, "change-name", in)
	stored, tag := read("")
	if accepted.Code != 200 || stored.Revision != initial.Revision+1 || stored.Name != in.Name || stored.GraceSeconds != week {
		t.Fatal(accepted.Code, stored)
	}
	repo.values[target] = json.RawMessage("14")
	f.s.Policies.Invalidate(g.PolicyGracePeriodDays)
	updated, _ := read(tag)
	if updated.GraceSeconds != 2*week || updated.Revision != stored.Revision {
		t.Fatal(updated.GraceSeconds, updated.Revision)
	}
	replay := api(t, f, manager, http.MethodPut, path, "change-name", in)
	var result g.GroupConfig
	if replay.Code != 200 || json.Unmarshal(replay.Body.Bytes(), &result) != nil || !result.GracePolicyManaged || result.GraceSeconds != updated.GraceSeconds || result.Revision != stored.Revision ||
		count(t, f, "g/audit") != audits+1 || pendingOutboxCount(t, f) != events+1 {
		t.Fatal("replay did not preserve revision and current policy", replay.Code, replay.Body)
	}
	f.s.Policies = nil
	in.GraceSeconds = 48 * 3600
	in.ExpectedRevision = updated.Revision
	local := api(t, f, manager, http.MethodPut, path, "local-grace", in)
	current, _ := read("")
	if local.Code != 200 || current.GracePolicyManaged || current.GraceSeconds != in.GraceSeconds {
		t.Fatal(local.Code, current)
	}
}
