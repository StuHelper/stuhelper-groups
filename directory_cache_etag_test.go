package groups_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	g "github.com/StuHelper/stuhelper-groups"
	"github.com/StuHelper/stuhelper-groups/httpapi"
	"github.com/StuHelper/stuhelper-platform/account"
)

func TestDirectoryL3CacheAndConditionalETag304(t *testing.T) {
	f := setup(t)
	cfg := config()
	cfg.Discoverable = true
	cfg.Name = "Algorithms Study"
	if _, err := configureCurrent(t, f, manager, "cfg-disc", cfg); err != nil {
		t.Fatal(err)
	}
	h := httpapi.Handler(f.s, func(r *http.Request) (account.Principal, error) {
		return user, nil
	})

	req1 := httptest.NewRequest(http.MethodGet, "/api/v1/groups/directory?school="+cfg.School, nil)
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d %s", w1.Code, w1.Body.String())
	}
	if cc := w1.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("expected private, no-cache, got %q", cc)
	}
	etag := w1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/groups/directory?school="+cfg.School, nil)
	req2.Header.Set("If-None-Match", etag)
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusNotModified || w2.Body.Len() != 0 {
		t.Fatalf("expected 304 empty body, got %d len=%d", w2.Code, w2.Body.Len())
	}

	// Mutating group name immediately invalidates L3 cache and emits a new ETag.
	cfg.Name = "Algorithms Study v2"
	if _, err := configureCurrent(t, f, manager, "cfg-disc-v2", cfg); err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodGet, "/api/v1/groups/directory?school="+cfg.School, nil)
	req3.Header.Set("If-None-Match", etag)
	w3 := httptest.NewRecorder()
	h.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK || w3.Header().Get("ETag") == etag {
		t.Fatalf("expected 200 with updated ETag after config change, got %d etag=%q", w3.Code, w3.Header().Get("ETag"))
	}

	// Global blacklist immediately revokes access with 403 even with matching ETag.
	if _, err := f.s.Blacklists(ctx, account.Principal{Issuer: "test", Subject: "root"}, "bl-global", g.BlacklistInput{
		Groups: []string{"*"}, Target: user.Key(),
	}); err != nil {
		t.Fatal(err)
	}
	req4 := httptest.NewRequest(http.MethodGet, "/api/v1/groups/directory?school="+cfg.School, nil)
	req4.Header.Set("If-None-Match", w3.Header().Get("ETag"))
	w4 := httptest.NewRecorder()
	h.ServeHTTP(w4, req4)
	if w4.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after global blacklist, got %d", w4.Code)
	}
}
