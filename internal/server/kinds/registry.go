package kinds

import (
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/many-question/seancer/internal/proto"
)

type Validator func(proto.TaskRequest, bool) *proto.RequestError

// LiveTaskRead grants a trusted adapter a fixed view of a same-user task.
type LiveTaskRead struct {
	Param           string   `json:"param"`
	AllowedKinds    []string `json:"allowed_kinds"`
	Subpath         string   `json:"subpath"`
	FallbackSubpath string   `json:"fallback_subpath,omitempty"`
	Env             string   `json:"env"`
}

type Manifest struct {
	LiveTaskRead    *LiveTaskRead `json:"live_task_read"`
	CatalogExec     []string      `json:"catalog_exec"`
	CatalogWatchEnv string        `json:"catalog_watch_env"`
	catalog         *catalogCache
	proto.Kind
	RequiredInputs    []string             `json:"required_inputs"`
	Exec              []string             `json:"exec"`
	Env               map[string]string    `json:"-"`
	AdapterDir        string               `json:"-"`
	Validate          Validator            `json:"-"`
	RequiredResources []proto.HostResource `json:"required_resources"`
	GrantTaskToken    bool                 `json:"grant_task_token"`
	RequiresSandbox   bool                 `json:"requires_sandbox"`
	Licenses          []string             `json:"licenses"`
}

func (m Manifest) EnvList() []string {
	var env []string
	for _, key := range slices.Sorted(maps.Keys(m.Env)) {
		env = append(env, key+"="+m.Env[key])
	}
	return env
}

type Registry struct {
	entries map[string]Manifest
	sandbox bool
}

var name = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func New(isolation string, selfTest func() error) (*Registry, error) {
	r := &Registry{entries: make(map[string]Manifest)}
	switch isolation {
	case "basic":
	case "cgroup_bwrap":
		// Only a successful probe enables sandbox manifests.
		if selfTest != nil {
			if err := selfTest(); err != nil {
				return nil, err
			}
			r.sandbox = true
		}
	default:
		return nil, errors.New("unknown isolation mode")
	}
	return r, r.Register(echo())
}

func (r *Registry) Register(m Manifest) error {
	if !name.MatchString(m.Kind.Kind) || m.Kind.Kind == "data" || strings.TrimSpace(m.Title) == "" || strings.TrimSpace(m.Description) == "" || len(m.Modes) == 0 {
		return errors.New("invalid kind manifest")
	}
	if _, ok := r.entries[m.Kind.Kind]; ok {
		return errors.New("duplicate kind")
	}
	m.RequiresSandbox = m.RequiresSandbox || m.GrantTaskToken
	if m.RequiresSandbox && !r.sandbox {
		return errors.New("kind requires verified sandbox")
	}
	for i, mode := range m.Modes {
		if slices.Contains(m.Modes[:i], mode) || (mode != proto.Call && mode != proto.Batch && mode != proto.Service) || (mode == proto.Service && len(m.Licenses) > 0) {
			return errors.New("invalid kind mode")
		}
	}
	if err := m.validateLiveRead(); err != nil {
		return err
	}
	if m.CatalogExec != nil {
		m.catalog = &catalogCache{}
	}
	r.entries[m.Kind.Kind] = m
	return nil
}
func (r *Registry) Get(key string) (proto.Kind, bool) {
	m, ok := r.entries[key]
	k := m.Kind
	if m.catalog != nil {
		k.Catalog = m.catalog.get(m)
	}
	return k, ok
}
func (r *Registry) List() proto.KindsResponse {
	out := proto.KindsResponse{Items: make([]proto.Kind, len(r.entries))}
	var wg sync.WaitGroup
	i := 0
	for key, m := range r.entries {
		idx := i
		i++
		load := func() {
			k, _ := r.Get(key)
			k.Examples = nil
			out.Items[idx] = k
		}
		if m.catalog != nil {
			wg.Go(load)
		} else {
			load()
		}
	}
	wg.Wait()
	slices.SortFunc(out.Items, func(a, b proto.Kind) int { return strings.Compare(a.Kind, b.Kind) })
	return out
}

func echo() Manifest {
	version := "1"
	resources := proto.Resources{CPU: 1, MemoryMB: 128, MaxRuntimeS: 60}
	return Manifest{Validate: validateEcho, Kind: proto.Kind{Kind: "echo", Version: &version, Title: "Echo a result", Description: "Optional inputs are hashed in receipt.inputs_digest. write_bytes creates payload.bin. Wait sleep_s seconds, then simulate fail or return summary and verdict. Summary is limited to 64 KiB.",
		Modes: []proto.Mode{proto.Call, proto.Batch, proto.Service}, DefaultResources: &resources,
		Params: json.RawMessage(`{"type":"object","properties":{
 "write_bytes":{"type":"integer","minimum":0},
 "sleep_s":{"type":"number","minimum":0,"default":0},
 "fail":{"type":["object","null"],"default":null,"required":["code"],"properties":{"code":{"type":"string"},"message":{"type":"string"},"retryable":{"type":"boolean","default":false}}},
 "summary":{"default":null},"verdict":{"enum":["pass","fail","none"],"default":"none"}
 }}`),
		Examples: []proto.Example{{Title: "Return a passing verdict", Task: proto.TaskRequest{Kind: "echo", Mode: proto.Call, Resources: resources, Params: json.RawMessage(`{"verdict":"pass"}`)}}}}}
}

// Names never executes catalog commands (including during offline checks).
func (r *Registry) Names() []string { return slices.Sorted(maps.Keys(r.entries)) }
