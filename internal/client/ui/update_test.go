package ui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCompareSemver(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
		ok   bool
	}{
		{"0.3.2", "0.3.1", 1, true},
		{"0.3.1", "0.3.1", 0, true},
		{"0.3.1", "0.3.2", -1, true},
		{"0.10.0", "0.3.9", 1, true},
		{"0.3.2", "0.3.2-rc.1", 1, true},
		{"0.3.2-rc.1", "0.3.2", -1, true},
		{"client/v0.3.2", "v0.3.1", 1, true},
		{"0.3.2", "dev", 0, false},
	} {
		got, ok := compareSemver(tc.a, tc.b)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("compareSemver(%q,%q) = (%d,%v), want (%d,%v)", tc.a, tc.b, got, ok, tc.want, tc.ok)
		}
	}
}

func TestUpdateEndpoint(t *testing.T) {
	var hits atomic.Int32
	var fail atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			w.WriteHeader(503)
			return
		}
		_ = json.NewEncoder(w).Encode([]githubRelease{
			{TagName: "server/v9.0.0", HTMLURL: defaultReleasesPage + "/tag/server/v9.0.0"},
			{TagName: "client/v9.9.9", Draft: true},
			{TagName: "client/v0.4.0-rc.1", Prerelease: true},
			{TagName: "client/v0.3.1", HTMLURL: defaultReleasesPage + "/tag/client/v0.3.1", PublishedAt: "2026-12-27T00:00:00Z"},
			{TagName: "client/v0.3.2", HTMLURL: defaultReleasesPage + "/tag/client/v0.3.2", PublishedAt: "2026-12-28T00:00:00Z"},
		})
	}))
	defer upstream.Close()

	s := setup(t)
	s.version, s.commit, s.releasesAPI = "0.3.1", "abc1234", upstream.URL
	h := s.handler("http://127.0.0.1:1", "k")

	call := func(path string) updateResult {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Seancer-Key", "k")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s: HTTP %d %s", path, w.Code, w.Body.String())
		}
		var out updateResult
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	got := call("/api/update")
	if !got.Available || got.LatestVersion != "0.3.2" || got.Tag != "client/v0.3.2" || got.CurrentVersion != "0.3.1" || got.Error != "" {
		t.Fatalf("unexpected update result: %+v", got)
	}
	// Cached on normal repeat call.
	_ = call("/api/update")
	if hits.Load() != 1 {
		t.Fatalf("expected cached update check, got %d upstream hits", hits.Load())
	}
	// Bypassed on force=1.
	_ = call("/api/update?force=1")
	if hits.Load() != 2 {
		t.Fatalf("expected force=1 to bypass cache, got %d hits", hits.Load())
	}
	// Up-to-date and dev versions report available=false.
	s.version = "0.3.2"
	if res := call("/api/update?force=1"); res.Available || res.LatestVersion != "0.3.2" {
		t.Fatalf("up-to-date flagged available: %+v", res)
	}
	s.version = "dev"
	if res := call("/api/update?force=1"); res.Available || res.LatestVersion != "0.3.2" {
		t.Fatalf("dev build flagged available: %+v", res)
	}
	// Failure returns 200 with error string and does not cache failure.
	fail.Store(true)
	if res := call("/api/update?force=1"); res.Error == "" || res.Available || res.ErrorCode != "update_http" || res.ErrorStatus != 503 {
		t.Fatalf("expected error payload on 503: %+v", res)
	}
}
