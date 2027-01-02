package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func quota(s string) (*int64, error) {
	if s == "default" {
		return nil, nil
	}
	if _, err := strconv.ParseUint(s, 10, 63); err == nil {
		s += "B"
	}
	n, err := proto.ParseBytes(s)
	return &n, err
}

func admin(ctx context.Context, c config.Config, db *store.Store, files *storage.Files, args []string) error {
	if len(args) == 1 && args[0] == "status" {
		return status(ctx, c, db)
	}
	if len(args) >= 2 && args[0] == "drain" {
		d := store.Drain{Draining: args[1] == "on"}
		switch {
		case len(args) == 2 && (d.Draining || args[1] == "off"):
		case d.Draining && len(args) == 4 && args[2] == "--reason":
			d.Reason = args[3]
		default:
			return errors.New("usage: drain on [--reason TEXT] | drain off")
		}
		if err := db.SetDrain(ctx, d); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(d)
	}
	usage := errors.New("admin: check | drain on [--reason TEXT] | drain off | user credit NAME add|sub|set AMOUNT | user budget NAME [--cap N|default] [--refill-amount N|default] [--period-s N|default] | user show NAME | user limits NAME [--cpu N|default] [--memory-mb N|default] | user create NAME [--quota SIZE] | user enable/disable NAME | key create NAME [--desc TEXT] | key list NAME | key revoke ID_OR_PREFIX | quota set NAME SIZE_OR_DEFAULT | status")
	if len(args) < 3 {
		return usage
	}
	name := args[2]
	switch args[0] + " " + args[1] {
	case "user show":
		if len(args) != 3 {
			return usage
		}
		var uid string
		var cpu, mem *int64
		if err := db.ReadDB().QueryRowContext(ctx, "SELECT user_id,max_cpu,max_memory_mb FROM users WHERE username=?", name).Scan(&uid, &cpu, &mem); err != nil {
			return err
		}
		effective, err := db.UserLimits(ctx, uid, store.UserLimits{CPU: c.Limits.MaxUserCPU, MemoryMB: c.Limits.MaxUserMemoryMB})
		if err != nil {
			return err
		}
		result := map[string]any{"username": name, "max_cpu": cpu, "max_memory_mb": mem, "effective": effective}
		if db.CurrentBudget().Enabled() {
			if err := db.ReadTx(ctx, func(tx *sql.Tx) error {
				b, err := db.Wallet(tx, uid, store.Now())
				if err != nil {
					return err
				}
				result["budget"] = b
				if c.Server.ClusterWallet {
					rows, err := tx.Query("SELECT relay_name FROM cluster_sources WHERE relay_name IS NOT NULL AND synced_at>=?", store.Stamp(store.Now().Add(-store.GateTTL)))
					if err != nil {
						return err
					}
					defer rows.Close()
					fresh := map[string]bool{}
					for rows.Next() {
						var n string
						if err = rows.Scan(&n); err != nil {
							return err
						}
						fresh[n] = true
					}
					if err = rows.Err(); err != nil {
						return err
					}
					var stale []string
					for _, r := range c.Relays {
						if !r.Disabled && !fresh[r.Name] {
							stale = append(stale, r.Name)
						}
					}
					slices.Sort(stale)
					if len(stale) > 0 {
						result["stale_relays"] = stale
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	case "user credit":
		if len(args) != 5 {
			return usage
		}
		amount, err := strconv.ParseFloat(args[4], 64)
		if err != nil {
			return err
		}
		return db.AdjustCredit(ctx, name, args[3], amount)
	case "user budget":
		fields := map[string]any{}
		for i := 3; i < len(args); i += 2 {
			if i+1 >= len(args) || args[i] != "--cap" && args[i] != "--refill-amount" && args[i] != "--period-s" {
				return usage
			}
			key, value := args[i][2:], args[i+1]
			if _, ok := fields[key]; ok {
				return usage
			}
			fields[key] = nil
			if value == "default" {
				continue
			}
			if key == "period-s" {
				n, err := strconv.ParseInt(value, 10, 64)
				if err != nil || n <= 0 || n > math.MaxInt64/1000000000 {
					return errors.New("invalid budget period")
				}
				fields[key] = n
			} else {
				n, err := strconv.ParseFloat(value, 64)
				if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 1e-6 {
					return errors.New("invalid budget amount")
				}
				fields[key] = n
			}
		}
		return db.UpdateBudget(ctx, name, fields)
	case "user limits":
		fields := map[string]*int64{}
		for i := 3; i < len(args); i += 2 {
			if i+1 >= len(args) || args[i] != "--cpu" && args[i] != "--memory-mb" {
				return usage
			}
			key := args[i][2:]
			if _, ok := fields[key]; ok {
				return usage
			}
			fields[key] = nil
			if args[i+1] != "default" {
				n, err := strconv.ParseUint(args[i+1], 10, 63)
				if err != nil {
					return err
				}
				fields[key] = new(int64(n))
			}
		}
		return db.UpdateLimits(ctx, name, fields)
	case "user create":
		var q *int64
		var err error
		if len(args) == 5 && args[3] == "--quota" {
			q, err = quota(args[4])
			if err != nil {
				return err
			}
		} else if len(args) != 3 {
			return usage
		}
		id, err := db.CreateUser(ctx, name, q, files.Prepare)
		if err == nil {
			fmt.Println(id)
		}
		return err
	case "user enable", "user disable":
		if len(args) != 3 {
			return usage
		}
		return db.Disable(ctx, name, args[1] == "disable")
	case "key create":
		desc := ""
		if len(args) == 5 && args[3] == "--desc" {
			desc = args[4]
		} else if len(args) != 3 {
			return usage
		}
		token, err := db.CreateKey(ctx, name, desc)
		if err == nil {
			fmt.Println(token)
		}
		return err
	case "key revoke":
		if len(args) != 3 {
			return usage
		}
		return db.Revoke(ctx, name)
	case "key list":
		if len(args) != 3 {
			return usage
		}
		rows, err := db.ReadDB().QueryContext(ctx, `SELECT key_id,key_prefix,coalesce(description,''),api_keys.created_at,coalesce(revoked_at,'active')
 FROM api_keys JOIN users USING(user_id) WHERE username=? ORDER BY api_keys.created_at`, name)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, prefix, desc, created, state string
			if err = rows.Scan(&id, &prefix, &desc, &created, &state); err != nil {
				return err
			}
			fmt.Printf("%s %s %q %s %s\n", id, prefix, desc, created, state)
		}
		return rows.Err()
	case "quota set":
		if len(args) != 4 {
			return usage
		}
		q, err := quota(args[3])
		if err != nil {
			return err
		}
		return db.Quota(ctx, name, q)
	}
	return usage
}

func status(ctx context.Context, c config.Config, db *store.Store) error {
	var users, pending, queued, running, trash int
	var mode string
	if err := db.ReadDB().QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT (SELECT count(*) FROM users),(SELECT count(*) FROM pending_fs_ops),
 count(*) FILTER(WHERE state='queued'),count(*) FILTER(WHERE state='running') FROM tasks WHERE is_deleted=0`).Scan(&users, &pending, &queued, &running); err != nil {
		return err
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(c.Server.DataRoot, &disk); err != nil {
		return err
	}
	dirs, err := os.ReadDir(filepath.Join(c.Server.DataRoot, "users"))
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(c.Server.DataRoot, "users", d.Name(), "_internal", "trash"))
		if err != nil {
			return err
		}
		trash += len(entries)
	}
	d, err := store.ReadDrain(ctx, db.ReadDB())
	if err != nil {
		return err
	}
	fmt.Printf("instance_id=%s users=%d journal_mode=%s pending_fs_ops=%d isolation=%s sandbox_verified=false free_bytes=%d queued=%d running=%d active_tasks=%d trash=%d draining=%t", db.InstanceID, users, mode, pending, c.Backend.Isolation, disk.Bavail*uint64(disk.Bsize), queued, running, queued+running, trash, d.Draining)
	if d.Reason != "" {
		fmt.Printf(" drain_reason=%q", d.Reason)
	}
	fmt.Println()
	return nil
}
