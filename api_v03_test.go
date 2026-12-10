package groups_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/httpapi"
	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	"github.com/getkin/kin-openapi/openapi3"
)

func api(t *testing.T, f *fixture, p account.Principal, method, path, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var data []byte
	var e error
	if body != nil {
		data, e = json.Marshal(body)
		if e != nil {
			t.Fatal(e)
		}
	}
	h := httpapi.Handler(f.s, func(*http.Request) (account.Principal, error) { return p, nil })
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func shape(t *testing.T, name string, body []byte) {
	t.Helper()
	d, e := openapi3.NewLoader().LoadFromData(g.OpenAPI())
	if e != nil {
		t.Fatal(e)
	}
	var v any
	if e = json.Unmarshal(body, &v); e != nil {
		t.Fatal(e)
	}
	if e = d.Components.Schemas[name].Value.VisitJSON(v); e != nil {
		t.Fatalf("%s: %v\n%s", name, e, body)
	}
}
func problem(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	shape(t, "Problem", w.Body.Bytes())
	var p struct {
		Code string `json:"code"`
	}
	if e := json.Unmarshal(w.Body.Bytes(), &p); e != nil {
		t.Fatal(e)
	}
	if p.Code != code {
		t.Fatalf("code=%s want=%s", p.Code, code)
	}
}

func TestEveryCollectionTypedPaginationAndAuthorization(t *testing.T) {
	f := setup(t)
	root := account.Principal{Issuer: "test", Subject: "root"}
	other := config()
	other.ID = "other"
	other.School = "other-school"
	if _, e := f.s.Configure(ctx, root, "other", other); e != nil {
		t.Fatal(e)
	}
	collections := map[string]string{"members": "MemberPage", "actions": "ActionPage", "reports": "ReportPage", "hits": "HitPage", "messages": "MessagePage", "subscriptions": "SubscriptionPage", "blacklist": "BlacklistPage", "warnings": "WarningsPage", "watch": "WatchPage", "deliveries": "DeliveryPage"}
	e := f.r.Transaction(ctx, func(tx g.Tx) error {
		for i := 1; i <= 52; i++ {
			id := fmt.Sprintf("id%03d", i)
			records := map[string]any{
				"members":       g.Member{Owner: id, Joined: true, State: "restored"},
				"actions":       g.Action{ID: id, Group: "g", Actor: g.Actor(manager), Command: g.Command{Kind: "warn", Target: user.Key()}, State: "pending", Created: f.now},
				"reports":       g.Report{Reporter: user.Key(), Message: "m", Reason: "reason", State: "open"},
				"hits":          g.Hit{Owner: user.Key(), Message: "m", Rules: []string{"keyword"}, State: "matched"},
				"messages":      g.Message{ID: id, Owner: user.Key(), Body: "body", Attachments: []string{}, Expires: f.now.Add(time.Hour)},
				"subscriptions": g.Subscription{Receiver: "g", Actor: g.Actor(manager), Enabled: true},
				"blacklist":     g.Blacklist{Until: f.now.Add(time.Hour)},
				"warnings":      g.Warnings{Count: 2}, "watch": g.Watch{Enabled: true}, "deliveries": g.Delivery{Receiver: "g", Action: id},
			}
			for collection, record := range records {
				if e := tx.Put("g/"+collection, id, record); e != nil {
					return e
				}
			}
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	for collection, schema := range collections {
		t.Run(collection, func(t *testing.T) {
			path := "/api/v1/groups/g/" + collection
			for _, page := range []struct {
				query  string
				n      int
				cursor string
			}{{"", 50, "id050"}, {"?limit=2", 2, "id002"}, {"?limit=2&cursor=id002", 2, "id004"}, {"?limit=2&cursor=id051", 1, ""}, {"?limit=100", 52, ""}} {
				w := api(t, f, manager, "GET", path+page.query, "", nil)
				if w.Code != 200 {
					t.Fatal(w.Code, w.Body.String())
				}
				shape(t, schema, w.Body.Bytes())
				var p struct {
					Items      []map[string]any `json:"items"`
					NextCursor string           `json:"next_cursor"`
				}
				if e := json.Unmarshal(w.Body.Bytes(), &p); e != nil {
					t.Fatal(e)
				}
				if len(p.Items) != page.n || p.NextCursor != page.cursor {
					t.Fatalf("%s: %+v", page.query, p)
				}
				for i := 1; i < len(p.Items); i++ {
					if p.Items[i-1]["id"].(string) >= p.Items[i]["id"].(string) {
						t.Fatal("unordered page")
					}
				}
			}
			for _, query := range []string{"?limit=0", "?limit=101", "?limit=bad", "?limit=", "?limit=1&limit=2"} {
				problem(t, api(t, f, manager, "GET", path+query, "", nil), 400, "groups_invalid_request")
			}
			problem(t, api(t, f, account.Principal{}, "GET", path, "", nil), 401, "groups_unauthenticated")
			problem(t, api(t, f, outsider, "GET", path, "", nil), 403, "groups_forbidden")
			problem(t, api(t, f, manager, "GET", "/api/v1/groups/other/"+collection, "", nil), 403, "groups_forbidden")
			problem(t, api(t, f, manager, "GET", "/api/v1/groups/missing/"+collection, "", nil), 404, "groups_not_found")
			f.revoked.Store(true)
			problem(t, api(t, f, manager, "GET", path, "", nil), 403, "groups_forbidden")
			f.revoked.Store(false)
		})
	}
	w := api(t, f, manager, "GET", "/api/v1/groups/g/arbitrary", "", nil)
	if w.Code != 404 {
		t.Fatal("generic collection route still exists")
	}
}

func TestGroupSummaryCountsMaskingAndScope(t *testing.T) {
	f := setup(t)
	root := account.Principal{Issuer: "test", Subject: "root"}
	other := config()
	other.ID = "a-private"
	if _, e := f.s.Configure(ctx, root, "other", other); e != nil {
		t.Fatal(e)
	}
	e := f.r.Transaction(ctx, func(tx g.Tx) error {
		for i, state := range []string{"restored", "grace", "extended", "removed"} {
			if e := tx.Put("g/members", fmt.Sprint(i), g.Member{Owner: fmt.Sprint(i), Joined: i < 3, State: state}); e != nil {
				return e
			}
		}
		for i, state := range []string{"pending", "unknown", "succeeded"} {
			if e := tx.Put("g/actions", fmt.Sprint(i), g.Action{State: state}); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	w := api(t, f, manager, "GET", "/api/v1/groups?limit=1", "", nil)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	shape(t, "GroupSummaryPage", w.Body.Bytes())
	var p g.Page[g.GroupSummary]
	if e = json.Unmarshal(w.Body.Bytes(), &p); e != nil {
		t.Fatal(e)
	}
	if len(p.Items) != 0 || p.NextCursor != "a-private" {
		t.Fatal(p)
	}
	w = api(t, f, manager, "GET", "/api/v1/groups?limit=1&cursor=a-private", "", nil)
	shape(t, "GroupSummaryPage", w.Body.Bytes())
	if e = json.Unmarshal(w.Body.Bytes(), &p); e != nil {
		t.Fatal(e)
	}
	if len(p.Items) != 1 {
		t.Fatal(p)
	}
	v := p.Items[0]
	if v.Name != "测试群" || v.Number != "*****6789" || v.MemberCount != 3 || v.PendingCount != 4 || v.Revision != 1 || !v.BotEnabled || !v.RequireStudent {
		t.Fatalf("summary: %+v", v)
	}
	if strings.Contains(w.Body.String(), "password") || strings.Contains(w.Body.String(), "123456789") {
		t.Fatal("summary leaked configuration")
	}
}

func TestConfigurationRevisionPasswordAndReplay(t *testing.T) {
	f := setup(t)
	in := config()
	in.ExpectedRevision = 1
	in.Mode = "password"
	in.Password = strptr("private-dynamic-password")
	w := api(t, f, manager, "PUT", "/api/v1/groups/g", "password", in)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	shape(t, "GroupConfig", w.Body.Bytes())
	var updated g.GroupConfig
	if e := json.Unmarshal(w.Body.Bytes(), &updated); e != nil {
		t.Fatal(e)
	}
	if updated.Revision != 2 || !updated.PasswordSet {
		t.Fatal(updated)
	}
	if strings.Contains(w.Body.String(), "password_hash") || strings.Contains(w.Body.String(), "private-dynamic-password") || strings.Contains(w.Body.String(), "password_digest") {
		t.Fatal("secret in response")
	}
	replay := api(t, f, manager, "PUT", "/api/v1/groups/g", "password", in)
	if replay.Code != 200 || replay.Body.String() != w.Body.String() {
		t.Fatal("replay changed result", replay.Body.String())
	}
	in.Name = "stale"
	problem(t, api(t, f, manager, "PUT", "/api/v1/groups/g", "stale", in), 409, "groups_conflict")
	var raw string
	if e := f.pool.QueryRow(ctx, "SELECT string_agg(data::text,' ') FROM groups.records").Scan(&raw); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(raw, "private-dynamic-password") {
		t.Fatal("plaintext persisted")
	}
	var record map[string]any
	if e := f.r.Transaction(ctx, func(tx g.Tx) error { return tx.Get("config", "g", &record) }); e != nil {
		t.Fatal(e)
	}
	digest, _ := record["password_digest"].(string)
	if !strings.Contains(digest, ":") {
		t.Fatal("missing salted password digest")
	}
	// Two distinct requests with the same revision cannot both write config/audit/outbox.
	in.Password = nil
	in.Mode = "before"
	in.ExpectedRevision = 2
	beforeAudit, beforeEvents := count(t, f, "g/audit"), 0
	if e := f.pool.QueryRow(ctx, "SELECT count(*) FROM groups.outbox_events").Scan(&beforeEvents); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			copy := in
			copy.Name = fmt.Sprint(i)
			_, e := f.s.Configure(ctx, manager, fmt.Sprint("concurrent", i), copy)
			results <- e
		}(i)
	}
	wg.Wait()
	close(results)
	success, conflict := 0, 0
	for e := range results {
		if e == nil {
			success++
		} else if errors.Is(e, g.ErrConflict) {
			conflict++
		} else {
			t.Fatal(e)
		}
	}
	if success != 1 || conflict != 1 || count(t, f, "g/audit") != beforeAudit+1 {
		t.Fatal("concurrent revision failure", success, conflict)
	}
	var afterEvents int
	if e := f.pool.QueryRow(ctx, "SELECT count(*) FROM groups.outbox_events").Scan(&afterEvents); e != nil || afterEvents != beforeEvents+1 {
		t.Fatal("conflict emitted event", e)
	}
	current, e := f.s.Configuration(ctx, manager, "g")
	if e != nil || current.Revision != 3 || !current.PasswordSet {
		t.Fatal(current, e)
	}
	in.ExpectedRevision = 3
	in.Password = strptr("")
	in.Number = nil
	current, e = f.s.Configure(ctx, manager, "clear", in)
	if e != nil || current.PasswordSet || current.Number != "*****6789" {
		t.Fatal(current, e)
	}
	data, _ := json.Marshal(in)
	var body map[string]any
	_ = json.Unmarshal(data, &body)
	delete(body, "expected_revision")
	problem(t, api(t, f, manager, "PUT", "/api/v1/groups/g", "missing-rev", body), 422, "groups_unprocessable")
	body["expected_revision"] = 4
	body["password_hash"] = "old"
	problem(t, api(t, f, manager, "PUT", "/api/v1/groups/g", "legacy", body), 422, "groups_unprocessable")
}

func TestCommandDiscriminatorRequiresKindSpecificFields(t *testing.T) {
	f := setup(t)
	cases := map[string][]string{
		"password": {"text"}, "report": {"message", "text"}, "recheck": {"target"}, "extend": {"target", "seconds"}, "exempt": {"target"}, "warn": {"target"}, "mute": {"target", "seconds"}, "unmute": {"target"}, "kick": {"target"}, "blacklist": {"target"}, "unblacklist": {"target"}, "send": {"text"}, "forward": {"message"}, "recall": {"message"}, "card": {"target", "text"}, "analyze": {"target"}, "preview": {"target", "text"}, "rule": {"target", "text", "message"}, "subscribe": {"receiver", "enabled"}, "feedback": {"target", "text"}, "watch": {"target", "enabled"}, "ai_execute": {"target"},
	}
	for kind, required := range cases {
		body := map[string]any{"kind": kind}
		for _, field := range required {
			switch field {
			case "seconds":
				body[field] = 60
			case "enabled":
				body[field] = false
			default:
				body[field] = "value"
			}
		}
		for _, field := range required {
			value := body[field]
			delete(body, field)
			problem(t, api(t, f, manager, "POST", "/api/v1/groups/g/commands", kind+field, body), 422, "groups_unprocessable")
			body[field] = value
		}
	}
	for _, body := range []any{map[string]any{}, map[string]any{"kind": "invented"}, map[string]any{"kind": "mute", "target": "x", "seconds": 0}, map[string]any{"kind": "send", "text": "hello", "target": "x"}, map[string]any{"kind": "dice", "target": user.Key()}, map[string]any{"kind": "subscribe", "receiver": "g", "enabled": nil}} {
		problem(t, api(t, f, manager, "POST", "/api/v1/groups/g/commands", "bad", body), 422, "groups_unprocessable")
	}
	if count(t, f, "g/actions") != 0 {
		t.Fatal("invalid command wrote actions")
	}
	for kind, body := range map[string]any{"mute": map[string]any{"kind": "mute", "target": user.Key(), "seconds": 30}, "send": map[string]any{"kind": "send", "text": "hello"}} {
		w := api(t, f, manager, "POST", "/api/v1/groups/g/commands", kind, body)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		shape(t, "Result", w.Body.Bytes())
	}
	if count(t, f, "g/actions") != 2 {
		t.Fatal("valid commands not queued")
	}
	command(t, f, manager, "enable", g.Command{Kind: "subscribe", Receiver: "g", Enabled: true})
	w := api(t, f, manager, "POST", "/api/v1/groups/g/commands", "subscribe", map[string]any{"kind": "subscribe", "receiver": "g", "enabled": false})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}

func TestAdminGroupCommandsUseAutomaticAudit(t *testing.T) {
	f := setup(t)
	putBatchMember(t, f, user.Key(), "grace", true)
	commands := []struct {
		kind   string
		fields map[string]any
		result string
	}{
		{kind: "warn", result: "pending"},
		{kind: "extend", fields: map[string]any{"seconds": 600}, result: "extended"},
		{kind: "blacklist", result: "blocked"},
		{kind: "watch", fields: map[string]any{"enabled": true}, result: "updated"},
	}
	for _, command := range commands {
		body := map[string]any{"kind": command.kind, "target": user.Key(), "text": "old manual reason"}
		for key, value := range command.fields {
			body[key] = value
		}
		problem(t, api(t, f, manager, "POST", "/api/v1/groups/g/commands", command.kind, body), 422, "groups_unprocessable")
		delete(body, "text")
		problem(t, api(t, f, outsider, "POST", "/api/v1/groups/g/commands", command.kind, body), 403, "groups_forbidden")
		want := api(t, f, manager, "POST", "/api/v1/groups/g/commands", command.kind, body)
		again := api(t, f, manager, "POST", "/api/v1/groups/g/commands", command.kind, body)
		if want.Code != 200 || again.Code != 200 || want.Body.String() != again.Body.String() {
			t.Fatalf("%s: first=%d %s, replay=%d %s", command.kind, want.Code, want.Body.String(), again.Code, again.Body.String())
		}
	}
	page, err := f.s.Audits(ctx, manager, "g", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range commands {
		var matches int
		for _, entry := range page.Items {
			if entry.Action == command.kind && entry.Actor == manager.Key() && entry.Target == user.Key() && entry.Time.Equal(f.now) && entry.Result == command.result {
				matches++
			}
		}
		if matches != 1 {
			t.Fatalf("%s: found %d matching audit entries, want one: %+v", command.kind, matches, page.Items)
		}
	}
}

func TestBulkBlacklistRejectsReasonsAndOmitsHistoricalReasons(t *testing.T) {
	f := setup(t)
	const path = "/api/v1/groups/blacklists"
	in := map[string]any{"groups": []string{"g"}, "target": user.Key(), "seconds": 0, "remove": false, "reason": "obsolete"}
	problem(t, api(t, f, manager, "POST", path, "block", in), 422, "groups_unprocessable")
	delete(in, "reason")
	if w := api(t, f, manager, "POST", path, "block", in); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if err := f.r.Transaction(ctx, func(tx g.Tx) error {
		return tx.Put("g/blacklist", outsider.Key(), map[string]any{"reason": "historic text", "permanent": true, "until": f.now})
	}); err != nil {
		t.Fatal(err)
	}
	w := api(t, f, manager, "GET", "/api/v1/groups/g/blacklist", "", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "reason") {
		t.Fatal(w.Code, w.Body.String())
	}
	shape(t, "BlacklistPage", w.Body.Bytes())
}

type readableGroupScopes func(context.Context, account.Principal) ([]admin.Scope, error)

func (f readableGroupScopes) ReadableGroupScopes(ctx context.Context, p account.Principal) ([]admin.Scope, error) {
	return f(ctx, p)
}

func TestGroupsSearchMatchesNamesAndMaskedNumbersWithinCurrentScope(t *testing.T) {
	f := setup(t)
	f.s.SearchScope = readableGroupScopes(func(_ context.Context, p account.Principal) ([]admin.Scope, error) {
		if p == manager && !f.revoked.Load() {
			return []admin.Scope{{School: "school", Group: "g", Module: "groups"}}, nil
		}
		return nil, nil
	})
	root := account.Principal{Issuer: "test", Subject: "root"}
	hidden := config()
	hidden.ID, hidden.Name, hidden.School = "a-hidden", "Hidden Match", "different-school"
	if _, err := f.s.Configure(ctx, root, "hidden", hidden); err != nil {
		t.Fatal(err)
	}
	cfg := config()
	cfg.Name = "Visible Match"
	if _, err := configureCurrent(t, f, manager, "visible", cfg); err != nil {
		t.Fatal(err)
	}
	list := func(query string) g.Page[g.GroupSummary] {
		t.Helper()
		w := api(t, f, manager, "GET", "/api/v1/groups?"+query, "", nil)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		var page g.Page[g.GroupSummary]
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	for _, query := range []string{"limit=1", "q=mAtch&limit=1", "q=6789"} {
		page := list(query)
		if len(page.Items) != 1 || page.Items[0].Name != "Visible Match" {
			t.Fatal(page)
		}
		if page.NextCursor != "" && page.NextCursor != page.Items[0].ID {
			t.Fatal("cursor identifies a group outside the current scope", page)
		}
	}
	if page := list("q=123456789"); len(page.Items) != 0 {
		t.Fatal("saved group number may only match its public projection", page)
	}
	f.revoked.Store(true)
	problem(t, api(t, f, manager, "GET", "/api/v1/groups?q=visible", "", nil), 403, "groups_forbidden")
}

type accountLabelReader func(context.Context, []account.Principal) (map[account.Principal]string, error)

func (f accountLabelReader) DisplayLabels(ctx context.Context, owners []account.Principal) (map[account.Principal]string, error) {
	return f(ctx, owners)
}

func TestGroupsLabelsCheckScopeAndRevocationBeforeDisclosure(t *testing.T) {
	f := setup(t)
	putBatchMember(t, f, user.Key(), "restored", true)
	putBatchMember(t, f, "legacy", "grace", false)
	calls := 0
	revoke := false
	f.s.Labels = accountLabelReader(func(_ context.Context, owners []account.Principal) (map[account.Principal]string, error) {
		calls++
		if len(owners) != 1 || owners[0] != user {
			t.Fatalf("labels queried outside authorized rows: %+v", owners)
		}
		if revoke {
			f.revoked.Store(true)
		}
		return map[account.Principal]string{user: "合成昵称", outsider: "不应展示"}, nil
	})
	const path = "/api/v1/groups/g/members"
	problem(t, api(t, f, outsider, "GET", path, "", nil), 403, "groups_forbidden")
	if calls != 0 {
		t.Fatal("unauthorized membership lookup accessed profile data")
	}
	w := api(t, f, manager, "GET", path, "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"display_label":"合成昵称"`) || strings.Contains(w.Body.String(), "不应展示") || calls != 1 {
		t.Fatal(w.Code, w.Body.String(), calls)
	}
	shape(t, "MemberPage", w.Body.Bytes())
	revoke = true
	problem(t, api(t, f, manager, "GET", path, "", nil), 403, "groups_forbidden")
}

func TestGroupActionDetailReturnsCurrentScopedOutcome(t *testing.T) {
	f := setup(t)
	result := command(t, f, manager, "pending-action", g.Command{Kind: "warn", Target: user.Key()})
	path := "/api/v1/groups/g/actions/" + result.ID
	read := func(state string) {
		t.Helper()
		w := api(t, f, manager, "GET", path, "", nil)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		shape(t, "Action", w.Body.Bytes())
		var action g.Action
		if err := json.Unmarshal(w.Body.Bytes(), &action); err != nil || action.ID != result.ID || action.State != state {
			t.Fatal(action, err)
		}
	}
	read("pending")
	if _, err := f.s.Execute(ctx, "g", result.ID); err != nil {
		t.Fatal(err)
	}
	read("succeeded")
	problem(t, api(t, f, outsider, "GET", path, "", nil), 403, "groups_forbidden")
	problem(t, api(t, f, manager, "GET", "/api/v1/groups/g/actions/missing", "", nil), 404, "groups_not_found")
}

func TestFinalSchemaInitializationAndLeaseRecovery(t *testing.T) {
	f := setup(t)
	root := account.Principal{Issuer: "test", Subject: "root"}
	in := config()
	in.ID = "initialized"
	in.Mode = "password"
	in.Password = strptr("configured-password")
	configured, e := f.s.Configure(ctx, root, "initialize", in)
	if e != nil {
		t.Fatal(e)
	}
	lease := f.now.Add(-time.Minute)
	e = f.r.Transaction(ctx, func(tx g.Tx) error {
		return tx.Put("initialized/actions", "action", g.Action{ID: "action", Group: "initialized", Actor: g.Actor(root), State: "executing", LeaseUntil: &lease})
	})
	if e != nil {
		t.Fatal(e)
	}
	if e = f.r.Migrate(ctx); e != nil {
		t.Fatal(e)
	}
	current, e := f.s.Configuration(ctx, root, "initialized")
	if e != nil || !current.PasswordSet || current.Revision != configured.Revision {
		t.Fatal("initialization changed configuration", current, e)
	}
	if _, e = f.s.Recover(ctx, "initialized", ""); e != nil {
		t.Fatal(e)
	}
	var action g.Action
	if e = f.r.Transaction(ctx, func(tx g.Tx) error { return tx.Get("initialized/actions", "action", &action) }); e != nil {
		t.Fatal(e)
	}
	if action.State != "unknown" || action.LeaseUntil != nil {
		t.Fatal(action)
	}
}

func TestExplicitErrorResponsesAndBulkDiscriminator(t *testing.T) {
	f := setup(t)
	d, e := openapi3.NewLoader().LoadFromData(g.OpenAPI())
	if e != nil {
		t.Fatal(e)
	}
	for path, item := range d.Paths.Map() {
		for method, op := range item.Operations() {
			if op.Responses.Default() != nil {
				t.Fatalf("default response at %s %s", method, path)
			}
			for _, code := range []string{"400", "401", "403", "503"} {
				if path == "/api/v1/groups/me" && code == "403" {
					continue
				}
				if op.Responses.Value(code) == nil {
					t.Fatalf("missing %s at %s %s", code, method, path)
				}
			}
		}
	}
	path := "/api/v1/groups/g/batch"
	invalid := map[string]any{"targets": []string{user.Key()}, "preview": false, "command": map[string]any{"kind": "mute"}}
	problem(t, api(t, f, manager, "POST", path, "bad-batch", invalid), 422, "groups_unprocessable")
	invalid["command"] = map[string]any{"kind": "mute", "seconds": 30, "target": user.Key()}
	problem(t, api(t, f, manager, "POST", path, "extra-target", invalid), 422, "groups_unprocessable")
	invalid["command"] = map[string]any{"kind": "mute", "seconds": 30}
	putBatchMember(t, f, user.Key(), "restored", true)
	w := api(t, f, manager, "POST", path, "batch", invalid)
	if w.Code != 200 || count(t, f, "g/actions") != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	shape(t, "BulkResult", w.Body.Bytes())
	problem(t, api(t, f, manager, "POST", "/api/v1/groups/g/commands", "", map[string]any{"kind": "send", "text": "hello"}), 400, "groups_invalid_request")
	c := config()
	c.BotEnabled = false
	if _, e = configureCurrent(t, f, manager, "disable-bot", c); e != nil {
		t.Fatal(e)
	}
	problem(t, api(t, f, manager, "POST", "/api/v1/groups/g/commands", "disabled", map[string]any{"kind": "send", "text": "hello"}), 422, "groups_disabled")
	h := httpapi.Handler(&g.Service{}, func(*http.Request) (account.Principal, error) { return manager, nil })
	r := httptest.NewRequest("GET", "/api/v1/groups", nil)
	unavailable := httptest.NewRecorder()
	h.ServeHTTP(unavailable, r)
	problem(t, unavailable, 503, "groups_unavailable")
}
