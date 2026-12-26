package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func terminal(s proto.State) bool {
	return s == proto.Succeeded || s == proto.Failed || s == proto.Canceled
}

func outcome(t proto.Task) error {
	switch t.State {
	case proto.Succeeded:
		if t.Result != nil && t.Result.Verdict == proto.Fail {
			return fail(7, "verdict_fail", t.ID)
		}
		return nil
	case proto.Canceled:
		return fail(6, "canceled", t.ID)
	case proto.Failed:
		if t.Result != nil && t.Result.Error != nil {
			return fail(1, string(t.Result.Error.Code), t.Result.Error.Message)
		}
		return fail(1, "failed", t.ID)
	default:
		return fail(4, "waiting", t.ID)
	}
}

// Wait follows the local successor chain, including submissions made by
// another process. It is also usable for a handle without a local record.
func (r *Router) Wait(ctx context.Context, h string, timeout time.Duration) (Result, error) {
	s, id, err := pack.Handle(h)
	if err != nil {
		return Result{}, fail(2, "bad_handle", err)
	}
	return r.follow(ctx, Result{Handles: map[string]string{"": s + "/" + id}}, time.Now().Add(timeout))
}

func (r *Router) follow(ctx context.Context, res Result, end time.Time) (Result, error) {
	if res.Tasks == nil {
		res.Tasks = map[string]proto.Task{}
	}
	res.Attempts = map[string][]string{}
	res.Errors = map[string]error{}
	done := make(chan progress, len(res.Handles))
	for n, h := range res.Handles {
		// Each handle has its own long poll, all sharing the same deadline.
		p := progress{name: n, handle: h, task: res.Tasks[n]}
		go func() {
			p.err = r.followOne(ctx, &p, end)
			done <- p
		}()
	}
	for range len(res.Handles) {
		p := <-done
		res.Handles[p.name], res.Tasks[p.name], res.Attempts[p.name] = p.handle, p.task, p.attempts
		res.Errors[p.name] = p.err
		if res.RunID == "" {
			res.RunID = p.runID
		}
	}
	var result error
	for _, n := range slices.Sorted(maps.Keys(res.Errors)) {
		e := res.Errors[n]
		if Priority(ExitCode(result), ExitCode(e)) != ExitCode(result) {
			result = e
		}
	}
	return res, result
}

type progress struct {
	name, handle, runID string
	task                proto.Task
	attempts            []string
	err                 error
}

func (r *Router) followOne(ctx context.Context, p *progress, end time.Time) error {
	for {
		h := p.handle
		if !slices.Contains(p.attempts, h) {
			p.attempts = append(p.attempts, h)
		}
		tr, err := r.State.Tracked(ctx, h)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return classify(err)
		}
		if tr.SupersededBy != "" {
			p.handle, p.task = tr.SupersededBy, proto.Task{}
			continue
		}
		var v record
		if err == nil {
			if err = json.Unmarshal(tr.SpecJSON, &v); err != nil {
				return classify(err)
			}
			p.runID = tr.RunID
		}
		if p.task.ID == "" || !terminal(p.task.State) && time.Now().Before(end) {
			next, err := r.read(ctx, h, v, end)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(end) {
					return fail(4, "waiting", h)
				}
				return classify(err)
			}
			p.task = next
		}
		t := p.task
		if !time.Now().Before(end) {
			return outcome(t)
		}
		if !terminal(t.State) {
			if err = pause(ctx, min(time.Until(end), 25*time.Millisecond)); err != nil {
				return classify(err)
			}
			continue
		}
		if !retryable(v, t) {
			return outcome(t)
		}
		next, err := r.retryFailed(ctx, v, t, end)
		if err != nil {
			if ExitCode(err) == 5 || ExitCode(err) == 4 {
				return classify(err)
			}
			if t.Result.Error.Code == proto.UpstreamFailed {
				return fail(1, "upstream_failed", err)
			}
			return fail(1, "retry_stopped", err)
		}
		if next == "" {
			return outcome(t)
		}
		p.handle, p.task = next, proto.Task{}
	}
}

func retryable(v record, t proto.Task) bool {
	return v.Handle != "" && v.Attempt < v.MaxAttempts && t.State == proto.Failed && t.Result != nil && t.Result.Error != nil &&
		(t.Result.Error.Retryable || t.Result.Error.Code == proto.UpstreamFailed)
}

// CanRetry checks a wait --any snapshot without submitting a successor.
func (r *Router) CanRetry(ctx context.Context, res Result) bool {
	h, t := res.Handles[""], res.Tasks[""]
	if res.RunID == "" || t.State != proto.Failed {
		return false
	}
	tr, err := r.State.Tracked(ctx, h)
	var v record
	if err != nil || json.Unmarshal(tr.SpecJSON, &v) != nil || !retryable(v, t) {
		return false
	}
	g := graph{r, map[string]record{h: v}, map[string]proto.Task{h: t}}
	root, err := g.root(ctx, h)
	if err != nil {
		return false
	}
	rv, rt, err := g.lookup(ctx, root)
	if err != nil || !retryable(rv, rt) || !rt.Result.Error.Retryable {
		return false
	}
	req, prev, err := g.chain(ctx, root)
	if err != nil {
		return false
	}
	j, err := r.resolve(req, prev)
	if err != nil {
		return false
	}
	defer j.close()
	_, ready, err := r.candidates(ctx, j)
	return err == nil && len(ready) > 0
}

// TaskExitCode classifies a task without triggering a retry.
func TaskExitCode(t proto.Task) int { return ExitCode(outcome(t)) }

// Priority combines two command or task codes according to client §6.4.
func Priority(a, b int) int {
	order := [...]int{2, 3, 5, 4, 1, 6, 7, 0}
	for _, code := range order {
		if a == code || b == code {
			return code
		}
	}
	return 5
}

func (r *Router) read(ctx context.Context, h string, v record, end time.Time) (proto.Task, error) {
	server, id, err := pack.Handle(h)
	if err != nil {
		return proto.Task{}, err
	}
	if time.Now().Before(end) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end)
		defer cancel()
	}
	c, i, err := r.identify(ctx, server)
	if err != nil {
		return proto.Task{}, err
	}
	if v.Handle != "" && (v.Instance != i.InstanceID || v.User != i.User) {
		return proto.Task{}, fail(5, "identity_changed", server)
	}
	wait := max(int64(0), int64(time.Until(end)/time.Second))
	if i.Limits.MaxWaitS > 0 {
		wait = min(wait, i.Limits.MaxWaitS)
	}
	return c.GetTask(ctx, proto.GetTaskRequest{ID: id, WaitS: wait})
}

type graph struct {
	*Router
	records map[string]record
	tasks   map[string]proto.Task
}

func (g *graph) lookup(ctx context.Context, h string) (record, proto.Task, error) {
	if v, ok := g.records[h]; ok {
		return v, g.tasks[h], nil
	}
	tr, err := g.State.Tracked(ctx, h)
	if err != nil || tr.SupersededBy != "" {
		return record{}, proto.Task{}, fail(1, "upstream_failed", "missing or superseded dependency "+h)
	}
	var v record
	if err = json.Unmarshal(tr.SpecJSON, &v); err != nil {
		return v, proto.Task{}, err
	}
	t, err := g.read(ctx, h, v, time.Time{})
	if err != nil {
		return v, t, err
	}
	g.records[h], g.tasks[h] = v, t
	return v, t, nil
}

// Every failed dependency must converge on one locally known root.
func (g *graph) root(ctx context.Context, h string) (string, error) {
	v, t, err := g.lookup(ctx, h)
	if err != nil {
		return "", err
	}
	if t.State == proto.Succeeded {
		return "", nil
	}
	if t.State != proto.Failed || t.Result == nil || t.Result.Error == nil {
		return "", fail(1, "upstream_failed", h)
	}
	if t.Result.Error.Code != proto.UpstreamFailed {
		if !t.Result.Error.Retryable {
			return "", fail(1, "not_retryable", h)
		}
		return h, nil
	}
	root := ""
	for _, dep := range v.Task.After {
		candidate, err := g.root(ctx, dep)
		if err != nil {
			return "", err
		}
		if candidate == "" {
			continue
		}
		if root != "" && root != candidate {
			return "", fail(1, "upstream_failed", "multiple failed roots")
		}
		root = candidate
	}
	if root == "" {
		return "", fail(1, "upstream_failed", "missing root")
	}
	return root, nil
}

func (r *Router) retryFailed(ctx context.Context, v record, t proto.Task, end time.Time) (string, error) {
	g := graph{r, map[string]record{v.Handle: v}, map[string]proto.Task{v.Handle: t}}
	root, err := g.root(ctx, v.Handle)
	if err != nil {
		if tr, e := r.State.Tracked(ctx, v.Handle); e == nil && tr.SupersededBy != "" {
			return tr.SupersededBy, nil
		}
		return "", err
	}
	a, err := r.acquire(ctx, root, true, end)
	if err != nil {
		return "", err
	}
	defer a.release()
	if a.retry.NewHandle == "" {
		var req Request
		var prev map[string]record
		if a.retry.RequestID == "" {
			g.Router = a.Router
			req, prev, err = g.chain(ctx, root)
			if err != nil {
				return "", err
			}
		}
		req.LimitCallWait = r.LimitCallWait
		req.Wait = time.Until(end)
		if _, err = a.submit(ctx, req, prev); err != nil {
			return "", classify(err)
		}
	}
	tr, err := r.State.Tracked(ctx, v.Handle)
	return tr.SupersededBy, err
}

func (g *graph) chain(ctx context.Context, root string) (Request, map[string]record, error) {
	first := g.records[root]
	req := Request{Route: first.Route, NoRefRewrite: first.NoRewrite}
	handles := []string{root}
	for i := 0; i < len(handles); i++ {
		children, err := g.State.Children(ctx, handles[i])
		if err != nil {
			return req, nil, err
		}
		for _, child := range children {
			if slices.Contains(handles, child) {
				continue
			}
			_, t, err := g.lookup(ctx, child)
			if err != nil {
				return req, nil, err
			}
			if t.State != proto.Failed || t.Result == nil || t.Result.Error == nil || t.Result.Error.Code != proto.UpstreamFailed {
				return req, nil, fail(1, "upstream_failed", "incomplete chain: "+child)
			}
			h, err := g.root(ctx, child)
			if err != nil {
				return req, nil, err
			}
			if h != root {
				return req, nil, fail(1, "upstream_failed", "ambiguous root")
			}
			handles = append(handles, child)
		}
	}
	names := map[string]string{}
	if len(handles) > 1 {
		req.Extensions = first.BatchExtensions
		req.Tasks = map[string]proto.TaskRequest{}
		for i, h := range handles {
			names[h] = fmt.Sprintf("task%d", i)
		}
	}
	prev := map[string]record{}
	for _, h := range handles {
		v := g.records[h]
		if v.Attempt >= v.MaxAttempts {
			return req, nil, fail(1, "max_attempts", h)
		}
		inputs, err := g.State.Inputs(ctx, v.RunID, h)
		if err != nil {
			return req, nil, err
		}
		if len(inputs) != len(v.Task.Inputs) {
			return req, nil, fail(1, "input_missing", h)
		}
		v.Expected = map[string]state.Input{}
		for _, in := range inputs {
			if in.Kind != "after_future" && len(in.SHA256) != 64 {
				return req, nil, fail(1, "input_missing", "missing sha256: "+in.Source)
			}
			v.Expected[in.Name] = in
		}
		t := v.Task
		t.Extensions = v.Extensions
		for i, dep := range t.After {
			if name, ok := names[dep]; ok {
				t.After[i] = "@" + name
			}
		}
		for k, in := range t.Inputs {
			ref, _ := pack.Parse(in.File)
			if name, ok := names[ref.Server+"/"+ref.TaskID]; ok && ref.TaskID != "" {
				in.File = "@" + name + "/" + strings.SplitN(ref.Path, "/", 3)[2]
				t.Inputs[k] = in
			}
		}
		name := names[h]
		prev[name] = v
		if req.Tasks != nil {
			req.Tasks[name] = t
		} else {
			req.Task = t
		}
	}
	return req, prev, nil
}
