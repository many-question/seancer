package router

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func TestFilters(t *testing.T) {
	for _, reason := range []string{"disabled", "unreachable", "no_kind", "no_mode", "over_limit", "policy", "no_quote"} {
		t.Run(reason, func(t *testing.T) {
			r, a, _ := fixture(t)
			req := request()
			switch reason {
			case "disabled":
				r.Config.Servers[0].Disabled = true
			case "unreachable":
				r.Config.Servers[0].URL = "http://127.0.0.1:0"
			case "no_kind":
				a.kind.Kind = "other"
			case "no_mode":
				a.kind.Modes = []proto.Mode{proto.Service}
			case "over_limit":
				a.info.Limits.Batch.CPU = 1
				req.Task.Resources.CPU = 2
			case "policy":
				req.Route.Exclude = []string{"aa"}
			case "no_quote":
				a.quote = func(proto.QuoteRequest, int) (int, any) { return reject(proto.Unsupported, "") }
			}
			p, err := r.Plan(t.Context(), req)
			check(t, err, 0, "")
			if p.Server != "bb" || p.Candidates[0].Excluded != reason {
				t.Fatal(p.Candidates[0])
			}
		})
	}
}

func TestCallOrdering(t *testing.T) {
	r, a, b := fixture(t)
	req := request()
	req.Task.Mode = proto.Call
	for i, h := range []*host{b, a} {
		u := []string{"USD", "CNY"}[i]
		q := state.CachedQuote{Remaining: 1, Quote: proto.Quote{Kind: h.kind.Kind, KindVersion: h.kind.Version, Mode: proto.Call, Resources: *h.kind.DefaultResources, QuoteSnapshot: proto.QuoteSnapshot{ID: "q", MaxTasks: 1, ExpiresAt: time.Now().Add(time.Hour), Price: proto.ComputePrice{Unit: u}}}}
		check(t, r.State.PutQuote(t.Context(), h.info.InstanceID, "u", q), 0, "")
		p, err := r.Plan(t.Context(), req)
		if i == 0 {
			check(t, err, 0, "")
			if p.Server != "bb" {
				t.Fatal(p)
			}
		} else {
			check(t, err, 2, "price_unit")
		}
	}
	req.Route.Strategy = "priority"
	r.Config.Routing.Order = []string{"bb"}
	p, err := r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Server != "bb" || len(a.quotes)+len(b.quotes) != 0 {
		t.Fatal(p)
	}
}

func TestWaveformLocality(t *testing.T) {
	r, a, b := fixture(t)
	b.price = 0
	r.Config.Routing.Locality = config.Locality{AllowTransfer: true, MaxTransfer: 100}
	a.files = []proto.File{{Path: "sim/tsk_old/raw", Type: "dir"}}
	req := request()
	req.Task.Inputs = map[string]proto.InputRef{"raw": {File: "aa:sim/tsk_old/raw"}}
	p, err := r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Server != "aa" || p.Candidates[1].Excluded != "locality" {
		t.Fatal(p)
	}
	req.Task.Inputs = nil
	req.Task.Params = []byte(`{"live_task":"aa/tsk_old"}`)
	p, err = r.Plan(t.Context(), req)
	check(t, err, 0, "")
	if p.Server != "aa" || string(p.Candidates[0].Tasks[""].Params) != `{"live_task":"tsk_old"}` {
		t.Fatal(p)
	}
}

func TestTransferConstraint(t *testing.T) {
	r, a, b := fixture(t)
	ctx := t.Context()
	b.price = 0
	req := request()
	req.Task.Inputs = map[string]proto.InputRef{"in": {File: "aa:sim/tsk_old/out"}}
	a.files = []proto.File{{Path: "sim/tsk_old/out", SHA256: strings.Repeat("a", 64), SizeBytes: 5}}
	r.Config.Routing.Locality = config.Locality{AllowTransfer: true, MaxTransfer: 4}
	p, err := r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Server != "aa" || p.Candidates[1].Excluded != "locality" {
		t.Fatal(p)
	}
	r.Config.Routing.Locality.MaxTransfer = 5
	p, err = r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Server != "bb" || p.Candidates[1].Tasks[""].Inputs["in"].File != "out-aaaaaaaa" {
		t.Fatal(p)
	}
	a.get = func(id string) proto.Task { return proto.Task{ID: id, State: proto.Running} }
	req.Task.After = []string{"aa/tsk_old"}
	p, err = r.Plan(ctx, req)
	check(t, err, 0, "")
	if p.Server != "aa" || p.Candidates[1].Excluded != "locality" {
		t.Fatal(p)
	}
}

type dialFailure struct{ host string }

func (d dialFailure) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == d.host && req.URL.Path == "/v1/tasks" {
		req.Body.Close()
		return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestPreSendFailure(t *testing.T) {
	r, a, b := fixture(t)
	r.Transport = dialFailure{strings.TrimPrefix(r.Config.Servers[0].URL, "http://")}
	req := request()
	r.Config.Routing.Affinity.Key = "label:campaign"
	req.Task.Labels = map[string]string{"campaign": "dial"}
	_, err := r.Run(t.Context(), req)
	check(t, err, 0, "")
	if len(a.bodies) != 0 || len(b.bodies) != 1 {
		t.Fatal("wrong target")
	}
}

func TestWaitForOwner(t *testing.T) {
	r, a, _ := fixture(t)
	ctx := t.Context()
	req := request()
	req.RunID = "shared"
	req.Wait = 2 * time.Second
	sent := make(chan struct{})
	release := make(chan struct{})
	a.submit = func([]byte, int) (int, any) { close(sent); <-release; return 201, success("tsk_shared") }
	var wg sync.WaitGroup
	run := func() {
		res, err := r.Run(ctx, req)
		if err != nil || res.Handles[""] != "aa/tsk_shared" {
			t.Errorf("%v %v", res, err)
		}
	}
	wg.Go(run)
	select {
	case <-sent:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("owner did not submit")
	}
	other := req
	other.Wait = 10 * time.Millisecond
	res, err := r.Run(ctx, other)
	close(release)
	check(t, err, 4, "submitting")
	if len(res.Handles) != 0 {
		t.Fatal(res)
	}
	wg.Go(run)
	wg.Wait()
	if len(a.bodies) != 1 {
		t.Fatal("duplicate submission")
	}
}

func TestWorkflowRefresh(t *testing.T) {
	r, a, b := fixture(t)
	req := Request{Tasks: map[string]proto.TaskRequest{"a": {Kind: "sim"}}}
	a.quote = func(q proto.QuoteRequest, i int) (int, any) {
		return 201, proto.Quote{QuoteSnapshot: proto.QuoteSnapshot{ID: "q", MaxTasks: 1, Price: proto.ComputePrice{Unit: "CNY", ComputePerMin: float64(i * i)}}, StartNow: true}
	}
	a.submit = func([]byte, int) (int, any) { return reject(proto.QuoteInvalid, "") }
	b.submit = func(raw []byte, i int) (int, any) {
		var q proto.BatchTaskRequest
		if err := json.Unmarshal(raw, &q); err != nil || len(q.Tasks) != 1 {
			t.Error(string(raw))
		}
		return 201, proto.BatchTaskResponse{Tasks: map[string]proto.Task{"a": success("tsk_new")}}
	}
	res, err := r.Run(t.Context(), req)
	check(t, err, 0, "")
	if res.Placement.Server != "bb" || len(a.quotes) != 2 || len(a.bodies) != 1 {
		t.Fatal(res)
	}
}

func TestConfirmationUserChange(t *testing.T) {
	r, a, b := fixture(t)
	r.Config.Retry.ConfirmRetries = 0
	a.submit = func([]byte, int) (int, any) { return reject(proto.Internal, "") }
	req := request()
	req.RunID = "identity"
	_, err := r.Run(t.Context(), req)
	check(t, err, 5, "submit_unknown")
	a.info.User = "different"
	_, err = r.Run(t.Context(), req)
	check(t, err, 5, "identity_changed")
	if len(a.bodies) != 1 || len(b.bodies) != 0 {
		t.Fatal("identity bypassed")
	}
}

func TestExitCodes(t *testing.T) {
	check(t, outcome(proto.Task{State: proto.Succeeded, Result: &proto.Result{Verdict: proto.Fail}}), 7, "verdict_fail")
	check(t, outcome(proto.Task{State: proto.Running}), 4, "waiting")
	check(t, classify(context.DeadlineExceeded), 5, "client_error")
}
