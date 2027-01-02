package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
)

// Keep source references separate from the exact wire body. The former
// are needed for digest checks and the latter must never be rebuilt.
type record struct {
	SpreadName string `json:",omitempty"`
	// The original placement is shared in runs. Successors keep their own decision.
	RetryPlacement *Placement `json:",omitempty"`
	Task           proto.TaskRequest
	// encoding/json skips the inline x-* fields when restoring Task.
	Extensions                            proto.Extensions
	BatchExtensions                       proto.Extensions `json:",omitempty"`
	RunID, Server, Instance, User, Handle string
	Route                                 config.Overrides
	NoRewrite, Switch                     bool
	Attempt, MaxAttempts                  int
	Affinity                              string
	TTL                                   config.Duration
	Inputs                                []state.Input
	Expected                              map[string]state.Input `json:"-"`
	Version                               int64
}

type metadata struct {
	spread    *frozenSpread
	Records   map[string]record
	Root      string
	Placement Placement
	Confirm   int
}

func (a *claim) prepare(ctx context.Context, j *job, c *Candidate, p Placement) (metadata, error) {
	m := metadata{Placement: p, Root: j.names[0], Records: map[string]record{}, Confirm: j.settings[j.names[0]].Retry.ConfirmRetries}
	s := state.Submission{Lease: a.lease, Endpoint: "tasks", ServerName: c.Server, InstanceID: c.info.InstanceID, UserName: c.info.User}
	var body any = c.Tasks[""]
	if j.req.Tasks != nil {
		s.Endpoint = "tasks_batch"
		body = proto.BatchTaskRequest{Tasks: c.Tasks, Extensions: j.req.Extensions}
	}
	var err error
	s.BodyJSON, err = json.Marshal(body)
	if err != nil {
		return m, err
	}
	a.records(j, c, &m)
	if a.retry != nil && a.LimitCallWait {
		budget := Request{LimitCallWait: true, Wait: time.Until(a.deadline)}
		if err := budget.checkBudget(m.Records[m.Root].Task); err != nil {
			return m, err
		}
	}
	return m, a.save(ctx, s, m)
}

func (a *claim) send(ctx context.Context, client *api.Client) (map[string]proto.Task, int, error) {
	if err := a.check(ctx); err != nil {
		return nil, 0, err
	}
	s := a.submission()
	if s.Endpoint == "tasks_batch" {
		b, err := client.SendBatch(ctx, s.BodyJSON)
		return b.Tasks, 0, err
	}
	t, status, err := client.SendTaskStatus(ctx, s.BodyJSON)
	return map[string]proto.Task{"": t}, status, err
}

// Confirmation never enters placement or withdrawal, including on a
// rejection that would have allowed failover on the first exchange.
func (a *claim) confirm(ctx context.Context, m metadata, manual bool) (Result, error) {
	s := a.submission()
	task := m.Records[m.Root].Task
	if a.LimitCallWait && task.Mode == proto.Call {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, a.deadline)
		defer cancel()
	}
	res := Result{RunID: a.id, Placement: m.Placement}
	count := m.Confirm
	if manual {
		count++
	}
	var last error = errors.New("submission not confirmed")
	for i := 0; i < count; i++ {
		if i > 0 || !manual {
			if err := pause(ctx, 50*time.Millisecond); err != nil {
				break
			}
		}
		if err := a.check(ctx); err != nil {
			return res, err
		}
		client, info, err := a.identify(ctx, s.ServerName)
		if errors.Is(err, state.ErrInstanceChanged) || err == nil && (info.InstanceID != s.InstanceID || info.User != s.UserName) {
			return res, fail(5, "identity_changed", s.ServerName)
		}
		if err == nil && (i > 0 || !manual) {
			budget := Request{LimitCallWait: a.LimitCallWait, Wait: time.Until(a.deadline)}
			if e := budget.checkBudget(task); e != nil {
				return res, fail(5, "submit_unknown", e)
			}
		}
		if err == nil {
			var tasks map[string]proto.Task
			tasks, _, err = a.send(ctx, client)
			if err == nil {
				return a.finish(ctx, m, tasks)
			}
		}
		if e := a.check(ctx); e != nil {
			return res, e
		}
		last = err
		var ae *api.APIError
		if errors.As(err, &ae) && ae.StatusCode != 500 && ae.StatusCode != 503 {
			d := ae.ErrorResponse.Error
			code := string(d.Code)
			if d.Reason != "" {
				code = string(d.Reason)
			}
			s.Status = "blocked:" + code
			if saveErr := a.save(ctx, s, m); saveErr != nil {
				return res, saveErr
			}
			return res, fail(5, code, err)
		}
	}
	return res, fail(5, "submit_unknown", last)
}

func queued(t proto.Task) bool {
	return t.State == proto.Queued && t.StartedAt == nil && t.Version == 1
}

func (a *claim) withdraw(ctx context.Context, c *Candidate, grace time.Duration, t proto.Task) (proto.Task, bool) {
	end := time.Now().Add(grace)
	for time.Now().Before(end) {
		left := time.Until(minTime(end, a.deadline))
		if left <= 0 {
			return t, false
		}
		seconds := int64(left / time.Second)
		if maxWait := c.info.Limits.MaxWaitS; maxWait > 0 {
			seconds = min(seconds, maxWait)
		}
		poll, cancel := context.WithDeadline(ctx, minTime(end, a.deadline))
		next, err := c.client.GetTask(poll, proto.GetTaskRequest{ID: t.ID, WaitS: seconds, Until: "started"})
		cancel()
		if err != nil || next.ID != t.ID {
			return t, false
		}
		t = next
		if !queued(t) {
			return t, false
		}
		if err = pause(ctx, min(time.Until(end), time.Until(a.deadline), 25*time.Millisecond)); err != nil {
			return t, false
		}
	}
	if !time.Now().Before(a.deadline) {
		return t, false
	}
	checkCtx, checkCancel := context.WithDeadline(ctx, a.deadline)
	usage, usageErr := c.client.Usage(checkCtx, proto.UsageRequest{})
	checkCancel()
	if usageErr == nil && usage.Budget != nil && !usage.Budget.CanSubmit {
		return t, false
	}
	cancelCtx, cancel := context.WithDeadline(ctx, a.deadline)
	defer cancel()
	canceled, status, err := c.client.CancelTaskStatus(cancelCtx, proto.CancelTaskRequest{ID: t.ID, IfVersion: new(int64(1))})
	if err != nil || status != 200 || canceled.ID != t.ID {
		return t, false
	}
	return canceled, canceled.State == proto.Canceled && canceled.StartedAt == nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (req Request) checkBudget(t proto.TaskRequest) error {
	if req.LimitCallWait && t.Mode == proto.Call && (req.Wait <= 0 || int64(req.Wait/time.Second) < t.Resources.MaxRuntimeS) {
		return fail(2, "invalid_request", "increase wait_s and mcp.max_wait to cover max_runtime_s or use batch mode")
	}
	return nil
}

func (a *claim) submit(ctx context.Context, req Request, prev map[string]record) (Result, error) {
	res := Result{RunID: a.id}
	if err := a.check(ctx); err != nil {
		return res, err
	}
	if code, blocked := strings.CutPrefix(a.submission().Status, "blocked:"); blocked {
		return res, fail(5, code, "confirmation stopped; verify the original submission")
	}
	if a.submission().RequestID != "" {
		m, err := a.load(ctx)
		if err != nil {
			return res, err
		}
		if err := req.checkBudget(m.Records[m.Root].Task); err != nil {
			return res, err
		}
		return a.confirm(ctx, m, true)
	}
	j, err := a.resolve(req, prev)
	if err != nil {
		return res, fail(2, "bad_request", err)
	}
	defer j.close()
	if req.Route.Spread {
		return a.startSpread(ctx, j)
	}
	if err := req.checkBudget(j.tasks[""]); err != nil {
		return res, err
	}
	if req.LimitCallWait && j.tasks[""].Mode == proto.Call {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, a.deadline)
		defer cancel()
	}
	p, order, err := a.place(ctx, j)
	res.Placement = p
	if e := a.check(ctx); e != nil {
		return res, e
	}
	if err != nil {
		return res, err
	}
	refreshed := map[string]bool{}
	uploaded := map[string]bool{}
	for {
		// The price-sorted head remains eligible for a final queued
		// submission after all immediate starts have been withdrawn.
		c := order[0]
		immediate := false
		if p.Strategy != "priority" {
			for _, v := range order {
				if v.StartNow && v.Tried == "" {
					c = v
					immediate = true
					break
				}
			}
		}
		p.selectServer(c)
		res.Placement = p
		if err = a.check(ctx); err != nil {
			return res, err
		}
		if len(uploaded) > 0 {
			req.Wait = time.Until(a.deadline)
		}
		if err := req.checkBudget(c.Tasks[""]); err != nil {
			return res, err
		}
		if !uploaded[c.Server] {
			if err = c.Uploads.Upload(ctx, c.client, a.State, c.info); err != nil {
				return res, err
			}
			uploaded[c.Server] = true
		}
		var fresh map[string]state.Affinity
		targets := map[string]state.Affinity{}
		for _, e := range j.settings {
			if key := affinity(e); key != "" {
				targets[key] = state.Affinity{ServerName: c.Server, InstanceID: c.info.InstanceID, ExpiresAt: time.Now().Add(time.Duration(e.Routing.Affinity.TTL))}
			}
		}
		if len(targets) > 0 {
			fresh, err = a.State.ReserveAffinities(ctx, targets)
			if errors.Is(err, state.ErrAffinityConflict) {
				c.exclude("affinity", err)
				order, err = rank(&p, j.route)
				if err != nil {
					return res, err
				}
				continue
			}
			if err != nil {
				return res, err
			}
		}
		refreshHere := false
		m, err := a.prepare(ctx, j, c, p)
		if err != nil {
			if len(fresh) > 0 && a.check(context.WithoutCancel(ctx)) == nil {
				err = errors.Join(err, a.State.ReleaseAffinities(context.WithoutCancel(ctx), fresh))
			}
			return res, err
		}
		tasks, status, err := a.send(ctx, c.client)
		if api.IsUnknownSubmit(err) && ctx.Err() != nil {
			return res, fail(5, "submit_unknown", err)
		}
		if e := a.check(ctx); e != nil {
			return res, e
		}
		if api.IsUnknownSubmit(err) {
			return a.confirm(ctx, m, false)
		}
		if err == nil {
			t := tasks[""]
			if immediate && len(targets) == 0 && status == 201 && req.Tasks == nil && c.Tasks[""].Mode == proto.Batch && queued(t) && time.Now().Before(a.deadline) {
				var withdrawn bool
				tasks[""], withdrawn = a.withdraw(ctx, c, time.Duration(j.route.StartGrace), t)
				if withdrawn {
					c.Tried = "queued_withdrawn"
				} else {
					return a.finish(ctx, m, tasks)
				}
			} else {
				return a.finish(ctx, m, tasks)
			}
		} else {
			// Clear the replayable body before letting a different server win.
			if e := a.save(ctx, state.Submission{Lease: a.lease}, metadata{}); e != nil {
				return res, e
			}
			if len(fresh) > 0 {
				if e := a.State.ReleaseAffinities(ctx, fresh); e != nil {
					return res, e
				}
			}
			var ae *api.APIError
			if !errors.As(err, &ae) || ae.StatusCode == 422 || ae.StatusCode == 503 || ae.StatusCode == 507 {
				c.Tried = "rejected"
				c.exclude("unreachable", err)
				if ae != nil {
					switch ae.StatusCode {
					case 422:
						c.Excluded = "no_quote"
					case 503:
						c.Excluded = "over_limit"
						if reason, ok := draining(err); ok {
							c.exclude("draining", reason)
						}
					case 507:
						c.Excluded = "storage"
					}
				}
			} else if ae.ErrorResponse.Error.Code == proto.QuoteInvalid && !refreshed[c.Server] {
				refreshed[c.Server] = true
				if t := c.Tasks[""]; t.Mode == proto.Call {
					if err = a.State.DiscardQuote(ctx, c.info.InstanceID, c.info.User, t.Quote); err != nil {
						return res, err
					}
					t.Quote = ""
					c.PriceUnit, c.ComputePerMin = "", 0
					c.Tasks[""] = t
				} else {
					a.quote(ctx, j, c)
				}
				refreshHere = req.Tasks == nil && c.Excluded == ""
			} else {
				return res, err
			}
		}
		order, err = rank(&p, j.route)
		if refreshHere {
			order = []*Candidate{c}
		}
		if err != nil {
			return res, err
		}
	}
}

func (a *claim) finish(ctx context.Context, m metadata, tasks map[string]proto.Task) (Result, error) {
	res := Result{RunID: a.id, Placement: m.Placement, Tasks: tasks, Handles: map[string]string{}, Attempts: map[string][]string{}}
	if err := a.check(ctx); err != nil {
		return res, err
	}
	s := a.submission()
	for n := range m.Records {
		t := tasks[n]
		if t.ID == "" {
			return res, errors.New("missing task id")
		}
		res.Handles[n] = s.ServerName + "/" + t.ID
		res.Attempts[n] = []string{res.Handles[n]}
	}
	for _, c := range res.Placement.Candidates {
		if c.Server == s.ServerName {
			c.Tried = "accepted"
			if t, ok := tasks[""]; ok {
				c.Tried = string(t.State)
				if t.Quote.Price.Unit != "" {
					c.PriceUnit, c.ComputePerMin = t.Quote.Price.Unit, t.Quote.Price.ComputePerMin
				}
			}
			c.pinned = res.Placement.PinnedBy
			res.Placement.selectServer(c)
		}
	}
	var tracked []state.Tracked
	aff := map[string]state.Affinity{}
	for n, v := range m.Records {
		h := res.Handles[n]
		tr := state.Tracked{Handle: h, RunID: v.RunID, Previous: v.Handle, Inputs: v.Inputs}
		if a.retry != nil {
			v.RetryPlacement = &res.Placement
		}
		v.Handle = h
		v.Version = tasks[n].Version
		for i, dep := range v.Task.After {
			if name, ok := strings.CutPrefix(dep, "@"); ok {
				dep = res.Handles[name]
			} else {
				server, id, _ := pack.Handle(dep)
				dep = server + "/" + id
			}
			v.Task.After[i] = dep
		}
		tr.After = v.Task.After
		for i, input := range v.Inputs {
			input.RootHandle = h
			ref, err := pack.Parse(input.Source)
			if err == nil && input.Kind == "data" && ref.Server == s.ServerName {
				if err = a.State.UseUpload(ctx, s.InstanceID, s.UserName, ref.Path, input.SHA256); err != nil {
					return res, err
				}
			}
			if err == nil && ref.Name != "" {
				input.Source = fmt.Sprintf("%s:%s/%s/%s", s.ServerName, m.Records[ref.Name].Task.Kind, tasks[ref.Name].ID, ref.Path)
				in := v.Task.Inputs[input.Name]
				in.File = input.Source
				v.Task.Inputs[input.Name] = in
			}
			v.Inputs[i] = input
		}
		if v.Affinity != "" {
			aff[v.Affinity] = state.Affinity{ServerName: s.ServerName, InstanceID: s.InstanceID, ExpiresAt: time.Now().Add(time.Duration(v.TTL))}
		}
		var err error
		tr.SpecJSON, err = json.Marshal(v)
		if err != nil {
			return res, err
		}
		tracked = append(tracked, tr)
	}
	if a.retry == nil && m.spread == nil {
		a.run.HandleJSON, _ = json.Marshal(res.Handles)
		a.run.ExplainJSON, _ = json.Marshal(res.Placement)
		a.run.TaskVersion = tasks[m.Root].Version
		a.run.Status = "accepted"
	} else if a.retry != nil {
		a.retry.NewHandle = res.Handles[m.Root]
		a.retry.Status = "accepted"
	}
	var quotes []state.CachedQuote
	for n, v := range m.Records {
		q := tasks[n].Quote
		if q.ID == "" || q.MaxTasks < 1 {
			continue
		}
		t := v.Task
		quotes = append(quotes, state.CachedQuote{Quote: proto.Quote{QuoteSnapshot: q, Kind: t.Kind, KindVersion: t.KindVersion, Mode: t.Mode, Resources: t.Resources}, Remaining: q.MaxTasks - 1})
	}
	if m.spread != nil {
		return res, a.finishPart(ctx, m.spread, res.Handles, tracked, aff, quotes)
	}
	if err := a.State.Finish(ctx, a.run, a.retry, tracked, aff, quotes); err != nil {
		return res, err
	}
	return res, nil
}

// Run reserves the run ID before placement. Supplying a previously used
// ID resumes the stored submission without rebuilding its wire body.
func (r Router) Run(ctx context.Context, req Request) (Result, error) {
	r.LimitCallWait = req.LimitCallWait
	deadline := time.Now().Add(req.Wait)
	var err error
	if req.RunID == "" {
		req.RunID, err = idgen.Run()
		if err != nil {
			return Result{}, classify(err)
		}
	}
	a, err := r.acquire(ctx, req.RunID, false, deadline)
	if err != nil {
		return Result{RunID: req.RunID}, classify(err)
	}
	res := Result{RunID: req.RunID}
	if len(a.run.HandleJSON) > 0 {
		err = json.Unmarshal(a.run.HandleJSON, &res.Handles)
		if err == nil {
			err = json.Unmarshal(a.run.ExplainJSON, &res.Placement)
		}
	} else if a.run.Status == "spread" || strings.HasPrefix(a.run.Status, "spread:blocked:") {
		var frozen frozenSpread
		if err = json.Unmarshal(a.run.SpecJSON, &frozen); err == nil {
			res, err = a.resumeSpread(ctx, &frozen)
		}
	} else {
		res, err = a.submit(ctx, req, nil)
	}
	a.release()
	if err != nil {
		return res, classify(err)
	}
	return r.follow(ctx, res, deadline)
}

func (r *Router) Explain(ctx context.Context, h string) (Placement, error) {
	tr, err := r.State.Tracked(ctx, h)
	if err != nil {
		return Placement{}, err
	}
	var v record
	if err = json.Unmarshal(tr.SpecJSON, &v); err != nil {
		return Placement{}, err
	}
	var p Placement
	if v.RetryPlacement != nil {
		p = *v.RetryPlacement
	} else {
		run, e := r.State.GetRun(ctx, tr.RunID)
		if e != nil {
			return p, e
		}
		if err = json.Unmarshal(run.ExplainJSON, &p); err != nil {
			return p, err
		}
	}
	if p.Spread != nil {
		for _, part := range p.Spread.Placements {
			if slices.Contains(part.Names, v.SpreadName) {
				p = part
				for _, candidate := range p.Candidates {
					if candidate.Server == p.Server {
						candidate.Tried = "accepted"
					}
				}
				break
			}
		}
	}
	p.Resources = v.Task.Resources
	return p, nil
}

func (a *claim) records(j *job, c *Candidate, m *metadata) {
	for _, n := range j.names {
		t, e := j.tasks[n], j.settings[n]
		t.Inputs = maps.Clone(t.Inputs)
		t.Resources, t.KindVersion = c.Tasks[n].Resources, c.Tasks[n].KindVersion
		for _, v := range c.inputs[n] {
			if v.Kind == "data" {
				in := t.Inputs[v.Name]
				in.File = v.Source
				t.Inputs[v.Name] = in
			}
		}
		old := j.previous[n]
		rec := record{
			Task: t, Extensions: t.Extensions, RunID: a.id, Server: c.Server, Instance: c.info.InstanceID, User: c.info.User,
			Route: e.Override, NoRewrite: j.req.NoRefRewrite, Inputs: c.inputs[n], Handle: old.Handle,
			Attempt: old.Attempt + 1, MaxAttempts: e.Retry.MaxAttempts, Switch: e.Retry.SwitchServer,
			Affinity: affinity(e), TTL: e.Routing.Affinity.TTL,
		}
		if j.req.Tasks != nil {
			rec.BatchExtensions = j.req.Extensions
		}
		if a.retry != nil {
			rec.RunID = old.RunID
			rec.MaxAttempts, rec.Switch = old.MaxAttempts, old.Switch
			rec.NoRewrite = old.NoRewrite
			if old.Handle == a.id {
				m.Root = n
			}
		}
		m.Records[n] = rec
	}
}
