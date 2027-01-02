package scheduler

import (
	"sync"
	"testing"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/store"
)

func TestLedger(t *testing.T) {
	c := config.Defaults()
	c.Backend.CPU = 3
	c.Backend.Memory = 16
	c.Limits.Service.MaxPerUser = 1
	l := NewLedger(c)
	r := proto.Resources{CPU: 1, MemoryMB: 8}
	s := l.Reserve("u", proto.Service, r, store.UserLimits{})
	if s == nil || l.CanStartNow("u", proto.Service, r, store.UserLimits{}) || !l.CanStartNow("v", proto.Service, r, store.UserLimits{}) {
		t.Fatal("service capacity")
	}
	v := l.Reserve("v", proto.Service, r, store.UserLimits{})
	if v == nil || l.CanStartNow("u", proto.Call, r, store.UserLimits{}) {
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
	if l.Snapshot().ReservedTasks != 0 || l.cpu != 3 || l.memory != 16 || len(l.users) != 0 {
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

func TestConcurrentUserReservations(t *testing.T) {
	l := NewLedger(config.Defaults())
	limits := store.UserLimits{CPU: 4, MemoryMB: 128}
	r := proto.Resources{CPU: 1, MemoryMB: 64}
	slots := make(chan *Reservation, 32)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			if s := l.Reserve("a", []proto.Mode{proto.Call, proto.Service, proto.Batch}[i%3], r, limits); s != nil {
				slots <- s
			}
		})
	}
	wg.Wait()
	close(slots)
	c, u := l.SnapshotUser("a", limits)
	if c.ReservedTasks != 2 || u.UsedCPU != 2 || u.FreeCPU != 2 || u.FreeMemoryMB != 0 || !l.CanStartNow("b", proto.Call, r, limits) {
		t.Fatal(c, u)
	}
	for slot := range slots {
		slot.Release()
		slot.Release()
	}
	if len(l.users) != 0 {
		t.Fatal(l.users)
	}
}

func TestResizeWhileReserved(t *testing.T) {
	c := config.Defaults()
	l := NewLedger(c)
	r := proto.Resources{CPU: 4, MemoryMB: 1024}
	slot := l.Reserve("u", proto.Batch, r, store.UserLimits{})
	c.Backend.CPU, c.Backend.Memory = 1, 256
	l.resize(c)
	if v, u := l.SnapshotUser("u", store.UserLimits{}); v.FreeCPU != 0 || v.FreeMemoryMB != 0 || u.FreeCPU != 0 || u.UsedCPU != 4 {
		t.Fatal(v, u)
	}
	slot.Release()
	slot.Release()
	if v := l.Snapshot(); v.FreeCPU != 1 || v.FreeMemoryMB != 256 {
		t.Fatal(v)
	}
}

func TestReattachedServiceReservations(t *testing.T) {
	c := config.Defaults()
	c.Backend.CPU = 2
	c.Limits.Service.MaxPerUser = 1
	l := NewLedger(c)
	slot := l.ReserveReattached("u", proto.Service, proto.Resources{CPU: 4, MemoryMB: 32})
	if cap, user := l.SnapshotUser("u", store.UserLimits{}); cap.ReservedTasks != 1 || cap.FreeCPU != 0 || user.UsedCPU != 4 {
		t.Fatal(cap, user)
	}
	c.Backend.CPU = 8
	l.resize(c)
	spec := proto.Resources{CPU: 1, MemoryMB: 32}
	if l.CanStartNow("u", proto.Service, spec, store.UserLimits{}) || !l.CanStartNow("v", proto.Service, spec, store.UserLimits{}) {
		t.Fatal("lost service count")
	}
	slot.Release()
	slot.Release()
	if l.Snapshot().FreeCPU != 8 || !l.CanStartNow("u", proto.Service, spec, store.UserLimits{}) {
		t.Fatal("reservation leak")
	}
}
