package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

type balance struct {
	proto.StorageUsage
	settled time.Time
	rate    float64
}

func (s *Store) balance(tx *sql.Tx, uid string) (balance, error) {
	var b balance
	var orphan int64
	var stamp string
	err := tx.QueryRow(`SELECT coalesce(quota_bytes,?),storage_settled_at,
 (SELECT meta_value FROM server_meta WHERE meta_key='storage_price_per_gb_min'),
 (SELECT coalesce(sum(size_bytes),0) FROM data_files WHERE user_id=u.user_id),
 (SELECT coalesce(sum(visible_output_bytes),0) FROM tasks WHERE user_id=u.user_id AND is_deleted=0),
 (SELECT coalesce(sum(size_bytes),0) FROM pinned_blobs WHERE user_id=u.user_id AND visible_refs=0 AND active_pin_count>0)
 FROM users u WHERE user_id=?`, s.DefaultQuota, uid).Scan(&b.QuotaBytes, &stamp, &b.rate, &b.DataBytes, &b.TasksBytes, &orphan)
	if err != nil {
		return b, err
	}
	b.settled, err = time.Parse(layout, stamp)
	b.UsedBytes = b.DataBytes + b.TasksBytes + orphan
	return b, err
}

func (b balance) cost(since, now time.Time) float64 {
	if since.Before(b.settled) {
		since = b.settled
	}
	return max(0, now.Sub(since).Minutes()) * b.rate * (float64(b.UsedBytes) / proto.GiB)
}

func (s *Store) Occupancy(tx *sql.Tx, uid string) (proto.StorageUsage, error) {
	b, err := s.balance(tx, uid)
	return b.StorageUsage, err
}

// Settle must precede all changes to visible bytes, orphan pins or rates.
func (s *Store) Settle(tx *sql.Tx, uid string, now time.Time) (proto.StorageUsage, error) {
	b, err := s.balance(tx, uid)
	if err != nil || !now.After(b.settled) {
		return b.StorageUsage, err
	}
	return b.StorageUsage, b.close(tx, uid, now)
}

func (b balance) close(tx *sql.Tx, uid string, now time.Time) error {
	if _, err := tx.Exec(`INSERT INTO storage_ledger(user_id,start_at,end_at,used_bytes,rate_per_gb_min,cost)
 VALUES(?,?,?,?,?,?)`, uid, Stamp(b.settled), Stamp(now), b.UsedBytes, b.rate, b.cost(b.settled, now)); err != nil {
		return err
	}
	return one(tx.Exec("UPDATE users SET storage_settled_at=? WHERE user_id=?", Stamp(now), uid))
}

func (s *Store) SettleBoot(ctx context.Context, boot time.Time) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error { return s.settleAll(tx, boot, true) })
}

func (s *Store) settleAll(tx *sql.Tx, now time.Time, boot bool) error {
	rows, err := tx.Query("SELECT user_id FROM users")
	if err != nil {
		return err
	}
	defer rows.Close()
	var users []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		users = append(users, id)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, uid := range users {
		b, err := s.balance(tx, uid)
		if err != nil {
			return err
		}
		if (boot || b.UsedBytes > 0) && now.After(b.settled) {
			if err = b.close(tx, uid, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// Match only the current running segment, never a previous run before a pause.
const running = ` FROM compute_ledger c JOIN tasks t USING(task_id,user_id)
 WHERE t.state='running' AND t.is_deleted=0 AND t.last_resumed_at=c.seg_start_at`

func advanceRunning(tx *sql.Tx, now time.Time) error {
	rows, err := tx.Query("SELECT c.segment_id,c.seg_start_at" + running)
	if err != nil {
		return err
	}
	defer rows.Close()
	type segment struct {
		id      int64
		seconds float64
	}
	var updates []segment
	for rows.Next() {
		var id int64
		var start string
		if err = rows.Scan(&id, &start); err != nil {
			return err
		}
		t, err := time.Parse(layout, start)
		if err != nil {
			return err
		}
		updates = append(updates, segment{id, max(0, now.Sub(t).Seconds())})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err = tx.Exec("UPDATE compute_ledger SET seg_end_at=?,run_s=?,cost=compute_per_min*?/60 WHERE segment_id=? AND seg_end_at<?", Stamp(now), u.seconds, u.seconds, u.id, Stamp(now)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Usage(ctx context.Context, uid string, since *time.Time) (proto.Usage, error) {
	var u proto.Usage
	err := s.ReadTx(ctx, func(tx *sql.Tx) error {
		b, err := s.balance(tx, uid)
		if err != nil {
			return err
		}
		now := Now()
		u.Budget, err = s.Wallet(tx, uid, now)
		if err != nil {
			return err
		}
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		if since != nil {
			start = since.UTC()
		}
		u.Storage = b.StorageUsage
		u.Cost.Since = start
		if err = tx.QueryRow(`SELECT count(*) FILTER(WHERE state='queued'),count(*) FILTER(WHERE state='running'),
 count(*) FILTER(WHERE state='running' AND mode='service') FROM tasks WHERE user_id=? AND is_deleted=0`, uid).Scan(&u.Tasks.Queued, &u.Tasks.Running, &u.Tasks.Service); err != nil {
			return err
		}
		if !start.Before(now) {
			return nil
		}
		u.Cost.Storage = b.cost(start, now)
		rows, err := tx.Query(`SELECT start_at,end_at,cost,'storage' FROM storage_ledger WHERE user_id=? AND end_at>?
 UNION ALL SELECT seg_start_at,seg_end_at,cost,'compute' FROM compute_ledger WHERE user_id=? AND seg_end_at>?
 UNION ALL SELECT c.seg_end_at,?,c.compute_per_min,'tail'`+running+" AND c.user_id=?", uid, Stamp(start), uid, Stamp(start), Stamp(now), uid)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a, z, kind string
			var cost float64
			if err = rows.Scan(&a, &z, &cost, &kind); err != nil {
				return err
			}
			from, err := time.Parse(layout, a)
			if err != nil {
				return err
			}
			to, err := time.Parse(layout, z)
			if err != nil {
				return err
			}
			if !to.After(from) || !to.After(start) {
				continue
			}
			if kind == "tail" {
				cost *= to.Sub(from).Minutes()
			}
			if start.After(from) {
				cost *= to.Sub(start).Seconds() / to.Sub(from).Seconds()
			}
			if kind == "storage" {
				u.Cost.Storage += cost
			} else {
				u.Cost.Compute += cost
			}
		}
		return rows.Err()
	})
	return u, err
}
