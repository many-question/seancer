package scheduler

import (
	"sync"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/store"
)

// Lock order: request gate -> task gate -> user namespace -> ledger -> writer.
// A reservation holds capacity, never the ledger mutex.
type Ledger struct {
	totalCPU, totalMemory, reserved int64
	mu                              sync.Mutex
	cpu, memory, limit              int64
	users                           map[string]reservedUser
}

func NewLedger(c config.Config) *Ledger {
	return &Ledger{totalCPU: c.Backend.CPU, totalMemory: c.Backend.Memory, cpu: c.Backend.CPU, memory: c.Backend.Memory, limit: c.Limits.Service.MaxPerUser, users: map[string]reservedUser{}}
}

type reservedUser struct{ cpu, memory, services int64 }

func (l *Ledger) Snapshot() proto.Capacity {
	c, _ := l.SnapshotUser("", store.UserLimits{})
	return c
}
func (l *Ledger) SnapshotUser(uid string, limits store.UserLimits) (proto.Capacity, proto.UserCapacity) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return proto.Capacity{TotalCPU: l.totalCPU, TotalMemoryMB: l.totalMemory, FreeCPU: l.cpu, FreeMemoryMB: l.memory, ReservedTasks: l.reserved}, l.available(uid, limits)
}
func (l *Ledger) available(uid string, limits store.UserLimits) proto.UserCapacity {
	u := l.users[uid]
	v := proto.UserCapacity{UsedCPU: u.cpu, UsedMemoryMB: u.memory, FreeCPU: l.cpu, FreeMemoryMB: l.memory}
	if limits.CPU > 0 {
		v.FreeCPU = min(v.FreeCPU, max(0, limits.CPU-u.cpu))
	}
	if limits.MemoryMB > 0 {
		v.FreeMemoryMB = min(v.FreeMemoryMB, max(0, limits.MemoryMB-u.memory))
	}
	return v
}
func (l *Ledger) fits(uid string, m proto.Mode, r proto.Resources, limits store.UserLimits) bool {
	v := l.available(uid, limits)
	return r.CPU > 0 && r.MemoryMB > 0 && r.CPU <= v.FreeCPU && r.MemoryMB <= v.FreeMemoryMB && (m != proto.Service || l.users[uid].services < l.limit)
}
func (l *Ledger) CanStartNow(uid string, m proto.Mode, r proto.Resources, limits store.UserLimits) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fits(uid, m, r, limits)
}

type Reservation struct{ release func() }

func (r *Reservation) Release() { r.release() }
func (l *Ledger) Reserve(uid string, m proto.Mode, r proto.Resources, limits store.UserLimits) *Reservation {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.fits(uid, m, r, limits) {
		return nil
	}
	l.reserved++
	l.cpu -= r.CPU
	l.memory -= r.MemoryMB
	u := l.users[uid]
	u.cpu += r.CPU
	u.memory += r.MemoryMB
	if m == proto.Service {
		u.services++
	}
	l.users[uid] = u
	return &Reservation{sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.reserved--
		l.cpu += r.CPU
		l.memory += r.MemoryMB
		u := l.users[uid]
		u.cpu -= r.CPU
		u.memory -= r.MemoryMB
		if m == proto.Service {
			u.services--
		}
		if u.cpu == 0 {
			delete(l.users, uid)
		} else {
			l.users[uid] = u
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
