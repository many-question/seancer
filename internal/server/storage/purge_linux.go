package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"syscall"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

// Labels have arbitrary keys. Compare them as values, never JSON paths.
const MatchLabels = `NOT EXISTS (SELECT 1 FROM json_each(?) l WHERE NOT EXISTS
 (SELECT 1 FROM json_each(labels_json) t WHERE t.key=l.key AND t.value=l.value))`

func (s *Files) Purge(ctx context.Context, uid, labels string, targets []string, out *proto.PurgeResponse) error {
	unlock, err := s.lock(ctx, uid)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := s.user(uid)
	if err != nil {
		return err
	}
	defer r.Close()
	del := slices.Contains(targets, "tasks")
	data := slices.Contains(targets, "data")
	var ops []operation
	missing := false
	removed := map[string]bool{}
	shared := map[string]bool{}
	var keys []string
	collect := func(info fs.FileInfo) {
		if info.Sys().(*syscall.Stat_t).Nlink > 1 {
			shared[inode(info)] = true
		} else {
			keys = append(keys, inode(info))
		}
	}
	// The namespace lock also fences terminal settlement. The selection stays
	// stable through the transaction, including tasks canceled in phase one.
	const terminal = `user_id=? AND is_deleted=0 AND state IN ('failed','succeeded','canceled') AND ` + MatchLabels
	scan := func(query, kind string, args ...any) error {
		rows, err := s.db.ReadDB().QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name, key string
			var size int64
			if err = rows.Scan(&name, &size, &key); err != nil {
				return err
			}
			id, err := idgen.Operation()
			if err != nil {
				return err
			}
			o := operation{ID: id, UID: uid, Kind: kind, Target: "home/" + strings.TrimSuffix(name, "/")}
			fi, err := checked(r, o.Target)
			if kind != "delete_file" && errors.Is(err, fs.ErrNotExist) {
				missing = true
				removed[o.Target] = true
				if del {
					out.DeletedTasks++
				}
				out.DeletedBytes += size
				continue
			}
			if err != nil {
				return err
			}
			o.Inode = inode(fi)
			if kind == "delete_file" {
				if !fi.Mode().IsRegular() || o.Inode != key {
					return errors.New("data inode does not match database")
				}
				collect(fi)
			} else {
				if !fi.IsDir() {
					return Invalid
				}
				removed[o.Target] = true
				if err = walkOutputs(ctx, r, o.Target, "", func(_ string, info fs.FileInfo) error { collect(info); return nil }); err != nil {
					return err
				}
				if del {
					out.DeletedTasks++
				}
			}
			out.DeletedBytes += size
			ops = append(ops, o)
		}
		return rows.Err()
	}
	if del || slices.Contains(targets, "outputs") {
		kind := "clear_task_outputs"
		if del {
			kind = "delete_task_dir"
		}
		if err = scan("SELECT dir,visible_output_bytes,'' FROM tasks WHERE "+terminal, kind, uid, labels); err != nil {
			return err
		}
	}
	if data {
		if err = scan(`SELECT 'data/'||name,d.size_bytes,b.fs_inode_key FROM data_files d JOIN pinned_blobs b USING(user_id,blob_id) WHERE d.user_id=?`, "delete_file", uid); err != nil {
			return err
		}
	}
	if missing {
		if err = s.outputKeys(ctx, uid, shared); err != nil {
			return err
		}
	} else if len(ops) == 0 {
		return nil
	}
	// All deleted trees disappear together. Only surviving paths keep a
	// shared inode visible. detach separately checks surviving data_files.
	if len(shared) > 0 {
		err = walkVisible(ctx, r, "home", removed, func(_ string, info fs.FileInfo) error {
			delete(shared, inode(info))
			if len(shared) == 0 {
				return fs.SkipAll
			}
			return nil
		})
		if err != nil {
			return err
		}
		for key := range shared {
			keys = append(keys, key)
		}
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	err = s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.db.Settle(tx, uid, store.Now()); err != nil {
			return err
		}
		if len(removed) > 0 {
			if _, err := tx.Exec("UPDATE tasks SET visible_output_bytes=0,is_deleted=? WHERE "+terminal, del, uid, labels); err != nil {
				return err
			}
			if del {
				if err := tombstone(tx, uid); err != nil {
					return err
				}
			}
		}
		if data {
			if _, err := tx.Exec("DELETE FROM data_files WHERE user_id=?", uid); err != nil {
				return err
			}
		}
		if err := detach(tx, uid, "IN (SELECT value FROM json_each(?))", string(encoded)); err != nil {
			return err
		}
		for _, o := range ops {
			if err := o.record(tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, o := range ops {
		if err = s.apply(o); err != nil {
			return err
		}
	}
	return nil
}
