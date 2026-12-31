package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
)

func TestClusterImport(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "db")
	cfg := config.Defaults()
	cfg.Server.ClusterWallet = true
	cfg.Relays = []config.Relay{{Name: "aa"}, {Name: "bb"}}
	cfg.Budget = config.Budget{Cap: 100, RefillAmount: 10, RefillPeriodS: 86400, RefillAnchor: "2026-01-01T00:00:00+08:00"}
	open := func() *Store {
		s, err := Open(ctx, path, 4096, 0)
		must(t, err)
		must(t, s.Configure(cfg))
		must(t, s.Start(ctx, 0))
		return s
	}
	s := open()
	defer func() { s.Close() }()
	uid, err := s.CreateUser(ctx, "alice", nil, nil)
	must(t, err)
	_, err = s.CreateUser(ctx, "bob", nil, nil)
	must(t, err)
	verify := func(posted, running float64) {
		t.Helper()
		u, e := s.Usage(ctx, uid, nil)
		must(t, e)
		w := u.Budget
		if w.PostedBalance != posted || w.RunningCost != running || w.Balance != money(posted-running) || !cfg.Budget.Aligned(w.NextRefillAt, 86400) {
			t.Fatal(w)
		}
	}
	m := Sample{Version: 1, InstanceID: "old", Unit: s.Unit, SampledAt: Now(), Users: []Meter{{Username: "alice", Closed: 2e6, Running: 1e6}, {Username: "bob", Closed: 10}, {Username: "absent", Closed: 1e6}}}
	exec := func(q string) { must(t, s.WriteTx(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(q); return err })) }
	exec("CREATE TRIGGER interrupt BEFORE INSERT ON cluster_costs BEGIN SELECT RAISE(ABORT,'before commit'); END")
	if s.ImportSample(ctx, "aa", m) == nil {
		t.Fatal("injected failure ignored")
	}
	verify(100, 0)
	exec("DROP TRIGGER interrupt")
	// Short task 11 already closed while task 10 still runs.
	must(t, s.ImportSample(ctx, "aa", m))
	s.Close()
	s = open()
	must(t, s.ImportSample(ctx, "aa", m))
	verify(98, 1)
	req, err := s.Credits(ctx, "aa", uid)
	must(t, err)
	if req.WorkerID != "old" || len(req.Users) != 1 || req.Users[0].Running != 1e6 || req.Users[0].Closed != 2e6 || req.Users[0].Budget.Balance != 97 {
		t.Fatal(req)
	}
	if s.ImportSample(ctx, "bb", m) == nil {
		t.Fatal("duplicate alias")
	}
	m.Users[0].Closed = 5e6
	m.Users[0].Running = 0
	m.Users[1].Closed = 9
	if s.ImportSample(ctx, "aa", m) == nil {
		t.Fatal("regressed")
	}
	verify(98, 1)
	m.Users = m.Users[:1]
	m.Unit = "other"
	if s.ImportSample(ctx, "aa", m) == nil {
		t.Fatal("currency mismatch")
	}
	m.Unit = s.Unit
	must(t, s.ImportSample(ctx, "aa", m))
	verify(95, 0)
	m.Users[0].Running = 6e6
	must(t, s.ImportSample(ctx, "aa", m))
	must(t, s.AdjustCredit(ctx, "alice", "set", 2))
	verify(8, 6)
	m.InstanceID = "replacement"
	m.Users[0].Closed = 1e6
	m.Users[0].Running = 3e6
	must(t, s.ImportSample(ctx, "aa", m))
	verify(7, 3)
	cfg.Relays = cfg.Relays[1:]
	s.Close()
	s = open()
	verify(7, 0)
	must(t, s.ImportSample(ctx, "bb", m))
	verify(7, 3)
	m.Users = []Meter{}
	must(t, s.ImportSample(ctx, "bb", m))
	verify(7, 0)
	var n int
	must(t, s.ReadDB().QueryRow("SELECT count(*) FROM users").Scan(&n))
	if n != 2 {
		t.Fatal(n)
	}
}

func TestManagedRecoveryAndGate(t *testing.T) {
	ctx := t.Context()
	cfg := config.Defaults()
	cfg.Server.ClusterWallet = true
	cfg.Gateway.Enabled = true
	path := filepath.Join(t.TempDir(), "worker")
	s, err := Open(ctx, path, 4096, 0)
	must(t, err)
	uid, err := s.CreateUser(ctx, "alice", nil, nil)
	must(t, err)
	must(t, s.Configure(cfg))
	post := func(cost float64) {
		must(t, s.WriteTx(ctx, func(tx *sql.Tx) error { return s.PostComputeCost(tx, uid, cost, Now()) }))
	}
	post(123) // first recovery precedes enrollment
	must(t, s.Start(ctx, 0))
	post(1.0000006)
	must(t, s.Close())
	s, err = Open(ctx, path, 4096, 0)
	must(t, err)
	defer s.Close()
	must(t, s.Configure(cfg))
	post(.5) // next recovery, before Start
	must(t, s.Start(ctx, 0))
	m, err := s.Sample(ctx)
	must(t, err)
	if m.Users[0].Closed != 1500001 {
		t.Fatal(m)
	}
	can := func(want bool) {
		t.Helper()
		u, e := s.Usage(ctx, uid, nil)
		must(t, e)
		if u.Budget.CanSubmit != want {
			t.Fatal(u.Budget)
		}
	}
	can(false)
	req := SyncRequest{Version: 1, EntryID: "entry", WorkerID: s.InstanceID, Unit: s.Unit, IssuedAt: Now(), Users: []Credit{{Username: "alice", Budget: proto.BudgetUsage{Balance: 1, Unit: s.Unit}, Closed: 1500001}}}
	s.InstallGate(req, false)
	can(false)
	s.InstallGate(req, true)
	can(true)
	old := req
	req.IssuedAt = req.IssuedAt.Add(time.Second)
	req.Users[0].Disabled = true
	s.InstallGate(req, false)
	can(false)
	old.Users[0].Disabled = false
	s.InstallGate(old, true)
	can(false)
	req.IssuedAt = req.IssuedAt.Add(time.Second)
	s.InstallGate(req, true)
	can(true)
	post(1)
	can(false)
	req.IssuedAt = req.IssuedAt.Add(time.Second)
	req.Users[0].Closed += 1e6
	s.InstallGate(req, true)
	can(true)
	req.IssuedAt = req.IssuedAt.Add(time.Second)
	req.Unit = "other"
	req.EntryID = ""
	s.InstallGate(req, true)
	if s.EntryID() != "entry" {
		t.Fatal("lost entry ID on unit mismatch")
	}
	can(false)
	if s.AdjustCredit(ctx, "alice", "add", 1) == nil || s.UpdateBudget(ctx, "alice", nil) == nil {
		t.Fatal("local credit changed")
	}

	// Newly created user admitted via forwarded header before next full poll survives stale in-flight poll.
	bobID, err := s.CreateUser(ctx, "bob", nil, nil)
	must(t, err)
	t0 := req.IssuedAt.Add(time.Second)
	s.InstallGate(SyncRequest{Version: 1, EntryID: "entry", WorkerID: s.InstanceID, Unit: s.Unit, IssuedAt: t0, Users: []Credit{{Username: "alice", Budget: proto.BudgetUsage{Balance: 1, Unit: s.Unit}, Closed: 2500001}}}, true)
	t2 := t0.Add(2 * time.Second)
	s.InstallGate(SyncRequest{Version: 1, EntryID: "entry", WorkerID: s.InstanceID, Unit: s.Unit, IssuedAt: t2, Users: []Credit{{Username: "bob", Budget: proto.BudgetUsage{Balance: 10, Unit: s.Unit}}}}, false)
	bobUsage, err := s.Usage(ctx, bobID, nil)
	must(t, err)
	if !bobUsage.Budget.CanSubmit {
		t.Fatalf("new user blocked after valid forwarded header: %+v", bobUsage.Budget)
	}
	// In-flight full poll sampled at t1 < t2 without bob must not erase bob's newer grant.
	s.InstallGate(SyncRequest{Version: 1, EntryID: "entry", WorkerID: s.InstanceID, Unit: s.Unit, IssuedAt: t0.Add(time.Second), Users: []Credit{{Username: "alice", Budget: proto.BudgetUsage{Balance: 1, Unit: s.Unit}, Closed: 2500001}}}, true)
	bobUsage, err = s.Usage(ctx, bobID, nil)
	must(t, err)
	if !bobUsage.Budget.CanSubmit {
		t.Fatalf("stale in-flight full poll erased new user grant: %+v", bobUsage.Budget)
	}

	// Managed Start() refuses queued tasks carrying quotes from another price unit.
	nowS := Stamp(Now())
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO quotes VALUES('qold',?,'echo',NULL,'batch',1,1,60,1,1,'OTHER',1,?,?)", bobID, nowS, nowS); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO tasks(task_id,task_seq,user_id,kind,mode,state,dir,cpu,memory_mb,max_runtime_s,quote_id,quote_snapshot_json,created_at)
 VALUES('told',1,?,'echo','batch','queued','dir',1,1,60,'qold','{}',?)`, bobID, nowS)
		return e
	}))
	if err := s.Start(ctx, 0); err == nil {
		t.Fatal("managed Start allowed queued task from another price unit")
	}

	// Stale cluster_sources row (> GateTTL) forces empty WorkerID so worker does not renew TTL infinitely.
	ec := config.Defaults()
	ec.Server.ClusterWallet = true
	ec.Budget = config.Budget{Cap: 100, RefillAmount: 100, RefillPeriodS: 3600}
	ec.Relays = []config.Relay{{Name: "w1", URL: "http://127.0.0.1:1", GatewayKey: "k"}}
	entry, err := Open(ctx, filepath.Join(t.TempDir(), "entry"), 4096, 0)
	must(t, err)
	defer entry.Close()
	must(t, entry.Configure(ec))
	must(t, entry.Start(ctx, 0))
	must(t, entry.ImportSample(ctx, "w1", Sample{Version: 1, InstanceID: "wk-1", Unit: ec.Price.Unit, SampledAt: Now(), Users: []Meter{}}))
	fresh, err := entry.Credits(ctx, "w1", "")
	must(t, err)
	if fresh.WorkerID != "wk-1" {
		t.Fatalf("expected fresh WorkerID wk-1, got %q", fresh.WorkerID)
	}
	must(t, entry.WriteTx(ctx, func(tx *sql.Tx) error {
		return one(tx.Exec("UPDATE cluster_sources SET synced_at=? WHERE relay_name='w1'", Stamp(Now().Add(-GateTTL-time.Second))))
	}))
	staleReq, err := entry.Credits(ctx, "w1", "")
	must(t, err)
	if staleReq.WorkerID != "" {
		t.Fatalf("expected empty WorkerID after GateTTL expiry, got %q", staleReq.WorkerID)
	}
}
