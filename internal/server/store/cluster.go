package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
)

const GateTTL = 10 * time.Second

func (s *Store) Configure(c config.Config) error {
	s.Budget, s.Unit = c.Budget, c.Price.Unit
	s.Managed = c.Server.ClusterWallet && c.Gateway.Enabled
	s.relays = activeRelays(c)
	if s.Managed && s.meterUnit != "" && s.meterUnit != s.Unit {
		return errors.New("cluster meter unit changed")
	}
	return nil
}

func activeRelays(c config.Config) map[string]string {
	var relays map[string]string
	if c.Server.ClusterWallet && !c.Gateway.Enabled {
		relays = map[string]string{}
		for _, r := range c.Relays {
			if !r.Disabled {
				relays[r.Name] = r.URL
			}
		}
	}
	return relays
}

func (s *Store) startCluster(tx *sql.Tx, now time.Time) error {
	if s.Managed {
		var mismatched int
		if err := tx.QueryRow(`SELECT count(*) FROM tasks t JOIN quotes q USING(quote_id)
 WHERE t.is_deleted=0 AND t.state IN ('queued','running') AND q.price_unit<>?`, s.Unit).Scan(&mismatched); err != nil {
			return err
		}
		if mismatched > 0 {
			return fmt.Errorf("cannot start managed cluster meter with %d active task(s) from another price unit", mismatched)
		}
		if s.meterUnit == "" {
			_, err := tx.Exec(`INSERT INTO server_meta VALUES('cluster_meter_unit',?),('cluster_meter_started_at',?)`, s.Unit, Stamp(now))
			return err
		}
	}
	return s.retireSources(tx, s.relays)
}
func (s *Store) retireSources(tx *sql.Tx, relays map[string]string) error {
	if relays == nil {
		return nil
	}
	rows, err := tx.Query("SELECT relay_name,unit FROM cluster_sources WHERE relay_name IS NOT NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	var retired []string
	for rows.Next() {
		var name, unit string
		if err = rows.Scan(&name, &unit); err != nil {
			return err
		}
		if target, ok := relays[name]; !ok || target != s.relays[name] || unit != s.Unit {
			retired = append(retired, name)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, name := range retired {
		if err = retire(tx, name); err != nil {
			return err
		}
	}
	return nil
}

func retire(tx *sql.Tx, name string) error {
	if _, err := tx.Exec("UPDATE cluster_costs SET running_u=0 WHERE instance_id=(SELECT instance_id FROM cluster_sources WHERE relay_name=?)", name); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE cluster_sources SET relay_name=NULL WHERE relay_name=?", name)
	return err
}

type Meter struct {
	UID      string `json:"-"`
	Username string `json:"username"`
	Closed   int64  `json:"closed_u"`
	Running  int64  `json:"running_u"`
}
type Sample struct {
	Version    int       `json:"version"`
	InstanceID string    `json:"instance_id"`
	Unit       string    `json:"unit"`
	SampledAt  time.Time `json:"sampled_at"`
	Users      []Meter   `json:"users"`
}
type Credit struct {
	Username string            `json:"username"`
	Disabled bool              `json:"disabled"`
	Closed   int64             `json:"base_closed_u"`
	Running  int64             `json:"base_running_u"`
	Budget   proto.BudgetUsage `json:"budget"`
}
type SyncRequest struct {
	Version  int       `json:"version"`
	EntryID  string    `json:"entry_id"`
	WorkerID string    `json:"worker_id"`
	Unit     string    `json:"unit"`
	IssuedAt time.Time `json:"issued_at"`
	Users    []Credit  `json:"users"`
}

func micros(cost float64) int64 { return int64(math.Round(cost * 1e6)) }

func segmentUnits(start string, price float64, now time.Time) (int64, error) {
	t, err := time.Parse(time.RFC3339Nano, start)
	if err != nil {
		return 0, err
	}
	return micros(max(0, now.Sub(t).Seconds()) * price / 60), nil
}

func runningUnits(tx *sql.Tx, uid string, now time.Time) (int64, error) {
	rows, err := tx.Query("SELECT c.seg_start_at,c.compute_per_min"+running+" AND c.user_id=?", uid)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var n int64
	for rows.Next() {
		var start string
		var price float64
		if err = rows.Scan(&start, &price); err != nil {
			return 0, err
		}
		v, err := segmentUnits(start, price, now)
		if err != nil {
			return 0, err
		}
		n += v
	}
	return n, rows.Err()
}

// All totals use one WAL snapshot. A closing segment can occur on only one side.
func (s *Store) Sample(ctx context.Context) (Sample, error) {
	out := Sample{Version: 1, InstanceID: s.InstanceID, Unit: s.Unit, Users: []Meter{}}
	err := s.ReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT u.user_id,u.username,coalesce(m.closed_u,0),r.seg_start_at,r.compute_per_min
 FROM users u LEFT JOIN cluster_meter m USING(user_id)
 LEFT JOIN (SELECT c.user_id,c.seg_start_at,c.compute_per_min` + running + `) r USING(user_id)
 ORDER BY u.user_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		out.SampledAt = Now()
		for rows.Next() {
			var m Meter
			var start *string
			var price *float64
			if err = rows.Scan(&m.UID, &m.Username, &m.Closed, &start, &price); err != nil {
				return err
			}
			n := len(out.Users)
			if n == 0 || out.Users[n-1].UID != m.UID {
				out.Users = append(out.Users, m)
			}
			if start != nil {
				v, err := segmentUnits(*start, *price, out.SampledAt)
				if err != nil {
					return err
				}
				out.Users[len(out.Users)-1].Running += v
			}
		}
		return rows.Err()
	})
	return out, err
}

// uid is empty for a full poll, or the authenticated user for a proxy header.
func (s *Store) Credits(ctx context.Context, relay, uid string) (SyncRequest, error) {
	out := SyncRequest{Version: 1, EntryID: s.InstanceID, Unit: s.Unit, Users: []Credit{}}
	err := s.ReadTx(ctx, func(tx *sql.Tx) error {
		out.IssuedAt = Now()
		if err := tx.QueryRow("SELECT coalesce((SELECT instance_id FROM cluster_sources WHERE relay_name=? AND synced_at>=?),'')", relay, Stamp(out.IssuedAt.Add(-GateTTL))).Scan(&out.WorkerID); err != nil {
			return err
		}
		q := `SELECT u.user_id,u.username,u.disabled,coalesce(c.posted_u,0),coalesce(c.running_u,0)
 FROM users u LEFT JOIN cluster_costs c ON c.user_id=u.user_id AND c.instance_id=?`
		args := []any{out.WorkerID}
		if uid != "" {
			q += " WHERE u.user_id=?"
			args = append(args, uid)
		}
		rows, err := tx.Query(q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var v Credit
			if err = rows.Scan(&id, &v.Username, &v.Disabled, &v.Closed, &v.Running); err != nil {
				return err
			}
			w, err := s.wallet(tx, id, out.IssuedAt, true)
			if err != nil {
				return err
			}
			v.Budget = w.BudgetUsage
			out.Users = append(out.Users, v)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Store) ImportSample(ctx context.Context, relay string, m Sample) error {
	if _, active := s.sources()[relay]; !active || m.Version != 1 || m.InstanceID == "" || m.InstanceID == s.InstanceID || m.Unit != s.Unit || m.Users == nil || m.SampledAt.IsZero() {
		return errors.New("invalid cluster sample or currency mismatch")
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := Now()
		var active string
		if err := tx.QueryRow("SELECT coalesce((SELECT instance_id FROM cluster_sources WHERE relay_name=?),'')", relay).Scan(&active); err != nil {
			return err
		}
		if active != "" && active != m.InstanceID {
			if err := retire(tx, relay); err != nil {
				return err
			}
		}
		// Never let aliases or currency changes share an accounting cursor.
		if err := one(tx.Exec(`INSERT INTO cluster_sources(instance_id,relay_name,unit,synced_at) VALUES(?,?,?,?)
 ON CONFLICT(instance_id) DO UPDATE SET relay_name=excluded.relay_name,synced_at=excluded.synced_at
 WHERE unit=excluded.unit AND (relay_name IS NULL OR relay_name=excluded.relay_name)`, m.InstanceID, relay, m.Unit, Stamp(now))); err != nil {
			return fmt.Errorf("cluster source binding: %w", err)
		}
		if _, err := tx.Exec("UPDATE cluster_costs SET running_u=0 WHERE instance_id=? AND running_u<>0", m.InstanceID); err != nil {
			return err
		}
		for _, v := range m.Users {
			var uid string
			var posted int64
			err := tx.QueryRow(`SELECT u.user_id,coalesce(c.posted_u,0) FROM users u LEFT JOIN cluster_costs c
 ON u.user_id=c.user_id AND c.instance_id=? WHERE username=?`, m.InstanceID, v.Username).Scan(&uid, &posted)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if v.Closed < posted || v.Running < 0 {
				return errors.New("cluster meter regressed or invalid")
			}
			if delta := v.Closed - posted; delta > 0 {
				if err = s.PostComputeCost(tx, uid, float64(delta)/1e6, now); err != nil {
					return err
				}
			}
			if v.Closed == posted && v.Running == 0 {
				continue
			}
			if _, err = tx.Exec(`INSERT INTO cluster_costs(instance_id,user_id,posted_u,running_u) VALUES(?,?,?,?)
 ON CONFLICT(instance_id,user_id) DO UPDATE SET posted_u=excluded.posted_u,running_u=excluded.running_u`, m.InstanceID, uid, v.Closed, v.Running); err != nil {
				return err
			}
		}
		return nil
	})
}
