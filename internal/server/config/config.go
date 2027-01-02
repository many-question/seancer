package config

import (
	"cmp"
	"errors"
	"math"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/configutil"
	"github.com/many-question/seancer/internal/proto"
)

type Resource struct {
	CPU         int64
	MemoryMB    int64 `toml:"memory_mb"`
	MaxRuntimeS int64 `toml:"max_runtime_s"`
}

func (r Resource) wire() *proto.Resources {
	return &proto.Resources{CPU: r.CPU, MemoryMB: r.MemoryMB, MaxRuntimeS: r.MaxRuntimeS}
}

type Budget struct {
	Cap           float64 `toml:"cap"`
	RefillAmount  float64 `toml:"refill_amount"`
	RefillPeriodS int64   `toml:"refill_period_s"`
	RefillAnchor  string  `toml:"refill_anchor"`
}

func (b Budget) Enabled() bool { return b.Cap > 0 && b.RefillPeriodS > 0 }

func (b Budget) Anchor(now time.Time, periodS int64) time.Time {
	if b.RefillAnchor == "" || periodS <= 0 {
		return now
	}
	anchor, err := time.Parse(time.RFC3339, b.RefillAnchor)
	if err != nil {
		return now
	}
	diff := now.Unix() - anchor.Unix()
	n := diff / periodS
	if diff < 0 && diff%periodS != 0 {
		n--
	}
	return time.Unix(anchor.Unix()+n*periodS, 0).UTC()
}

func (b Budget) Aligned(t time.Time, periodS int64) bool {
	if b.RefillAnchor == "" || periodS <= 0 {
		return true
	}
	anchor, err := time.Parse(time.RFC3339, b.RefillAnchor)
	if err != nil {
		return true
	}
	u := t.UTC()
	return u.Nanosecond() == 0 && (u.Unix()-anchor.Unix())%periodS == 0
}

type Price struct {
	Unit    string
	Storage float64     `toml:"storage_per_gb_min"`
	CPU     float64     `toml:"cpu_per_core_min"`
	Memory  float64     `toml:"memory_per_gb_min"`
	Tiers   []PriceTier `toml:"tiers"`
}

type PriceTier struct {
	MinLoad    float64 `toml:"min_load"`
	Multiplier float64 `toml:"multiplier"`
}

func (p Price) MultiplierFor(loadRatio float64) float64 {
	for i := len(p.Tiers) - 1; i >= 0; i-- {
		if loadRatio >= p.Tiers[i].MinLoad {
			return p.Tiers[i].Multiplier
		}
	}
	return 1
}

type Config struct {
	Budget  Budget
	Relays  []Relay
	Gateway Gateway
	Server  struct {
		Name, Listen  string
		ClusterWallet bool   `toml:"cluster_wallet"`
		InternalURL   string `toml:"internal_url"`
		DataRoot      string `toml:"data_root"`
		DBPath        string `toml:"db_path"`
		Synchronous   string `toml:"db_synchronous"`
		BillingCycle  string `toml:"billing_cycle"`
	}
	Price  Price
	Quotes struct {
		TTL      int64 `toml:"ttl_s"`
		Max      int64 `toml:"max_tasks_per_quote"`
		Implicit int64 `toml:"implicit_max_tasks"`
	}
	Limits struct {
		MaxUserCPU      int64 `toml:"max_user_cpu"`
		MaxUserMemoryMB int64 `toml:"max_user_memory_mb"`
		Call, Batch     Resource
		Service         struct {
			Resource
			MaxPerUser int64 `toml:"max_per_user"`
		}
		Active  int64 `toml:"max_active_tasks"`
		Submit  int64 `toml:"max_batch_submit"`
		Storage int64 `toml:"storage_bytes"`
		Upload  int64 `toml:"max_upload_bytes"`
		Wait    int64 `toml:"max_wait_s"`
	}
	Backend struct {
		Type, Isolation string
		CgroupRoot      string `toml:"cgroup_root"`
		BwrapPath       string `toml:"bwrap_path"`
		PidsMax         int64  `toml:"pids_max"`
		CPU             int64  `toml:"total_cpu"`
		Memory          int64  `toml:"total_memory_mb"`
		Grace           int64  `toml:"kill_grace_s"`
	}
	Retention struct {
		Call      int64 `toml:"call_s"`
		Events    int64 `toml:"events_s"`
		MaxEvents int64 `toml:"max_events_per_user"`
		Cache     int64 `toml:"unpacked_cache_max_bytes"`
		Unpack    int64 `toml:"max_unpack_bytes"`
		Files     int64 `toml:"max_unpack_files"`
	}
	Resources []proto.HostResource
	Kinds     struct {
		PyRun bool     `toml:"enable_builtin_py_run"`
		Echo  bool     `toml:"enable_builtin_echo"`
		Dirs  []string `toml:"manifest_dirs"`
	}
}

func Defaults() Config {
	var c Config
	c.Server.Name = "seancer"
	c.Server.Synchronous = "FULL"
	c.Server.BillingCycle = "monthly_utc"
	c.Price.Unit = "CNY"
	c.Quotes.TTL, c.Quotes.Max, c.Quotes.Implicit = 600, 200, 20
	l := &c.Limits
	l.Active, l.Submit, l.Storage, l.Upload, l.Wait = 2000, 100, proto.TiB, 10*proto.GiB, 60
	l.Call = Resource{4, 8192, 60}
	l.Batch = Resource{64, 262144, 604800}
	l.Service.Resource = Resource{1, 2048, 604800}
	l.Service.MaxPerUser = 8
	c.Backend.Type, c.Backend.Isolation = "local", "basic"
	c.Backend.CPU, c.Backend.Memory, c.Backend.Grace = 64, 262144, 5
	r := &c.Retention
	r.Call, r.Events, r.MaxEvents, r.Cache, r.Unpack, r.Files = 86400, 604800, 200000, 100*proto.GiB, 20*proto.GiB, 100000
	c.Resources = []proto.HostResource{}
	c.Backend.PidsMax = 256
	c.Kinds.Echo = true
	return c
}

func Load(path string) (Config, error) {
	c := Defaults()
	if err := configutil.Load(path, &c, true); err != nil {
		return c, err
	}
	if c.Server.DBPath == "" {
		c.Server.DBPath = filepath.Join(c.Server.DataRoot, "db", "seancer.sqlite3")
	}
	if err := c.validateRelays(); err != nil {
		return c, err
	}
	slices.SortFunc(c.Price.Tiers, func(a, b PriceTier) int { return cmp.Compare(a.MinLoad, b.MinLoad) })
	return c, c.validate()
}

func (c Config) validate() error {
	s := c.Server
	_, port, err := net.SplitHostPort(s.Listen)
	if err != nil {
		return err
	}
	if _, err = strconv.ParseUint(port, 10, 16); err != nil {
		return err
	}
	if strings.TrimSpace(s.DataRoot) == "" || strings.TrimSpace(s.Name) == "" || s.Synchronous != "FULL" || s.BillingCycle != "monthly_utc" {
		return errors.New("require server name, data_root, FULL and monthly_utc")
	}
	if s.InternalURL != "" {
		u, err := url.Parse(s.InternalURL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("invalid internal_url")
		}
	}
	b := c.Backend
	if b.Isolation != "basic" && b.Isolation != "cgroup_bwrap" {
		return errors.New("invalid backend.isolation")
	}
	if b.BwrapPath != "" && !strings.HasPrefix(b.BwrapPath, "/") {
		return errors.New("backend.bwrap_path must be absolute")
	}
	if b.PidsMax <= 0 {
		return errors.New("invalid backend.pids_max")
	}
	if c.Kinds.PyRun && (b.Isolation == "basic" || s.InternalURL == "") {
		return errors.New("py.run requires cgroup_bwrap and server.internal_url")
	}
	if !c.Kinds.Echo {
		return errors.New("builtin echo is required")
	}
	if c.Server.ClusterWallet {
		hasRelay := false
		for _, r := range c.Relays {
			hasRelay = hasRelay || !r.Disabled
		}
		entry := hasRelay && !c.Gateway.Enabled && c.Budget.Enabled()
		worker := !hasRelay && c.Gateway.Enabled && c.Budget == (Budget{})
		if !entry && !worker {
			return errors.New("cluster_wallet requires either active relays and budget, or gateway alone without budget")
		}
	}
	bgt := c.Budget
	if bgt.RefillPeriodS < 0 || bgt.RefillPeriodS > math.MaxInt64/1000000000 || bgt.Enabled() && bgt.RefillAmount == 0 {
		return errors.New("invalid budget period or refill amount")
	}
	for _, n := range []float64{bgt.Cap, bgt.RefillAmount} {
		if n < 0 || math.IsNaN(n) || math.IsInf(n, 0) || n > 0 && n < 1e-6 {
			return errors.New("invalid budget amount (minimum 0.000001)")
		}
	}
	if bgt.RefillAnchor != "" {
		t, err := time.Parse(time.RFC3339, bgt.RefillAnchor)
		if err != nil || t.Nanosecond() != 0 {
			return errors.New("invalid budget refill_anchor (expected whole-second RFC3339)")
		}
	}
	if c.Price.Unit == "" {
		return errors.New("missing price unit")
	}
	for _, p := range []float64{c.Price.Storage, c.Price.CPU, c.Price.Memory} {
		if p < 0 || math.IsNaN(p) || math.IsInf(p, 0) {
			return errors.New("prices must be finite and nonnegative")
		}
	}
	for i, tier := range c.Price.Tiers {
		for _, v := range []float64{tier.MinLoad, tier.Multiplier} {
			if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return errors.New("price.tiers min_load and multiplier must be finite and positive")
			}
		}
		if i > 0 && tier.MinLoad == c.Price.Tiers[i-1].MinLoad {
			return errors.New("duplicate price.tiers min_load")
		}
	}
	l, r, q := c.Limits, c.Retention, c.Quotes
	if l.MaxUserCPU < 0 || l.MaxUserMemoryMB < 0 {
		return errors.New("user limits must be non-negative")
	}
	if min(l.Active, l.Submit, l.Storage, l.Upload, l.Wait, l.Service.MaxPerUser, b.CPU, b.Memory, b.Grace, r.Events, r.MaxEvents, r.Cache, r.Unpack, r.Files, q.TTL, q.Implicit, q.Max) <= 0 || r.Call < 86400 {
		return errors.New("limits must be positive and call retention at least 86400s")
	}
	for _, v := range []Resource{l.Call, l.Batch, l.Service.Resource} {
		if min(v.CPU, v.MemoryMB, v.MaxRuntimeS) <= 0 {
			return errors.New("all three modes require positive resource limits")
		}
	}
	return nil
}

func (c Config) Info(id, user string, quota int64) proto.Info {
	l := c.Limits
	info := proto.Info{InstanceID: id, Name: c.Server.Name, User: user, Protocol: "1.0", Features: []string{}, Resources: c.Resources,
		Price:  proto.StoragePrice{Unit: c.Price.Unit, StoragePerGBMin: c.Price.Storage},
		Limits: proto.Limits{Call: l.Call.wire(), Batch: l.Batch.wire(), Service: &proto.ServiceLimits{Resources: *l.Service.wire(), MaxPerUser: l.Service.MaxPerUser}, MaxActiveTasks: l.Active, MaxBatchSubmit: l.Submit, StorageBytes: quota, MaxUploadBytes: l.Upload, MaxWaitS: l.Wait}}
	for _, r := range c.Relays {
		if !r.Disabled {
			info.Relays = append(info.Relays, proto.RelayInfo{Name: r.Name})
		}
	}
	if len(info.Relays) > 0 {
		info.Features = append(info.Features, "relays")
	}
	return info
}

// Reloadable compares the process identity, isolation and billing contracts.
func (c Config) Reloadable(next Config) error {
	oldServer, newServer := c.Server, next.Server
	oldServer.Name = newServer.Name
	switch {
	case oldServer != newServer:
		return errors.New("reload cannot change server settings other than name")
	case c.Gateway.Enabled != next.Gateway.Enabled:
		return errors.New("reload cannot change gateway.enabled")
	case c.Price.Unit != next.Price.Unit:
		return errors.New("reload cannot change price.unit")
	case c.Budget.Enabled() != next.Budget.Enabled() || c.Budget.RefillAnchor != next.Budget.RefillAnchor:
		return errors.New("reload cannot change budget activation or refill_anchor")
	case c.Backend.Type != next.Backend.Type || c.Backend.Isolation != next.Backend.Isolation || c.Backend.CgroupRoot != next.Backend.CgroupRoot || c.Backend.BwrapPath != next.Backend.BwrapPath:
		return errors.New("reload cannot change backend type or isolation settings")
	case c.Kinds.PyRun != next.Kinds.PyRun:
		return errors.New("reload cannot change enable_builtin_py_run")
	}
	return nil
}
