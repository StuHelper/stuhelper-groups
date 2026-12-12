package groups_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/httpapi"
	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/transport"
)

func TestGroupsAuthenticationProblem(t *testing.T) {
	h := httpapi.Handler(&g.Service{}, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/groups/g", nil))
	var p transport.ProblemDetails
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || p.Status != 401 || w.Code != 401 || p.Code != "groups_unauthenticated" || p.Type == "" || p.Title == "" ||
		p.RequestID == "" || p.RequestID != w.Header().Get("X-Request-ID") ||
		w.Header().Get("Content-Type") != "application/problem+json" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("ETag") != "" {
		t.Fatal(w.Header(), w.Body)
	}
}

func TestGroupIDsReserveRouteNames(t *testing.T) {
	f := setup(t)
	root := account.Principal{Issuer: "test", Subject: "root"}
	for _, id := range []string{"directory", "me", "operations", "blacklists"} {
		t.Run(id, func(t *testing.T) {
			c := config()
			c.ID = id
			w := api(t, f, root, http.MethodPut, "/api/v1/groups/"+id, "reserved-"+id, c)
			p := decodeProblem(t, w, 422, "groups_unprocessable")
			if p.Field != "id" || p.Reason != "invalid_field" {
				t.Fatal(p)
			}
		})
	}
}

func TestGroupsConditionalReadsRecheckScopeAndContent(t *testing.T) {
	f := setup(t)
	root := account.Principal{Issuer: "test", Subject: "root"}
	caller := root
	h := httpapi.Handler(f.s, func(*http.Request) (account.Principal, error) { return caller, nil })
	get := func(path, tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/groups"+path, nil)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{"", "/g", "/g/governance-policy", "/operations/archive-settings"} {
		t.Run(path, func(t *testing.T) {
			first := get(path, "")
			tag := first.Header().Get("ETag")
			if first.Code != 200 || len(tag) < 3 || tag[0] != '"' || first.Header().Get("Cache-Control") != "private, no-cache" {
				t.Fatal(first.Code, first.Header(), first.Body)
			}
			if hit := get(path, tag); hit.Code != 304 || hit.Body.Len() != 0 || hit.Header().Get("ETag") != tag {
				t.Fatal(hit.Code, hit.Header(), hit.Body)
			}
			caller = account.Principal{}
			denied := get(path, tag)
			caller = root
			problem(t, denied, 401, "groups_unauthenticated")
			if denied.Header().Get("Cache-Control") != "no-store" || denied.Header().Get("ETag") != "" || denied.Header().Get("Content-Type") != "application/problem+json" {
				t.Fatal(denied.Header())
			}
			if path == "/g" {
				caller = manager
				f.revoked.Store(true)
				forbidden := get(path, tag)
				f.revoked.Store(false)
				caller = root
				problem(t, forbidden, 403, "groups_forbidden")
				c := config()
				c.Name = "Updated"
				c.ExpectedRevision = 1
				if _, err := f.s.Configure(ctx, manager, "new-name", c); err != nil {
					t.Fatal(err)
				}
				changed := get(path, tag)
				if changed.Code != 200 || changed.Header().Get("ETag") == tag || changed.Header().Get("ETag") == "" || changed.Body.String() == first.Body.String() {
					t.Fatal(changed.Code, changed.Header(), changed.Body)
				}
			}
		})
	}
	for _, path := range []string{"/g/members", "/g/reports", "/g/messages", "/g/audit"} {
		res := get(path, "*")
		if res.Code != 200 || res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("ETag") != "" {
			t.Fatalf("sensitive GET %s: %d %v", path, res.Code, res.Header())
		}
	}
}
