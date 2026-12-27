package config

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

// Rule patches distinguish absent fields from explicit false, zero and empty lists.
type Routing struct {
	Strategy      string   `toml:"strategy" json:"strategy"`
	Order         []string `toml:"order" json:"order"`
	QuoteTimeout  Duration `toml:"quote_timeout" json:"quote_timeout"`
	StartGrace    Duration `toml:"start_grace" json:"start_grace"`
	AllowOverride bool     `toml:"allow_override" json:"allow_override"`
	Locality      Locality `toml:"locality" json:"locality"`
	Affinity      Affinity `toml:"affinity" json:"affinity"`
}

type RoutingPatch struct {
	Strategy      *string       `toml:"strategy" json:"strategy,omitempty"`
	Order         *[]string     `toml:"order" json:"order,omitempty"`
	QuoteTimeout  *Duration     `toml:"quote_timeout" json:"quote_timeout,omitempty"`
	StartGrace    *Duration     `toml:"start_grace" json:"start_grace,omitempty"`
	AllowOverride *bool         `toml:"allow_override" json:"allow_override,omitempty"`
	Locality      LocalityPatch `toml:"locality" json:"locality,omitempty"`
	Affinity      AffinityPatch `toml:"affinity" json:"affinity,omitempty"`
}

type Locality struct {
	AllowTransfer bool  `toml:"allow_transfer" json:"allow_transfer"`
	MaxTransfer   Bytes `toml:"max_transfer" json:"max_transfer"`
}

type LocalityPatch struct {
	AllowTransfer *bool  `toml:"allow_transfer" json:"allow_transfer,omitempty"`
	MaxTransfer   *Bytes `toml:"max_transfer" json:"max_transfer,omitempty"`
}

type Affinity struct {
	Key string   `toml:"key" json:"key"`
	TTL Duration `toml:"ttl" json:"ttl"`
}

type AffinityPatch struct {
	Key *string   `toml:"key" json:"key,omitempty"`
	TTL *Duration `toml:"ttl" json:"ttl,omitempty"`
}

type Retry struct {
	ConfirmRetries int  `toml:"confirm_retries" json:"confirm_retries"`
	MaxAttempts    int  `toml:"max_attempts" json:"max_attempts"`
	SwitchServer   bool `toml:"switch_server" json:"switch_server"`
}

type RetryPatch struct {
	ConfirmRetries *int  `toml:"confirm_retries" json:"confirm_retries,omitempty"`
	MaxAttempts    *int  `toml:"max_attempts" json:"max_attempts,omitempty"`
	SwitchServer   *bool `toml:"switch_server" json:"switch_server,omitempty"`
}

func (p RoutingPatch) apply(v *Routing) {
	if p.Strategy != nil {
		v.Strategy = *p.Strategy
	}
	if p.Order != nil {
		v.Order = *p.Order
	}
	if p.QuoteTimeout != nil {
		v.QuoteTimeout = *p.QuoteTimeout
	}
	if p.StartGrace != nil {
		v.StartGrace = *p.StartGrace
	}
	if p.AllowOverride != nil {
		v.AllowOverride = *p.AllowOverride
	}
	p.Locality.apply(&v.Locality)
	p.Affinity.apply(&v.Affinity)
}

func (p LocalityPatch) apply(v *Locality) {
	if p.AllowTransfer != nil {
		v.AllowTransfer = *p.AllowTransfer
	}
	if p.MaxTransfer != nil {
		v.MaxTransfer = *p.MaxTransfer
	}
}

func (p AffinityPatch) apply(v *Affinity) {
	if p.Key != nil {
		v.Key = *p.Key
	}
	if p.TTL != nil {
		v.TTL = *p.TTL
	}
}

func (p RetryPatch) apply(v *Retry) {
	if p.ConfirmRetries != nil {
		v.ConfirmRetries = *p.ConfirmRetries
	}
	if p.MaxAttempts != nil {
		v.MaxAttempts = *p.MaxAttempts
	}
	if p.SwitchServer != nil {
		v.SwitchServer = *p.SwitchServer
	}
}

type Match struct {
	Kind   string            `json:"kind"`
	Mode   proto.Mode        `json:"mode"`
	Labels map[string]string `json:"labels"`
}

type Resources struct {
	CPU         *int64    `json:"cpu,omitempty"`
	Memory      *Bytes    `json:"memory,omitempty"`
	MaxRuntime  *Duration `toml:"max_runtime" json:"max_runtime,omitempty"`
	MemoryMB    *int64    `toml:"memory_mb" json:"memory_mb,omitempty"`
	MaxRuntimeS *int64    `toml:"max_runtime_s" json:"max_runtime_s,omitempty"`
}

type Defaults struct {
	Params    map[string]any    `json:"params"`
	Resources Resources         `json:"resources"`
	Labels    map[string]string `json:"labels"`
}

type Policy struct {
	Allow []string `json:"allow"`
	Deny  []string `json:"deny"`
}

type Rule struct {
	Match    Match        `json:"match"`
	Defaults Defaults     `json:"defaults"`
	Routing  RoutingPatch `json:"routing"`
	Retry    RetryPatch   `json:"retry"`
	Servers  Policy       `json:"servers"`
}

func glob(pattern, s string) bool {
	// Labels are strings, not filesystem paths. '*' can span slashes.
	ok, _ := path.Match(strings.ReplaceAll(pattern, "/", "\x00"), strings.ReplaceAll(s, "/", "\x00"))
	return ok
}

func (m Match) Matches(task Match) bool {
	if m.Kind != "" && !glob(m.Kind, task.Kind) || m.Mode != "" && m.Mode != task.Mode {
		return false
	}
	for k, v := range m.Labels {
		found := false
		for name, value := range task.Labels {
			if glob(k, name) && glob(v, value) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (r Resources) merge(dst *proto.Resources) error {
	if r.Memory != nil && r.MemoryMB != nil || r.MaxRuntime != nil && r.MaxRuntimeS != nil {
		return errors.New("duplicate resource units")
	}
	if r.CPU != nil {
		dst.CPU = *r.CPU
	}
	if r.MemoryMB != nil {
		dst.MemoryMB = *r.MemoryMB
	}
	if r.MaxRuntimeS != nil {
		dst.MaxRuntimeS = *r.MaxRuntimeS
	}
	if r.Memory != nil {
		dst.MemoryMB = (int64(*r.Memory)-1)/proto.MiB + 1
	}
	if r.MaxRuntime != nil {
		if *r.MaxRuntime <= 0 {
			return errors.New("max_runtime must be positive")
		}
		dst.MaxRuntimeS = int64(*r.MaxRuntime / Duration(time.Second))
	}
	for _, n := range []*int64{r.CPU, r.MemoryMB, r.MaxRuntimeS} {
		if n != nil && *n <= 0 {
			return errors.New("resources must be positive")
		}
	}
	return nil
}

func (r Rule) validate(base Effective) error {
	switch r.Match.Mode {
	case "", proto.Call, proto.Batch, proto.Service:
	default:
		return errors.New("invalid match.mode")
	}
	patterns := []string{r.Match.Kind}
	for k, v := range r.Match.Labels {
		patterns = append(patterns, k, v)
	}
	for _, p := range patterns {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("invalid match pattern %q", p)
		}
	}
	if err := r.Defaults.Resources.merge(&proto.Resources{}); err != nil {
		return err
	}
	r.Routing.apply(&base.Routing)
	r.Retry.apply(&base.Retry)
	return base.validate()
}

type Overrides struct {
	Spread   bool     `json:"spread,omitempty"`
	Server   string   `json:"server,omitempty"`
	Exclude  []string `json:"exclude,omitempty"`
	Strategy string   `json:"strategy,omitempty"`
}

// Allows combines rule restrictions with explicit server selection.
func (e Effective) Allows(name string) bool {
	return (e.Override.Server == "" || name == e.Override.Server) &&
		(e.Policy.Allow == nil || slices.Contains(e.Policy.Allow, name)) &&
		!slices.Contains(e.Policy.Deny, name) && !slices.Contains(e.Override.Exclude, name)
}

// Resolve matches the original task, then applies explicit task fields and CLI routing last.
func (c Config) Resolve(task Match, params map[string]any, res proto.Resources, cli Overrides) (Effective, error) {
	return c.resolve(task, params, res, cli, true)
}

// ResolveRetry applies current routing constraints to an already normalized task.
func (c Config) ResolveRetry(task Match, res proto.Resources, cli Overrides) (Effective, error) {
	return c.resolve(task, nil, res, cli, false)
}

func (c Config) resolve(task Match, params map[string]any, res proto.Resources, cli Overrides, defaults bool) (Effective, error) {
	e := c.Effective
	e.Params = map[string]any{}
	e.Labels = map[string]string{}
	if task.Mode == "" {
		task.Mode = proto.Batch
	}
	for _, r := range c.Rules {
		if !r.Match.Matches(task) {
			continue
		}
		if defaults {
			maps.Copy(e.Params, r.Defaults.Params)
			maps.Copy(e.Labels, r.Defaults.Labels)
			if err := r.Defaults.Resources.merge(&e.Resources); err != nil {
				return Effective{}, err
			}
		}
		r.Routing.apply(&e.Routing)
		r.Retry.apply(&e.Retry)
		if r.Servers.Allow != nil {
			e.Policy.Allow = r.Servers.Allow
		}
		if r.Servers.Deny != nil {
			e.Policy.Deny = r.Servers.Deny
		}
	}
	maps.Copy(e.Params, params)
	maps.Copy(e.Labels, task.Labels)
	if res.CPU != 0 {
		e.Resources.CPU = res.CPU
	}
	if res.MemoryMB != 0 {
		e.Resources.MemoryMB = res.MemoryMB
	}
	if res.MaxRuntimeS != 0 {
		e.Resources.MaxRuntimeS = res.MaxRuntimeS
	}
	if !e.Routing.AllowOverride && (cli.Spread || cli.Server != "" || cli.Exclude != nil || cli.Strategy != "") {
		return Effective{}, errors.New("routing.allow_override is false")
	}
	e.Override = cli
	if cli.Strategy != "" {
		e.Routing.Strategy = cli.Strategy
	}
	return e, e.validate()
}
