package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// A batch has one submission but each child has an independent successor.
type Tracked struct {
	Handle, RunID, SupersededBy, Previous string
	SpecJSON                              json.RawMessage
	After                                 []string
	Inputs                                []Input
}

func (s *Store) Tracked(ctx context.Context, h string) (Tracked, error) {
	t := Tracked{Handle: h}
	var raw []byte
	err := s.pool.ReadDB().QueryRowContext(ctx, "SELECT run_id,spec_json,superseded_by FROM tracked_tasks WHERE handle=?", h).Scan(&t.RunID, &raw, &t.SupersededBy)
	t.SpecJSON = raw
	return t, err
}

func (s *Store) Children(ctx context.Context, h string) ([]string, error) {
	rows, err := s.pool.ReadDB().QueryContext(ctx, "SELECT downstream FROM dependencies WHERE upstream=? ORDER BY downstream", h)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) PrepareRetry(ctx context.Context, r Retry, spec json.RawMessage) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := s.saveRetry(ctx, tx, r); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO retry_specs VALUES(?,?)", r.RootHandle, []byte(spec))
		return err
	})
}

func (s *Store) RetrySpec(ctx context.Context, h string) (json.RawMessage, error) {
	var b []byte
	err := s.pool.ReadDB().QueryRowContext(ctx, "SELECT spec_json FROM retry_specs WHERE root_handle=?", h).Scan(&b)
	return b, err
}

// Finish publishes all handles, edges and successors under the same fence
// as the submission. A crash before commit leaves only the replayable body.
func (s *Store) Finish(ctx context.Context, run Run, retry *Retry, tasks []Tracked, aff map[string]Affinity, quotes []CachedQuote) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		sub := run.Submission
		if retry != nil {
			sub = retry.Submission
		}
		if err := sub.checkSend(sub.Lease, s.now()); err != nil {
			return err
		}
		if retry == nil {
			if err := s.saveRun(ctx, tx, run, nil); err != nil {
				return err
			}
		} else if err := s.saveRetry(ctx, tx, *retry); err != nil {
			return err
		}
		return track(ctx, tx, sub, tasks, aff, quotes)
	})
}

// FinishPart advances a frozen workflow and publishes the accepted children
// under the same lease fence. No new request can race this transaction.
func (s *Store) FinishPart(ctx context.Context, run Run, tasks []Tracked, aff map[string]Affinity, quotes []CachedQuote) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		sub := run.Submission
		if err := sub.checkSend(run.Lease, s.now()); err != nil {
			return err
		}
		run.Submission = Submission{Lease: run.Lease, Status: "spread"}
		if len(run.HandleJSON) > 0 {
			run.Status = "accepted"
		}
		if err := s.saveRun(ctx, tx, run, nil); err != nil {
			return err
		}
		return track(ctx, tx, sub, tasks, aff, quotes)
	})
}

func track(ctx context.Context, tx *sql.Tx, sub Submission, tasks []Tracked, aff map[string]Affinity, quotes []CachedQuote) error {
	for _, t := range tasks {
		if _, err := tx.ExecContext(ctx, "INSERT INTO tracked_tasks(handle,run_id,spec_json) VALUES(?,?,?)", t.Handle, t.RunID, []byte(t.SpecJSON)); err != nil {
			return err
		}
		if err := insertInputs(ctx, tx, t.RunID, t.Inputs); err != nil {
			return err
		}
		for _, h := range t.After {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO dependencies VALUES(?,?)", h, t.Handle); err != nil {
				return err
			}
		}
		if t.Previous != "" {
			if err := changed(tx.ExecContext(ctx, "UPDATE tracked_tasks SET superseded_by=? WHERE handle=? AND superseded_by=''", t.Handle, t.Previous)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE runs SET superseded_by=? WHERE run_id=? AND endpoint='tasks' AND (superseded_by='' OR superseded_by=?)", t.Handle, t.RunID, t.Previous); err != nil {
				return err
			}
		}
	}
	// Each accepted task consumes one use, even when batch children
	// share a quote. Publish the cache with the handles exactly once.
	for _, q := range quotes {
		raw, err := json.Marshal(q.Quote)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO quotes_cache VALUES(?,?,?,?,?,?) ON CONFLICT(instance_id,user_name,quote_id) DO UPDATE SET remaining=max(0,remaining-1)", sub.InstanceID, sub.UserName, q.ID, raw, q.ExpiresAt.UnixNano(), q.Remaining); err != nil {
			return err
		}
	}
	for key, a := range aff {
		if _, err := tx.ExecContext(ctx, "INSERT INTO affinities VALUES(?,?,?,?) ON CONFLICT(affinity_key) DO UPDATE SET expires_at=max(expires_at,excluded.expires_at) WHERE server_name=excluded.server_name AND instance_id=excluded.instance_id", key, a.ServerName, a.InstanceID, a.ExpiresAt.UnixNano()); err != nil {
			return err
		}
	}
	return nil
}

// CheckLease also covers the placement phase before any ID is allocated.
func (s *Store) CheckLease(ctx context.Context, id string, l Lease, retry bool) error {
	t := runs
	if retry {
		t = retries
	}
	var expiry int64
	var first sql.NullInt64
	err := s.pool.ReadDB().QueryRowContext(ctx, "SELECT lease_expires_at,first_sent_at FROM "+t.table+" WHERE "+t.key+"=? AND lease_owner=? AND lease_epoch=?", id, l.Owner, l.Epoch).Scan(&expiry, &first)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return err
	}
	now := s.now()
	if now.UnixNano() >= expiry {
		return ErrLeaseLost
	}
	if first.Valid && !now.Before(time.Unix(0, first.Int64).Add(replayWindow)) {
		return ErrIdempotencyExpired
	}
	return nil
}

func (s *Store) Release(ctx context.Context, id string, l Lease, retry bool) error {
	t := runs
	if retry {
		t = retries
	}
	return s.exec(ctx, "UPDATE "+t.table+" SET lease_expires_at=0 WHERE "+t.key+"=? AND lease_owner=? AND lease_epoch=? AND lease_expires_at>?", id, l.Owner, l.Epoch, s.now().UnixNano())
}

func (s *Store) DiscardQuote(ctx context.Context, instance, user, id string) error {
	return s.exec(ctx, "UPDATE quotes_cache SET remaining=0 WHERE instance_id=? AND user_name=? AND quote_id=?", instance, user, id)
}
