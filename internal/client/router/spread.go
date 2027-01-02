package router

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

// SpreadPlan is a preview. Only compact decisions and the pending submissions
// are frozen; clients, local files and inventory snapshots stay in memory.
type SpreadPlan struct {
	Placements      []Placement                `json:"placements"`
	TaskServers     map[string]string          `json:"task_servers"`
	UploadsByServer map[string]pack.UploadPlan `json:"uploads_by_server,omitempty"`
	targets         []*Candidate
}
type preparedInput struct {
	task, key string
	file      pack.File
}
type account struct{ instance, user string }

func (c *Candidate) account() account { return account{c.info.InstanceID, c.info.User} }

// Reject internal @task dependency cycles before probing, uploading, or
// freezing a spread plan so a cyclic component cannot leave partial commits.
func (j *job) checkAcyclic() error {
	indeg := make(map[string]int, len(j.names))
	dependents := make(map[string][]string, len(j.names))
	for _, n := range j.names {
		seen := map[string]bool{}
		for _, h := range j.tasks[n].After {
			dep, ok := strings.CutPrefix(h, "@")
			if !ok || seen[dep] {
				continue
			}
			seen[dep] = true
			indeg[n]++
			dependents[dep] = append(dependents[dep], n)
		}
	}
	var queue []string
	for _, n := range j.names {
		if indeg[n] == 0 {
			queue = append(queue, n)
		}
	}
	visited := 0
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		visited++
		for _, next := range dependents[n] {
			indeg[next]--
			if indeg[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if visited != len(j.names) {
		return errors.New("dependency cycle in workflow")
	}
	return nil
}

// Both dependency edges and equal effective affinity keys imply co-location.
// Walking in sorted name order also gives a stable order between components.
func (j *job) components() [][]string {
	edges := map[string][]string{}
	link := func(a, b string) { edges[a] = append(edges[a], b); edges[b] = append(edges[b], a) }
	keys := map[string]string{}
	for _, n := range j.names {
		if k := affinity(j.settings[n]); k != "" {
			if first := keys[k]; first != "" {
				link(first, n)
			} else {
				keys[k] = n
			}
		}
		for _, h := range j.tasks[n].After {
			if dep, ok := strings.CutPrefix(h, "@"); ok {
				link(n, dep)
			}
		}
	}
	seen := map[string]bool{}
	var groups [][]string
	for _, n := range j.names {
		if seen[n] {
			continue
		}
		seen[n] = true
		names := []string{n}
		for i := 0; i < len(names); i++ {
			for _, other := range edges[names[i]] {
				if !seen[other] {
					seen[other] = true
					names = append(names, other)
				}
			}
		}
		slices.Sort(names)
		groups = append(groups, names)
	}
	return groups
}

type allocation struct {
	cpu, memory, count int64
	uploads            pack.UploadPlan
	owner              *Candidate
}

func (u allocation) fits(c *Candidate) bool {
	l, t := c.info.Limits, c.usage.Tasks
	total := u.count + int64(len(c.Tasks))
	return !exceeds(total, l.MaxBatchSubmit) && !exceeds(total+t.Running+t.Queued, l.MaxActiveTasks)
}

func (u allocation) add(c *Candidate) allocation {
	u.count += int64(len(c.Tasks))
	for _, task := range c.Tasks {
		if !slices.ContainsFunc(task.After, func(h string) bool { return strings.HasPrefix(h, "@") }) {
			u.cpu += task.Resources.CPU
			u.memory += task.Resources.MemoryMB
		}
	}
	return u
}

func (u allocation) pressure(c *Candidate) (float64, bool) {
	cap, load := effectiveCapacity(c.info), c.info.HostLoad
	if cap == nil || load == nil || cap.TotalCPU <= 0 || cap.TotalMemoryMB <= 0 || load.CPUCount <= 0 {
		return 0, false
	}
	v := u.add(c)
	return max(float64(cap.TotalCPU-cap.FreeCPU+v.cpu)/float64(cap.TotalCPU),
		float64(cap.TotalMemoryMB-cap.FreeMemoryMB+v.memory)/float64(cap.TotalMemoryMB),
		(load.Load1+float64(v.cpu))/float64(load.CPUCount)), true
}

// Add against a copy of the destination union. Only the chosen candidate
// commits its filenames and byte budget to the next component.
func (c *Candidate) stageUploads(plan pack.UploadPlan) error {
	plan = plan.Clone()
	for _, f := range c.prepared {
		name, err := plan.Add(f.file)
		if err != nil {
			return err
		}
		inputs := c.Tasks[f.task].Inputs
		in := inputs[f.key]
		in.File = name
		inputs[f.key] = in
	}
	c.Uploads = plan
	return nil
}

func (r *Router) spread(ctx context.Context, j *job) (*SpreadPlan, error) {
	probes, err := r.probes(ctx, j)
	if err != nil {
		return nil, err
	}
	used := map[account]allocation{}
	var groups []Placement
	for _, names := range j.components() {
		part := *j
		part.names = names
		part.transfers = nil
		p, ready, err := r.evaluate(ctx, &part, probes)
		j.transfers = append(j.transfers, part.transfers...)
		if err != nil {
			return nil, err
		}
		p.Names = names
		var wg sync.WaitGroup
		for _, c := range ready {
			if !used[c.account()].fits(c) {
				c.exclude("over_limit", "task count")
				continue
			}
			if len(c.prepared) > 0 {
				u, ok := used[c.account()]
				if !ok {
					u.uploads, err = pack.Plan(ctx, c.client)
					if err != nil {
						c.exclude("storage", err)
						continue
					}
					used[c.account()] = u
				}
				if err = c.stageUploads(u.uploads); err != nil {
					c.exclude("storage", err)
					continue
				}
				if !c.storageFits() {
					continue
				}
			}
			wg.Go(func() { r.quote(ctx, &part, c) })
		}
		wg.Wait()
		if _, err = rank(&p, j.route); err != nil {
			return nil, err
		}
		groups = append(groups, p)
	}
	slices.SortStableFunc(groups, func(a, b Placement) int {
		if d := len(a.Order) - len(b.Order); d != 0 {
			return d
		}
		return len(b.Names) - len(a.Names)
	})
	plan := &SpreadPlan{TaskServers: map[string]string{}, UploadsByServer: map[string]pack.UploadPlan{}}
	targets := map[string]*Candidate{}
	for _, p := range groups {
		var choices []*Candidate
		for _, c := range p.Candidates {
			if c.Excluded != "" {
				continue
			}
			u := used[c.account()]
			if !u.fits(c) {
				c.exclude("over_limit", "combined task count")
				continue
			}
			if len(c.prepared) > 0 && len(u.uploads.Items) > 0 {
				if err = c.stageUploads(u.uploads); err != nil {
					c.exclude("storage", err)
					continue
				}
				if !c.storageFits() {
					continue
				}
			}
			choices = append(choices, c)
		}
		if len(choices) == 0 {
			return nil, fail(3, "no_server", "no room for "+strings.Join(p.Names, ", "))
		}
		// Use a single tie-break metric for each price/start tier, including
		// mixed fleets where telemetry is incomplete.
		type tier struct {
			now   bool
			price float64
		}
		fallback := map[tier]bool{}
		scores := map[*Candidate]float64{}
		for _, c := range choices {
			score, ok := used[c.account()].pressure(c)
			if !ok {
				fallback[tier{c.StartNow, c.ComputePerMin}] = true
			}
			scores[c] = score
		}
		sortChoices(choices, func(c *Candidate) float64 {
			if fallback[tier{c.StartNow, c.ComputePerMin}] {
				return float64(used[c.account()].count)
			}
			return scores[c]
		})
		p.Order = nil
		for _, c := range choices {
			p.Order = append(p.Order, c.Server)
		}
		c := choices[0]
		p.selectServer(c)
		plan.Placements = append(plan.Placements, p)
		dest := targets[c.Server]
		if dest == nil {
			dest = &Candidate{Server: c.Server, info: c.info, client: c.client, Tasks: map[string]proto.TaskRequest{}, inputs: map[string][]state.Input{}}
			targets[c.Server] = dest
			plan.targets = append(plan.targets, dest)
		}
		maps.Copy(dest.Tasks, c.Tasks)
		maps.Copy(dest.inputs, c.inputs)
		if !c.expires.IsZero() && (dest.expires.IsZero() || c.expires.Before(dest.expires)) {
			dest.expires = c.expires
		}
		for _, n := range p.Names {
			plan.TaskServers[n] = c.Server
		}
		u := used[c.account()].add(c)
		if u.owner == nil {
			u.owner = dest
		}
		if len(c.prepared) > 0 {
			u.uploads = c.Uploads
		}
		// The union is reported once per target, never once per candidate.
		for _, option := range p.Candidates {
			option.Uploads = pack.UploadPlan{}
			option.prepared = nil
		}
		u.owner.Uploads = u.uploads
		used[c.account()] = u
	}
	for _, c := range plan.targets {
		plan.UploadsByServer[c.Server] = c.Uploads
	}
	return plan, nil
}

func sortChoices(choices []*Candidate, score func(*Candidate) float64) {
	slices.SortStableFunc(choices, func(a, b *Candidate) int {
		if a.StartNow != b.StartNow {
			if a.StartNow {
				return -1
			}
			return 1
		}
		if a.ComputePerMin != b.ComputePerMin {
			return cmp.Compare(a.ComputePerMin, b.ComputePerMin)
		}
		return cmp.Compare(score(a), score(b))
	})
}

// A pending part contains the quoted wire batch and the source references
// needed by retry. Once tracked, only its handles and identity remain here.
type frozenSpread struct {
	Version int           `json:"version"`
	Parts   []*spreadPart `json:"parts"`
}
type spreadPart struct {
	Server   string            `json:"server"`
	Instance string            `json:"instance_id"`
	User     string            `json:"user"`
	Names    []string          `json:"names"`
	State    string            `json:"state"`
	Handles  map[string]string `json:"handles,omitempty"`
	Records  map[string]record `json:"records,omitempty"`
	Body     json.RawMessage   `json:"body,omitempty"`
	Expires  time.Time         `json:"expires_at"`
	client   *api.Client
}

func (a *claim) startSpread(ctx context.Context, j *job) (Result, error) {
	// Only a definite drain rejection on a fresh submission permits moving
	// pending components. Replays always use the persisted identity and body.
	j.drained = map[string]string{}
	res := Result{RunID: a.id}
	var accepted []*spreadPart
	var placements []Placement
	for {
		res.FailedServer = ""
		plan, err := a.spread(ctx, j)
		if err != nil {
			return res, err
		}
		frozen := &frozenSpread{Version: 1, Parts: slices.Clone(accepted)}
		if err = a.freeze(ctx, j, plan, frozen, placements, &res); err != nil {
			return res, err
		}
		res, err = a.resumeSpread(ctx, frozen)
		reason, ok := draining(err)
		if !ok || a.run.RequestID != "" {
			return res, err
		}
		j.drained[res.FailedServer] = reason
		j.names = slices.Sorted(slices.Values(res.Pending))
		for _, part := range frozen.Parts[len(accepted):] {
			if part.State == "accepted" {
				accepted = append(accepted, part)
			}
		}
		for _, p := range plan.Placements {
			if _, ok := res.Handles[p.Names[0]]; ok {
				placements = append(placements, p)
			}
		}
	}
}

func (a *claim) freeze(ctx context.Context, j *job, plan *SpreadPlan, frozen *frozenSpread, accepted []Placement, res *Result) error {
	var err error
	for _, c := range plan.targets {
		part := &spreadPart{Server: c.Server, Instance: c.info.InstanceID, User: c.info.User, Names: slices.Sorted(maps.Keys(c.Tasks)), State: "pending", Expires: c.expires, client: c.client}
		part.Body, err = json.Marshal(proto.BatchTaskRequest{Tasks: c.Tasks, Extensions: j.req.Extensions})
		if err != nil {
			return err
		}
		var check proto.BatchTaskRequest
		if err = proto.DecodeRequest(part.Body, &check); err != nil {
			return fail(2, "bad_request", err)
		}
		sub := *j
		sub.names = part.Names
		part.Records = map[string]record{}
		a.records(&sub, c, &metadata{Records: part.Records})
		for name, v := range part.Records {
			v.SpreadName = name
			v.Route.Spread = false // retries follow actual dependency edges, not the parent partition
			v.BatchExtensions = nil
			v.Task.Labels = nil
			if bytes.Equal(v.Task.Params, c.Tasks[name].Params) {
				v.Task.Params = nil
			}
			part.Records[name] = v
		}
		frozen.Parts = append(frozen.Parts, part)
	}
	// Keep the explanation once per component, without duplicating payloads.
	for _, p := range plan.Placements {
		for _, c := range p.Candidates {
			c.Tasks = nil
		}
	}
	a.run.ExplainJSON, err = json.Marshal(Placement{Spread: &SpreadPlan{Placements: append(accepted, plan.Placements...)}})
	if err != nil {
		return err
	}
	for _, c := range plan.targets {
		if err = c.Uploads.Upload(ctx, c.client, a.State, c.info); err != nil {
			res.FailedServer = c.Server
			return err
		}
	}
	return a.persistSpread(ctx, frozen, state.Submission{})
}

func (a *claim) persistSpread(ctx context.Context, f *frozenSpread, s state.Submission) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	s.Lease, s.Status = a.lease, "spread"
	a.run.Submission = s
	a.run.SpecJSON = raw
	if err = a.State.SaveRun(ctx, a.run); err != nil {
		return err
	}
	a.run, err = a.State.GetRun(ctx, a.id)
	return err
}

func (a *claim) resumeSpread(ctx context.Context, f *frozenSpread) (Result, error) {
	res := Result{RunID: a.id, Tasks: map[string]proto.Task{}, Handles: map[string]string{}}
	if f.Version != 1 || len(f.Parts) == 0 {
		return res, errors.New("invalid frozen spread plan")
	}
	for _, part := range f.Parts {
		if part.State == "accepted" {
			maps.Copy(res.Handles, part.Handles)
		} else {
			res.Pending = append(res.Pending, part.Names...)
		}
	}
	if code, blocked := strings.CutPrefix(a.run.Status, "spread:blocked:"); blocked {
		res.FailedServer = a.run.ServerName
		return res, fail(5, code, "confirmation stopped; verify the original submission")
	}
	for _, part := range f.Parts {
		if part.State == "accepted" {
			continue
		}
		group, err := a.sendPart(ctx, f, part)
		if err != nil {
			res.FailedServer = part.Server
			return res, err
		}
		maps.Copy(res.Tasks, group.Tasks)
		maps.Copy(res.Handles, group.Handles)
		res.Pending = res.Pending[len(part.Names):]
	}
	return res, nil
}

func (a *claim) sendPart(ctx context.Context, f *frozenSpread, p *spreadPart) (Result, error) {
	var empty Result
	if err := a.check(ctx); err != nil {
		return empty, err
	}
	client := p.client
	if client == nil {
		c, info, err := a.identify(ctx, p.Server)
		if errors.Is(err, state.ErrInstanceChanged) || err == nil && (info.InstanceID != p.Instance || info.User != p.User) {
			return empty, fail(5, "identity_changed", p.Server)
		}
		if err != nil {
			return empty, err
		}
		client = c
	}
	replay := a.run.RequestID != ""
	var batch proto.BatchTaskRequest
	body := p.Body
	if replay {
		if p.Server != a.run.ServerName || p.Instance != a.run.InstanceID || p.User != a.run.UserName {
			return empty, state.ErrAttemptChanged
		}
		body = a.run.BodyJSON
	}
	if err := proto.DecodeRequest(body, &batch); err != nil {
		return empty, err
	}
	var fresh map[string]state.Affinity
	if !replay {
		if !p.Expires.IsZero() && !time.Now().Before(p.Expires) {
			c := &Candidate{Server: p.Server, Tasks: batch.Tasks, client: client}
			a.quote(ctx, &job{names: p.Names, route: a.Config.Routing}, c)
			if c.Excluded != "" || c.mixedUnits {
				return empty, fail(3, "no_quote", p.Server+" "+c.Detail)
			}
			var err error
			body, err = json.Marshal(batch)
			if err != nil {
				return empty, err
			}
			p.Expires = c.expires
		}
		targets := map[string]state.Affinity{}
		for _, v := range p.Records {
			if v.Affinity != "" {
				targets[v.Affinity] = state.Affinity{ServerName: p.Server, InstanceID: p.Instance, ExpiresAt: time.Now().Add(time.Duration(v.TTL))}
			}
		}
		var err error
		if len(targets) > 0 {
			fresh, err = a.State.ReserveAffinities(ctx, targets)
			if err != nil {
				return empty, err
			}
		}
		// Once locked the sole authoritative copy of this body is in runs.body_json.
		p.Body = nil
		sub := state.Submission{ServerName: p.Server, InstanceID: p.Instance, UserName: p.User, Endpoint: "tasks_batch", BodyJSON: body}
		if err = a.persistSpread(ctx, f, sub); err != nil {
			if len(fresh) > 0 && a.check(context.WithoutCancel(ctx)) == nil {
				err = errors.Join(err, a.State.ReleaseAffinities(context.WithoutCancel(ctx), fresh))
			}
			return empty, err
		}
	}
	tasks, _, err := a.send(ctx, client)
	if err != nil {
		var ae *api.APIError
		if replay {
			if errors.As(err, &ae) && ae.StatusCode != 500 && ae.StatusCode != 502 && ae.StatusCode != 503 {
				d := ae.ErrorResponse.Error
				code := string(d.Code)
				if d.Reason != "" {
					code = string(d.Reason)
				}
				s := a.submission()
				s.Lease, s.Status = a.lease, "spread:blocked:"+code
				a.run.Submission = s
				if saveErr := a.State.SaveRun(ctx, a.run); saveErr != nil {
					return empty, saveErr
				}
				return empty, fail(5, code, err)
			}
			return empty, fail(5, "submit_unknown", err)
		}
		if api.IsUnknownSubmit(err) || errors.As(err, &ae) && ae.StatusCode == 502 {
			return empty, fail(5, "submit_unknown", err)
		}
		// Only a definite first rejection unlocks the submission. A fresh
		// drain rejection can then replan the remaining components.
		p.Body = body
		if ae != nil && ae.ErrorResponse.Error.Code == proto.QuoteInvalid {
			p.Expires = time.Now()
		}
		if e := a.persistSpread(ctx, f, state.Submission{}); e != nil {
			return empty, e
		}
		if len(fresh) > 0 {
			err = errors.Join(err, a.State.ReleaseAffinities(ctx, fresh))
		}
		return empty, err
	}
	// Rehydrate only for tracking. The pending plan does not duplicate
	// large parameters and labels already stored in the frozen wire body.
	for name, v := range p.Records {
		v.BatchExtensions = batch.Extensions
		v.Task.Labels = batch.Tasks[name].Labels
		if len(v.Task.Params) == 0 {
			v.Task.Params = batch.Tasks[name].Params
		}
		p.Records[name] = v
	}
	m := metadata{Root: p.Names[0], Records: p.Records, spread: f}
	group, err := a.finish(ctx, m, tasks)
	if err != nil {
		return empty, fail(5, "submit_unknown", err)
	}
	return group, nil
}

func (a *claim) finishPart(ctx context.Context, f *frozenSpread, handles map[string]string, tracked []state.Tracked, aff map[string]state.Affinity, quotes []state.CachedQuote) error {
	all := map[string]string{}
	complete := true
	for _, part := range f.Parts {
		if part.State == "pending" && part.Server == a.run.ServerName {
			part.State, part.Handles, part.Records = "accepted", handles, nil
		}
		complete = complete && part.State == "accepted"
		maps.Copy(all, part.Handles)
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	a.run.SpecJSON = raw
	if complete {
		a.run.HandleJSON, err = json.Marshal(all)
		if err != nil {
			return err
		}
	}
	if err = a.State.FinishPart(ctx, a.run, tracked, aff, quotes); err != nil {
		return err
	}
	a.run.Submission = state.Submission{Lease: a.lease, Status: "spread"}
	return nil
}
