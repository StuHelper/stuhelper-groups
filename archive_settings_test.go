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

func TestArchiveSettingsAreGlobalRevisionedAndAudited(t *testing.T) {
	f := setup(t)
	root := account.Principal{Issuer: "test", Subject: "root"}
	group := config()
	group.ID = "archive-settings"
	if _, err := f.s.Configure(ctx, root, "named-group", group); err != nil {
		t.Fatal(err)
	}
	namedGroup := api(t, f, root, http.MethodGet, "/api/v1/groups/archive-settings", "", nil)
	if namedGroup.Code != http.StatusOK {
		t.Fatal(namedGroup.Code)
	}
	shape(t, "GroupConfig", namedGroup.Body.Bytes())
	const apiPath = "/api/v1/groups/operations/archive-settings"
	read := func() map[string]any {
		t.Helper()
		w := api(t, f, root, http.MethodGet, apiPath, "", nil)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		shape(t, "ArchiveSettingsRead", w.Body.Bytes())
		var policy map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &policy); err != nil {
			t.Fatal(err)
		}
		return policy
	}
	problem(t, api(t, f, manager, http.MethodGet, apiPath, "", nil), 403, "groups_forbidden")
	problem(t, api(t, f, root, http.MethodGet, apiPath+"?unexpected=value", "", nil), 400, "groups_invalid_request")
	problem(t, api(t, f, root, http.MethodGet, apiPath+"/worker", "", nil), 401, "groups_unauthenticated")
	if out := read(); out["revision"] != float64(0) || out["retention_days"] != nil {
		t.Fatal(out)
	}
	enrollment := map[string]any{"enabled": true, "platforms": []string{"qq"}, "until": nil}
	in := map[string]any{"expected_revision": 0, "automatic_enrollment": enrollment, "retention_days": 30}
	problem(t, api(t, f, manager, http.MethodPut, apiPath, "administrator", in), 403, "groups_forbidden")
	problem(t, api(t, f, root, http.MethodPut, apiPath, "invalid", in), 400, "groups_invalid_request")
	enrollment["until"] = f.now.Add(time.Hour)
	oldEvents := pendingOutboxCount(t, f)
	first := api(t, f, root, http.MethodPut, apiPath, "publish", in)
	replay := api(t, f, root, http.MethodPut, apiPath, "publish", in)
	if first.Code != 200 || replay.Code != 200 || first.Body.String() != replay.Body.String() {
		t.Fatal(first.Code, first.Body.String(), replay.Code, replay.Body.String())
	}
	problem(t, api(t, f, root, http.MethodPut, apiPath, "stale", in), 409, "groups_conflict")
	if out := read(); out["revision"] != float64(1) || out["retention_days"] != float64(30) {
		t.Fatal(out)
	}
	if got := read()["worker"].(map[string]any)["state"]; got != "unreported" {
		t.Fatal(got)
	}
	acknowledge := func(payload string, status int) {
		t.Helper()
		handler := httpapi.ArchiveSettingsWorkerHandler(f.s, func(*http.Request) error { return nil })
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, apiPath+"/worker", strings.NewReader(payload)))
		if w.Code != status {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	acknowledge(`{"revision":0}`, 409)
	acknowledge(`{"revision":1}`, 204)
	if got := read()["worker"].(map[string]any)["state"]; got != "applied" {
		t.Fatal(got)
	}
	f.now = f.now.Add(time.Minute)
	if got := read()["worker"].(map[string]any)["state"]; got != "stale" {
		t.Fatal(got)
	}
	if count(t, f, "*/audit") != 1 || pendingOutboxCount(t, f) != oldEvents+1 {
		t.Fatal("one committed revision must produce exactly one audit entry and event")
	}
	observed := api(t, f, root, http.MethodGet, "/api/v1/groups/*/audit", "", nil)
	if observed.Code != 200 {
		t.Fatal(observed.Code, observed.Body.String())
	}
}

func TestArchiveWorkerRejectsUpdatePolicyClaims(t *testing.T) {
	f := setup(t)
	handler := httpapi.ArchiveSettingsWorkerHandler(f.s, func(*http.Request) error { return g.ErrForbidden })
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/groups/operations/archive-settings/worker", strings.NewReader(`{"revision":0}`)))
	problem(t, w, 403, "groups_forbidden")
}

func pendingOutboxCount(t *testing.T, f *fixture) int {
	t.Helper()
	var count int
	if err := f.pool.QueryRow(ctx, "SELECT count(*) FROM groups.outbox_events").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}
