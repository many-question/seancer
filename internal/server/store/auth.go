package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"unicode"

	"github.com/many-question/seancer/internal/idgen"
)

var ids = idgen.New()

type User struct {
	ID, Name, TaskID string
	Quota            int64
}

func digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) Authenticate(ctx context.Context, token string) (User, error) {
	var u User
	hash := digest(token)
	err := s.ReadDB().QueryRowContext(ctx, `SELECT u.user_id,u.username,coalesce(u.quota_bytes,?),k.task_id
 FROM users u JOIN (
 SELECT user_id,'' task_id FROM api_keys WHERE key_sha256=? AND revoked_at IS NULL
 UNION ALL
 SELECT k.user_id,k.task_id FROM task_tokens k JOIN tasks t USING(task_id,user_id)
 WHERE token_sha256=? AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>?)
 AND t.state='running' AND t.is_deleted=0
 ) k USING(user_id) WHERE disabled=0`, s.DefaultQuota, hash, hash, Stamp(Now())).Scan(&u.ID, &u.Name, &u.Quota, &u.TaskID)
	return u, err
}

func (s *Store) CreateUser(ctx context.Context, name string, quota *int64, prepare func(string) error) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("empty username")
	}
	id, err := ids.Next("usr_")
	if err != nil {
		return "", err
	}
	if prepare != nil {
		if err = prepare(id); err != nil {
			return "", err
		}
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		return s.insertUser(tx, id, name, quota)
	})
	return id, err
}

func one(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return errors.New("expected exactly one matching record")
	}
	return err
}

func (s *Store) Disable(ctx context.Context, name string, disabled bool) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return one(tx.Exec("UPDATE users SET disabled=? WHERE username=?", disabled, name))
	})
}

func (s *Store) Quota(ctx context.Context, name string, quota *int64) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var uid string
		if err := tx.QueryRow("SELECT user_id FROM users WHERE username=?", name).Scan(&uid); err != nil {
			return err
		}
		if _, err := s.Settle(tx, uid, Now()); err != nil {
			return err
		}
		return one(tx.Exec("UPDATE users SET quota_bytes=? WHERE user_id=?", quota, uid))
	})
}

func (s *Store) CreateKey(ctx context.Context, name, desc string) (string, error) {
	id, err := ids.Next("key_")
	if err != nil {
		return "", err
	}
	var raw [32]byte
	rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		return one(tx.Exec(`INSERT INTO api_keys(key_id,user_id,key_prefix,key_sha256,description,created_at)
 SELECT ?,user_id,?,?,?,? FROM users WHERE username=?`, id, token[:8], digest(token), desc, Stamp(Now()), name))
	})
	if err != nil {
		return "", err
	}
	return token, nil
}
func (s *Store) Revoke(ctx context.Context, key string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return one(tx.Exec("UPDATE api_keys SET revoked_at=? WHERE (key_id=? OR key_prefix=?) AND revoked_at IS NULL", Stamp(Now()), key, key))
	})
}

func IssueToken(tx *sql.Tx, uid, id, token string) error {
	_, err := tx.Exec("INSERT INTO task_tokens(token_sha256,task_id,user_id,created_at) VALUES(?,?,?,?)", digest(token), id, uid, Stamp(Now()))
	return err
}

func (s *Store) insertUser(tx *sql.Tx, id, name string, quota *int64) error {
	nowTime := Now()
	now := Stamp(nowTime)
	var balance, settled any
	if s.Budget.Enabled() {
		balance, settled = money(s.Budget.Cap), Stamp(s.Budget.Anchor(nowTime, s.Budget.RefillPeriodS))
	}
	_, err := tx.Exec("INSERT INTO users(user_id,username,quota_bytes,created_at,storage_settled_at,credit_balance,credit_settled_at) VALUES(?,?,?,?,?,?,?)", id, name, quota, now, now, balance, settled)
	return err
}

// GatewayUser serializes the first lookup and directory creation with other writers.
func (s *Store) GatewayUser(ctx context.Context, name string, create bool, prepare func(string) error) (User, error) {
	var u User
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsSpace) >= 0 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return u, sql.ErrNoRows
	}
	const query = "SELECT user_id,username,coalesce(quota_bytes,?),disabled FROM users WHERE username=?"
	var disabled bool
	scan := func(row *sql.Row) error { return row.Scan(&u.ID, &u.Name, &u.Quota, &disabled) }
	err := scan(s.ReadDB().QueryRowContext(ctx, query, s.DefaultQuota, name))
	if create && errors.Is(err, sql.ErrNoRows) {
		err = s.WriteTx(ctx, func(tx *sql.Tx) error {
			if e := scan(tx.QueryRowContext(ctx, query, s.DefaultQuota, name)); !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			id, e := ids.Next("usr_")
			if e != nil {
				return e
			}
			if e = prepare(id); e != nil {
				return e
			}
			u = User{ID: id, Name: name, Quota: s.DefaultQuota}
			return s.insertUser(tx, id, name, nil)
		})
	}
	if disabled {
		return User{}, sql.ErrNoRows
	}
	return u, err
}

type UserLimits struct {
	CPU      int64 `json:"max_cpu"`
	MemoryMB int64 `json:"max_memory_mb"`
}

func (s *Store) UserLimits(ctx context.Context, uid string, defaults UserLimits) (UserLimits, error) {
	var l UserLimits
	err := s.ReadDB().QueryRowContext(ctx, "SELECT coalesce(max_cpu,?),coalesce(max_memory_mb,?) FROM users WHERE user_id=?", defaults.CPU, defaults.MemoryMB, uid).Scan(&l.CPU, &l.MemoryMB)
	return l, err
}

// Missing options leave their column untouched. A supplied nil restores inheritance.
func (s *Store) UpdateLimits(ctx context.Context, name string, fields map[string]*int64) error {
	cpu, c := fields["cpu"]
	mem, m := fields["memory-mb"]
	if !c && !m {
		return errors.New("expected --cpu or --memory-mb")
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return one(tx.Exec(`UPDATE users SET max_cpu=CASE WHEN ? THEN ? ELSE max_cpu END,
 max_memory_mb=CASE WHEN ? THEN ? ELSE max_memory_mb END WHERE username=?`, c, cpu, m, mem, name))
	})
}
