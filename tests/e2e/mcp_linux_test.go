package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMCPDaemon(t *testing.T) {
	dir := t.TempDir()
	bin := binary(t, "seancerd")
	aa, bb := start(t, bin, 1), start(t, bin, 2)
	c := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}
	servers := server("aa", aa.url, aa.key) + server("bb", bb.url, bb.key)
	c.write(servers + `[mcp]
max_wait="5s"
allow_purge=true
expose_kinds=["echo"]
[[rules]]
match.labels.short="yes"
defaults.resources.max_runtime_s=3
`)
	s := c.mcp()
	defer s.close()
	if s.tools["run_echo"] == nil || s.tools["seancer_purge"] == nil {
		t.Fatal(s.tools)
	}
	s.call(0, "seancer_servers", obj{})
	s.call(0, "seancer_kinds", obj{})
	s.call(0, "seancer_kind", obj{"kind": "echo@1"})
	task := obj{"kind": "echo", "mode": "call"}
	for _, args := range []obj{
		{"task": task, "wait_s": 0}, {"task": task, "wait_s": 90}, {"task": task},
		{"task": obj{"kind": "echo", "mode": "call", "labels": obj{"short": "yes"}}, "wait_s": 2},
	} {
		if got := s.call(2, "seancer_run", args); got["error_code"] != "invalid_request" || got["ok"] != false {
			t.Fatal(got)
		}
	}
	if aa.count()+bb.count() != 0 {
		t.Fatal("call submitted despite budget")
	}
	events := func() obj { return s.call(0, "seancer_events", obj{"sub": "watch", "max": 2, "wait_s": 0}) }
	emit := func(server string, n int) {
		s.call(0, "seancer_emit", obj{"server": server, "type": "x.custom", "data": obj{"n": n}})
	}
	emit("aa", 0)
	if got := events(); len(got["events"].([]any)) != 0 {
		t.Fatal(got)
	}
	s.call(0, "run_echo", obj{"mode": "call", "labels": obj{"short": "yes"}, "wait_s": 3})
	if got := events(); len(got["events"].([]any)) != 0 {
		t.Fatal(got)
	}
	for _, order := range [][]string{{"aa", "aa", "aa", "aa", "aa"}, {"aa", "aa", "bb", "aa", "bb"}} {
		for i, name := range order {
			emit(name, i+1)
		}
		n := 0
		for _, size := range []int{2, 2, 1, 0} {
			items := events()["events"].([]any)
			if len(items) != size {
				t.Fatal(items)
			}
			for _, v := range items {
				event := v.(obj)
				if event["server"] != order[n] || event["data"].(obj)["n"] != float64(n+1) {
					t.Fatal(n, event)
				}
				n++
			}
		}
	}
	emit("aa", 42)
	aa.stop()
	db := dbAt(t, aa.db)
	change(t, db, "UPDATE task_events SET time='2000-01-01T00:00:00Z'")
	aa.serve()
	eventually(t, func() bool {
		var n int
		check(t, db.QueryRow("SELECT count(*) FROM task_events").Scan(&n))
		return n == 0
	})
	gap := events()["gaps"].([]any)[0].(obj)
	if gap["gap"] != true || gap["server"] != "aa" || !strings.Contains(gap["message"].(string), "x.*") || events()["gaps"] != nil {
		t.Fatal(gap)
	}

	batch := obj{"kind": "echo", "route": obj{"server": "aa"}, "params": obj{"sleep_s": 0.3, "write_bytes": 10}}
	s.call(0, "seancer_plan", obj{"task": batch})
	args := obj{"task": batch, "run_id": "restore", "wait_s": 0}
	r := s.call(4, "seancer_run", args)
	h := r["handle"].(string)
	handles := obj{"handles": []string{h}}
	s.call(0, "seancer_status", handles)
	s.call(0, "seancer_wait", handles)
	before := aa.count()
	if got := s.call(0, "seancer_run", args); got["handle"] != h || got["run_id"] != "restore" || aa.count() != before {
		t.Fatal(got)
	}
	s.call(2, "seancer_events", obj{"sub": "watch", "task": h, "wait_s": 0})
	s.call(0, "seancer_events", obj{"sub": "filtered", "task": h, "wait_s": 0})
	s.call(2, "seancer_events", obj{"sub": "filtered", "task": "bb/" + h[3:], "wait_s": 0})
	s.call(0, "seancer_result", obj{"handle": h, "fetch": "all", "out_dir": "out"})
	s.call(0, "seancer_explain", obj{"handle": h})
	var logPath string
	check(t, filepath.WalkDir(filepath.Dir(aa.db), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == "echo.log" && filepath.Base(filepath.Dir(path)) == h[3:] {
			logPath = path
		}
		return err
	}))
	var log strings.Builder
	for i := 1; i <= 210; i++ {
		fmt.Fprintln(&log, i)
	}
	check(t, os.WriteFile(logPath, []byte(log.String()), 0600))
	for _, n := range []int{200, 3} {
		a := obj{"handle": h}
		if n != 200 {
			a["tail"] = n
		}
		got := s.call(0, "seancer_logs", a)
		txt := got["text"].(string)
		if got["log"] != txt || got["handle"] != h || strings.Count(txt, "\n") != n || !strings.HasPrefix(txt, fmt.Sprintln(211-n)) {
			t.Fatal(got)
		}
	}
	s.call(2, "seancer_logs", obj{"handle": "invalid"})
	flow := obj{"tasks": obj{"a": obj{"kind": "echo"}, "b": obj{"kind": "echo", "after": []string{"a"}}}}
	s.call(0, "seancer_plan", obj{"task": flow})
	s.call(0, "seancer_run", obj{"task": flow})
	running := s.call(4, "run_echo", obj{"params": obj{"sleep_s": 10}, "wait_s": 0})
	s.call(0, "seancer_cancel", obj{"handles": []any{running["handle"]}})
	s.call(0, "seancer_usage", obj{})
	s.call(0, "seancer_gc", obj{"uploads": "0s", "task_files": "0s", "dry_run": true})
	ref := "aa:keep"
	check(t, os.WriteFile(filepath.Join(dir, "input"), []byte("kept"), 0600))
	s.call(0, "seancer_files", obj{"op": "put", "ref": ref, "src": "input"})
	s.call(0, "seancer_files", obj{"op": "ls", "ref": "aa:"})
	s.call(0, "seancer_purge", obj{"server": "aa", "cancel": true})
	s.call(0, "seancer_files", obj{"op": "get", "ref": ref, "dst": "copy"})
	b, err := os.ReadFile(filepath.Join(dir, "copy"))
	check(t, err)
	if string(b) != "kept" {
		t.Fatal(string(b))
	}
	s.call(0, "seancer_files", obj{"op": "rm", "ref": ref})
}

func TestMCPRecovery(t *testing.T) {
	dir := t.TempDir()
	bin := binary(t, "seancerd")
	p := pair{client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}, start(t, bin, 1), start(t, bin, 2)}
	var drop atomic.Bool
	drop.Store(true)
	p.proxy(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if drop.Load() && r.Method == "POST" && r.URL.Path == "/v1/tasks" {
			next.ServeHTTP(httptest.NewRecorder(), r)
			http.Error(w, "lost response", 500)
			return
		}
		next.ServeHTTP(w, r)
	})
	args := obj{"task": obj{"kind": "echo", "route": obj{"server": "aa"}}, "run_id": "lost"}
	first := p.mcp()
	got := first.call(5, "seancer_run", args)
	first.close()
	if got["error_code"] != "submit_unknown" || got["run_id"] != "lost" || p.aa.count() != 1 {
		t.Fatal(got)
	}
	drop.Store(false)
	s := p.mcp()
	defer s.close()
	recovered := s.call(0, "seancer_run", args)
	if recovered["run_id"] != "lost" || recovered["handle"] == nil || p.aa.count() != 1 || p.bb.count() != 0 {
		t.Fatal(recovered)
	}

	s.call(0, "seancer_events", obj{"sub": "observe", "wait_s": 0})
	failed := s.call(4, "seancer_run", obj{"wait_s": 0, "task": obj{"kind": "echo", "params": obj{"sleep_s": 0.1, "fail": obj{"code": "system_error", "message": "retry", "retryable": true}}}})
	handles := obj{"handles": []any{failed["handle"]}}
	eventually(t, func() bool { return s.call(0, "seancer_status", handles)["state"] == "failed" })
	s.call(0, "seancer_events", obj{"sub": "observe", "wait_s": 0})
	if p.aa.count()+p.bb.count() != 2 {
		t.Fatal("read caused retry")
	}
	s.call(1, "seancer_wait", handles)
	if p.aa.count()+p.bb.count() != 3 {
		t.Fatal("wait did not retry")
	}
}
