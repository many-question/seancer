package scheduler

import (
	"cmp"
	"context"
	"database/sql"
	"log"
	"slices"
	"time"

	"github.com/many-question/seancer/internal/server/store"
)

func (a *Admission) patrol() {
	interval := a.QuotaInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	quotas := map[string]int64{}
	for {
		select {
		case <-a.stop:
			return
		case <-ticker.C:
			if err := a.inspectRunning(quotas); err != nil {
				log.Printf("storage inspection: %v", err)
			}
			a.signal()
		}
	}
}

func (a *Admission) inspectRunning(quotas map[string]int64) error {
	// PrepareTerminal replays pending operations under the user's namespace lock.
	rows, err := a.db.ReadDB().Query(`SELECT user_id FROM tasks WHERE state='running'
 UNION SELECT user_id FROM pending_fs_ops`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var users []string
	for rows.Next() {
		var uid string
		if err = rows.Scan(&uid); err != nil {
			return err
		}
		users = append(users, uid)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	ctx := context.Background()
	for _, uid := range users {
		select {
		case <-a.stop:
			return nil
		default:
		}
		ids, err := a.refreshOutputs(ctx, uid, quotas)
		if err != nil {
			log.Printf("scan outputs %s: %v", uid, err)
			continue
		}
		for _, id := range ids {
			if _, err = a.stopGroup(ctx, uid, "{}", id); err != nil {
				log.Printf("quota stop %s: %v", id, err)
				break
			}
		}
	}
	return nil
}

func (a *Admission) refreshOutputs(ctx context.Context, uid string, quotas map[string]int64) ([]string, error) {
	p, err := a.files.PrepareTerminal(ctx, uid, "", false)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	rows, err := a.db.ReadDB().QueryContext(ctx, "SELECT task_id,dir,visible_output_bytes FROM tasks WHERE user_id=? AND state='running' ORDER BY task_seq DESC", uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type output struct {
		id, dir     string
		size, delta int64
	}
	var outputs []output
	var growth int64
	changed := false
	for rows.Next() {
		var v output
		var old int64
		if err = rows.Scan(&v.id, &v.dir, &old); err != nil {
			return nil, err
		}
		v.size, err = p.OutputBytes(ctx, v.dir)
		if err != nil {
			log.Printf("scan %s: %v", v.id, err)
			continue
		}
		v.delta = v.size - old
		growth += v.delta
		changed = changed || v.delta != 0
		outputs = append(outputs, v)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if changed {
		err = a.db.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := a.db.Settle(tx, uid, store.Now()); err != nil {
				return err
			}
			for _, v := range outputs {
				if v.delta == 0 {
					continue
				}
				if _, err := tx.Exec("UPDATE tasks SET visible_output_bytes=? WHERE task_id=? AND state='running'", v.size, v.id); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	excess, quota, err := a.excess(ctx, uid)
	if err != nil {
		return nil, err
	}
	previous := quotas[uid]
	quotas[uid] = quota
	if excess <= 0 {
		return nil, nil
	}
	var ids []string
	if growth < excess && quota >= previous {
		// Retained excess alone cannot implicate another writer.
		for _, v := range outputs {
			if v.delta > 0 && v.size > quota {
				ids = append(ids, v.id)
			}
		}
		return ids, nil
	}
	// Preserve descending task_seq for equal deltas. On a quota cut
	// without any growth, stop at most the largest live writer.
	slices.SortStableFunc(outputs, func(a, b output) int { return cmp.Compare(b.delta, a.delta) })
	if len(outputs) > 0 && outputs[0].delta <= 0 {
		largest := slices.MaxFunc(outputs, func(a, b output) int { return cmp.Compare(a.size, b.size) })
		if largest.size > 0 {
			return []string{largest.id}, nil
		}
	}
	for _, v := range outputs {
		if excess <= 0 || v.delta <= 0 {
			break
		}
		ids = append(ids, v.id)
		excess -= v.delta
	}
	return ids, nil
}

func (a *Admission) excess(ctx context.Context, uid string) (int64, int64, error) {
	var excess, quota int64
	err := a.db.ReadTx(ctx, func(tx *sql.Tx) error {
		b, err := a.db.Occupancy(tx, uid)
		excess, quota = b.UsedBytes-b.QuotaBytes, b.QuotaBytes
		return err
	})
	return excess, quota, err
}
