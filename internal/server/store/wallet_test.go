package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/server/config"
)

func TestRefill(t *testing.T) {
	start := Now()
	// 20 hours at 150/hour with 1000 initially and no unused room.
	balance, stamp := refill(1000, 1000, 100, start, start.Add(20*time.Hour), time.Hour)
	balance -= 20 * 150
	if balance != -2000 {
		t.Fatal(balance)
	}
	for _, tc := range []struct {
		hours int
		want  float64
	}{{0, -2000}, {1, -1900}, {19, -100}, {20, 0}, {21, 100}, {100, 1000}} {
		got, next := refill(balance, 1000, 100, stamp, stamp.Add(time.Duration(tc.hours)*time.Hour+time.Minute), time.Hour)
		if got != tc.want || !next.Equal(stamp.Add(time.Duration(tc.hours)*time.Hour)) {
			t.Fatal(tc, got, next)
		}
	}
	got, next := refill(2200, 1000, 100, start, start.Add(3*time.Hour+time.Second), time.Hour)
	if got != 2200 || !next.Equal(start.Add(3*time.Hour)) {
		t.Fatal(got, next)
	}
}

func TestCreditWallet(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "db"), 4096, 0)
	must(t, err)
	defer s.Close()
	uid, err := s.CreateUser(ctx, "alice", nil, nil)
	must(t, err)
	use := func(uid string, want float64) {
		t.Helper()
		u, e := s.Usage(ctx, uid, new(Now().Add(time.Hour)))
		must(t, e)
		if u.Budget == nil || u.Budget.Balance != want || u.Budget.CanSubmit != (want > 0) {
			t.Fatal(u.Budget)
		}
	}
	s.Budget = config.Budget{Cap: 100, RefillAmount: 5, RefillPeriodS: 3600}
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error { return s.PostComputeCost(tx, uid, 123, Now()) }))
	must(t, s.Start(ctx, 0))
	use(uid, 100)
	user, err := s.GatewayUser(ctx, "gateway", true, func(string) error { return nil })
	must(t, err)
	use(user.ID, 100)
	id, err := s.CreateUser(ctx, "bob", nil, nil)
	must(t, err)
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error { return s.PostComputeCost(tx, id, 2, Now()) }))
	use(id, 98)
	must(t, s.AdjustCredit(ctx, "alice", "add", 50))
	must(t, s.Start(ctx, 0))
	use(uid, 150)
	must(t, s.AdjustCredit(ctx, "alice", "set", 0.3))
	must(t, s.AdjustCredit(ctx, "alice", "sub", 0.1))
	must(t, s.AdjustCredit(ctx, "alice", "sub", 0.2))
	use(uid, 0)
	// Two running segments. A heartbeat changes ledger snapshots, never credit.
	must(t, s.AdjustCredit(ctx, "alice", "set", 100))
	now := Now()
	start := Stamp(now.Add(-time.Minute))
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO quotes VALUES('q',?,'echo',NULL,'batch',1,1,600,2,2,'unit',2,?,?)", uid, start, start); e != nil {
			return e
		}
		for i, name := range []string{"ta", "tb"} {
			if _, e := tx.Exec(`INSERT INTO tasks(task_id,task_seq,user_id,kind,mode,state,dir,cpu,memory_mb,max_runtime_s,quote_id,quote_snapshot_json,created_at,last_resumed_at)
 VALUES(?,?,?,'echo','batch','running','dir',1,1,600,'q','{}',?,?)`, name, i+1, uid, start, start); e != nil {
				return e
			}
			if _, e := tx.Exec("INSERT INTO compute_ledger VALUES(NULL,?,?,?,?,0,2,0)", name, uid, start, start); e != nil {
				return e
			}
		}
		return advanceRunning(tx, now)
	}))
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		for i, name := range []string{"ta", "tb", ""} {
			w, e := s.Wallet(tx, uid, now)
			if e != nil {
				return e
			}
			if w.PostedBalance != 100-2*float64(i) || w.RunningCost != 4-2*float64(i) || w.Balance != 96 {
				t.Fatal(w)
			}
			if name != "" {
				if e = s.PostComputeCost(tx, uid, 2, now); e != nil {
					return e
				}
				if _, e = tx.Exec("UPDATE tasks SET state='succeeded',last_resumed_at=NULL WHERE task_id=?", name); e != nil {
					return e
				}
			}
		}
		return nil
	}))
}

func TestWalletPolicyChangesAndRounding(t *testing.T) {
	ctx := t.Context()

	// Pre-budget user configured before first Start() keeps NULL balance until Start().
	s, err := Open(ctx, filepath.Join(t.TempDir(), "db"), 4096, 0)
	must(t, err)
	defer s.Close()
	uid, err := s.CreateUser(ctx, "bob", nil, nil)
	must(t, err)
	s.Budget = config.Budget{Cap: 1000, RefillAmount: 500, RefillPeriodS: 3600}
	s.Unit = "credits"
	must(t, s.UpdateBudget(ctx, "bob", map[string]any{"cap": float64(100)}))
	var stored *float64
	must(t, s.ReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT credit_balance FROM users WHERE user_id=?", uid).Scan(&stored)
	}))
	if stored != nil {
		t.Fatal("pre-start UpdateBudget initialized balance early", *stored)
	}
	must(t, s.Start(ctx, 0))
	must(t, s.ReadTx(ctx, func(tx *sql.Tx) error {
		w, e := s.Wallet(tx, uid, Now())
		if e != nil {
			return e
		}
		if w.Balance != 100 || w.Cap != 100 {
			t.Fatal(w)
		}
		return nil
	}))

	// Shortening refill period after 59m must reset anchor to now, not grant 59 retroactive periods.
	must(t, s.AdjustCredit(ctx, "bob", "set", -5000))
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		return one(tx.Exec("UPDATE users SET credit_settled_at=? WHERE user_id=?", Stamp(Now().Add(-59*time.Minute)), uid))
	}))
	must(t, s.UpdateBudget(ctx, "bob", map[string]any{"period-s": int64(60)}))
	must(t, s.ReadTx(ctx, func(tx *sql.Tx) error {
		w, e := s.Wallet(tx, uid, Now())
		if e != nil {
			return e
		}
		if w.Balance != -5000 {
			t.Fatal("retroactive refill on period change", w)
		}
		return nil
	}))

	// Per-segment 1e-6 rounding matches individual terminal PostComputeCost rounding.
	must(t, s.AdjustCredit(ctx, "bob", "set", 3e-6))
	now := Now()
	segStart := Stamp(now.Add(-time.Second))
	rate := 1.4e-6 * 60 // 1.4e-6 per second -> rounds to 1e-6 individually
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO quotes VALUES('q2',?,'echo',NULL,'batch',1,1,600,2,2,'credits',?, ?, ?)", uid, rate, segStart, segStart); e != nil {
			return e
		}
		for i, id := range []string{"r1", "r2"} {
			if _, e := tx.Exec(`INSERT INTO tasks(task_id,task_seq,user_id,kind,mode,state,dir,cpu,memory_mb,max_runtime_s,quote_id,quote_snapshot_json,created_at,last_resumed_at)
 VALUES(?,?,?,'echo','batch','running','dir',1,1,600,'q2','{}',?,?)`, id, i+1, uid, segStart, segStart); e != nil {
				return e
			}
			if _, e := tx.Exec("INSERT INTO compute_ledger VALUES(NULL,?,?,?,?,0,?,0)", id, uid, segStart, segStart, rate); e != nil {
				return e
			}
		}
		return nil
	}))
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		w, e := s.Wallet(tx, uid, now)
		if e != nil {
			return e
		}
		if w.RunningCost != 2e-6 || w.Balance != 1e-6 || !w.CanSubmit {
			t.Fatal("per-segment rounding mismatch", w)
		}
		for _, id := range []string{"r1", "r2"} {
			if e = s.PostComputeCost(tx, uid, 1.4e-6, now); e != nil {
				return e
			}
			if _, e = tx.Exec("UPDATE tasks SET state='succeeded',last_resumed_at=NULL WHERE task_id=?", id); e != nil {
				return e
			}
		}
		after, e := s.Wallet(tx, uid, now)
		if e != nil {
			return e
		}
		if after.Balance != w.Balance {
			t.Fatal("balance drifted across settlement", w, after)
		}
		return nil
	}))
}

func TestWalletRefillAnchor(t *testing.T) {
	b := config.Budget{
		Cap:           100,
		RefillAmount:  100,
		RefillPeriodS: 86400,
		RefillAnchor:  "2026-01-01T00:00:00+08:00",
	}
	cst := time.FixedZone("CST", 8*3600)
	for _, tc := range []struct {
		now, want time.Time
	}{
		{time.Date(2026, 12, 27, 20, 51, 19, 0, cst), time.Date(2026, 12, 27, 0, 0, 0, 0, cst).UTC()},
		{time.Date(2026, 12, 27, 23, 59, 59, 0, cst), time.Date(2026, 12, 27, 0, 0, 0, 0, cst).UTC()},
		{time.Date(2026, 12, 28, 0, 0, 0, 0, cst), time.Date(2026, 12, 28, 0, 0, 0, 0, cst).UTC()},
		{time.Date(2025, 12, 31, 12, 0, 0, 0, cst), time.Date(2025, 12, 31, 0, 0, 0, 0, cst).UTC()},
	} {
		got := b.Anchor(tc.now, 86400)
		if !got.Equal(tc.want) || !b.Aligned(got, 86400) {
			t.Fatalf("Anchor(%v) = %v, want %v", tc.now, got, tc.want)
		}
	}

	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "db"), 4096, 0)
	must(t, err)
	defer s.Close()
	s.Budget = b
	s.Unit = "cpu-hour"

	// New user gets midnight-aligned next_refill_at.
	u1, err := s.CreateUser(ctx, "alice", nil, nil)
	must(t, err)
	now := Now()
	expectedNext := b.Anchor(now, 86400).Add(24 * time.Hour)
	must(t, s.ReadTx(ctx, func(tx *sql.Tx) error {
		w, e := s.Wallet(tx, u1, now)
		if e != nil {
			return e
		}
		if w.Balance != 100 || !w.NextRefillAt.Equal(expectedNext) {
			t.Fatalf("new user wallet = %+v, want next=%v", w, expectedNext)
		}
		return nil
	}))

	// Off-grid existing user snaps on Start(); already-aligned user preserves missed midnight refill.
	u2, err := s.CreateUser(ctx, "bob", nil, nil)
	must(t, err)
	must(t, s.AdjustCredit(ctx, "alice", "set", 20))
	must(t, s.AdjustCredit(ctx, "bob", "set", 20))
	offGrid := b.Anchor(now, 86400).Add(7 * time.Hour)
	yesterdayMidnight := b.Anchor(now, 86400).Add(-24 * time.Hour)
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		if e := one(tx.Exec("UPDATE users SET credit_settled_at=? WHERE user_id=?", Stamp(offGrid), u1)); e != nil {
			return e
		}
		return one(tx.Exec("UPDATE users SET credit_settled_at=? WHERE user_id=?", Stamp(yesterdayMidnight), u2))
	}))
	must(t, s.Start(ctx, 0))
	must(t, s.ReadTx(ctx, func(tx *sql.Tx) error {
		w1, e := s.Wallet(tx, u1, now)
		if e != nil {
			return e
		}
		if w1.Balance != 20 || !w1.NextRefillAt.Equal(expectedNext) {
			t.Fatalf("off-grid user did not snap cleanly: %+v", w1)
		}
		w2, e := s.Wallet(tx, u2, now)
		if e != nil {
			return e
		}
		if w2.Balance != 100 || !w2.NextRefillAt.Equal(expectedNext) {
			t.Fatalf("aligned user missed midnight refill across restart: %+v", w2)
		}
		return nil
	}))

	// Verify 1 core * 1 hour at 1/60 per core-min = exact 1.0 cpu-hour.
	if got := money(3600 * (0.016666666666666666) / 60); got != 1.0 {
		t.Fatalf("1 cpu-hour = %v, want 1.0", got)
	}
}
