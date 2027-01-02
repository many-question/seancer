package scheduler

import (
	"testing"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/store"
)

func TestProjectedPrice(t *testing.T) {
	c := config.Defaults()
	c.Backend.CPU, c.Backend.Memory = 16, 10000
	c.Price.Tiers = []config.PriceTier{{MinLoad: .5, Multiplier: 2}, {MinLoad: .8, Multiplier: 4}}
	host := HostMetrics{Load: &proto.HostLoad{CPUCount: 100, Load1: 999}}
	a := &Admission{c: c, Ledger: NewLedger(c), SampleHost: func() HostMetrics { return host }}
	for load, want := range map[float64]float64{20: 1, 49: 1, 50: 2, 79: 2, 80: 4, 120: 4} {
		host.Load.Load5 = load
		if got := a.CurrentPriceMultiplier(); got != want {
			t.Fatalf("load5 %g: got %g want %g", load, got, want)
		}
	}
	host.Load.Load5 = 49
	if a.projectedMultiplier(1, 0) != 2 {
		t.Fatal("host CPU projection")
	}
	host.Load = nil
	host.TotalMemoryMB, host.UsedMemoryMB = memoryMB("MemTotal: 1024000 kB\nMemFree: 1 kB\nMemAvailable: 204800 kB\n")
	if host.TotalMemoryMB != 1000 || host.UsedMemoryMB != 800 || a.CurrentPriceMultiplier() != 4 {
		t.Fatal(host)
	}
	host.UsedMemoryMB = 490
	if a.projectedMultiplier(0, 10) != 2 {
		t.Fatal("host memory projection")
	}
	host.TotalMemoryMB, host.UsedMemoryMB = memoryMB("MemTotal: 1024 kB\n")
	if host.TotalMemoryMB != 0 || a.CurrentPriceMultiplier() != 1 {
		t.Fatal(host)
	}
	if a.projectedMultiplier(8, 0) != 2 || a.projectedMultiplier(0, 8000) != 4 {
		t.Fatal("empty node projection")
	}
	for _, r := range []proto.Resources{{CPU: 7, MemoryMB: 1}, {CPU: 1, MemoryMB: 4900}} {
		slot := a.Ledger.Reserve("u", proto.Batch, r, store.UserLimits{})
		if a.CurrentPriceMultiplier() != 1 || a.projectedMultiplier(1, 100) != 2 {
			t.Fatal("missing reservations", r)
		}
		slot.Release()
	}
	a.c.Price.Tiers = nil
	a.SampleHost = func() HostMetrics { t.Fatal("sampled without tiers"); return HostMetrics{} }
	if a.projectedMultiplier(16, 10000) != 1 {
		t.Fatal("static pricing")
	}
}

func TestPriceAfterShrink(t *testing.T) {
	for _, r := range []proto.Resources{{CPU: 8, MemoryMB: 1}, {CPU: 1, MemoryMB: 800}} {
		c := config.Defaults()
		c.Backend.CPU, c.Backend.Memory = 8, 800
		c.Price.Tiers = []config.PriceTier{{MinLoad: 4, Multiplier: 4}, {MinLoad: 4.5, Multiplier: 5}}
		a := &Admission{c: c, Ledger: NewLedger(c), SampleHost: func() HostMetrics { return HostMetrics{} }}
		slot := a.Ledger.Reserve("u", proto.Batch, r, store.UserLimits{})
		c.Backend.CPU, c.Backend.Memory = 2, 200
		a.Ledger.resize(c)
		if a.CurrentPriceMultiplier() != 4 || a.projectedMultiplier(1, 100) != 5 {
			t.Fatal("overcommit lost from price", r)
		}
		s := a.Ledger.Snapshot()
		if s.FreeCPU < 0 || s.FreeMemoryMB < 0 {
			t.Fatal(s)
		}
		slot.Release()
		if a.CurrentPriceMultiplier() != 1 {
			t.Fatal("released reservation still charged")
		}
	}
}
