package scheduler

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

func HostLoad() *proto.HostLoad {
	raw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return nil
	}
	load := proto.HostLoad{CPUCount: int64(runtime.NumCPU())}
	if _, err := fmt.Sscan(string(raw), &load.Load1, &load.Load5); err != nil {
		return nil
	}
	return &load
}

type HostMetrics struct {
	Load                        *proto.HostLoad
	TotalMemoryMB, UsedMemoryMB float64
}

func memoryMB(meminfo string) (total, used float64) {
	var size int64
	available := int64(-1)
	for line := range strings.SplitSeq(meminfo, "\n") {
		if value, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			var n int64
			var unit string
			if cnt, _ := fmt.Sscan(value, &n, &unit); cnt == 2 && unit == "kB" {
				size = n
			}
		} else if value, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			var n int64
			var unit string
			if cnt, _ := fmt.Sscan(value, &n, &unit); cnt == 2 && unit == "kB" {
				available = n
			}
		}
		if size > 0 && available >= 0 {
			return float64(size) / 1024, float64(max(0, size-available)) / 1024
		}
	}
	// Missing MemAvailable does not imply a full host.
	return 0, 0
}

func (a *Admission) SampleHostMetrics() HostMetrics {
	if a.SampleHost != nil {
		return a.SampleHost()
	}
	mem, _ := os.ReadFile("/proc/meminfo")
	total, used := memoryMB(string(mem))
	return HostMetrics{Load: HostLoad(), TotalMemoryMB: total, UsedMemoryMB: used}
}

func (a *Admission) priceMultiplierFor(c proto.Capacity, host HostMetrics) float64 {
	return a.multiplierFor(c, host, 0, 0)
}

func (a *Admission) CurrentPriceMultiplier() float64 {
	a.settings.RLock()
	defer a.settings.RUnlock()
	return a.projectedMultiplier(0, 0)
}

// Sample before taking the SQLite writer or reserving the incoming task.
// Aggregate in floats so a large quote count cannot wrap the resource sum.
func (a *Admission) projectedMultiplier(addCPU, addMemoryMB float64) float64 {
	if len(a.c.Price.Tiers) == 0 {
		return 1
	}
	capacity, _ := a.Ledger.snapshot("", store.UserLimits{})
	return a.multiplierFor(capacity, a.SampleHostMetrics(), addCPU, addMemoryMB)
}

func (a *Admission) multiplierFor(c proto.Capacity, host HostMetrics, addCPU, addMemoryMB float64) float64 {
	if len(a.c.Price.Tiers) == 0 {
		return 1
	}
	cpu := (float64(c.TotalCPU-c.FreeCPU) + addCPU) / float64(c.TotalCPU)
	memory := (float64(c.TotalMemoryMB-c.FreeMemoryMB) + addMemoryMB) / float64(c.TotalMemoryMB)
	pressure := max(cpu, memory)
	if l := host.Load; l != nil && l.CPUCount > 0 {
		pressure = max(pressure, (max(0, l.Load5)+addCPU)/float64(l.CPUCount))
	}
	if host.TotalMemoryMB > 0 {
		pressure = max(pressure, (host.UsedMemoryMB+addMemoryMB)/host.TotalMemoryMB)
	}
	return a.c.Price.MultiplierFor(pressure)
}
