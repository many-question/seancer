package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func money(n float64) float64 { return math.Round(n*1e6) / 1e6 }

// Advance whole periods only. Even a full wallet consumes elapsed periods.
func refill(balance, cap, amount float64, settled, now time.Time, period time.Duration) (float64, time.Time) {
	n := max(0, now.Sub(settled)/period)
	room := max(0, cap-balance)
	return money(balance + min(room, float64(n)*amount)), settled.Add(n * period)
}

type wallet struct {
	proto.BudgetUsage
	settled     time.Time
	initialized bool
}

// Posting needs only the stored balance. Reads and "set" also account for
// every active segment from its start, independent of ledger heartbeats.
func (s *Store) wallet(tx *sql.Tx, uid string, now time.Time, live bool) (wallet, error) {
	w := wallet{}
	var stored *float64
	var stamp *string
	b := s.CurrentBudget()
	err := tx.QueryRow(`SELECT credit_balance,credit_settled_at,coalesce(credit_cap,?),
 coalesce(credit_refill_amount,?),coalesce(credit_refill_period_s,?) FROM users WHERE user_id=?`, b.Cap, b.RefillAmount, b.RefillPeriodS, uid).Scan(&stored, &stamp, &w.Cap, &w.RefillAmount, &w.RefillPeriodS)
	if err != nil {
		return w, err
	}
	w.Unit = s.Unit
	w.Cap, w.RefillAmount = money(w.Cap), money(w.RefillAmount)
	w.PostedBalance, w.settled = w.Cap, b.Anchor(now, w.RefillPeriodS)
	if stored != nil && stamp != nil {
		w.initialized = true
		w.PostedBalance = *stored
		w.settled, err = time.Parse(layout, *stamp)
		if err != nil {
			return w, err
		}
	}
	period := time.Duration(w.RefillPeriodS) * time.Second
	w.PostedBalance, w.settled = refill(w.PostedBalance, w.Cap, w.RefillAmount, w.settled, now, period)
	w.NextRefillAt = w.settled.Add(period)
	if live {
		units, err := runningUnits(tx, uid, now)
		if err != nil {
			return w, err
		}
		if s.sources() != nil {
			w.Shared, w.WalletID = true, s.InstanceID
			var remote int64
			if err := tx.QueryRow(`SELECT coalesce(sum(running_u),0) FROM cluster_costs JOIN cluster_sources USING(instance_id)
 WHERE user_id=? AND relay_name IS NOT NULL`, uid).Scan(&remote); err != nil {
				return w, err
			}
			units += remote
		}
		w.RunningCost = float64(units) / 1e6
	}
	w.Balance = money(w.PostedBalance - w.RunningCost)
	w.InDebt, w.CanSubmit = w.Balance <= 0, w.Balance > 0
	return w, nil
}

func (s *Store) Wallet(tx *sql.Tx, uid string, now time.Time) (*proto.BudgetUsage, error) {
	if s.Managed {
		return s.managedWallet(tx, uid, now)
	}
	if !s.CurrentBudget().Enabled() {
		return nil, nil
	}
	w, err := s.wallet(tx, uid, now, true)
	if s.sources() != nil && err == nil {
		var disabled bool
		if err = tx.QueryRow("SELECT disabled FROM users WHERE user_id=?", uid).Scan(&disabled); disabled {
			w.CanSubmit = false
		}
	}
	return &w.BudgetUsage, err
}

func (w wallet) save(tx *sql.Tx, uid string) error {
	return one(tx.Exec("UPDATE users SET credit_balance=?, credit_settled_at=? WHERE user_id=?", money(w.PostedBalance), Stamp(w.settled), uid))
}

func (s *Store) PostComputeCost(tx *sql.Tx, uid string, cost float64, now time.Time) error {
	if s.Managed {
		// Skip recovery of work that predated the first enrollment.
		if s.meterUnit == "" {
			return nil
		}
		_, err := tx.Exec(`INSERT INTO cluster_meter(user_id,closed_u) VALUES(?,?)
 ON CONFLICT(user_id) DO UPDATE SET closed_u=closed_u+excluded.closed_u`, uid, micros(cost))
		return err
	}
	if !s.CurrentBudget().Enabled() {
		return nil
	}
	w, err := s.wallet(tx, uid, now, false)
	// A pre-wallet task may be finalized during boot recovery.
	if err != nil || !w.initialized {
		return err
	}
	w.PostedBalance -= money(cost)
	return w.save(tx, uid)
}

func (s *Store) AdjustCredit(ctx context.Context, name, op string, amount float64) error {
	if s.Managed {
		return errors.New("wallet managed by entry gateway")
	}
	if !s.CurrentBudget().Enabled() {
		return errors.New("budget disabled")
	}
	if math.IsNaN(amount) || math.IsInf(money(amount), 0) || op != "set" && amount < 0 {
		return errors.New("invalid credit amount")
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var uid string
		if err := tx.QueryRow("SELECT user_id FROM users WHERE username=?", name).Scan(&uid); err != nil {
			return err
		}
		w, err := s.wallet(tx, uid, Now(), op == "set")
		if err != nil {
			return err
		}
		switch op {
		case "add":
			w.PostedBalance += money(amount)
		case "sub":
			w.PostedBalance -= money(amount)
		case "set":
			w.PostedBalance = money(amount) + w.RunningCost
		default:
			return errors.New("expected add, sub or set")
		}
		return w.save(tx, uid)
	})
}

// Settle at the old rate before changing a user's refill policy.
func (s *Store) UpdateBudget(ctx context.Context, name string, fields map[string]any) error {
	if s.Managed {
		return errors.New("wallet managed by entry gateway")
	}
	if !s.CurrentBudget().Enabled() {
		return errors.New("budget disabled")
	}
	cap, c := fields["cap"]
	amount, a := fields["refill-amount"]
	period, p := fields["period-s"]
	if !c && !a && !p {
		return errors.New("missing budget options")
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var uid string
		if err := tx.QueryRow("SELECT user_id FROM users WHERE username=?", name).Scan(&uid); err != nil {
			return err
		}
		now := Now()
		w, err := s.wallet(tx, uid, now, false)
		if err != nil {
			return err
		}
		if w.initialized {
			b := s.CurrentBudget()
			nextPeriod := w.RefillPeriodS
			if p {
				nextPeriod = b.RefillPeriodS
				if v, ok := period.(int64); ok {
					nextPeriod = v
				}
			}
			if nextPeriod != w.RefillPeriodS || !b.Aligned(w.settled, nextPeriod) {
				w.settled = b.Anchor(now, nextPeriod)
			}
			if err = w.save(tx, uid); err != nil {
				return err
			}
		}
		return one(tx.Exec(`UPDATE users SET credit_cap=CASE WHEN ? THEN ? ELSE credit_cap END,
 credit_refill_amount=CASE WHEN ? THEN ? ELSE credit_refill_amount END,
 credit_refill_period_s=CASE WHEN ? THEN ? ELSE credit_refill_period_s END WHERE user_id=?`, c, cap, a, amount, p, period, uid))
	})
}

func (s *Store) initWallets(tx *sql.Tx, now time.Time) error {
	b := s.CurrentBudget()
	rows, err := tx.Query(`SELECT user_id,credit_balance,credit_settled_at,coalesce(credit_cap,?),coalesce(credit_refill_period_s,?) FROM users`, b.Cap, b.RefillPeriodS)
	if err != nil {
		return err
	}
	type pending struct {
		uid     string
		initBal *float64
		settled string
	}
	var updates []pending
	for rows.Next() {
		var uid string
		var bal *float64
		var stamp *string
		var capVal float64
		var periodS int64
		if err = rows.Scan(&uid, &bal, &stamp, &capVal, &periodS); err != nil {
			rows.Close()
			return err
		}
		aligned := Stamp(b.Anchor(now, periodS))
		if bal == nil {
			v := money(capVal)
			updates = append(updates, pending{uid: uid, initBal: &v, settled: aligned})
			continue
		}
		if b.RefillAnchor != "" {
			if stamp == nil {
				updates = append(updates, pending{uid: uid, settled: aligned})
			} else if t, e := time.Parse(layout, *stamp); e == nil && !b.Aligned(t, periodS) {
				updates = append(updates, pending{uid: uid, settled: aligned})
			}
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, u := range updates {
		if u.initBal != nil {
			if _, err = tx.Exec("UPDATE users SET credit_balance=?,credit_settled_at=? WHERE user_id=?", *u.initBal, u.settled, u.uid); err != nil {
				return err
			}
		} else {
			if _, err = tx.Exec("UPDATE users SET credit_settled_at=? WHERE user_id=?", u.settled, u.uid); err != nil {
				return err
			}
		}
	}
	return nil
}
