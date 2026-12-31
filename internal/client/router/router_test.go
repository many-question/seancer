package router

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

type host struct {
	info    proto.Info
	kind    proto.Kind
	usage   proto.Usage
	price   float64
	unit    string
	now     bool
	quote   func(proto.QuoteRequest, int) (int, any)
	submit  func([]byte, int) (int, any)
	cancel  func() (int, any)
	get     func(string) proto.Task
	files   []proto.File
	mu      sync.Mutex
	bodies  [][]byte
	quotes  []proto.QuoteRequest
	cancels int
}

func success(id string) proto.Task { return proto.Task{ID: id, Version: 2, State: proto.Succeeded} }
func reject(code proto.ErrorCode, reason proto.ConflictReason) (int, any) {
	return code.HTTPStatus(), proto.ErrorResponse{Error: proto.RequestError{Code: code, Reason: reason, Message: "rejected by mock"}}
}

func (h *host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status := 200
	var out any
	switch r.URL.Path {
	case "/v1/info":
		out = h.info
	case "/v1/kinds":
		out = proto.KindsResponse{Items: []proto.Kind{h.kind}}
	case "/v1/usage":
		out = h.usage
	case "/v1/files":
		out = proto.ListFilesResponse{Items: h.files}
	case "/v1/quotes":
		var q proto.QuoteRequest
		raw, _ := io.ReadAll(r.Body)
		if err := proto.DecodeRequest(raw, &q); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		h.mu.Lock()
		h.quotes = append(h.quotes, q)
		i := len(h.quotes)
		h.mu.Unlock()
		status, out = 201, proto.Quote{QuoteSnapshot: proto.QuoteSnapshot{ID: fmt.Sprint("q", i), MaxTasks: 1, ExpiresAt: time.Now().Add(time.Hour), Price: proto.ComputePrice{Unit: h.unit, ComputePerMin: h.price}}, StartNow: h.now}
		if h.quote != nil {
			status, out = h.quote(q, i)
		}
	case "/v1/tasks", "/v1/tasks/batch":
		raw, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.bodies = append(h.bodies, raw)
		i := len(h.bodies)
		h.mu.Unlock()
		status, out = 201, success("tsk_"+h.info.InstanceID)
		if h.submit != nil {
			status, out = h.submit(raw, i)
		}
	default:
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			if r.URL.Query().Get("if_version") != "1" {
				http.Error(w, "no fence", 400)
				return
			}
			h.mu.Lock()
			h.cancels++
			h.mu.Unlock()
			status, out = h.cancel()
		} else if strings.HasPrefix(r.URL.Path, "/v1/tasks/") {
			id := strings.TrimPrefix(r.URL.Path, "/v1/tasks/")
			out = success(id)
			if h.get != nil {
				out = h.get(id)
			}
		} else if r.Method == "PUT" {
			b, _ := io.ReadAll(r.Body)
			status, out = 201, proto.File{Path: strings.TrimPrefix(r.URL.Path, "/v1/files/"), SHA256: fmt.Sprintf("%x", sha256.Sum256(b)), SizeBytes: int64(len(b))}
		} else {
			http.NotFound(w, r)
			return
		}
	}
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(out)
}

func fixture(t *testing.T) (*Router, *host, *host) {
	t.Helper()
	t.Setenv("SEANCER_CONFIG", filepath.Join(t.TempDir(), "unused"))
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg.Routing.StartGrace = config.Duration(40 * time.Millisecond)
	makeHost := func(name string, cpu int64) *host {
		lim := &proto.Resources{CPU: 32, MemoryMB: 4096, MaxRuntimeS: 120}
		h := &host{info: proto.Info{InstanceID: name, User: "u", Limits: proto.Limits{Call: lim, Batch: lim, Service: &proto.ServiceLimits{Resources: *lim}}}, kind: proto.Kind{Kind: "sim", Modes: []proto.Mode{proto.Call, proto.Batch, proto.Service}, Version: new("1"), DefaultResources: &proto.Resources{CPU: cpu, MemoryMB: 64, MaxRuntimeS: 10}}, unit: "CNY", price: float64(cpu), now: true}
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		cfg.Servers = append(cfg.Servers, config.Server{Name: name, URL: s.URL, Key: "secret"})
		return h
	}
	a, b := makeHost("aa", 1), makeHost("bb", 2)
	return &Router{Config: cfg, State: db}, a, b
}

func request() Request { return Request{Task: proto.TaskRequest{Kind: "sim"}} }
func check(t *testing.T, err error, exit int, code string) {
	t.Helper()
	if ExitCode(err) != exit || code != "" && (err == nil || !strings.Contains(err.Error(), code)) {
		t.Fatalf("expected %d %s, got %v", exit, code, err)
	}
}

func TestPlan(t *testing.T) {
	r, a, b := fixture(t)
	ctx := t.Context()
	req := request()
	p, err := r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Server != "aa" || p.Resources.CPU != 1 || p.Candidates[1].Resources.CPU != 2 || value(a.quotes[0].KindVersion) != "1" || len(a.bodies) > 0 {
		t.Fatal(p)
	}
	a.now = false
	p, err = r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Server != "bb" {
		t.Fatal(p)
	}
	b.unit = "USD"
	_, err = r.Plan(ctx, req)
	check(t, err, 2, "priority")
	r.Config.Routing.Order = []string{"bb", "aa"}
	req.Route.Strategy = "priority"
	p, err = r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Server != "bb" {
		t.Fatal(p)
	}
	for _, v := range []*string{new("2"), nil} {
		b.kind.Version = v
		_, err = r.Plan(ctx, req)
		check(t, err, 2, "aa=")
	}
	a.kind.Version = nil
	_, err = r.Plan(ctx, req)
	check(t, err, 2, "kind_version")
	a.kind.Version = new("1")
	req.Task.Kind = "sim@1"
	p, err = r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Server != "aa" || p.Candidates[1].Excluded != "kind_version" {
		t.Fatal(p)
	}
	a.kind.DefaultResources = nil
	_, err = r.Plan(ctx, req)
	check(t, err, 2, "max_runtime_s")
}

func TestConstraints(t *testing.T) {
	r, a, b := fixture(t)
	ctx := t.Context()
	req := request()
	r.Config.Routing.Affinity.Key = "label:campaign"
	req.Task.Labels = map[string]string{"campaign": "x"}
	_, err := r.Run(ctx, req)
	check(t, err, 0, "")
	b.price = 0
	p, err := r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Server != "aa" || value(p.PinnedBy) != "affinity:x" {
		t.Fatal(p)
	}
	a.info.InstanceID = "changed"
	p, err = r.Plan(ctx, req)
	check(t, err, 3, "instance_changed")
	if p.Candidates[1].Excluded != "affinity" {
		t.Fatal(p)
	}
	r.Config.Routing.Affinity.Key = "none"
	r.Config.Routing.Locality.AllowTransfer = true
	req.Task.Parent = new("aa/tsk_old")
	_, err = r.Plan(ctx, req)
	check(t, err, 3, "locality")
	req.Task.Parent = nil
	req.Task.After = []string{"aa:tsk_old"}
	_, err = r.Plan(ctx, req)
	check(t, err, 3, "locality")
	req.Task.After = nil
	req.Task.Params = json.RawMessage(`{"nested":["bb/tsk_old","bb:data/foo"]}`)
	p, err = r.Plan(ctx, req)
	check(t, err, 0, "")
	if string(p.Candidates[1].Tasks[""].Params) != `{"nested":["tsk_old","foo"]}` {
		t.Fatal(p)
	}
}

func TestQuoteRejection(t *testing.T) {
	r, a, b := fixture(t)
	a.quote = func(proto.QuoteRequest, int) (int, any) { return reject(proto.BadRequest, "") }
	b.quote = func(proto.QuoteRequest, int) (int, any) { return reject(proto.Unsupported, "") }
	_, err := r.Plan(t.Context(), request())
	check(t, err, 2, "rejected by mock")
}

func TestCall(t *testing.T) {
	r, a, b := fixture(t)
	req := request()
	req.Task.Mode = proto.Call
	b.submit = func([]byte, int) (int, any) { return reject(proto.BadRequest, "") }
	a.submit = func(raw []byte, i int) (int, any) {
		var task proto.TaskRequest
		json.Unmarshal(raw, &task)
		if i == 2 {
			if task.Quote != "cached" {
				t.Error(task)
			}
			return reject(proto.QuoteInvalid, "")
		}
		if task.Quote != "" {
			t.Error(task)
		}
		v := success(fmt.Sprint("tsk_", i))
		v.Quote = proto.QuoteSnapshot{ID: "cached", MaxTasks: 3, ExpiresAt: time.Now().Add(time.Hour), Price: proto.ComputePrice{Unit: "CNY", ComputePerMin: 2}}
		if i > 1 {
			v.Quote.ID = "replacement"
		}
		return 200, v
	}
	for range 2 {
		_, err := r.Run(t.Context(), req)
		check(t, err, 0, "")
	}
	if len(a.quotes)+len(b.quotes) != 0 || len(a.bodies) != 3 {
		t.Fatal(a.quotes, len(a.bodies))
	}
	x, _ := proto.SubmissionID(a.bodies[1])
	y, _ := proto.SubmissionID(a.bodies[2])
	if x == y {
		t.Fatal("reused id")
	}
	cached, err := r.State.Quotes(t.Context(), "aa", "u")
	check(t, err, 0, "")
	if len(cached) != 1 || cached[0].ID != "replacement" || cached[0].Remaining != 2 {
		t.Fatal(cached)
	}
}

func TestWorkflow(t *testing.T) {
	r, a, b := fixture(t)
	req := Request{Tasks: map[string]proto.TaskRequest{"a": {Kind: "sim"}, "b": {Kind: "sim", After: []string{"a"}, Inputs: map[string]proto.InputRef{"x": {File: "@a/out"}}}}}
	a.quote = func(q proto.QuoteRequest, i int) (int, any) {
		return 201, proto.Quote{QuoteSnapshot: proto.QuoteSnapshot{ID: fmt.Sprint(i), MaxTasks: 1, Price: proto.ComputePrice{Unit: "CNY", ComputePerMin: 1}}, StartNow: i == 1}
	}
	a.submit = func(raw []byte, i int) (int, any) {
		var q proto.BatchTaskRequest
		if err := proto.DecodeRequest(raw, &q); err != nil || !slices.Equal(q.Tasks["b"].After, []string{"@a"}) || q.Tasks["b"].Quote == q.Tasks["a"].Quote {
			t.Errorf("%s: %v", raw, err)
		}
		return 201, proto.BatchTaskResponse{Tasks: map[string]proto.Task{"a": success("tsk_a"), "b": success("tsk_b")}}
	}
	res, err := r.Run(t.Context(), req)
	check(t, err, 0, "")
	for _, h := range res.Handles {
		p, e := r.Explain(t.Context(), h)
		if e != nil || p.Server != "aa" || len(p.Candidates) != 2 || p.Resources.CPU == 0 {
			t.Fatal(h, p, e)
		}
	}
	if res.Placement.Server != "aa" || len(a.quotes) != 2 || *a.quotes[0].Count != 2 || *a.quotes[1].Count != 1 || len(a.quotes[1].Inputs) != 0 || len(b.bodies) != 0 {
		t.Fatal(res, a.quotes)
	}
}

func TestGrace(t *testing.T) {
	for _, mode := range []string{"withdraw", "started", "conflict", "internal", "replay", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			r, a, b := fixture(t)
			req := request()
			req.Wait = time.Second
			queued := proto.Task{State: proto.Queued, Version: 1, ID: "tsk_old"}
			a.submit = func(_ []byte, i int) (int, any) {
				if i > 1 {
					return 201, success("tsk_new")
				}
				if mode == "replay" {
					return 200, queued
				}
				return 201, queued
			}
			var done atomic.Bool
			a.get = func(id string) proto.Task {
				if done.Load() || mode == "replay" {
					return success(id)
				}
				return queued
			}
			a.cancel = func() (int, any) {
				done.Store(true)
				v := queued
				v.State = proto.Canceled
				switch mode {
				case "started":
					v.StartedAt = new(time.Now())
				case "conflict":
					return reject(proto.Conflict, proto.VersionMismatch)
				case "internal":
					return reject(proto.Internal, "")
				}
				return 200, v
			}
			if mode == "fallback" {
				b.now = false
			}
			res, err := r.Run(t.Context(), req)
			if mode == "started" {
				check(t, err, 6, "")
			} else {
				check(t, err, 0, "")
			}
			if (mode == "withdraw") != (len(b.bodies) == 1) || mode == "fallback" && len(a.bodies) != 2 || mode == "replay" && a.cancels != 0 {
				t.Fatal(res, len(a.bodies), len(b.bodies))
			}
		})
	}
}

func TestStoragePlan(t *testing.T) {
	r, a, _ := fixture(t)
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "file"), []byte("test"), 0600)
	check(t, err, 0, "")
	a.usage.Storage.QuotaBytes = 1
	req := request()
	req.Task.Inputs = map[string]proto.InputRef{"a": {File: dir, Entry: new("file")}}
	p, err := r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Server != "bb" || p.Candidates[0].Excluded != "storage" || p.Candidates[1].Uploads.Bytes == 0 || value(p.Candidates[1].Tasks[""].Inputs["a"].Entry) != "file" {
		t.Fatal(p)
	}
}

func TestRemoteInputs(t *testing.T) {
	ctx := t.Context()
	r, a, _ := fixture(t)
	sum := strings.Repeat("a", 64)
	check(t, r.State.TouchUpload(ctx, "aa", "u", "owned", sum, 1), 0, "")
	check(t, r.State.TouchUpload(ctx, "aa", "u", "changed", strings.Repeat("b", 64), 1), 0, "")
	a.files = []proto.File{{Path: "owned", SHA256: sum}, {Path: "changed", SHA256: sum}, {Path: "foreign", SHA256: sum}}
	a.get = func(id string) proto.Task { return proto.Task{ID: id, State: proto.Running} }
	req := request()
	req.Task.Parent = new("aa/tsk_live")
	req.Task.Inputs = map[string]proto.InputRef{"p": {File: "aa:sim/tsk_live/out"}, "a": {File: "aa:owned"}, "b": {File: "aa:changed"}, "c": {File: "aa:foreign"}}
	_, err := r.Plan(ctx, req)
	check(t, err, 3, "file missing")
	a.files = append(a.files, proto.File{Path: "sim/tsk_live/out", SHA256: sum})
	time.Sleep(2 * time.Millisecond)
	res, err := r.Run(ctx, req)
	check(t, err, 0, "")
	rows, err := r.State.Uploads(ctx, "aa", "u")
	check(t, err, 0, "")
	if len(rows) != 2 || !rows[0].LastUsedAt.Equal(rows[0].UploadedAt) || !rows[1].LastUsedAt.After(rows[1].UploadedAt) {
		t.Fatal(rows)
	}
	inputs, err := r.State.Inputs(ctx, res.RunID, res.Handles[""])
	check(t, err, 0, "")
	if !slices.ContainsFunc(inputs, func(i state.Input) bool { return i.Name == "p" && i.Kind == "task_output" && i.SHA256 == sum }) {
		t.Fatal(inputs)
	}
}

func TestCampaignRace(t *testing.T) {
	r, a, b := fixture(t)
	ctx := t.Context()
	r.Config.Routing.Affinity.Key = "label:campaign"
	var count atomic.Int32
	ready := make(chan struct{})
	// Both callers must finish filtering before either can reserve the key.
	quote := func(q proto.QuoteRequest, i int) (int, any) {
		if count.Add(1) == 4 {
			close(ready)
		}
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			t.Error("quote barrier")
		}
		return 201, proto.Quote{QuoteSnapshot: proto.QuoteSnapshot{ID: "q", MaxTasks: 1, Price: proto.ComputePrice{Unit: "CNY"}}}
	}
	a.quote, b.quote = quote, quote
	a.submit = func(_ []byte, i int) (int, any) { return 201, success(fmt.Sprintf("tsk_a%d", i)) }
	b.submit = func(_ []byte, i int) (int, any) { return 201, success(fmt.Sprintf("tsk_b%d", i)) }
	var wg sync.WaitGroup
	for _, first := range []string{"aa", "bb"} {
		wg.Go(func() {
			client := *r
			client.Config.Routing.Order = []string{first}
			req := request()
			req.Route.Strategy = "priority"
			req.Task.Labels = map[string]string{"campaign": "race"}
			if _, err := client.Run(ctx, req); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(a.bodies) != 2 && len(b.bodies) != 2 {
		t.Fatal("split campaign", len(a.bodies), len(b.bodies))
	}
}

func TestCampaignRejection(t *testing.T) {
	for _, code := range []proto.ErrorCode{proto.BadRequest, proto.Internal, proto.Unsupported} {
		t.Run(string(code), func(t *testing.T) {
			r, a, _ := fixture(t)
			r.Config.Retry.ConfirmRetries = 0
			req := request()
			r.Config.Routing.Affinity.Key = "label:campaign"
			req.Task.Labels = map[string]string{"campaign": "key"}
			a.submit = func([]byte, int) (int, any) { return reject(code, "") }
			_, err := r.Run(t.Context(), req)
			pin, e := r.State.GetAffinity(t.Context(), "key")
			switch code {
			case proto.BadRequest:
				check(t, err, 2, "")
				if e == nil {
					t.Fatal(pin)
				}
			case proto.Internal:
				check(t, err, 5, "submit_unknown")
				if e != nil || pin.ServerName != "aa" {
					t.Fatal(pin, e)
				}
			case proto.Unsupported:
				check(t, err, 0, "")
				if e != nil || pin.ServerName != "bb" {
					t.Fatal(pin, e)
				}
			}
		})
	}
}

func TestPlanPressure(t *testing.T) {
	r, a, b := fixture(t)
	b.price = a.price
	req := request()
	want := func(server string) Placement {
		t.Helper()
		p, err := r.Plan(t.Context(), req)
		if err != nil || p.Server != server {
			t.Fatal(p, err)
		}
		return p
	}
	a.info.HostLoad = &proto.HostLoad{CPUCount: 4, Load1: 3}
	want("aa") // No shared telemetry.
	b.info.HostLoad = &proto.HostLoad{CPUCount: 4, Load1: 1}
	want("bb")
	b.info.Capacity = &proto.Capacity{TotalCPU: 8, TotalMemoryMB: 1024, FreeCPU: 6, FreeMemoryMB: 64}
	p := want("bb")
	if *p.Candidates[1].TotalSlots != 4 || *p.Candidates[1].FreeSlots != 1 || p.Candidates[0].FreeSlots != nil {
		t.Fatal(p.Candidates)
	}
	a.info.Capacity = &proto.Capacity{TotalCPU: 8, TotalMemoryMB: 1024, FreeCPU: 8, FreeMemoryMB: 1024}
	want("aa")
	b.info.Capacity.FreeMemoryMB = 1024
	b.info.Capacity.FreeCPU = 1
	want("aa")
	b.info.Capacity.FreeCPU = 8
	a.price = 0.5
	want("aa")
	a.price = b.price
	req.Route.Strategy = "priority"
	r.Config.Routing.Order = []string{"aa", "bb"}
	want("aa")
	req.Route.Strategy = "cheapest_available"
	req.Route.Server = "aa"
	want("aa")
}

func TestPlanPressureMixedThreeNodes(t *testing.T) {
	r, a, b := fixture(t)
	c := &host{info: a.info, kind: a.kind, unit: a.unit, price: a.price, now: a.now}
	c.info.InstanceID = "cc"
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	r.Config.Servers = append(r.Config.Servers, config.Server{Name: "cc", URL: srv.URL, Key: "secret"})
	b.price = a.price
	a.info.HostLoad = &proto.HostLoad{CPUCount: 10, Load1: 9}
	a.info.Capacity = &proto.Capacity{TotalCPU: 10, FreeCPU: 9, TotalMemoryMB: 1000, FreeMemoryMB: 900}
	b.info.Capacity = &proto.Capacity{TotalCPU: 10, FreeCPU: 8, TotalMemoryMB: 1000, FreeMemoryMB: 800}
	c.info.HostLoad = &proto.HostLoad{CPUCount: 10, Load1: 1}
	c.info.Capacity = &proto.Capacity{TotalCPU: 10, FreeCPU: 8, TotalMemoryMB: 1000, FreeMemoryMB: 800}
	p, err := r.Plan(t.Context(), request())
	if err != nil {
		t.Fatal(err)
	}
	if p.Server != "aa" || !slices.Equal(p.Order, []string{"aa", "bb", "cc"}) {
		t.Fatal(p.Order)
	}
}

func TestWithdrawSkipsIndebtedServer(t *testing.T) {
	r, a, _ := fixture(t)
	queued := proto.Task{ID: "tsk_q", Version: 1, State: proto.Queued}
	a.submit = func(_ []byte, _ int) (int, any) {
		a.usage.Budget = &proto.BudgetUsage{Balance: -5, CanSubmit: false, InDebt: true}
		return 201, queued
	}
	a.get = func(_ string) proto.Task { return queued }
	a.cancel = func() (int, any) { return 200, proto.Task{ID: "tsk_q", Version: 2, State: proto.Canceled} }
	req := request()
	req.Wait = 120 * time.Millisecond
	res, err := r.Run(t.Context(), req)
	check(t, err, 4, "")
	if a.cancels != 0 || res.Handles[""] != "aa/tsk_q" {
		t.Fatal("indebted queued task should not be withdrawn", a.cancels, res)
	}
}

func TestOptInAffinity(t *testing.T) {
	r, a, b := fixture(t)
	req := request()
	req.Task.Labels = map[string]string{"campaign": "group"}
	_, err := r.Run(t.Context(), req)
	check(t, err, 0, "")
	b.price = 0
	p, err := r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Server != "bb" || p.PinnedBy != nil {
		t.Fatal(p)
	}
	b.price = 3
	r.Config.Rules = []config.Rule{{Routing: config.RoutingPatch{Affinity: config.AffinityPatch{Key: new("label:campaign")}}}}
	a.submit = func([]byte, int) (int, any) { return 201, success("tsk_second") }
	_, err = r.Run(t.Context(), req)
	check(t, err, 0, "")
	b.price = 0
	p, err = r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Server != "aa" || value(p.PinnedBy) != "affinity:group" {
		t.Fatal(p)
	}
}

func TestPlanMultipliers(t *testing.T) {
	r, a, b := fixture(t)
	a.info.Price.Multiplier = 8
	b.info.Price.Multiplier = 2
	a.quote = func(_ proto.QuoteRequest, i int) (int, any) {
		return 201, proto.Quote{PriceMultiplier: []float64{4, 1}[i%2], QuoteSnapshot: proto.QuoteSnapshot{ID: fmt.Sprint(i), MaxTasks: 1, Price: proto.ComputePrice{Unit: a.unit, ComputePerMin: 1}}, StartNow: true}
	}
	for _, mode := range []proto.Mode{proto.Call, proto.Batch, proto.Service} {
		req := request()
		req.Task.Mode = mode
		p, err := r.Plan(t.Context(), req)
		check(t, err, 0, "")
		if p.Candidates[1].PriceMultiplier != 2 || (mode == proto.Call && p.Candidates[0].PriceMultiplier != 8) || (mode != proto.Call && p.Candidates[0].PriceMultiplier >= 8) {
			t.Fatal(p.Candidates)
		}
	}
	req := workflow(2)
	req.Route.Spread = false
	p, err := r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Candidates[0].PriceMultiplier != 4 {
		t.Fatal(p.Candidates[0])
	}
}
