package scheduler

import (
	"sync"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
)

// Lock order: request gate -> task gate -> user namespace -> ledger -> writer.
// A reservation holds capacity, never the ledger mutex.
type Ledger struct {
	totalCPU, totalMemory, reserved int64
	mu                              sync.Mutex
	cpu, memory, limit              int64
	services                        map[string]int64
}

func NewLedger(c config.Config) *Ledger {
	return &Ledger{totalCPU: c.Backend.CPU, totalMemory: c.Backend.Memory, cpu: c.Backend.CPU, memory: c.Backend.Memory, limit: c.Limits.Service.MaxPerUser, services: map[string]int64{}}
}

func (l *Ledger) Snapshot() proto.Capacity {
	l.mu.Lock()
	defer l.mu.Unlock()
	return proto.Capacity{TotalCPU: l.totalCPU, TotalMemoryMB: l.totalMemory, FreeCPU: l.cpu, FreeMemoryMB: l.memory, ReservedTasks: l.reserved}
}

func (l *Ledger) fits(uid string, m proto.Mode, r proto.Resources) bool {
	return r.CPU > 0 && r.MemoryMB > 0 && r.CPU <= l.cpu && r.MemoryMB <= l.memory && (m != proto.Service || l.services[uid] < l.limit)
}
func (l *Ledger) CanStartNow(uid string, m proto.Mode, r proto.Resources) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fits(uid, m, r)
}

type Reservation struct{ release func() }

func (r *Reservation) Release() { r.release() }
func (l *Ledger) Reserve(uid string, m proto.Mode, r proto.Resources) *Reservation {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.fits(uid, m, r) {
		return nil
	}
	l.reserved++
	l.cpu -= r.CPU
	l.memory -= r.MemoryMB
	if m == proto.Service {
		l.services[uid]++
	}
	return &Reservation{sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.reserved--
		l.cpu += r.CPU
		l.memory += r.MemoryMB
		if m == proto.Service {
			l.services[uid]--
			if l.services[uid] == 0 {
				delete(l.services, uid)
			}
		}
	})}
}

type requestKey struct{ uid, id string }
type gate struct {
	mu   sync.Mutex
	refs int
}
type gates struct {
	mu     sync.Mutex
	active map[requestKey]*gate
}

func (g *gates) lock(k requestKey) func() {
	if k.id == "" {
		return func() {}
	}
	g.mu.Lock()
	if g.active == nil {
		g.active = make(map[requestKey]*gate)
	}
	v := g.active[k]
	if v == nil {
		v = &gate{}
		g.active[k] = v
	}
	v.refs++
	g.mu.Unlock()
	v.mu.Lock()
	return sync.OnceFunc(func() {
		v.mu.Unlock()
		g.mu.Lock()
		defer g.mu.Unlock()
		v.refs--
		if v.refs == 0 {
			delete(g.active, k)
		}
	})
}

type CallNotifier struct {
	mu   sync.Mutex
	subs map[string]map[chan struct{}]bool
}

func (n *CallNotifier) Subscribe(id string) (<-chan struct{}, func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.subs == nil {
		n.subs = make(map[string]map[chan struct{}]bool)
	}
	if n.subs[id] == nil {
		n.subs[id] = make(map[chan struct{}]bool)
	}
	ch := make(chan struct{})
	n.subs[id][ch] = true
	return ch, func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		delete(n.subs[id], ch)
		if len(n.subs[id]) == 0 {
			delete(n.subs, id)
		}
	}
}
func (n *CallNotifier) Notify(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for ch := range n.subs[id] {
		close(ch)
	}
	delete(n.subs, id)
}
