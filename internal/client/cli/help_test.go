package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func TestOfflineHelp(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("SEANCER_CONFIG", "bad.toml")
	write(t, "bad.toml", "[invalid")
	for name := range options {
		if _, ok := usages[name]; !ok {
			t.Fatal(name)
		}
	}
	for name := range usages {
		for _, flag := range []string{"--help", "-h"} {
			args := append(strings.Fields(name), flag)
			text := invoke(t, true, 0, args...)
			if !strings.Contains(text, "seancer "+name) {
				t.Fatal(text)
			}
			var result object
			out := invoke(t, false, 0, args...)
			if json.Unmarshal([]byte(out), &result) != nil || result["command"] != name || result["usage"] == "" {
				t.Fatal(out)
			}
		}
	}
	if !json.Valid([]byte(invoke(t, true, 0, "--json", "-h"))) || !strings.Contains(invoke(t, true, 0, "--help"), "files") {
		t.Fatal("top help")
	}
	for _, bad := range []string{"unknown -h", "files nope --help", "config invalid -h", "ui --bad -h", "gc --uploads --help", "gc --uploads -h", "run echo --run-id -h", "files ls -r -h"} {
		invoke(t, false, 2, strings.Fields(bad)...)
	}
	c := command{flags: map[string][]string{}}
	if err := c.parse([]string{"config", "remove", "--", "--help"}); err != nil || c.has("help") || c.args[1] != "--help" {
		t.Fatal(err, c.args)
	}
}

func TestRemovePaths(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("SEANCER_CONFIG", "config.toml")
	deleted := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			deleted <- r.URL.EscapedPath()
			fmt.Fprint(w, "{}")
			return
		}
		json.NewEncoder(w).Encode(proto.Info{InstanceID: "id", User: "user"})
	}))
	defer srv.Close()
	write(t, "config.toml", fmt.Sprintf("[client]\nstate_dir=%q\n[[servers]]\nname='srv'\nurl=%q\nkey='test'\n", t.TempDir(), srv.URL))
	for _, ref := range []string{"srv:bundle.tar", "srv:data/bundle.tar"} {
		invoke(t, false, 0, "files", "rm", ref)
		if got := <-deleted; got != "/v1/files/bundle.tar" {
			t.Fatal(got)
		}
	}
	invoke(t, false, 0, "files", "rm", "-r", "srv:sim.spectre/tsk_123")
	if got := <-deleted; got != "/v1/files/sim.spectre/tsk_123/" {
		t.Fatal(got)
	}
	for _, args := range []string{"files rm srv:data/sim.spectre/tsk_123/", "files rm -r srv:one", "files rm -r srv:data/tsk_x", "files rm -r srv:echo/tsk_x/sub", "files rm -r srv:echo/other", "files rm -r srv:echo/tsk_", "files ls -r srv:", "files get -r srv:echo/tsk_x", "ls -r"} {
		invoke(t, false, 2, strings.Fields(args)...)
	}
	if len(deleted) != 0 {
		t.Fatal("invalid deletion")
	}
}

func TestCleanupRelayScope(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("SEANCER_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	var offline, changed atomic.Bool
	var deletes, purges, relayHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		relay := strings.HasPrefix(path, "/v1/relays/")
		if relay {
			relayHits.Add(1)
			_, tail, _ := strings.Cut(strings.TrimPrefix(path, "/v1/relays/"), "/")
			path = "/" + tail
		} else if offline.Load() {
			http.Error(w, "offline", 503)
			return
		}
		var out any = object{}
		switch path {
		case "/v1/info":
			info := proto.Info{InstanceID: "gateway", User: "user", Features: []string{"relays"}, Relays: []proto.RelayInfo{{Name: "worker"}, {Name: "alias"}}}
			if relay {
				info.InstanceID = "downstream"
				if changed.Load() {
					info.InstanceID = "changed"
				}
			}
			out = info
		case "/v1/tasks":
			out = proto.ListTasksResponse{Items: []proto.Task{{ID: "tsk_x", Kind: "echo", State: proto.Succeeded, Dir: "echo/tsk_x/", EndedAt: new(time.Unix(1, 0))}}}
		case "/v1/files/echo/tsk_x/":
			if r.Method != "DELETE" {
				t.Error(r.Method)
			}
			if relay {
				deletes.Add(1)
			}
		case "/v1/purge":
			if relay {
				purges.Add(1)
			}
		default:
			t.Error(path)
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	dir := t.TempDir()
	configure := func(discover bool) {
		write(t, os.Getenv("SEANCER_CONFIG"), fmt.Sprintf("[client]\nstate_dir=%q\n[[servers]]\nname='gw'\nurl=%q\nkey='test'\ndiscover_relays=%t\n", dir, srv.URL, discover))
	}
	configure(true)
	run := func(code int, s string) { t.Helper(); invoke(t, false, code, strings.Fields(s)...) }
	run(0, "servers")
	if relayHits.Load() != 2 {
		t.Fatal("expected discovery")
	}
	relayHits.Store(0)
	gc := "gc --task-files 1s"
	purge := "purge --all-servers --delete outputs --yes"
	run(0, gc)
	run(0, gc+" --all-servers")
	run(0, purge)
	for _, args := range []string{gc + " --include-relays", gc + " --server gw --all-servers", purge + " --server gw", "purge --server gw --yes --include-relays", "purge --all-servers --include-relays --cancel"} {
		run(2, args)
	}
	if deletes.Load() != 0 || purges.Load() != 0 || relayHits.Load() != 0 {
		t.Fatal("default cleanup reached a relay")
	}
	gc += " --all-servers --include-relays"
	purge += " --include-relays"
	run(0, gc+" --dry-run")
	if deletes.Load() != 0 {
		t.Fatal("dry run deleted")
	}
	run(0, gc)
	run(0, purge)
	if deletes.Load() != 1 || purges.Load() != 1 {
		t.Fatal("dedup", deletes.Load(), purges.Load())
	}
	relayHits.Store(0)
	offline.Store(true)
	run(5, gc)
	offline.Store(false)
	configure(false)
	run(0, purge)
	if relayHits.Load() != 0 {
		t.Fatal("stale or disabled discovery")
	}
	configure(true)
	changed.Store(true)
	run(5, purge)
	if purges.Load() != 1 {
		t.Fatal("TOFU bypassed")
	}
}
