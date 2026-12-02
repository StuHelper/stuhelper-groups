package groups_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-platform/account"
)

func TestDirectoryPaginatesVisibleGroupsAndDisclosesStageRules(t *testing.T) {
	f := setup(t)
	administrator := account.Principal{Issuer: "test", Subject: "root"}
	for _, item := range []struct {
		id, school string
		accept     bool
	}{
		{"a-main", "alumni-school", false},
		{"b-other-school", "unqualified", true},
		{"c-restricted", "alumni-school", true},
		{"d-alumni", "alumni-school", true},
		{"e-unknown", "unknown-stage", true},
	} {
		cfg := config()
		cfg.ID, cfg.School = item.id, item.school
		cfg.Discoverable, cfg.AcceptAlumni = true, item.accept
		if _, err := f.s.Configure(ctx, administrator, "configure-"+item.id, cfg); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.s.Blacklists(ctx, administrator, "restrict", g.BlacklistInput{
		Groups: []string{"c-restricted"}, Target: user.Key(), Reason: "fixture",
	}); err != nil {
		t.Fatal(err)
	}
	f.s.Facts = groupFactsFunc(func(_ context.Context, _ account.Principal, _, school string) (g.Facts, error) {
		return g.Facts{
			StudentKnown: true,
			Student:      school != "unqualified",
			StageKnown:   school != "unknown-stage",
			Alumni:       school == "alumni-school",
		}, nil
	})
	read := func(query string) (ids, stages []string, cursor string) {
		t.Helper()
		w := api(t, f, user, "GET", "/api/v1/groups/directory"+query, "", nil)
		if w.Code != 200 {
			t.Fatalf("directory: %d %s", w.Code, w.Body.String())
		}
		shape(t, "DirectoryGroupPage", w.Body.Bytes())
		for _, hidden := range []string{"b-other-school", "c-restricted"} {
			if strings.Contains(w.Body.String(), hidden) {
				t.Fatalf("directory exposed a hidden group in page data: %s", w.Body.String())
			}
		}
		var page struct {
			Items []struct {
				ID    string `json:"id"`
				Stage string `json:"student_stage_status"`
			} `json:"items"`
			Cursor string `json:"next_cursor"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			ids = append(ids, item.ID)
			stages = append(stages, item.Stage)
		}
		return ids, stages, page.Cursor
	}
	ids, stages, cursor := read("?limit=2")
	if strings.Join(ids, ",") != "a-main,d-alumni" || strings.Join(stages, ",") != "alumni_not_accepted,eligible" || cursor != "d-alumni" {
		t.Fatalf("first page: %v %v %q", ids, stages, cursor)
	}
	ids, stages, cursor = read("?limit=2&cursor=" + cursor)
	if strings.Join(ids, ",") != "e-unknown" || strings.Join(stages, ",") != "unknown" || cursor != "" {
		t.Fatalf("last page: %v %v %q", ids, stages, cursor)
	}
}
