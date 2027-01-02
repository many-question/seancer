package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

func (s *Files) capacity(tx *sql.Tx, uid, name string, b proto.StorageUsage) (int64, bool, error) {
	var credit int64
	var pinned bool
	err := tx.QueryRow(`SELECT d.size_bytes,b.active_pin_count>0 FROM data_files d
 JOIN pinned_blobs b USING(user_id,blob_id) WHERE d.user_id=? AND d.name=?`, uid, name).Scan(&credit, &pinned)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if pinned {
		credit = 0
	}
	return b.QuotaBytes - (b.UsedBytes - credit), pinned, err
}

func (s *Files) stage(r *os.Root, o *operation, f *proto.File, body io.Reader, budget int64) error {
	if budget < 0 {
		return Full
	}
	tmp, err := r.OpenFile(o.tmp(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer tmp.Close()
	h := sha256.New()
	upload := s.maxUpload.Load()
	limit := min(upload, budget)
	f.SizeBytes, err = io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, limit))
	if err != nil {
		return err
	}
	if f.SizeBytes == limit {
		var extra [1]byte
		if _, err = io.ReadFull(body, extra[:]); err == nil {
			if limit == upload {
				return TooLarge
			}
			return Full
		} else if err != io.EOF {
			return err
		}
	}
	f.SHA256 = hex.EncodeToString(h.Sum(nil))
	if err = tmp.Chmod(0444); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	fi, err := tmp.Stat()
	if err != nil {
		return err
	}
	o.Inode = inode(fi)
	return syncDir(r, "_internal/tmp")
}

func (s *Files) Put(ctx context.Context, uid, name string, body io.Reader) (proto.File, bool, error) {
	f := proto.File{Path: name}
	if !simple(name) {
		return f, false, Invalid
	}
	id, err := idgen.Operation()
	if err != nil {
		return f, false, err
	}
	o := operation{ID: id, UID: uid, Kind: "put_replace", Target: "home/data/" + name}
	r, err := s.user(uid)
	if err != nil {
		return f, false, err
	}
	defer r.Close()
	var budget int64
	err = s.db.ReadTx(ctx, func(tx *sql.Tx) error {
		b, err := s.db.Occupancy(tx, uid)
		if err != nil {
			return err
		}
		budget, _, err = s.capacity(tx, uid, name, b)
		return err
	})
	if err != nil {
		return f, false, err
	}
	// A failed COMMIT may have reached disk. Once commit is attempted,
	// leave the stage for replay unless the transaction definitely rolled back.
	s.uploads.Store(id, true)
	defer s.uploads.Delete(id)
	keep := false
	defer func() {
		if !keep {
			r.Remove(o.tmp())
			r.Remove(o.bak())
		}
	}()
	if err = s.stage(r, &o, &f, body, budget); err != nil {
		return f, false, err
	}
	unlock, err := s.lock(ctx, uid)
	if err != nil {
		return f, false, err
	}
	defer unlock()
	old, err := checked(r, o.Target)
	created := errors.Is(err, fs.ErrNotExist)
	if !created {
		if err != nil {
			return f, false, err
		}
		if !old.Mode().IsRegular() {
			return f, false, Invalid
		}
		o.OldInode = inode(old)
		if err = r.Link(o.Target, o.bak()); err != nil {
			return f, false, err
		}
		if err = syncDir(r, "_internal/stage"); err != nil {
			return f, false, err
		}
	}
	err = s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		f.ModifiedAt = store.Now()
		b, err := s.db.Settle(tx, uid, f.ModifiedAt)
		if err != nil {
			return err
		}
		room, pin, err := s.capacity(tx, uid, name, b)
		if err != nil {
			return err
		}
		if f.SizeBytes > room {
			return Full
		}
		o.Pinned = pin
		if !created {
			if err = removeData(tx, uid, name, o.OldInode); err != nil {
				return err
			}
		}
		blob := "blob_" + id
		if _, err = tx.Exec(`INSERT INTO pinned_blobs(blob_id,user_id,fs_inode_key,size_bytes,sha256,visible_refs)
 VALUES(?,?,?,?,?,1)`, blob, uid, o.Inode, f.SizeBytes, f.SHA256); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO data_files(user_id,name,blob_id,size_bytes,sha256,modified_at) VALUES(?,?,?,?,?,?)", uid, name, blob, f.SizeBytes, f.SHA256, store.Stamp(f.ModifiedAt)); err != nil {
			return err
		}
		if err = o.record(tx); err != nil {
			return err
		}
		if s.checkpoint != nil {
			s.checkpoint("before")
		}
		keep = true
		return nil
	})
	if err != nil {
		return f, false, err
	}
	return f, created, s.finish(o, r)
}
