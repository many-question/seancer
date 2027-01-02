package store

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/many-question/seancer/internal/server/config"
)

func (s *Store) CurrentBudget() config.Budget {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Budget
}
func (s *Store) quota() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.DefaultQuota
}
func (s *Store) sources() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.relays
}

// Keep each WAL read snapshot paired with one generation of wallet defaults.
// This gate is separate from mu: reads inside fn also consult CurrentBudget.
// Take the gate before acquiring a connection, never from inside a transaction.
func (s *Store) ReadTx(ctx context.Context, fn func(*sql.Tx) error) error {
	s.generation.RLock()
	defer s.generation.RUnlock()
	return s.Pool.ReadTx(ctx, fn)
}

// Settle under the old prices. Publish the new defaults only after COMMIT.
// Synchronizers for retired sources have already stopped.
func (s *Store) Reload(ctx context.Context, c config.Config) error {
	s.generation.Lock()
	defer s.generation.Unlock()
	relays := activeRelays(c)
	locked := false
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := Now()
		var price float64
		if err := tx.QueryRow("SELECT meta_value FROM server_meta WHERE meta_key='storage_price_per_gb_min'").Scan(&price); err != nil {
			return err
		}
		if price != c.Price.Storage {
			if err := s.settleAll(tx, now, true); err != nil {
				return err
			}
			if err := setStoragePrice(tx, c.Price.Storage, now); err != nil {
				return err
			}
		}
		if c.Budget.Enabled() && c.Budget != s.CurrentBudget() {
			if err := s.settleBudget(tx, c.Budget, now); err != nil {
				return err
			}
		}
		if err := s.retireSources(tx, relays); err != nil {
			return err
		}
		s.mu.Lock()
		locked = true
		return nil
	})
	if err == nil {
		s.Budget, s.DefaultQuota, s.relays = c.Budget, c.Limits.Storage, relays
	}
	return err
}

func setStoragePrice(tx *sql.Tx, price float64, now time.Time) error {
	value := strconv.FormatFloat(price, 'g', -1, 64)
	if _, err := tx.Exec(`UPDATE server_meta SET meta_value=? WHERE meta_key='storage_price_updated_at'
 AND (SELECT meta_value FROM server_meta WHERE meta_key='storage_price_per_gb_min')<>?`, Stamp(now), value); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE server_meta SET meta_value=? WHERE meta_key='storage_price_per_gb_min'", value)
	return err
}

func (s *Store) settleBudget(tx *sql.Tx, next config.Budget, now time.Time) error {
	rows, err := tx.Query("SELECT user_id,coalesce(credit_refill_period_s,?) FROM users WHERE credit_balance IS NOT NULL", next.RefillPeriodS)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var uid string
		var period int64
		if err = rows.Scan(&uid, &period); err != nil {
			return err
		}
		w, err := s.wallet(tx, uid, now, false)
		if err != nil {
			return err
		}
		if period != w.RefillPeriodS {
			w.settled = next.Anchor(now, period)
		}
		if err = w.save(tx, uid); err != nil {
			return err
		}
	}
	return rows.Err()
}
