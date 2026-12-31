package router

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func TestFirstSubmit(t *testing.T) {
	for _, code := range []proto.ErrorCode{proto.Unsupported, proto.Busy, proto.StorageFull, proto.BadRequest, proto.Unauthorized, proto.NotFound, proto.Conflict, proto.QuoteInvalid} {
		t.Run(string(code), func(t *testing.T) {
			r, a, b := fixture(t)
			a.submit = func(_ []byte, i int) (int, any) {
				if i > 1 {
					return 201, success("tsk_ok")
				}
				if code == proto.Conflict {
					return reject(code, proto.UpstreamTerminal)
				}
				return reject(code, "")
			}
			_, err := r.Run(t.Context(), request())
			switch code {
			case proto.Unsupported, proto.Busy, proto.StorageFull:
				check(t, err, 0, "")
				if len(b.bodies) != 1 {
					t.Fatal("no fallback")
				}
				x, _ := proto.SubmissionID(a.bodies[0])
				y, _ := proto.SubmissionID(b.bodies[0])
				if x == y {
					t.Fatal("same id")
				}
				return
			case proto.BadRequest:
				check(t, err, 2, "bad_request")
			case proto.QuoteInvalid:
				check(t, err, 0, "")
				if len(a.quotes) != 2 {
					t.Fatal("quote not refreshed")
				}
			default:
				check(t, err, 5, "")
			}
			if len(b.bodies) != 0 {
				t.Fatal("unsafe fallback")
			}
		})
	}
}

func TestConfirmation(t *testing.T) {
	for _, reason := range []proto.ConflictReason{"", proto.IdempotencyDeleted, proto.IdempotencyPayloadMismatch} {
		t.Run("confirm"+string(reason), func(t *testing.T) {
			r, a, b := fixture(t)
			req := request()
			req.RunID = "run_confirm"
			a.submit = func(raw []byte, i int) (int, any) {
				if i == 1 {
					return reject(proto.Internal, "")
				}
				if !bytes.Equal(raw, a.bodies[0]) {
					t.Error("changed body")
				}
				if reason != "" {
					return reject(proto.Conflict, reason)
				}
				if i <= 3 {
					return reject(proto.Busy, "")
				}
				return 200, success("tsk_recovered")
			}
			_, err := r.Run(t.Context(), req)
			if reason != "" {
				check(t, err, 5, string(reason))
				_, err = r.Run(t.Context(), req)
				check(t, err, 5, string(reason))
				if len(a.bodies) != 2 {
					t.Fatal("retried terminal confirmation")
				}
			} else {
				check(t, err, 5, "submit_unknown")
				res, err := r.Run(t.Context(), Request{RunID: req.RunID})
				check(t, err, 0, "")
				if len(a.bodies) != 4 || res.Handles[""] != "aa/tsk_recovered" || len(a.quotes) != 1 {
					t.Fatal(res)
				}
			}
			if len(b.bodies) > 0 {
				t.Fatal("unsafe fallback")
			}
		})
	}
}

func TestLease(t *testing.T) {
	r, a, b := fixture(t)
	ctx := t.Context()
	req := request()
	req.RunID = "owned"
	x, err := r.State.AcquireRun(ctx, state.Run{RunID: req.RunID}, "other", time.Hour)
	check(t, err, 0, "")
	res, err := r.Run(ctx, req)
	check(t, err, 4, "submitting")
	if len(res.Handles) > 0 || len(a.quotes) > 0 {
		t.Fatal(res)
	}
	x.Submission = state.Submission{Lease: x.Lease, ServerName: "aa", InstanceID: "aa", UserName: "u", RequestID: "stale", Endpoint: "tasks", BodyJSON: json.RawMessage(`{"request_id":"stale"}`), FirstSentAt: time.Now().Add(-23 * time.Hour)}
	check(t, r.State.SaveRun(ctx, x), 0, "")
	check(t, r.State.Release(ctx, x.RunID, x.Lease, false), 0, "")
	_, err = r.Run(ctx, req)
	check(t, err, 5, "idempotency_expired")
	if len(a.bodies)+len(b.bodies) != 0 {
		t.Fatal("expired submission sent")
	}
}

func TestTakeover(t *testing.T) {
	r, a, b := fixture(t)
	ctx := t.Context()
	r.LeaseTTL = 200 * time.Millisecond
	req := request()
	req.RunID = "takeover"
	a.submit = func(raw []byte, i int) (int, any) {
		if i == 1 {
			time.Sleep(230 * time.Millisecond)
		}
		return 201, success("tsk_same")
	}
	_, err := r.Run(ctx, req)
	check(t, err, 5, "lease_lost")
	r.LeaseTTL = time.Minute
	res, err := r.Run(ctx, req)
	check(t, err, 0, "")
	if len(a.bodies) != 2 || !bytes.Equal(a.bodies[0], a.bodies[1]) || len(b.bodies) > 0 || res.Handles[""] != "aa/tsk_same" {
		t.Fatal(res)
	}
}

func failed(id string) proto.Task {
	e := &proto.TaskError{Code: proto.SystemError, Retryable: true}
	if id == "tsk_child" {
		e.Code = proto.UpstreamFailed
		e.Retryable = false
	}
	return proto.Task{ID: id, Version: 3, State: proto.Failed, Result: &proto.Result{Error: e}}
}

func TestRetry(t *testing.T) {
	for _, mode := range []string{"switch", "alias", "changed", "parent", "campaign", "version", "missing_digest"} {
		t.Run(mode, func(t *testing.T) {
			r, a, b := fixture(t)
			ctx := t.Context()
			req := request()
			file := filepath.Join(t.TempDir(), "in")
			check(t, os.WriteFile(file, []byte("data"), 0600), 0, "")
			req.Task.Inputs = map[string]proto.InputRef{"in": {File: file}}
			switch mode {
			case "alias":
				b.info.InstanceID = a.info.InstanceID
			case "parent":
				req.Task.Parent = new("aa/tsk_parent")
			case "campaign":
				r.Config.Routing.Affinity.Key = "label:campaign"
				req.Task.Labels = map[string]string{"campaign": "same"}
			case "missing_digest":
				req.Task.Inputs["in"] = proto.InputRef{File: "aa:sim/tsk_old/out"}
				a.files = []proto.File{{Path: "sim/tsk_old/out"}}
			}
			a.submit = func([]byte, int) (int, any) { return 201, failed("tsk_root") }
			res, err := r.Run(ctx, req)
			check(t, err, 1, "")
			a.get = failed
			r.Config.Rules = []config.Rule{{Defaults: config.Defaults{Params: map[string]any{"new": true}, Labels: map[string]string{"extra": "new"}}}}
			if mode == "changed" {
				check(t, os.WriteFile(file, []byte("diff"), 0600), 0, "")
			}
			if mode == "version" {
				b.kind.Version = new("2")
			}
			if r.CanRetry(ctx, res) != (mode == "switch") {
				t.Fatal("wrong --any retry eligibility")
			}
			res, err = r.Wait(ctx, res.Handles[""], 2*time.Second)
			if mode == "switch" {
				check(t, err, 0, "")
				if len(b.bodies) == 1 && (bytes.Contains(b.bodies[0], []byte("extra")) || bytes.Contains(b.bodies[0], []byte(`"new"`))) {
					t.Fatal(string(b.bodies[0]))
				}
				for h, want := range map[string]string{"aa/tsk_root": "aa", "bb/tsk_bb": "bb"} {
					p, e := r.Explain(ctx, h)
					if e != nil || p.Server != want || len(p.Candidates) != 2 || p.Resources.CPU == 0 {
						t.Fatal(h, p, e)
					}
				}
				if len(res.Attempts[""]) != 2 || len(b.bodies) != 1 || res.Handles[""] != "bb/tsk_bb" {
					t.Fatal(res)
				}
			} else {
				check(t, err, 1, "retry_stopped")
				if len(b.bodies) > 0 {
					t.Fatal("unsafe retry")
				}
			}
		})
	}
}

func TestChain(t *testing.T) {
	r, a, b := fixture(t)
	ctx := t.Context()
	req := Request{Tasks: map[string]proto.TaskRequest{"root": {Kind: "sim"}, "child": {Kind: "sim", After: []string{"root"}, Inputs: map[string]proto.InputRef{"x": {File: "@root/out"}}}}}
	a.submit = func([]byte, int) (int, any) {
		return 201, proto.BatchTaskResponse{Tasks: map[string]proto.Task{"root": failed("tsk_root"), "child": failed("tsk_child")}}
	}
	a.get = failed
	b.submit = func(raw []byte, i int) (int, any) {
		var q proto.BatchTaskRequest
		if err := proto.DecodeRequest(raw, &q); err != nil || len(q.Tasks) != 2 || bytes.Contains(raw, []byte("new_default")) || q.Tasks["task1"].Inputs["x"].File != "@task0/out" || q.Tasks["task1"].After[0] != "@task0" {
			t.Errorf("chain %s: %v", raw, err)
		}
		time.Sleep(30 * time.Millisecond)
		return 201, proto.BatchTaskResponse{Tasks: map[string]proto.Task{"task0": success("tsk_new"), "task1": success("tsk_next")}}
	}
	res, err := r.Run(ctx, req)
	check(t, err, 1, "")
	r.Config.Rules = []config.Rule{{Defaults: config.Defaults{Params: map[string]any{"new_default": true}}}}
	var wg sync.WaitGroup
	for _, h := range res.Handles {
		wg.Go(func() {
			got, err := r.Wait(ctx, h, 3*time.Second)
			if err != nil || len(got.Attempts[""]) != 2 {
				t.Errorf("%s: %v %v", h, got, err)
			}
		})
	}
	wg.Wait()
	if len(b.bodies) != 1 {
		t.Fatal(len(b.bodies))
	}
	lease, err := r.State.GetRetry(ctx, "aa/tsk_root")
	check(t, err, 0, "")
	if lease.NewHandle != "bb/tsk_new" {
		t.Fatal(lease)
	}
}

func TestRetryConfirmation(t *testing.T) {
	r, a, b := fixture(t)
	ctx := t.Context()
	r.Config.Retry = config.Retry{MaxAttempts: 2, SwitchServer: true}
	a.submit = func([]byte, int) (int, any) { return 201, failed("tsk_root") }
	a.get = failed
	b.submit = func(raw []byte, i int) (int, any) {
		if i == 1 {
			return reject(proto.Internal, "")
		}
		if !bytes.Equal(raw, b.bodies[0]) {
			t.Error("changed confirmation")
		}
		return 200, success("tsk_next")
	}
	req := request()
	req.Wait = time.Second
	res, err := r.Run(ctx, req)
	check(t, err, 5, "submit_unknown")
	res, err = r.Wait(ctx, res.Handles[""], time.Second)
	check(t, err, 0, "")
	if res.Handles[""] != "bb/tsk_next" || len(b.bodies) != 2 {
		t.Fatal(res)
	}
}

func TestWorkflowSharedDeadline(t *testing.T) {
	r, a, b := fixture(t)
	req := Request{Wait: 500 * time.Millisecond, Tasks: map[string]proto.TaskRequest{"a": {Kind: "sim"}, "z": {Kind: "sim", Params: json.RawMessage("null"), Extensions: proto.Extensions{"x-tag": json.RawMessage("42")}}}}
	running := func(id string) proto.Task { return proto.Task{ID: id, State: proto.Running} }
	a.submit = func([]byte, int) (int, any) {
		return 201, proto.BatchTaskResponse{Tasks: map[string]proto.Task{"a": running("tsk_slow"), "z": running("tsk_fast")}}
	}
	a.get = func(id string) proto.Task {
		if id == "tsk_slow" {
			return running(id)
		}
		return failed(id)
	}
	b.submit = func(raw []byte, _ int) (int, any) {
		var q proto.TaskRequest
		if err := proto.DecodeRequest(raw, &q); err != nil || string(q.Params) != "null" || string(q.Extensions["x-tag"]) != "42" {
			t.Errorf("%s: %v", raw, err)
		}
		return 201, success("tsk_next")
	}
	res, err := r.Run(t.Context(), req)
	check(t, err, 4, "waiting")
	if res.Tasks["a"].State != proto.Running || res.Tasks["z"].State != proto.Succeeded || res.Handles["z"] != "bb/tsk_next" || len(res.Attempts["z"]) != 2 {
		t.Fatal(res)
	}
}

func TestCallRemainingBudget(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		r, a, b := fixture(t)
		req := request()
		req.Task.Mode = proto.Call
		req.LimitCallWait = true
		req.Wait = 10 * time.Second
		a.submit = func([]byte, int) (int, any) {
			if unknown {
				return 500, proto.ErrorResponse{Error: proto.RequestError{Code: proto.Internal}}
			}
			return 200, failed("tsk_root")
		}
		_, err := r.Run(t.Context(), req)
		if unknown {
			check(t, err, 5, "submit_unknown")
		} else {
			check(t, err, 1, "retry_stopped")
		}
		if len(a.bodies) != 1 || len(b.bodies) != 0 {
			t.Fatal(len(a.bodies), len(b.bodies))
		}
	}
}

func TestCallManualConfirmationEqualBudget(t *testing.T) {
	r, a, b := fixture(t)
	r.Config.MCP.MaxWait = config.Duration(10 * time.Second)
	req := request()
	req.Task.Mode = proto.Call
	req.RunID = "run_equal"
	req.LimitCallWait = true
	req.Wait = time.Duration(r.Config.MCP.MaxWait)
	a.submit = func(_ []byte, i int) (int, any) {
		if i == 1 {
			return reject(proto.Internal, "")
		}
		return 200, success("tsk_recovered")
	}
	_, err := r.Run(t.Context(), req)
	check(t, err, 5, "submit_unknown")
	res, err := r.Run(t.Context(), req)
	check(t, err, 0, "")
	if res.Handles[""] != "aa/tsk_recovered" || len(a.bodies) != 2 || !bytes.Equal(a.bodies[0], a.bodies[1]) || len(b.bodies) != 0 {
		t.Fatal(res)
	}
}
