package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/server/config"
)

func TestReloadAccounting(t *testing.T) {
	ctx := t.Context()
	c := config.Defaults()
	c.Budget = config.Budget{Cap: 100, RefillAmount: 2, RefillPeriodS: 60}
	c.Server.ClusterWallet = true
	c.Price.Storage = 2
	c.Relays = []config.Relay{{Name: "old", URL: "http://old"}}
	s, err := Open(ctx, filepath.Join(t.TempDir(), "db"), c.Limits.Storage, 2)
	must(t, err)
	defer s.Close()
	must(t, s.Configure(c))
	uid, err := s.CreateUser(ctx, "test", nil, nil)
	must(t, err)
	exec := func(q string, args ...any) {
		t.Helper()
		must(t, s.WriteTx(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err }))
	}
	exec("UPDATE users SET storage_settled_at=?, credit_balance=0, credit_settled_at=?", Stamp(Now().Add(-time.Minute)), Stamp(Now().Add(-65*time.Second)))
	exec("INSERT INTO pinned_blobs VALUES('b',?,NULL,1073741824,NULL,0,1)", uid)
	exec("INSERT INTO cluster_sources VALUES('worker','old',?,?)", s.Unit, Stamp(Now()))
	exec("INSERT INTO cluster_costs VALUES('worker',?,7,9)", uid)
	next := c
	next.Price.Storage = 3
	next.Limits.Storage++
	next.Budget.RefillAmount = 10
	next.Relays = []config.Relay{{Name: "new", URL: "http://new"}}
	exec(`CREATE TRIGGER reject_reload BEFORE UPDATE ON cluster_sources BEGIN SELECT RAISE(ABORT,'reject'); END`)
	// A key rotation at the same URL must not touch the instance binding.
	rotated := c
	rotated.Relays = []config.Relay{{Name: "old", URL: "http://old", GatewayKey: "rotated"}}
	must(t, s.Reload(ctx, rotated))
	if s.Reload(ctx, next) == nil || s.quota() != c.Limits.Storage || s.CurrentBudget() != c.Budget || s.sources()["old"] != "http://old" {
		t.Fatal("failed reload published defaults")
	}
	var count int
	must(t, s.ReadDB().QueryRow("SELECT count(*) FROM storage_ledger").Scan(&count))
	if count != 0 {
		t.Fatal("settlement not rolled back")
	}
	exec("DROP TRIGGER reject_reload")
	must(t, s.Reload(ctx, next))
	var rate, price, credit float64
	var end, updated string
	var posted, running int
	must(t, s.ReadDB().QueryRow(`SELECT rate_per_gb_min,end_at,(SELECT meta_value FROM server_meta WHERE meta_key='storage_price_per_gb_min'),
 (SELECT meta_value FROM server_meta WHERE meta_key='storage_price_updated_at'),credit_balance,posted_u,running_u
 FROM storage_ledger JOIN users USING(user_id) JOIN cluster_costs USING(user_id)`).Scan(&rate, &end, &price, &updated, &credit, &posted, &running))
	if rate != 2 || end != updated || price != 3 || credit != 2 || posted != 7 || running != 0 || s.quota() != next.Limits.Storage || s.CurrentBudget() != next.Budget || s.sources()["new"] != "http://new" || len(s.sources()) != 1 {
		t.Fatal(rate, end, price, updated, credit, posted, running)
	}
}

func TestDrainReason(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "db"), 10, 0)
	must(t, err)
	defer s.Close()
	for _, reason := range []string{"two\nlines", "bad\x00text", strings.Repeat("x", 257)} {
		if s.SetDrain(ctx, Drain{Draining: true, Reason: reason}) == nil {
			t.Fatal("accepted invalid reason")
		}
	}
	d, err := ReadDrain(ctx, s.ReadDB())
	must(t, err)
	if d != (Drain{}) {
		t.Fatal(d)
	}
}

func TestCreditsAcrossBudgetReload(t *testing.T) {
	ctx := t.Context()
	c := config.Defaults()
	c.Server.ClusterWallet = true
	c.Relays = []config.Relay{{Name: "worker", URL: "http://worker"}}
	c.Budget = config.Budget{Cap: 100, RefillAmount: 1, RefillPeriodS: 3600}
	s, err := Open(ctx, filepath.Join(t.TempDir(), "db"), c.Limits.Storage, 0)
	must(t, err)
	defer s.Close()
	must(t, s.Configure(c))
	const users = 500
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i<?)
 INSERT INTO users(user_id,username,storage_settled_at,created_at,credit_balance,credit_settled_at)
 SELECT 'u'||i,'user'||i,?,?,-6,? FROM ids`, users, Stamp(Now()), Stamp(Now()), Stamp(Now().Add(-61*time.Minute)))
		return e
	}))
	// Both valid snapshots contain -5. Applying the new refill to old rows would yield +4.
	next := c
	next.Budget.RefillAmount = 10
	done := make(chan error, 1)
	go func() {
		time.Sleep(5 * time.Millisecond)
		done <- s.Reload(ctx, next)
	}()
	first, err := s.Credits(ctx, "worker", "")
	must(t, <-done)
	must(t, err)
	second, err := s.Credits(ctx, "worker", "")
	must(t, err)
	for _, req := range []SyncRequest{first, second} {
		if len(req.Users) != users {
			t.Fatal(len(req.Users))
		}
		for _, u := range req.Users {
			if u.Budget.RefillAmount != req.Users[0].Budget.RefillAmount || u.Budget.Balance != -5 || u.Budget.CanSubmit {
				t.Fatalf("mixed wallet snapshot: %+v", u)
			}
		}
	}
	if second.Users[0].Budget.RefillAmount != 10 {
		t.Fatal("new budget missing")
	}
}
