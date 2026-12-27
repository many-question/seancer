package scheduler

import (
	"sync"
	"testing"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
)

func TestLedger(t *testing.T) {
	c := config.Defaults()
	c.Backend.CPU = 3
	c.Backend.Memory = 16
	c.Limits.Service.MaxPerUser = 1
	l := NewLedger(c)
	r := proto.Resources{CPU: 1, MemoryMB: 8}
	s := l.Reserve("u", proto.Service, r)
	if s == nil || l.CanStartNow("u", proto.Service, r) || !l.CanStartNow("v", proto.Service, r) {
		t.Fatal("service capacity")
	}
	v := l.Reserve("v", proto.Service, r)
	if v == nil || l.CanStartNow("u", proto.Call, r) {
		t.Fatal("memory capacity")
	}
	if got := l.Snapshot(); got != (proto.Capacity{TotalCPU: 3, FreeCPU: 1, TotalMemoryMB: 16, ReservedTasks: 2}) {
		t.Fatal(got)
	}
	s.Release()
	s.Release()
	if got := l.Snapshot(); got.ReservedTasks != 1 || got.FreeCPU != 2 || got.FreeMemoryMB != 8 {
		t.Fatal(got)
	}
	v.Release()
	if l.Snapshot().ReservedTasks != 0 || l.cpu != 3 || l.memory != 16 || len(l.services) != 0 {
		t.Fatal(l)
	}
}
func TestGateAndNotify(t *testing.T) {
	var g gates
	var wg sync.WaitGroup
	count := 0
	for range 100 {
		wg.Go(func() { unlock := g.lock(requestKey{"u", "r"}); count++; unlock(); unlock() })
	}
	wg.Wait()
	if count != 100 || len(g.active) != 0 {
		t.Fatal(count)
	}
	var n CallNotifier
	ch, cancel := n.Subscribe("t")
	_, unsub := n.Subscribe("t")
	unsub()
	n.Notify("t")
	cancel()
	select {
	case <-ch:
	default:
		t.Fatal("missed notification")
	}
	if len(n.subs) != 0 {
		t.Fatal("leaked subscription")
	}
}
