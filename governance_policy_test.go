package groups_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/httpapi"
	"github.com/StuHelper/stuhelper-platform/account"
)

func TestGovernancePolicyRequiresCurrentGroupScopeAndWorkerReceipt(t *testing.T) {
	f := setup(t)
	owner := account.Principal{Issuer: "test", Subject: "root"}
	group := config()
	group.ID = "other"
	if _, err := f.s.Configure(ctx, owner, "other-group", group); err != nil {
		t.Fatal(err)
	}
	target := g.GovernanceTarget{Platform: "onebot", Bot: "100010001", Group: "100010002"}
	f.s.GovernanceTarget = func(group string) (g.GovernanceTarget, bool) { return target, group == "g" }
	const path = "/api/v1/groups/g/governance-policy"
	const worker = "/api/v1/groups/operations/governance-policy/worker"
	in := map[string]any{"expected_revision": 0, "nickname_ads": true, "message_ads": true, "recall": true, "clear_card": false}
	read := func() g.GovernancePolicyView {
		t.Helper()
		res := api(t, f, manager, http.MethodGet, path, "", nil)
		if res.Code != 200 {
			t.Fatalf("read policy: %d %s", res.Code, res.Body)
		}
		shape(t, "GovernancePolicyView", res.Body.Bytes())
		var policy g.GovernancePolicyView
		if err := json.Unmarshal(res.Body.Bytes(), &policy); err != nil {
			t.Fatal(err)
		}
		return policy
	}
	problem(t, api(t, f, manager, http.MethodPut, "/api/v1/groups/other/governance-policy", "denied", in), 403, "groups_forbidden")
	problem(t, api(t, f, owner, http.MethodPut, "/api/v1/groups/other/governance-policy", "absent", in), 422, "groups_unprocessable")
	problem(t, api(t, f, manager, http.MethodGet, worker, "", nil), 401, "groups_unauthenticated")
	if p := read(); !p.Configurable || p.State != "local" || p.Desired != nil {
		t.Fatalf("no policy has been published: %+v", p)
	}
	h := httpapi.GovernancePolicyWorkerHandler(f.s, "g", func(*http.Request) error { return nil })
	request := func(method, data string, expected int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, worker, strings.NewReader(data)))
		if w.Code != expected || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("worker %s: %d %s", method, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	workerSnapshot := request(http.MethodGet, "", 200)
	shape(t, "GovernanceWorkerSnapshot", workerSnapshot)
	var registered g.GovernanceWorkerSnapshot
	if err := json.Unmarshal(workerSnapshot, &registered); err != nil || registered.PolicyID == nil {
		t.Fatal("worker snapshot lacks its registration identity", err)
	}
	acknowledge := func(id string, revision int64, local *g.GovernanceFlags, status int) {
		t.Helper()
		data, err := json.Marshal(g.GovernanceWorkerAck{PolicyID: id, Revision: revision, Local: local})
		if err != nil {
			t.Fatal(err)
		}
		request(http.MethodPost, string(data), status)
	}
	acknowledge(*registered.PolicyID, 0, &g.GovernanceFlags{MessageAds: true, ClearCard: true}, 204)
	if p := read(); p.Local == nil || p.Local.NicknameAds || !p.Local.ClearCard || !p.ClearCardAvailable {
		t.Fatalf("reported local settings not used as initial values: %+v", p)
	}
	events, audits := pendingOutboxCount(t, f), count(t, f, "g/audit")
	first := api(t, f, manager, http.MethodPut, path, "publish", in)
	replay := api(t, f, manager, http.MethodPut, path, "publish", in)
	if first.Code != 200 || replay.Code != 200 || first.Body.String() != replay.Body.String() {
		t.Fatalf("publish/replay: %d %s / %d %s", first.Code, first.Body, replay.Code, replay.Body)
	}
	shape(t, "GovernancePolicy", first.Body.Bytes())
	problem(t, api(t, f, manager, http.MethodPut, path, "conflict", in), 409, "groups_conflict")
	if p := read(); p.Desired == nil || p.Desired.Revision != 1 || !p.Desired.Recall || p.State != "pending" {
		t.Fatalf("pending policy: %+v", p)
	}
	shape(t, "GovernanceWorkerSnapshot", request(http.MethodGet, "", 200))
	acknowledge(*registered.PolicyID, 2, nil, 409)
	acknowledge(*registered.PolicyID, 1, nil, 204)
	if p := read(); p.State != "applied" || p.AppliedRevision == nil || *p.AppliedRevision != 1 {
		t.Fatalf("applied policy: %+v", p)
	}
	f.now = f.now.Add(time.Minute)
	if p := read(); p.State != "stale" {
		t.Fatalf("old worker receipt: %+v", p)
	}
	if count(t, f, "g/audit") != audits+1 || pendingOutboxCount(t, f) != events+1 {
		t.Fatal("one revision must commit one audit and one event")
	}
	target.Group = "100010003"
	if p := read(); p.State != "local" || p.Desired != nil {
		t.Fatalf("previous physical group policy followed a new tuple: %+v", p)
	}
	acknowledge(*registered.PolicyID, 0, &g.GovernanceFlags{}, 409)
	var reassigned g.GovernanceWorkerSnapshot
	if err := json.Unmarshal(request(http.MethodGet, "", 200), &reassigned); err != nil ||
		reassigned.PolicyID == nil || *reassigned.PolicyID == *registered.PolicyID {
		t.Fatal("reassigned physical target reused the previous registration identity", err)
	}
	f.revoked.Store(true)
	problem(t, api(t, f, manager, http.MethodPut, path, "publish", in), 403, "groups_forbidden")
}

func TestGovernanceTargetRejectsAliasesAndDuplicatePhysicalRooms(t *testing.T) {
	official := g.GovernanceTarget{Platform: "official", Bot: "100010001", Group: "1234567890ABCDEF1234567890ABCDEF"}
	alias := g.GovernanceTarget{Platform: "qq", Bot: official.Bot, Group: strings.ToLower(official.Group)}
	routes := map[string]g.GovernanceTarget{"first": official, "second": alias}
	if _, ok := g.UniqueGovernanceTarget(routes, "first"); ok {
		t.Fatal("ambiguous physical group is configurable")
	}
	delete(routes, "second")
	if target, ok := g.UniqueGovernanceTarget(routes, "first"); !ok || target != alias {
		t.Fatalf("normalized target: %+v %v", target, ok)
	}
	routes["invalid"] = g.GovernanceTarget{Platform: "qq", Bot: "invalid", Group: official.Group}
	if _, ok := g.UniqueGovernanceTarget(routes, "invalid"); ok {
		t.Fatal("target with invalid bot ID is configurable")
	}
}
