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
	"sync"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

// Plan probes and requests quotes without acquiring a run lease, uploading
// data or creating tasks. Returned upload items are a preview only.
func (r *Router) Plan(ctx context.Context, req Request) (Placement, error) {
	j, err := r.resolve(req, nil)
	if err != nil {
		return Placement{}, fail(2, "bad_request", err)
	}
	defer j.close()
	if req.Route.Spread {
		plan, err := r.spread(ctx, j)
		return Placement{Spread: plan}, classify(err)
	}
	p, _, err := r.place(ctx, j)
	return p, classify(err)
}

func (r *Router) probe(ctx context.Context, s config.Server, c *Candidate) {
	client, err := r.ClientFor(ctx, s)
	if err != nil {
		c.unreachable(err)
		return
	}
	c.client = client
	var wg sync.WaitGroup
	var e1, e2, e3 error
	wg.Go(func() {
		c.info, e1 = client.Info(ctx)
		if e1 == nil {
			e1 = r.Bind(ctx, s, c.info, false)
		}
	})
	wg.Go(func() { c.kinds, e2 = client.Kinds(ctx) })
	wg.Go(func() { c.usage, e3 = client.Usage(ctx, proto.UsageRequest{}) })
	wg.Wait()
	if errors.Is(e1, state.ErrInstanceChanged) {
		c.exclude("instance_changed", e1)
	} else if err = errors.Join(e1, e2, e3); err != nil {
		c.unreachable(err)
	}
}

func (c *Candidate) unreachable(err error) {
	if code := api.TLSCode(err); code != "" {
		c.exclude(code, code)
	} else {
		c.exclude("unreachable", err)
	}
}

func affinity(e config.Effective) string {
	key, ok := strings.CutPrefix(e.Routing.Affinity.Key, "label:")
	if !ok {
		return ""
	}
	return e.Labels[key]
}

func value(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func exceeds(v, max int64) bool { return max > 0 && v > max }

func (c *Candidate) filter(ctx context.Context, r *Router, j *job) error {
	if reason, ok := j.drained[c.Server]; ok {
		c.exclude("draining", reason)
		return nil
	}
	if c.info.Draining {
		c.exclude("draining", c.info.DrainReason)
		return nil
	}
	if b := c.usage.Budget; b != nil && b.Balance <= 0 {
		c.exclude("over_limit", "compute budget exhausted until at least "+b.NextRefillAt.String())
		return nil
	}
	l := c.info.Limits
	if j.req.Tasks != nil && exceeds(int64(len(j.names)), l.MaxBatchSubmit) || exceeds(int64(len(j.names)), l.MaxActiveTasks) {
		c.exclude("over_limit", "task count")
		return nil
	}
	for _, n := range j.names {
		t, e := j.tasks[n], j.settings[n]
		if !e.Allows(c.Server) {
			c.exclude("policy", "server restriction")
			return nil
		}
		if e.Override.Server != "" {
			c.pinned = new("override")
		}
		if old, ok := j.previous[n]; ok {
			if old.Task.KindVersion == nil && old.Server != c.Server {
				c.exclude("kind_version", "unversioned kind")
				return nil
			}
			if old.Switch && old.Instance == c.info.InstanceID || old.Server == c.Server && old.User != c.info.User {
				c.exclude("policy", "retry server restriction")
				return nil
			}
		}
		if key := affinity(e); key != "" {
			a, err := r.State.GetAffinity(ctx, key)
			if err == nil {
				c.pinned = new("affinity:" + key)
				if a.ServerName != c.Server || a.InstanceID != c.info.InstanceID {
					c.exclude("affinity", key)
					return nil
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		idx := slices.IndexFunc(c.kinds.Items, func(k proto.Kind) bool { return k.Kind == t.Kind })
		if idx < 0 {
			c.exclude("no_kind", t.Kind)
			return nil
		}
		k := c.kinds.Items[idx]
		if t.KindVersion != nil && value(k.Version) != *t.KindVersion || j.previous != nil && value(j.previous[n].Task.KindVersion) != value(k.Version) {
			c.exclude("kind_version", t.Kind)
			return nil
		}
		if value(k.Version) != "" {
			t.KindVersion = k.Version
		}
		var limit *proto.Resources
		switch t.Mode {
		case proto.Call:
			limit = l.Call
		case proto.Batch:
			limit = l.Batch
		case proto.Service:
			if l.Service != nil {
				limit = &l.Service.Resources
			}
		}
		if !slices.Contains(k.Modes, t.Mode) || limit == nil {
			c.exclude("no_mode", t.Mode)
			return nil
		}
		res := &t.Resources
		if d := k.DefaultResources; d != nil {
			if res.CPU == 0 {
				res.CPU = d.CPU
			}
			if res.MemoryMB == 0 {
				res.MemoryMB = d.MemoryMB
			}
			if res.MaxRuntimeS == 0 {
				res.MaxRuntimeS = d.MaxRuntimeS
			}
		}
		var missing []string
		if res.CPU < 1 {
			missing = append(missing, "cpu")
		}
		if res.MemoryMB < 1 {
			missing = append(missing, "memory_mb")
		}
		if res.MaxRuntimeS < 1 {
			missing = append(missing, "max_runtime_s")
		}
		if len(missing) > 0 {
			c.exclude("no_quote", "missing "+strings.Join(missing, ", "))
			return nil
		}
		if exceeds(res.CPU, limit.CPU) || exceeds(res.MemoryMB, limit.MemoryMB) || exceeds(res.MaxRuntimeS, limit.MaxRuntimeS) {
			c.exclude("over_limit", *res)
			return nil
		}
		if n == j.names[0] {
			c.Resources = *res
			if cap := effectiveCapacity(c.info); cap != nil {
				c.TotalSlots = new(min(cap.TotalCPU/res.CPU, cap.TotalMemoryMB/res.MemoryMB))
				c.FreeSlots = new(min(cap.FreeCPU/res.CPU, cap.FreeMemoryMB/res.MemoryMB))
			}
		}
		t.After = slices.Clone(t.After)
		t.Inputs = maps.Clone(t.Inputs)
		c.Tasks[n] = t
	}
	return nil
}

func (r *Router) candidates(ctx context.Context, j *job) (Placement, []*Candidate, error) {
	probes, err := r.probes(ctx, j)
	if err != nil {
		return Placement{}, nil, err
	}
	return r.evaluate(ctx, j, probes)
}

func (r *Router) probes(ctx context.Context, j *job) ([]*Candidate, error) {
	var probes []*Candidate
	var wg sync.WaitGroup

	probeAll := func(list []config.Server) {
		for _, s := range list {
			c := &Candidate{Server: s.Name}
			probes = append(probes, c)
			if s.Disabled {
				c.exclude("disabled", "disabled")
				continue
			}
			wg.Go(func() {
				probe, cancel := context.WithTimeout(ctx, time.Duration(j.route.QuoteTimeout))
				defer cancel()
				r.probe(probe, s, c)
			})
		}
		wg.Wait()
	}
	probeAll(r.Config.Servers)
	relays, err := r.Relays(ctx, r.Config.Servers)
	if err != nil {
		return nil, err
	}
	probeAll(relays)
	return probes, nil
}

// Each component gets its own mutable tasks, exclusions and quote decisions.
func (r *Router) evaluate(ctx context.Context, j *job, probes []*Candidate) (Placement, []*Candidate, error) {
	p := Placement{Strategy: j.route.Strategy}
	servers := map[string]*Candidate{}
	for _, probe := range probes {
		c := *probe
		c.Tasks = map[string]proto.TaskRequest{}
		c.inputs = map[string][]state.Input{}
		servers[c.Server] = &c
		p.Candidates = append(p.Candidates, &c)
	}
	var ready []*Candidate
	var missing []string
	complete := false
	for _, c := range p.Candidates {
		if c.Excluded != "" {
			continue
		}
		if err := c.filter(ctx, r, j); err != nil {
			return p, nil, err
		}
		if c.Excluded == "no_quote" {
			missing = append(missing, c.Server+": "+c.Detail)
		}
		if c.Excluded == "over_limit" {
			complete = true
		}
		if c.Excluded != "" {
			continue
		}
		complete = true
		pin := c.pinned
		if err := r.inputs(ctx, j, c, servers); err != nil {
			if ExitCode(err) == 2 {
				return p, nil, err
			}
			c.exclude("locality", err)
			continue
		}
		if j.req.Route.Spread && pin != nil {
			c.pinned = pin
		}
		if c.storageFits() {
			ready = append(ready, c)
		}
	}
	if !complete && len(missing) > 0 {
		return p, nil, fail(2, "missing_resources", strings.Join(missing, "; "))
	}
	for _, n := range j.names {
		if len(ready) < 2 || j.tasks[n].KindVersion != nil {
			continue
		}
		var versions []string
		first := value(ready[0].Tasks[n].KindVersion)
		conflict := first == ""
		for _, c := range ready {
			v := value(c.Tasks[n].KindVersion)
			versions = append(versions, fmt.Sprintf("%s=%q", c.Server, v))
			conflict = conflict || first != v
		}
		if conflict {
			return p, nil, fail(2, "kind_version", j.tasks[n].Kind+" specify kind@version: "+strings.Join(versions, ", "))
		}
	}
	return p, ready, nil
}

func (r *Router) place(ctx context.Context, j *job) (Placement, []*Candidate, error) {
	p, ready, err := r.candidates(ctx, j)
	if err != nil {
		return p, nil, err
	}
	var wg sync.WaitGroup
	for _, c := range ready {
		wg.Go(func() { r.quote(ctx, j, c) })
	}
	wg.Wait()
	order, err := rank(&p, j.route)
	return p, order, err
}

func (c *Candidate) pin(server string) error {
	if server != c.Server {
		return fmt.Errorf("requires %s", server)
	}
	c.pinned = new("locality")
	return nil
}

func (c *Candidate) rewrite(v any, servers map[string]*Candidate) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		for k, a := range x {
			b, err := c.rewrite(a, servers)
			if err != nil {
				return nil, err
			}
			x[k] = b
		}
	case []any:
		for k, a := range x {
			b, err := c.rewrite(a, servers)
			if err != nil {
				return nil, err
			}
			x[k] = b
		}
	case string:
		if server, id, err := pack.Handle(x); err == nil {
			return id, c.pin(server)
		}
		if ref, err := pack.Parse(x); err == nil && servers[ref.Server] != nil {
			return ref.Path, c.pin(ref.Server)
		}
	}
	return v, nil
}

func (r *Router) inputs(ctx context.Context, j *job, c *Candidate, servers map[string]*Candidate) error {
	listed := false
	for _, n := range j.names {
		t := c.Tasks[n]
		for i, h := range t.After {
			if strings.HasPrefix(h, "@") {
				continue
			}
			server, id, _ := pack.Handle(h)
			if err := c.pin(server); err != nil {
				return err
			}
			t.After[i] = id
		}
		if t.Parent != nil {
			server, id, _ := pack.Handle(*t.Parent)
			if err := c.pin(server); err != nil {
				return err
			}
			t.Parent = &id
		}
		noRewrite := j.req.NoRefRewrite
		if old, ok := j.previous[n]; ok {
			noRewrite = old.NoRewrite
		}
		if !noRewrite {
			var params any
			dec := json.NewDecoder(strings.NewReader(string(t.Params)))
			dec.UseNumber()
			if err := dec.Decode(&params); err != nil {
				return err
			}
			v, err := c.rewrite(params, servers)
			if err != nil {
				return err
			}
			t.Params, err = json.Marshal(v)
			if err != nil {
				return err
			}
		}
		policy := j.settings[n].Routing.Locality
		budget := pack.Transfer{Allowed: policy.AllowTransfer, Remaining: int64(policy.MaxTransfer)}
		for _, key := range slices.Sorted(maps.Keys(t.Inputs)) {
			in := t.Inputs[key]
			ref, _ := pack.Parse(in.File)
			rec := state.Input{Name: key, Source: in.File, Kind: "data"}
			var f pack.File
			var err error
			switch {
			case ref.Name != "":
				rec.Kind = "after_future"
			case ref.Server == "":
				var ok bool
				f, ok = j.files[in.File]
				if !ok {
					db := r.State
					if j.previous != nil {
						db = nil
					}
					f, err = pack.Prepare(ctx, db, in.File, r.Config.Pack)
					if err != nil {
						return fail(2, "input_missing", err)
					}
					j.files[in.File] = f
				}
				if f.Entry != "" {
					in.Entry = &f.Entry
				}
				rec.Source, rec.SHA256 = f.Source, f.SHA256
			default:
				src := servers[ref.Server]
				if src == nil || src.client == nil || src.info.InstanceID == "" || src.Excluded == "instance_changed" || src.Excluded == "unreachable" {
					return fmt.Errorf("unavailable source %s", ref.Server)
				}
				in.File = ref.Path
				if ref.TaskID != "" {
					rec.Kind = "task_output"
					upstream, err := src.client.GetTask(ctx, proto.GetTaskRequest{ID: ref.TaskID})
					if err != nil {
						return err
					}
					parent := ref.Server == c.Server && ref.TaskID == value(t.Parent)
					if !terminal(upstream.State) && !parent {
						if err = c.pin(ref.Server); err != nil {
							return err
						}
						if !slices.Contains(t.After, ref.TaskID) {
							return fail(2, "bad_request", "unfinished output requires after")
						}
						rec.Kind = "after_future"
						break
					}
				}
				remote, err := pack.Lookup(ctx, src.client, ref)
				if err != nil {
					return err
				}
				if remote.Type == "dir" {
					if err = c.pin(ref.Server); err != nil {
						return err
					}
				}
				rec.SHA256 = remote.SHA256
				if rec.Kind == "data" && len(rec.SHA256) != 64 {
					return errors.New("data missing sha256")
				}
				if ref.Server != c.Server {
					f, err = budget.Copy(ctx, src.client, remote, true)
					if err != nil {
						return err
					}
					if remote.SHA256 == "" {
						j.transfers = append(j.transfers, f)
					}
				} else if !budget.Allowed {
					c.pinned = new("locality")
				}
			}
			if old, ok := j.previous[n]; ok {
				prev, exists := old.Expected[key]
				if !exists || prev.Kind != "after_future" && (len(prev.SHA256) != 64 || prev.SHA256 != rec.SHA256) {
					return fail(2, "input_changed", "missing or changed sha256: "+rec.Source)
				}
			}
			if f.Name != "" && j.req.Route.Spread {
				c.prepared = append(c.prepared, preparedInput{n, key, f})
			} else if f.Name != "" {
				if !listed {
					c.Uploads, err = pack.Plan(ctx, c.client)
					if err != nil {
						return err
					}
					listed = true
				}
				in.File, err = c.Uploads.Add(f)
				if err != nil {
					return err
				}
			}
			t.Inputs[key] = in
			c.inputs[n] = append(c.inputs[n], rec)
		}
		c.Tasks[n] = t
	}
	return nil
}

func effectiveCapacity(info proto.Info) *proto.Capacity {
	if info.Capacity == nil || info.UserCapacity == nil {
		return info.Capacity
	}
	cap := *info.Capacity
	if n := info.Limits.MaxUserCPU; n > 0 {
		cap.TotalCPU = min(n, cap.TotalCPU)
	}
	if n := info.Limits.MaxUserMemoryMB; n > 0 {
		cap.TotalMemoryMB = min(n, cap.TotalMemoryMB)
	}
	cap.FreeCPU = min(cap.FreeCPU, info.UserCapacity.FreeCPU)
	cap.FreeMemoryMB = min(cap.FreeMemoryMB, info.UserCapacity.FreeMemoryMB)
	return &cap
}

func (c *Candidate) storageFits() bool {
	u := c.usage.Storage
	quota := u.QuotaBytes
	if quota == 0 {
		quota = c.info.Limits.StorageBytes
	}
	if quota > 0 && c.Uploads.Bytes > 0 && c.Uploads.Bytes > quota-u.UsedBytes {
		c.exclude("storage", "insufficient quota")
		return false
	}
	for _, it := range c.Uploads.Items {
		if !it.Skip && exceeds(it.Size, c.info.Limits.MaxUploadBytes) {
			c.exclude("over_limit", "max_upload_bytes")
		}
	}
	return c.Excluded == ""
}
