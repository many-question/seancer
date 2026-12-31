package store

import (
	"database/sql"
	"maps"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

// Grant is also the wire envelope for a single proxied request.
type Grant struct {
	Credit
	WorkerID string    `json:"worker_id"`
	IssuedAt time.Time `json:"issued_at"`
}

type GateSnapshot struct {
	entryID          string
	issued, received time.Time
	users            map[string]Grant
}

// A forwarded request may refresh one user's baseline, never the poll TTL.
// CAS preserves newer headers racing a full synchronization.
func (s *Store) InstallGate(req SyncRequest, full bool) map[string]bool {
	// A currency conflict invalidates the last authorization immediately.
	if req.Unit != s.Unit && full {
		req.WorkerID = s.InstanceID
		req.Users = nil
	}
	if req.WorkerID != s.InstanceID || req.IssuedAt.IsZero() {
		return nil
	}
	for {
		old := s.gate.Load()
		now := time.Now()
		next := &GateSnapshot{entryID: req.EntryID, issued: req.IssuedAt, received: now, users: make(map[string]Grant, len(req.Users))}
		if next.entryID == "" && old != nil {
			next.entryID = old.entryID
		}
		if full {
			if old != nil && !req.IssuedAt.After(old.issued) {
				return nil
			}
		} else {
			if old == nil || now.Sub(old.received) > GateTTL || len(req.Users) != 1 || req.Users[0].Budget.Unit != s.Unit {
				return nil
			}
			if v, ok := old.users[req.Users[0].Username]; ok {
				if !req.IssuedAt.After(v.IssuedAt) {
					return nil
				}
			} else if !req.IssuedAt.After(old.issued) {
				return nil
			}
			next.entryID = old.entryID
			next.received, next.issued, next.users = old.received, old.issued, maps.Clone(old.users)
		}
		changed := map[string]bool{}
		for _, u := range req.Users {
			u.Budget.Shared, u.Budget.WalletID = true, next.entryID
			g := Grant{Credit: u, WorkerID: req.WorkerID, IssuedAt: req.IssuedAt}
			var prior Grant
			if old != nil {
				prior = old.users[u.Username]
			}
			if prior.IssuedAt.After(req.IssuedAt) {
				g = prior
			}
			next.users[u.Username] = g
			if prior.Credit != g.Credit || old == nil || now.Sub(old.received) > GateTTL {
				changed[u.Username] = true
			}
		}
		if full && old != nil {
			for name, prior := range old.users {
				if _, ok := next.users[name]; !ok {
					if req.Unit == s.Unit && prior.IssuedAt.After(req.IssuedAt) {
						next.users[name] = prior
					} else {
						changed[name] = true
					}
				}
			}
		}
		if s.gate.CompareAndSwap(old, next) {
			return changed
		}
	}
}

func (s *Store) managedWallet(tx *sql.Tx, uid string, now time.Time) (*proto.BudgetUsage, error) {
	gate := s.gate.Load()
	blocked := &proto.BudgetUsage{Unit: s.Unit, Shared: true}
	if gate != nil {
		blocked.WalletID = gate.entryID
	}
	if gate == nil || now.Sub(gate.received) > GateTTL {
		return blocked, nil
	}
	var name string
	var closed int64
	var disabled bool
	if err := tx.QueryRow(`SELECT username,disabled,coalesce(closed_u,0) FROM users LEFT JOIN cluster_meter USING(user_id) WHERE user_id=?`, uid).Scan(&name, &disabled, &closed); err != nil {
		return nil, err
	}
	g, ok := gate.users[name]
	if !ok || g.Budget.Unit != s.Unit || closed < g.Closed {
		return blocked, nil
	}
	current, err := runningUnits(tx, uid, now)
	if err != nil {
		return nil, err
	}
	b := g.Budget
	delta := float64((closed-g.Closed)+(current-g.Running)) / 1e6
	b.Balance = money(b.Balance - delta)
	b.PostedBalance = money(b.PostedBalance - float64(closed-g.Closed)/1e6)
	b.RunningCost = money(b.RunningCost + float64(current-g.Running)/1e6)
	b.InDebt = b.Balance <= 0
	b.CanSubmit = !disabled && !g.Disabled && g.Budget.Balance > 0 && b.Balance > 0
	return &b, nil
}

// EntryID identifies the wallet even if its most recent snapshot has expired.
func (s *Store) EntryID() string {
	if gate := s.gate.Load(); gate != nil {
		return gate.entryID
	}
	return ""
}
