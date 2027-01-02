package router

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

type spreadHost struct {
	*host
	infos, kinds, usages, puts atomic.Int32
	lose, uploadFail           atomic.Bool
}

func (h *spreadHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/info":
		h.infos.Add(1)
	case "/v1/kinds":
		h.kinds.Add(1)
	case "/v1/usage":
		h.usages.Add(1)
	case "/v1/tasks/batch":
		if h.lose.Swap(false) {
			// Let the server accept the body, then lose the entire response.
			h.host.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
	}
	if r.Method == "PUT" {
		h.puts.Add(1)
		if h.uploadFail.Load() {
			http.Error(w, "failed", 507)
			return
		}
	}
	h.host.ServeHTTP(w, r)
}

func accepted(raw []byte, _ int) (int, any) {
	var batch proto.BatchTaskRequest
	if err := proto.DecodeRequest(raw, &batch); err != nil {
		panic(err)
	}
	tasks := map[string]proto.Task{}
	for n := range batch.Tasks {
		tasks[n] = success("tsk_" + n)
	}
	return 201, proto.BatchTaskResponse{Tasks: tasks}
}

func spreadFixture(t *testing.T, count int) (*Router, []*spreadHost, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SEANCER_CONFIG", filepath.Join(dir, "missing"))
	cfg, err := config.Load()
	check(t, err, 0, "")
	db, err := state.Open(t.Context(), dir)
	check(t, err, 0, "")
	t.Cleanup(func() { db.Close() })
	var hosts []*spreadHost
	for _, name := range []string{"aa", "bb", "cc", "dd"}[:count] {
		h := &spreadHost{host: &host{
			info: proto.Info{InstanceID: name, User: "tester", Limits: proto.Limits{Batch: &proto.Resources{CPU: 32, MemoryMB: 4096, MaxRuntimeS: 60}},
				HostLoad: &proto.HostLoad{CPUCount: 8}, Capacity: &proto.Capacity{TotalCPU: 8, FreeCPU: 8, TotalMemoryMB: 4096, FreeMemoryMB: 4096}},
			kind: proto.Kind{Kind: "sim", Version: new("1"), Modes: []proto.Mode{proto.Batch}, DefaultResources: &proto.Resources{CPU: 1, MemoryMB: 64, MaxRuntimeS: 10}},
			unit: "USD", price: 1, now: true, submit: accepted}}
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		cfg.Servers = append(cfg.Servers, config.Server{Name: name, URL: srv.URL, Key: "test"})
		hosts = append(hosts, h)
	}
	return &Router{Config: cfg, State: db}, hosts, filepath.Join(dir, "state.sqlite3")
}

func workflow(count int) Request {
	req := Request{Route: config.Overrides{Spread: true}, RunID: "spread-run", Tasks: map[string]proto.TaskRequest{}}
	for i := 0; i < count; i++ {
		req.Tasks[fmt.Sprintf("task%02d", i)] = proto.TaskRequest{Kind: "sim"}
	}
	return req
}

func TestSpreadBalance(t *testing.T) {
	for _, mode := range []string{"equal", "busy", "old", "atomic"} {
		t.Run(mode, func(t *testing.T) {
			r, h, _ := spreadFixture(t, 4)
			req := workflow(17)
			want := []int{5, 4, 4, 4}
			switch mode {
			case "busy":
				h[0].info.HostLoad.Load1 = 100
				want = []int{0, 6, 6, 5}
			case "old":
				for _, v := range h {
					v.info.Capacity = nil
					v.info.HostLoad = nil
				}
			case "atomic":
				req.Route.Spread = false
				want = []int{17, 0, 0, 0}
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "data"), []byte("shared"), 0600); err != nil {
				t.Fatal(err)
			}
			for n, v := range req.Tasks {
				v.Inputs = map[string]proto.InputRef{"in": {File: dir}}
				req.Tasks[n] = v
			}
			res, err := r.Run(t.Context(), req)
			check(t, err, 0, "")
			if len(res.Handles) != 17 {
				t.Fatal(res.Handles)
			}
			for i, v := range h {
				if v.infos.Load() != 1 || v.kinds.Load() != 1 || v.usages.Load() != 1 {
					t.Fatal("repeated probes", i)
				}
				if want[i] == 0 {
					if len(v.bodies) != 0 || v.puts.Load() != 0 {
						t.Fatal("unused node", i)
					}
					continue
				}
				if len(v.bodies) != 1 || v.puts.Load() != 1 {
					t.Fatal(i, len(v.bodies), v.puts.Load())
				}
				var batch proto.BatchTaskRequest
				if e := proto.DecodeRequest(v.bodies[0], &batch); e != nil || len(batch.Tasks) != want[i] {
					t.Fatal(i, e, len(batch.Tasks))
				}
				for n := range batch.Tasks {
					p, err := r.Explain(t.Context(), res.Handles[n])
					check(t, err, 0, "")
					if p.Server != v.info.InstanceID {
						t.Fatal(n, p)
					}
				}
			}
		})
	}
}

func TestSpreadComponents(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	ctx := t.Context()
	req := workflow(4)
	for _, i := range []int{1, 3} {
		prev := fmt.Sprintf("task%02d", i-1)
		req.Tasks[fmt.Sprintf("task%02d", i)] = proto.TaskRequest{Kind: "sim", After: []string{prev}, Inputs: map[string]proto.InputRef{"x": {File: "@" + prev + "/out"}}}
	}
	res, err := r.Run(ctx, req)
	check(t, err, 0, "")
	for i, n := range []string{"task00", "task02"} {
		children, err := r.State.Children(ctx, res.Handles[n])
		check(t, err, 0, "")
		if !slices.Equal(children, []string{fmt.Sprintf("%s/tsk_task%02d", h[i].info.InstanceID, i*2+1)}) {
			t.Fatal(children)
		}
	}
	req = workflow(3)
	for _, n := range []string{"task01", "task02"} {
		req.Tasks[n] = proto.TaskRequest{Kind: "sim", Labels: map[string]string{"campaign": "lock"}}
	}
	r.Config.Routing.Affinity.Key = "label:campaign"
	check(t, r.State.PutAffinity(ctx, "lock", state.Affinity{ServerName: "bb", InstanceID: "bb", ExpiresAt: time.Now().Add(time.Hour)}), 0, "")
	p, err := r.Plan(ctx, req)
	check(t, err, 0, "")
	if value(p.Spread.Placements[0].PinnedBy) != "affinity:lock" || p.Spread.TaskServers["task02"] != "bb" || p.Spread.TaskServers["task01"] != "bb" || p.Spread.TaskServers["task00"] != "aa" {
		t.Fatal(p.Spread)
	}
	h[1].info.Limits.MaxBatchSubmit = 1
	_, err = r.Plan(ctx, req)
	check(t, err, 3, "no_server")
	h[0].info.Limits.MaxActiveTasks = 1
	_, err = r.Plan(ctx, workflow(3))
	check(t, err, 3, "no_server")
	h[1].info.Limits.Batch.CPU = 1
	req = workflow(2)
	req.Tasks["task01"] = proto.TaskRequest{Kind: "sim", Resources: proto.Resources{CPU: 2}}
	p, err = r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Spread.TaskServers["task01"] != "aa" || p.Spread.TaskServers["task00"] != "bb" {
		t.Fatal(p.Spread)
	}
}

func TestSpreadValidation(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	for _, name := range []string{"single", "one", "call", "service", "priority", "server", "override"} {
		q := workflow(2)
		switch name {
		case "single":
			q.Tasks = nil
			q.Task = proto.TaskRequest{Kind: "sim"}
		case "one":
			delete(q.Tasks, "task01")
		case "call", "service":
			q.Tasks["task01"] = proto.TaskRequest{Kind: "sim", Mode: proto.Mode(name)}
		case "priority":
			q.Route.Strategy = name
		case "server":
			q.Route.Server = "aa"
		case "override":
			r.Config.Routing.AllowOverride = false
		}
		_, e := r.Plan(t.Context(), q)
		check(t, e, 2, "")
	}
	if h[0].infos.Load() != 0 {
		t.Fatal("invalid request probed a server")
	}
}

func TestSpreadUploadFailure(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	q := workflow(2)
	file := filepath.Join(t.TempDir(), "in")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	q.Tasks["task01"] = proto.TaskRequest{Kind: "sim", Inputs: map[string]proto.InputRef{"x": {File: file}}}
	h[1].uploadFail.Store(true)
	if _, err := r.Run(t.Context(), q); err == nil || len(h[0].bodies) != 0 {
		t.Fatal(err)
	}
	h[1].uploadFail.Store(false)
	_, err := r.Run(t.Context(), q)
	check(t, err, 0, "")
}

// Inject failure in SQLite itself, after the remote has answered or between
// commits. These triggers do not require production test hooks.
func TestSpreadRecovery(t *testing.T) {
	for _, mode := range []string{"lost", "502", "finish", "between", "reject", "expired", "instance", "user"} {
		t.Run(mode, func(t *testing.T) {
			r, h, path := spreadFixture(t, 3)
			ctx := t.Context()
			db, err := sql.Open("sqlite", path)
			check(t, err, 0, "")
			defer db.Close()
			exec := func(q string) { t.Helper(); _, e := db.Exec(q); check(t, e, 0, "") }
			req := workflow(3)
			r.Config.Routing.Affinity.Key = "label:campaign"
			req.Tasks["task01"] = proto.TaskRequest{Kind: "sim", Labels: map[string]string{"campaign": "b-campaign"}, Params: json.RawMessage(`{"value":42}`)}
			expected := "submit_unknown"
			switch mode {
			case "finish":
				exec("CREATE TRIGGER interrupt BEFORE INSERT ON tracked_tasks WHEN NEW.handle LIKE 'bb/%' BEGIN SELECT RAISE(ABORT,'simulated crash'); END")
			case "between":
				exec("CREATE TRIGGER interrupt AFTER INSERT ON tracked_tasks WHEN NEW.handle LIKE 'aa/%' BEGIN UPDATE runs SET lease_expires_at=0; END")
				expected = "lease_lost"
			case "reject", "502":
				h[1].submit = func(raw []byte, i int) (int, any) {
					if i == 1 {
						if mode == "502" {
							return 502, proto.ErrorResponse{Error: proto.RequestError{Code: proto.Internal, Message: "relay unavailable"}}
						}
						return reject(proto.Busy, "")
					}
					return accepted(raw, i)
				}
				if mode == "reject" {
					expected = "busy"
				}
			default:
				h[1].lose.Store(true)
			}
			got, err := r.Run(ctx, req)
			check(t, err, 5, expected)
			if len(got.Handles) != 1 || got.Handles["task00"] != "aa/tsk_task00" || !slices.Equal(got.Pending, []string{"task01", "task02"}) || got.FailedServer != "bb" || len(h[2].bodies) != 0 {
				t.Fatal(got, err)
			}
			saved, err := r.State.GetRun(ctx, req.RunID)
			check(t, err, 0, "")
			if len(saved.HandleJSON) != 0 || (saved.RequestID != "") != (expected == "submit_unknown") {
				t.Fatal(saved.Submission)
			}
			if _, err = r.Wait(ctx, got.Handles["task00"], time.Second); err != nil {
				t.Fatal(err)
			}
			if _, err = r.State.Tracked(ctx, "bb/tsk_task01"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("premature tracking", err)
			}
			exec("DROP TRIGGER IF EXISTS interrupt")
			if mode == "reject" {
				if _, err := r.State.GetAffinity(ctx, "b-campaign"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("rejected attempt left affinity", err)
				}
			}
			if mode == "between" {
				if len(h[1].bodies) != 0 {
					t.Fatal("B already sent")
				}
				var f frozenSpread
				check(t, json.Unmarshal(saved.SpecJSON, &f), 0, "")
				f.Parts[1].Expires = time.Now().Add(-time.Hour)
				raw, _ := json.Marshal(f)
				if _, err = db.Exec("UPDATE runs SET spec_json=?", raw); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "expired" {
				exec("UPDATE runs SET first_sent_at=1")
			}
			if mode == "instance" {
				h[1].info.InstanceID = "changed"
			}
			if mode == "user" {
				h[1].info.User = "changed"
			}
			h[1].price = 100
			res, err := r.Run(ctx, Request{RunID: req.RunID, Task: proto.TaskRequest{Kind: "unrelated"}})
			if len(h[0].bodies) != 1 {
				t.Fatal("A repeated")
			}
			if mode == "expired" || mode == "instance" || mode == "user" {
				code := "identity_changed"
				if mode == "expired" {
					code = "idempotency_expired"
				}
				check(t, err, 5, code)
				if len(h[1].bodies) != 1 || len(h[2].bodies) != 0 {
					t.Fatal("unsafe replay")
				}
				return
			}
			check(t, err, 0, "")
			if !strings.HasPrefix(res.Handles["task01"], "bb/") || len(h[2].bodies) != 1 {
				t.Fatal(res)
			}
			if expected == "submit_unknown" && (len(h[1].bodies) != 2 || !bytes.Equal(h[1].bodies[0], h[1].bodies[1]) || !bytes.Equal(h[1].bodies[0], saved.BodyJSON)) {
				t.Fatal("changed locked body")
			}
			if mode == "between" && (len(h[1].quotes) != 4 || len(h[0].quotes) != 3 || !bytes.Contains(h[1].bodies[0], []byte("q4"))) {
				t.Fatal("wrong quote refresh")
			}
			if mode == "reject" && bytes.Equal(h[1].bodies[0], h[1].bodies[1]) {
				t.Fatal("reused rejected request id")
			}
			final, e := r.State.GetRun(ctx, req.RunID)
			check(t, e, 0, "")
			if final.RequestID != "" || len(final.HandleJSON) == 0 || final.Status != "accepted" {
				t.Fatal(final.Submission)
			}
			_, err = r.Run(ctx, Request{RunID: req.RunID})
			check(t, err, 0, "")
			if len(h[2].bodies) != 1 {
				t.Fatal("repeated a complete run")
			}
		})
	}
}

func TestSpreadWaitAndFailure(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	req := workflow(2)
	h[1].submit = func([]byte, int) (int, any) {
		return 201, proto.BatchTaskResponse{Tasks: map[string]proto.Task{"task01": failed("tsk_bad")}}
	}
	res, err := r.Run(t.Context(), req)
	check(t, err, 1, "")
	if len(res.Handles) != 2 || res.Tasks["task00"].State != proto.Succeeded {
		t.Fatal(res)
	}
	_, err = r.Wait(t.Context(), res.Handles["task00"], time.Second)
	check(t, err, 0, "")

	req.RunID = "waiting"
	req.Wait = time.Second
	for _, v := range h {
		v.submit = func(raw []byte, i int) (int, any) {
			_, out := accepted(raw, i)
			tasks := out.(proto.BatchTaskResponse).Tasks
			for n, task := range tasks {
				task.ID += "_waiting"
				task.State = proto.Running
				tasks[n] = task
			}
			return 201, out
		}
		v.get = func(id string) proto.Task { return proto.Task{ID: id, State: proto.Running} }
	}
	start := time.Now()
	res, err = r.Run(t.Context(), req)
	check(t, err, 4, "")
	if time.Since(start) > 1700*time.Millisecond || len(res.Errors) != 2 {
		t.Fatal("deadline not shared", res)
	}
}

// A failed chain is retried as a unit; the independent component keeps
// its original handle even when the retry switches to its server.
func TestSpreadRetryChain(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	r.Config.Retry = config.Retry{MaxAttempts: 2, SwitchServer: true}
	req := workflow(3)
	req.Tasks["task01"] = proto.TaskRequest{Kind: "sim", After: []string{"task00"}, Inputs: map[string]proto.InputRef{"x": {File: "@task00/out"}}}
	h[0].submit = func([]byte, int) (int, any) {
		return 201, proto.BatchTaskResponse{Tasks: map[string]proto.Task{"task00": failed("tsk_root"), "task01": failed("tsk_child")}}
	}
	h[0].get = failed
	res, err := r.Run(t.Context(), req)
	check(t, err, 1, "")
	again, err := r.Wait(t.Context(), res.Handles["task01"], 3*time.Second)
	check(t, err, 0, "")
	if len(again.Attempts[""]) != 2 || len(h[1].bodies) != 2 || len(h[0].bodies) != 1 {
		t.Fatal(again)
	}
	var retry proto.BatchTaskRequest
	check(t, proto.DecodeRequest(h[1].bodies[1], &retry), 0, "")
	if len(retry.Tasks) != 2 || retry.Tasks["task1"].Inputs["x"].File != "@task0/out" {
		t.Fatal(retry)
	}
	other, err := r.State.Tracked(t.Context(), res.Handles["task02"])
	check(t, err, 0, "")
	if other.SupersededBy != "" {
		t.Fatal("independent task was retried")
	}
}

func TestSpreadFileCollision(t *testing.T) {
	// Two distinct files with the same eight-digit digest prefix need the
	// second name allocated against the union, not the original inventory.
	shared := pack.File{Name: "cell", SHA256: strings.Repeat("a", 64)}
	second := shared
	second.SHA256 = strings.Repeat("a", 8) + strings.Repeat("b", 56)
	var plan pack.UploadPlan
	for i, file := range []pack.File{shared, second, shared} {
		c := Candidate{Tasks: map[string]proto.TaskRequest{"task": {Inputs: map[string]proto.InputRef{"x": {}}}}, prepared: []preparedInput{{"task", "x", file}}}
		check(t, c.stageUploads(plan), 0, "")
		plan = c.Uploads
		expected := "cell-aaaaaaaa"
		if i == 1 {
			expected += "bbbbbbbb"
		}
		if got := c.Tasks["task"].Inputs["x"].File; got != expected {
			t.Fatal(got)
		}
	}
	if len(plan.Items) != 2 {
		t.Fatal(plan)
	}
}

func TestSpreadResourcePressure(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	req := workflow(3)
	// The dependent task does not add to peak admission demand.
	req.Tasks["task01"] = proto.TaskRequest{Kind: "sim", After: []string{"task00"}, Resources: proto.Resources{CPU: 8}}
	h[1].info.Capacity.FreeCPU = 6
	p, err := r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Spread.TaskServers["task02"] != "aa" {
		t.Fatal(p.Spread.TaskServers)
	}
	h[0].info.Capacity.FreeMemoryMB = 64
	p, err = r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Spread.TaskServers["task00"] != "bb" {
		t.Fatal(p.Spread.TaskServers)
	}
	h[0].price = 0.5
	p, err = r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Spread.TaskServers["task00"] != "aa" {
		t.Fatal(p.Spread.TaskServers)
	}
	h[0].now = false
	p, err = r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Spread.TaskServers["task00"] != "bb" {
		t.Fatal(p.Spread.TaskServers)
	}
}

func TestSpreadReplayTerminalConflict(t *testing.T) {
	for _, reason := range []proto.ConflictReason{proto.IdempotencyDeleted, proto.IdempotencyPayloadMismatch} {
		t.Run(string(reason), func(t *testing.T) {
			r, h, _ := spreadFixture(t, 2)
			var calls atomic.Int32
			h[1].submit = func(_ []byte, _ int) (int, any) {
				if calls.Add(1) == 1 {
					return 502, proto.ErrorResponse{Error: proto.RequestError{Code: proto.Internal, Message: "gateway lost response"}}
				}
				return reject(proto.Conflict, reason)
			}
			req := workflow(2)
			req.RunID = "run-terminal-" + string(reason)
			res, err := r.Run(t.Context(), req)
			check(t, err, 5, "submit_unknown")
			if res.Handles["task00"] == "" || !slices.Equal(res.Pending, []string{"task01"}) {
				t.Fatal(res)
			}
			res, err = r.Run(t.Context(), req)
			check(t, err, 5, string(reason))
			if res.Handles["task00"] == "" || res.FailedServer != "bb" || !slices.Equal(res.Pending, []string{"task01"}) {
				t.Fatal(res)
			}
			// Subsequent resume must stay blocked and issue zero POSTs.
			res, err = r.Run(t.Context(), req)
			check(t, err, 5, string(reason))
			if res.Handles["task00"] == "" || res.FailedServer != "bb" || len(h[0].bodies) != 1 || len(h[1].bodies) != 2 {
				t.Fatal(res, len(h[0].bodies), len(h[1].bodies))
			}
		})
	}
}

func TestSpreadCycleRejected(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	req := workflow(3)
	req.Tasks["task01"] = proto.TaskRequest{Kind: "sim", After: []string{"task02"}}
	req.Tasks["task02"] = proto.TaskRequest{Kind: "sim", After: []string{"task01"}}
	_, err := r.Plan(t.Context(), req)
	check(t, err, 2, "cycle")
	_, err = r.Run(t.Context(), req)
	check(t, err, 2, "cycle")
	if len(h[0].bodies) != 0 || len(h[1].bodies) != 0 || len(h[0].quotes) != 0 || len(h[1].quotes) != 0 {
		t.Fatal("cyclic workflow probed or submitted")
	}
}

func TestSpreadLargestComponentFirst(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	for _, node := range h {
		node.info.Limits.MaxBatchSubmit = 2
	}
	req := Request{
		Route: config.Overrides{Spread: true},
		Tasks: map[string]proto.TaskRequest{
			"a": {Kind: "sim"},
			"b": {Kind: "sim"},
			"c": {Kind: "sim"},
			"d": {Kind: "sim", After: []string{"c"}},
		},
	}
	p, err := r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Spread.TaskServers["c"] != p.Spread.TaskServers["d"] || p.Spread.TaskServers["a"] != p.Spread.TaskServers["b"] || p.Spread.TaskServers["a"] == p.Spread.TaskServers["c"] {
		t.Fatal(p.Spread.TaskServers)
	}
}

func TestUserSlotsAndSpread(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	h[0].info.Limits.MaxUserCPU = 2
	h[0].info.UserCapacity = &proto.UserCapacity{UsedCPU: 1, FreeCPU: 1, FreeMemoryMB: 4096}
	p, err := r.Plan(t.Context(), workflow(5))
	check(t, err, 0, "")
	c := p.Spread.Placements[0].Candidates[0]
	if *c.TotalSlots != 2 || *c.FreeSlots != 1 {
		t.Fatal(c)
	}
	for _, node := range p.Spread.TaskServers {
		if node != "bb" {
			t.Fatal(p)
		}
	}
	r.Config.Servers = r.Config.Servers[:1]
	_, err = r.Plan(t.Context(), workflow(5))
	check(t, err, 0, "")
}

func TestBudgetRouting(t *testing.T) {
	for _, mode := range []proto.Mode{proto.Batch, proto.Call} {
		r, a, b := fixture(t)
		a.usage.Budget = &proto.BudgetUsage{Balance: -1}
		req := request()
		req.Task.Mode = mode
		req.RunID = "budget"
		if mode == proto.Call {
			b.submit = func([]byte, int) (int, any) { return 200, success("tsk_call") }
		}
		p, err := r.Plan(t.Context(), req)
		check(t, err, 0, "")
		if p.Server != "bb" || p.Candidates[0].Excluded != "over_limit" {
			t.Fatal(p)
		}
		_, err = r.Run(t.Context(), req)
		check(t, err, 0, "")
		if len(a.bodies) != 0 || len(a.quotes) != 0 || len(b.bodies) != 1 {
			t.Fatal(mode)
		}
	}
	r, h, _ := spreadFixture(t, 2)
	h[0].usage.Budget = &proto.BudgetUsage{Balance: 0}
	_, err := r.Run(t.Context(), workflow(3))
	check(t, err, 0, "")
	if len(h[0].bodies) != 0 || len(h[0].quotes) != 0 || len(h[1].bodies) != 1 {
		t.Fatal("spread to debtor")
	}
}

func TestTieredQuoteRouting(t *testing.T) {
	for _, mult := range []float64{2, 4} {
		r, h, _ := spreadFixture(t, 2)
		h[0].price, h[0].info.Price.Multiplier = mult, mult
		h[1].info.Price.Multiplier = 1
		p, err := r.Plan(t.Context(), request())
		check(t, err, 0, "")
		if p.Server != "bb" {
			t.Fatal(p.Server)
		}
		p, err = r.Plan(t.Context(), workflow(4))
		check(t, err, 0, "")
		if len(p.Spread.TaskServers) != 4 {
			t.Fatal(p.Spread.TaskServers)
		}
		for name, server := range p.Spread.TaskServers {
			if server != "bb" {
				t.Fatal(name, server)
			}
		}
		// The current multiplier is informational. The quote already includes it.
		h[0].price = .75
		p, err = r.Plan(t.Context(), request())
		check(t, err, 0, "")
		if p.Server != "aa" {
			t.Fatal("multiplier applied twice", p.Server)
		}
	}
}

func TestDrainRouting(t *testing.T) {
	ctx := t.Context()
	r, a, _ := fixture(t)
	a.info.Draining = true
	a.info.DrainReason = "upgrade"
	req := request()
	p, e := r.Plan(ctx, req)
	check(t, e, 0, "")
	if p.Server != "bb" || p.Candidates[0].Excluded != "draining" || p.Candidates[0].Detail != "upgrade" || len(a.quotes) != 0 {
		t.Fatal(p)
	}
	req.Route.Server = "aa"
	_, e = r.Plan(ctx, req)
	check(t, e, 3, "draining")
	sr, h, _ := spreadFixture(t, 2)
	h[0].info.Draining = true
	_, e = sr.Run(ctx, workflow(4))
	check(t, e, 0, "")
	if len(h[0].bodies) != 0 || len(h[0].quotes) != 0 || len(h[1].bodies) != 1 {
		t.Fatal("spread selected draining node")
	}
}

func TestDrainAfterQuote(t *testing.T) {
	ctx := t.Context()
	busy := func([]byte, int) (int, any) {
		return 503, proto.ErrorResponse{Error: proto.RequestError{Code: proto.Busy, Message: "server is draining: upgrade"}}
	}
	r, a, b := fixture(t)
	a.submit = busy
	_, err := r.Run(ctx, request())
	check(t, err, 0, "")
	if len(a.bodies) != 1 || len(b.bodies) != 1 {
		t.Fatal("missing failover")
	}
	for _, i := range []int{0, 1} {
		sr, h, _ := spreadFixture(t, 2)
		h[i].submit = busy
		req := workflow(4)
		res, err := sr.Run(ctx, req)
		check(t, err, 0, "")
		if len(res.Handles) != 4 || len(h[i].bodies) != 1 || len(h[1-i].bodies) != i+1 {
			t.Fatal(res)
		}
		for _, handle := range res.Handles {
			p, e := sr.Explain(ctx, handle)
			check(t, e, 0, "")
			if !strings.HasPrefix(handle, p.Server+"/") || p.Server == h[i].info.InstanceID {
				t.Fatal(handle, p)
			}
		}
		_, err = sr.Run(ctx, req)
		check(t, err, 0, "")
		if len(h[1-i].bodies) != i+1 {
			t.Fatal("duplicate POST")
		}
	}
}

func TestSpreadDrainReplanUploadFailure(t *testing.T) {
	r, h, _ := spreadFixture(t, 2)
	req := workflow(2)
	file := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	req.Tasks["task01"] = proto.TaskRequest{Kind: "sim", Inputs: map[string]proto.InputRef{"x": {File: file}}}
	h[1].submit = func([]byte, int) (int, any) {
		h[0].uploadFail.Store(true)
		return 503, proto.ErrorResponse{Error: proto.RequestError{Code: proto.Busy, Message: "server is draining"}}
	}
	res, err := r.Run(t.Context(), req)
	if err == nil || res.FailedServer != "aa" || h[0].puts.Load() != 1 || len(res.Handles) != 1 || len(res.Pending) != 1 {
		t.Fatal(res, err)
	}
}
