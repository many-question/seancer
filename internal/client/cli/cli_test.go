package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/proto"
)

func write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}
func invoke(t *testing.T, tty bool, code int, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	got := Run(t.Context(), args, &out, &stderr, tty, "v1", "abc")
	if code != got {
		t.Fatalf("%v: got %d want %d: %s %s", args, got, code, out.String(), stderr.String())
	}
	return out.String()
}

func TestTaskFiles(t *testing.T) {
	dir := t.TempDir()
	for _, body := range []string{
		`kind: echo@1
mode: call
inputs: {a: 'C:\work\x', b: aa:foo}
resources: {cpu: 1.01, memory: 32GiB, max_runtime: 2h}
route:
  exclude:
    - bb
params:
  nested: [null, true, 2, "a # b", {x: 'y, z'}] # ignore
`,
		`{"kind":"echo@1","mode":"call","resources":{"cpu":1.01,"memory":"32GiB","max_runtime":"2h"},"route":{"exclude":["bb"]},"params":{"nested":[null,true,2,"a # b",{"x":"y, z"}]},"inputs":{"a":"C:\\work\\x","b":"aa:foo"}}`,
	} {
		file := filepath.Join(dir, "task")
		write(t, file, body)
		c := command{Router: &router.Router{}, flags: map[string][]string{}}
		if err := c.parse([]string{"run", "-f", file, "--wait", "bad", "--label", "k=v", "--set", "args.x=42", "--set", "ref=aa/tsk_a"}); err != nil {
			t.Fatal(err)
		}
		r, e := c.request()
		if e != nil || r.Wait <= 0 || r.Task.Inputs["a"].File != `C:\work\x` || r.Task.Resources != (proto.Resources{CPU: 2, MemoryMB: 32768, MaxRuntimeS: 7200}) || r.Task.Labels["k"] != "v" || r.Route.Exclude[0] != "bb" || string(r.Task.Params) != `{"args":{"x":42},"nested":[null,true,2,"a # b",{"x":"y, z"}],"ref":"aa/tsk_a"}` {
			t.Fatal(r, e, string(r.Task.Params))
		}
	}
	for _, s := range []string{"", "kind: a\nkind: b", "kind: echo\n bad: y", "after: [invalid", "kind: 'oops"} {
		if _, err := parseFile([]byte(s)); err == nil {
			t.Fatal(s)
		}
	}
}

func TestCommands(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("SEANCER_CONFIG", filepath.Join(dir, "user.toml"))
	var calls, submits, ranges atomic.Int32
	var changed atomic.Bool
	lim := proto.Resources{CPU: 8, MemoryMB: 512, MaxRuntimeS: 60}
	kind := proto.Kind{Kind: "echo", Version: new("1"), Modes: []proto.Mode{proto.Batch, proto.Call}, DefaultResources: &lim}
	log := strings.Repeat("line\n", 50000) + "penultimate\n" + strings.Repeat("x", 70000) + "\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		var v any = object{}
		switch path {
		case "info":
			id := "i"
			if changed.Load() {
				id = "j"
			}
			v = proto.Info{InstanceID: id, User: "alice", Limits: proto.Limits{Call: &lim, Batch: &lim}}
		case "kinds":
			v = proto.KindsResponse{Items: []proto.Kind{kind}}
		case "kinds/echo":
			v = kind
		case "usage":
		case "quotes":
			v = proto.Quote{QuoteSnapshot: proto.QuoteSnapshot{ID: "quo_x", MaxTasks: 1, ExpiresAt: time.Now().Add(time.Hour), Price: proto.ComputePrice{Unit: "CNY"}}, StartNow: true}
		case "tasks":
			if r.Method == "GET" {
				v = proto.ListTasksResponse{Items: []proto.Task{{ID: "tsk_one", Kind: "echo", KindVersion: new("1"), State: proto.Succeeded, Result: &proto.Result{Verdict: proto.Pass}}}}
			}
			if r.Method == "POST" {
				submits.Add(1)
				var q proto.TaskRequest
				if e := json.NewDecoder(r.Body).Decode(&q); e != nil {
					t.Error(e)
				}
				if q.Mode == proto.Call && string(q.Params) != `{"a":"tsk_one","b":"foo"}` {
					t.Error(string(q.Params))
				}
				w.WriteHeader(201)
				v = proto.Task{ID: "tsk_one", Kind: "echo", State: proto.Succeeded, Mode: q.Mode}
				if q.Mode == proto.Batch {
					v = proto.Task{ID: "tsk_failed", State: proto.Failed, Result: &proto.Result{Error: &proto.TaskError{Code: proto.SystemError, Retryable: true}}}
				}
			}
		case "tasks/tsk_one/cancel":
			v = proto.Task{ID: "tsk_one", State: proto.Canceled}
		case "files":
			if r.URL.Query().Get("dir") == "sim/tsk_wave" {
				v = proto.ListFilesResponse{Items: []proto.File{{Path: "sim/tsk_wave/raw", Type: "dir"}}}
				break
			}
			v = proto.ListFilesResponse{Items: []proto.File{{Path: "foo", SHA256: strings.Repeat("a", 64)}}}
		case "files/foo":
			switch r.Method {
			case "GET":
				io.WriteString(w, "abc")
				return
			case "PUT":
				v = proto.File{Path: "foo", SizeBytes: 3, SHA256: strings.Repeat("a", 64)}
			case "DELETE":
			}
		case "files/echo/tsk_one/main.log":
			if ranges.Add(1) == 1 && !strings.HasPrefix(r.Header.Get("Range"), "bytes=-") {
				t.Error("missing suffix range")
			}
			http.ServeContent(w, r, "main.log", time.Time{}, strings.NewReader(log))
			return
		case "purge":
			b, _ := io.ReadAll(r.Body)
			if !bytes.Contains(b, []byte(`"delete":[]`)) {
				t.Error(string(b))
			}
		case "events":
			if r.Method == "POST" {
				var q proto.PublishEventRequest
				err := json.NewDecoder(r.Body).Decode(&q)
				if q.Type == "x.reject" {
					w.WriteHeader(400)
					json.NewEncoder(w).Encode(proto.ErrorResponse{Error: proto.RequestError{Code: proto.BadRequest, Message: "invalid event"}})
					return
				}
				if err != nil || q.Type != "x.ready" || q.Task != "tsk_one" || string(q.Data) != `{"n":42}` {
					t.Error(q, err)
				}
				v = proto.Event{Seq: 7, Task: q.Task, Type: q.Type, Data: q.Data}
				break
			}
			if r.URL.Query().Get("after") == "" {
				v = proto.EventsResponse{LastSeq: 5}
			} else {
				v = proto.EventsResponse{LastSeq: 6, Gap: r.URL.Query().Get("after") == "5"}
			}
		default:
			id := strings.TrimPrefix(path, "tasks/")
			task := proto.Task{ID: id, Kind: "echo", Mode: proto.Batch, State: proto.Succeeded, Log: new("echo/tsk_one/main.log"), EndedAt: new(time.Unix(10, 0)), Result: &proto.Result{Verdict: proto.Pass, Outputs: map[string]string{"out": "foo"}}}
			switch id {
			case "tsk_wave":
				task.Dir = "sim/tsk_wave/"
				task.Result.Outputs = map[string]string{"raw_dir": "sim/tsk_wave/raw", "out": "foo"}
			case "tsk_failed":
				task.EndedAt = new(time.Unix(7, 0))
				task.State = proto.Failed
				task.Result.Error = &proto.TaskError{Code: proto.SystemError, Retryable: true}
			case "tsk_cancel":
				task.State = proto.Canceled
				task.EndedAt = new(time.Unix(5, 0))
			case "tsk_verdict":
				task.Result.Verdict = proto.Fail
			case "tsk_active":
				task.State = proto.Running
			case "tsk_bad":
				http.Error(w, "offline", 500)
				return
			case "tsk_one":
			default:
				t.Errorf("unexpected %s", path)
			}
			v = task
		}
		json.NewEncoder(w).Encode(v)
	}))
	defer srv.Close()
	write(t, "user.toml", fmt.Sprintf("[client]\nstate_dir=%q\n[[servers]]\nname='aa'\nurl=%q\nkey='redact-this'\n", dir, srv.URL))
	run := func(code int, args ...string) object {
		t.Helper()
		s := invoke(t, false, code, args...)
		var data object
		if json.Unmarshal([]byte(s), &data) != nil || data["exit_code"] != float64(code) || strings.Contains(s, "redact-this") {
			t.Fatal(s)
		}
		return data
	}
	write(t, ".seancer.toml", `[[rules]]
match={kind="echo"}
defaults={params={x=1}}
[[rules]]
match={kind="other"}
`)
	shown := run(0, "config", "show", "--effective", "--json")
	if shown["user_config_path"] != filepath.Join(dir, "user.toml") || shown["project_config_path"] != filepath.Join(dir, ".seancer.toml") {
		t.Fatal(shown)
	}
	row := run(0, "ls", "--json")["tasks"].([]any)[0].(object)
	if row["handle"] != "aa/tsk_one" || row["verdict"] != string(proto.Pass) || row["kind_version"] != "1" {
		t.Fatal(row)
	}
	for _, key := range []string{"started_at", "ended_at", "message", "usage", "parent", "after"} {
		if _, ok := row[key]; !ok {
			t.Fatal(key)
		}
	}
	rules := shown["config"].(object)["rules"].([]any)
	if len(rules) != 2 || rules[0].(object)["match"].(object)["kind"] != "echo" {
		t.Fatal(rules)
	}
	for _, raw := range []string{"null", "123", "false", `"str"`, `[1,{"n":true}]`, `{"x":1}`} {
		write(t, "params.json", `{"kind":"echo","params":`+raw+`,"x-tag":{"a":true}}`)
		data := run(0, "plan", "-f", "params.json")
		task := data["placement"].(object)["candidates"].([]any)[0].(object)["tasks"].(object)[""].(object)
		got, _ := json.Marshal(task["params"])
		if _, ok := task["params"]; !ok || string(got) != raw || task["x-tag"].(object)["a"] != true {
			t.Fatal(task)
		}
	}
	write(t, ".seancer.toml", "")
	if json.Valid([]byte(invoke(t, true, 0, "servers"))) || !json.Valid([]byte(invoke(t, true, 0, "--json", "servers"))) {
		t.Fatal("TTY selection")
	}
	if !strings.Contains(invoke(t, true, 0, "-version"), "v1 (commit abc)") {
		t.Fatal("version")
	}
	run(0, "--version")
	run(0, "kinds")
	run(0, "kind", "echo@1")
	run(0, "plan", "echo", "--set", "resources.cpu=2")
	write(t, "task.yaml", "kind: echo@1\nroute: {server: aa}\nparams: {ref: aa:foo}\n")
	plan := run(0, "plan", "-f", "task.yaml", "--no-ref-rewrite")
	task := plan["placement"].(object)["candidates"].([]any)[0].(object)["tasks"].(object)[""].(object)
	if task["params"].(object)["ref"] != "aa:foo" {
		t.Fatal(task)
	}
	if submits.Load() != 0 {
		t.Fatal("plan submitted")
	}
	if v := run(0, "run", "echo@1", "--mode", "call", "--wait", "0", "--set", "a=aa/tsk_one", "--set", "b=aa:foo"); v["handle"] != "aa/tsk_one" || v["run_id"] == "" {
		t.Fatal(v)
	}
	beforeExplain := calls.Load()
	if p := run(0, "explain", "aa/tsk_one")["placement"].(object); p["server"] != "aa" || p["reason"] == "" || len(p["candidates"].([]any)) != 1 {
		t.Fatal(p)
	}
	if v := run(2, "explain", "bb/tsk_missing"); v["error_code"] != "not_found" || v["ok"] != false || calls.Load() != beforeExplain {
		t.Fatal(v)
	}
	run(2, "emit", "aa", "x.ready", "--task", "bb/tsk_one")
	run(2, "emit", "aa", "task.state")
	run(2, "emit", "aa", "x.ready", "--data", "{")
	run(2, "emit", "aa", "x.ready", "--data", "{\"x\":1,\"x\":2}")
	run(2, "emit", "aa", "x.ready", "--data", "\""+strings.Repeat("a", proto.MaxEventDataBytes)+"\"")
	run(2, "emit", "aa", "x.reject", "--data", "{}")
	run(2, "events", "--follow", "--wait", "1")
	if v := run(0, "emit", "aa", "x.ready", "--task", "aa/tsk_one", "--data", `{"n":42}`); v["server"] != "aa" || v["event"].(object)["seq"] != float64(7) {
		t.Fatal(v)
	}
	write(t, ".seancer.toml", "[pack]\nabsolute_paths='copy'\nexternal_paths=['/pdk']\n")
	write(t, "dep.sp", "* model\n")
	write(t, "entry.scs", "include /pdk/lib\ninclude \""+filepath.Join(dir, "dep.sp")+"\"\n")
	preview := run(0, "plan", "echo", "--in", "net=entry.scs")
	upload := preview["uploads"].([]any)[0].(object)
	in := preview["placement"].(object)["candidates"].([]any)[0].(object)["tasks"].(object)[""].(object)["inputs"].(object)["net"].(object)
	if in["entry"] != "entry.scs" || in["file"] != upload["name"] || upload["skip"] != false || upload["size_bytes"].(float64) <= 0 || upload["kept"].([]any)[0] != "/pdk/lib" || upload["rewritten"].([]any)[0].(object)["to"] != "_abs/dep.sp" {
		t.Fatal(preview)
	}
	write(t, "entry.scs", "include $VAR/lib")
	if v := run(2, "plan", "echo", "--in", "net=entry.scs"); !strings.Contains(v["message"].(string), "archive") {
		t.Fatal(v)
	}
	write(t, ".seancer.toml", "")
	run(2, "run", "echo", "--set", "resources.cpu=0")
	run(3, "plan", "missing")
	run(0, "status", "aa/tsk_failed", "aa/tsk_active")
	run(5, "status", "aa/tsk_bad")
	run(5, "wait", "aa/tsk_bad", "aa/tsk_failed", "--any")
	run(4, "wait", "aa/tsk_failed", "aa/tsk_active", "--timeout", "0")
	run(1, "wait", "aa/tsk_cancel", "aa/tsk_failed", "aa/tsk_verdict")
	run(6, "wait", "aa/tsk_failed", "aa/tsk_cancel", "--any")
	run(6, "wait", "aa/tsk_verdict", "aa/tsk_cancel")
	run(7, "result", "aa/tsk_verdict")
	if v := run(2, "result", "aa/tsk_active"); v["ok"] != false || v["error_code"] != "not_terminal" {
		t.Fatal(v)
	}
	run(0, "result", "aa/tsk_one", "--fetch", "auto", "-o", "out")
	for _, mode := range []string{"auto", "all"} {
		v := run(0, "result", "aa/tsk_wave", "--fetch", mode)["outputs"].(object)["raw_dir"].(object)
		if v["skipped"] != "directory" || v["ref"] != "aa:sim/tsk_wave/raw" {
			t.Fatal(v)
		}
	}
	run(2, "result", "aa/tsk_wave", "--fetch", "raw_dir")
	run(2, "result", "aa/tsk_wave", "--fetch", "out,raw_dir", "-o", "partial")
	if _, err := os.Stat("partial/foo"); !os.IsNotExist(err) {
		t.Fatal("download before directory preflight", err)
	}
	if b, e := os.ReadFile("out/foo"); e != nil || string(b) != "abc" {
		t.Fatal(string(b), e)
	}
	write(t, "out/foo", "keep")
	fetch := func() object {
		return run(0, "result", "aa/tsk_one", "--fetch", "auto", "-o", "out")["outputs"].(object)["out"].(object)
	}
	if got := fetch(); got["local"] != filepath.Join("out", "foo-tsk_one") {
		t.Fatal(got)
	}
	write(t, "out/foo-tsk_one", "also keep")
	if got := fetch(); got["local"] != nil {
		t.Fatal(got)
	}
	for path, want := range map[string]string{"out/foo": "keep", "out/foo-tsk_one": "also keep"} {
		if b, e := os.ReadFile(path); e != nil || string(b) != want {
			t.Fatal(path, string(b), e)
		}
	}
	if v := run(0, "logs", "aa/tsk_one", "--tail", "2"); v["log"] != "penultimate\n"+strings.Repeat("x", 70000)+"\n" || ranges.Load() != 2 {
		t.Fatal("tail", ranges.Load())
	}
	run(0, "cancel", "aa/tsk_one")
	run(0, "ls", "--kind", "echo", "--label", "a=b", "--server", "aa")
	run(0, "files", "ls", "aa:")
	run(0, "files", "get", "aa:foo", "local")
	run(0, "files", "put", "local", "aa:foo")
	run(0, "files", "rm", "aa:foo")
	if _, ok := run(0, "usage", "--since", "2026-01-01T00:00:00Z")["shared_wallets"]; ok {
		t.Fatal("unexpected wallet group")
	}
	run(0, "gc", "--uploads", "14d", "--dry-run")
	before := calls.Load()
	run(2, "purge", "--server", "aa")
	if calls.Load() != before {
		t.Fatal("unconfirmed purge contacted server")
	}
	run(0, "purge", "--all-servers", "--cancel", "--yes")
	if !strings.Contains(invoke(t, false, 0, "events", "--sub", "s"), `"gap":true`) || invoke(t, false, 0, "events", "--sub", "s") != "" {
		t.Fatal("cursor")
	}
	run(2, "events", "--sub", "s", "--task", "aa/tsk_one")
	if submits.Load() != 1 {
		t.Fatal("unexpected retry")
	}
	write(t, ".seancer.toml", "[retry]\nmax_attempts=1\n")
	run(1, "run", "echo", "--wait", "0")
	run(1, "wait", "aa/tsk_failed", "aa/tsk_one", "--any", "--timeout", "1s")
	if submits.Load() != 2 {
		t.Fatal("retried exhausted failure")
	}
	changed.Store(true)
	run(5, "servers")
	run(0, "servers", "--accept", "aa")
	run(0, "servers")
	write(t, ".seancer.toml", "[routing]\nallow_override=false\n")
	run(2, "plan", "-f", "task.yaml")
}

func TestRelayCommands(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("SEANCER_CONFIG", filepath.Join(dir, "user.toml"))
	var probes atomic.Int32
	var changed, offline, removed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing gateway credential")
		}
		var v any
		switch r.URL.Path {
		case "/v1/info":
			probes.Add(1)
			if offline.Load() {
				http.Error(w, "offline", 503)
				return
			}
			i := proto.Info{InstanceID: "gw", User: "alice", Features: []string{"relays"}}
			if !removed.Load() {
				i.Relays = []proto.RelayInfo{{Name: "bb"}}
			}
			v = i
		case "/v1/relays/bb/v1/info":
			id := "one"
			if changed.Load() {
				id = "two"
			}
			v = proto.Info{InstanceID: id, User: "alice", Features: []string{"relays"}, Relays: []proto.RelayInfo{{Name: "cc"}}}
		case "/v1/relays/bb/v1/tasks/tsk_one":
			v = proto.Task{ID: "tsk_one", State: proto.Succeeded}
		case "/v1/tasks":
			v = proto.ListTasksResponse{}
		case "/v1/relays/bb/v1/tasks":
			v = proto.ListTasksResponse{Items: []proto.Task{{ID: "tsk_one", State: proto.Succeeded}}}
		default:
			t.Error(r.URL.Path)
		}
		json.NewEncoder(w).Encode(v)
	}))
	defer srv.Close()
	cfg := fmt.Sprintf("[client]\nstate_dir=%q\n[[servers]]\nname='gw'\nurl=%q\nkey='test'\n", dir, srv.URL)
	write(t, "user.toml", cfg)
	if b := invoke(t, false, 0, "ls"); !strings.Contains(b, "bb/tsk_one") {
		t.Fatal(b)
	}
	before := probes.Load()
	invoke(t, false, 0, "status", "bb/tsk_one")
	if probes.Load() != before {
		t.Fatal("cache miss")
	}
	offline.Store(true)
	if b := invoke(t, false, 5, "servers"); !strings.Contains(b, `"bb"`) {
		t.Fatal("offline gateway removed cached relay", b)
	}
	invoke(t, false, 0, "status", "bb/tsk_one")
	offline.Store(false)
	changed.Store(true)
	if b := invoke(t, false, 5, "servers"); !strings.Contains(b, "instance_changed") {
		t.Fatal(b)
	}
	invoke(t, false, 0, "servers", "--accept", "bb")
	invoke(t, false, 0, "status", "bb/tsk_one")
	invoke(t, false, 0, "config", "enable", "gw")
	if b, _ := os.ReadFile("user.toml"); strings.Contains(string(b), "bb") {
		t.Fatal("persisted relay")
	}
	removed.Store(true)
	invoke(t, false, 0, "servers")
	invoke(t, false, 2, "status", "bb/tsk_one")
	removed.Store(false)
	before = probes.Load()
	invoke(t, false, 0, "status", "bb/tsk_one")
	if probes.Load() != before+1 {
		t.Fatal("expected one lazy refresh")
	}
	write(t, "user.toml", cfg+"discover_relays=false\n")
	invoke(t, false, 0, "config", "enable", "gw")
	invoke(t, false, 0, "servers")
	invoke(t, false, 2, "status", "bb/tsk_one")
}

func TestSharedWalletAccounts(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("SEANCER_CONFIG", "user.toml")
	config := fmt.Sprintf("[client]\nstate_dir=%q\n", t.TempDir())
	for _, node := range []struct {
		name, user string
		balance    float64
	}{{"aa", "first", 0}, {"bb", "first", 12}, {"cc", "second", 7}} {
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/info" {
				json.NewEncoder(w).Encode(proto.Info{InstanceID: node.name, User: node.user})
				return
			}
			b := &proto.BudgetUsage{Shared: true, WalletID: "entry", Balance: node.balance}
			if node.balance > 0 {
				b.NextRefillAt = time.Now()
			}
			json.NewEncoder(w).Encode(proto.Usage{Budget: b})
		}))
		t.Cleanup(h.Close)
		config += fmt.Sprintf("[[servers]]\nname=%q\nurl=%q\nkey='test'\n", node.name, h.URL)
	}
	write(t, "user.toml", config)
	var data object
	line := invoke(t, false, 0, "usage")
	if err := json.Unmarshal([]byte(line), &data); err != nil {
		t.Fatal(err)
	}
	groups := data["shared_wallets"].(object)
	for user, want := range map[string]float64{"first": 12, "second": 7} {
		w := groups["entry/"+user].(object)
		if len(groups) != 2 || w["user"] != user || w["budget"].(object)["balance"] != want {
			t.Fatal(line)
		}
	}
}
