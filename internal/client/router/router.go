// Package router implements placement, durable submission and retry for v1.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

type Router struct {
	Config        config.Config
	State         *state.Store
	Transport     http.RoundTripper
	Pool          *TransportPool
	checkLease    func(context.Context) error
	LeaseTTL      time.Duration
	LimitCallWait bool // Also bound synchronous retries during Wait.
}

// Supply either Task or a nonempty workflow Tasks. Wait is a total budget.
// A single task uses the empty name in the result maps.
type Request struct {
	Task          proto.TaskRequest
	Tasks         map[string]proto.TaskRequest
	Extensions    proto.Extensions
	Route         config.Overrides
	NoRefRewrite  bool
	RunID         string
	Wait          time.Duration
	LimitCallWait bool // Reject synchronous submissions that exceed Wait.
}

type Result struct {
	Pending      []string
	FailedServer string
	RunID        string
	Placement    Placement
	Tasks        map[string]proto.Task
	Handles      map[string]string
	Attempts     map[string][]string
	Errors       map[string]error
}

type Placement struct {
	Spread     *SpreadPlan     `json:"spread,omitempty"`
	Names      []string        `json:"names,omitempty"`
	Server     string          `json:"server"`
	Strategy   string          `json:"strategy"`
	PriceUnit  string          `json:"price_unit"`
	Resources  proto.Resources `json:"resources"`
	Reason     string          `json:"reason"`
	PinnedBy   *string         `json:"pinned_by"`
	Candidates []*Candidate    `json:"candidates"`
	Order      []string        `json:"order"`
}

type Candidate struct {
	expires         time.Time
	prepared        []preparedInput
	TotalSlots      *int64                       `json:"total_slots,omitempty"`
	FreeSlots       *int64                       `json:"free_slots,omitempty"`
	Server          string                       `json:"server"`
	PriceMultiplier float64                      `json:"price_multiplier,omitempty"`
	ComputePerMin   float64                      `json:"compute_per_min"`
	PriceUnit       string                       `json:"price_unit,omitempty"`
	StartNow        bool                         `json:"start_now"`
	Tried           string                       `json:"tried,omitempty"`
	Excluded        string                       `json:"excluded,omitempty"`
	Detail          string                       `json:"detail,omitempty"`
	Resources       proto.Resources              `json:"resources"`
	Tasks           map[string]proto.TaskRequest `json:"tasks,omitempty"`
	Uploads         pack.UploadPlan              `json:"uploads"`
	client          *api.Client
	info            proto.Info
	kinds           proto.KindsResponse
	usage           proto.Usage
	inputs          map[string][]state.Input
	badRequest      bool
	mixedUnits      bool
	pinned          *string
}

func (c *Candidate) exclude(code string, detail any) {
	c.Excluded = code
	c.Detail = fmt.Sprint(detail)
}

func (p *Placement) selectServer(c *Candidate) {
	p.Server, p.PriceUnit, p.Resources, p.PinnedBy = c.Server, c.PriceUnit, c.Resources, c.pinned
	p.Reason = p.Strategy + ": " + c.Server
	for _, v := range p.Candidates {
		if v.Tried != "" {
			p.Reason += fmt.Sprintf(" %s=%s", v.Server, v.Tried)
		}
	}
}

type Error struct {
	Exit    int    `json:"exit_code"`
	Code    string `json:"error_code"`
	Message string `json:"message"`
}

func (e *Error) Error() string                { return e.Code + ": " + e.Message }
func fail(exit int, code string, v any) error { return &Error{exit, code, fmt.Sprint(v)} }

// ExitCode maps a Run, Wait or Plan error to the CLI exit status.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Exit
	}
	return 5
}

func classify(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if code := api.TLSCode(err); code != "" {
		return fail(5, code, err)
	}
	if errors.Is(err, state.ErrIdempotencyExpired) {
		return fail(5, "idempotency_expired", err)
	}
	if errors.Is(err, state.ErrLeaseLost) {
		return fail(5, "lease_lost", err)
	}
	var a *api.APIError
	if errors.As(err, &a) {
		d := a.ErrorResponse.Error
		code := string(d.Code)
		if d.Reason != "" {
			code = string(d.Reason)
		}
		if a.StatusCode == 400 {
			return fail(2, code, d.Message)
		}
		return fail(5, code, d.Message)
	}
	return fail(5, "client_error", err)
}

func (r *Router) identify(ctx context.Context, name string) (*api.Client, proto.Info, error) {
	if s, ok := r.Lookup(ctx, r.Config.Servers, name); ok {
		c, err := r.ClientFor(ctx, s)
		if err != nil {
			return nil, proto.Info{}, err
		}
		i, err := c.Info(ctx)
		if err == nil {
			err = r.Bind(ctx, s, i, false)
		}
		return c, i, err
	}
	return nil, proto.Info{}, fmt.Errorf("server %s unavailable", name)
}

type job struct {
	drained   map[string]string
	req       Request
	names     []string
	tasks     map[string]proto.TaskRequest
	settings  map[string]config.Effective
	route     config.Routing
	files     map[string]pack.File
	transfers []pack.File
	previous  map[string]record
}

func (j *job) close() {
	for _, f := range j.transfers {
		f.Close()
	}
	for _, f := range j.files {
		f.Close()
	}
}

func (r *Router) resolve(req Request, previous map[string]record) (*job, error) {
	j := &job{req: req, tasks: map[string]proto.TaskRequest{}, settings: map[string]config.Effective{}, files: map[string]pack.File{}, previous: previous}
	tasks := req.Tasks
	if tasks == nil {
		tasks = map[string]proto.TaskRequest{"": req.Task}
	} else if len(tasks) == 0 || req.Task.Kind != "" {
		return nil, errors.New("expected a task or a workflow")
	}
	if req.Route.Spread && (len(req.Tasks) < 2 || req.Route.Server != "" || req.Route.Strategy == "priority") {
		return nil, errors.New("spread requires a multi-task batch without server or priority")
	}
	j.names = slices.Sorted(maps.Keys(tasks))
	for _, n := range j.names {
		t := tasks[n]
		t.RequestID, t.Quote = "", ""
		if t.Mode == "" {
			t.Mode = proto.Batch
		}
		if req.Tasks != nil && (n == "" || strings.Contains(n, "/") || strings.HasPrefix(n, "@") || t.Mode != proto.Batch) {
			return nil, fmt.Errorf("invalid workflow task %q", n)
		}
		k, v, err := pack.SplitKind(t.Kind)
		if err != nil {
			return nil, err
		}
		if v != nil {
			if t.KindVersion != nil && *t.KindVersion != *v {
				return nil, errors.New("conflicting kind_version")
			}
			t.KindVersion = v
		}
		t.Kind = k
		var params map[string]any
		if len(t.Params) > 0 && !json.Valid(t.Params) {
			return nil, errors.New("invalid params")
		}
		mergeParams := len(t.Params) == 0 || strings.HasPrefix(strings.TrimSpace(string(t.Params)), "{")
		if mergeParams && len(t.Params) > 0 && previous == nil {
			dec := json.NewDecoder(strings.NewReader(string(t.Params)))
			dec.UseNumber()
			if err = dec.Decode(&params); err != nil {
				return nil, err
			}
		}
		match := config.Match{Kind: k, Mode: t.Mode, Labels: t.Labels}
		var e config.Effective
		if old, ok := previous[n]; ok {
			e, err = r.Config.ResolveRetry(match, t.Resources, old.Route)
		} else {
			e, err = r.Config.Resolve(match, params, t.Resources, req.Route)
		}
		if err != nil {
			return nil, err
		}
		if req.Route.Spread && e.Routing.Strategy == "priority" {
			return nil, errors.New("spread cannot use priority")
		}
		if t.Mode != proto.Batch && t.Mode != proto.Service && t.Mode != proto.Call || t.KindVersion != nil && *t.KindVersion == "" || t.Mode != proto.Batch && len(t.After) > 0 {
			return nil, errors.New("invalid mode, after or version")
		}
		if e.Resources.CPU < 0 || e.Resources.MemoryMB < 0 || e.Resources.MaxRuntimeS < 0 {
			return nil, errors.New("resources must be positive")
		}
		t.Resources, t.Labels = e.Resources, e.Labels
		if previous == nil && mergeParams {
			t.Params, err = json.Marshal(e.Params)
			if err != nil {
				return nil, err
			}
		}
		t.After = slices.Clone(t.After)
		t.Inputs = maps.Clone(t.Inputs)
		for i, h := range t.After {
			if _, ok := tasks[strings.TrimPrefix(h, "@")]; ok && req.Tasks != nil {
				t.After[i] = "@" + strings.TrimPrefix(h, "@")
			} else if _, _, err = pack.Handle(h); err != nil {
				return nil, err
			}
		}
		if t.Parent != nil {
			if _, _, err = pack.Handle(*t.Parent); err != nil {
				return nil, err
			}
		}
		for _, in := range t.Inputs {
			ref, err := pack.Parse(in.File)
			if err != nil {
				return nil, err
			}
			if ref.Name != "" && !slices.Contains(t.After, "@"+ref.Name) {
				return nil, fmt.Errorf("%s must be in after", ref.Name)
			}

		}
		j.tasks[n], j.settings[n] = t, e
	}
	if req.Route.Spread {
		if err := j.checkAcyclic(); err != nil {
			return nil, err
		}
	}
	j.route = j.settings[j.names[0]].Routing
	return j, nil
}
