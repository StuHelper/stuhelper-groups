package groups_test

import (
	"errors"
	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-platform/account"
	"testing"
)

func TestReceiptScope(t *testing.T) {
	f := setup(t)
	root := account.Principal{Issuer: "test", Subject: "root"}
	key := "same/key"
	c := config()
	c.ID = "second"
	if _, err := f.s.Configure(ctx, root, key, c); err != nil {
		t.Fatal(err)
	}
	warn := g.Command{Kind: "warn", Target: user.Key(), Text: "reason"}
	for _, id := range []string{"g", "second"} {
		for range 2 {
			if _, err := f.s.Command(ctx, root, id, key, warn); err != nil {
				t.Fatal(err)
			}
		}
		if count(t, f, id+"/actions") != 1 {
			t.Fatal("duplicate action", id)
		}
	}
	changed := warn
	changed.Text = "different"
	if _, err := f.s.Command(ctx, root, "g", key, changed); !errors.Is(err, g.ErrConflict) {
		t.Fatal(err)
	}
}
