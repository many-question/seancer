package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/many-question/seancer/internal/server/store"
)

var (
	Invalid  = errors.New("invalid relative file path or directory operation")
	TooLarge = errors.New("file exceeds max_upload_bytes")
	Full     = errors.New("upload would exceed storage quota")
	Active   = errors.New("task has not reached a terminal state")
)

type Files struct {
	db         *store.Store
	root       string
	maxUpload  atomic.Int64
	locks      sync.Map
	uploads    sync.Map     // operation IDs registered before the stage is created
	checkpoint func(string) // optional crash-test probe
}

func New(db *store.Store, root string, maxUpload int64) *Files {
	s := &Files{db: db, root: root}
	s.SetUploadLimit(maxUpload)
	return s
}
func (s *Files) SetUploadLimit(limit int64) {
	s.maxUpload.Store(limit)
}

func syncDir(r *os.Root, dirs ...string) error {
	for _, dir := range dirs {
		f, err := r.Open(dir)
		if err != nil {
			return err
		}
		if err = errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Files) Identity() error {
	if err := os.MkdirAll(filepath.Join(s.root, "users"), 0700); err != nil {
		return err
	}
	r, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer r.Close()
	data, err := r.ReadFile("instance_id")
	if errors.Is(err, fs.ErrNotExist) {
		var tmp *os.File
		tmp, err = os.CreateTemp(s.root, ".instance-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.WriteString(s.db.InstanceID + "\n")
		if err = errors.Join(err, tmp.Chmod(0444), tmp.Sync(), tmp.Close()); err != nil {
			return err
		}
		if err = r.Link(filepath.Base(tmp.Name()), "instance_id"); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		data, err = r.ReadFile("instance_id")
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != s.db.InstanceID {
		return errors.New("instance_id differs from database")
	}
	return syncDir(r, ".")
}

func valid(p string) bool {
	if !fs.ValidPath(p) || p == "." || strings.Contains(p, "\\") || !utf8.ValidString(p) || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(p, "/") {
		if len(part) > 255 {
			return false
		}
	}
	return true
}

func simple(name string) bool { return valid(name) && !strings.Contains(name, "/") }

func (s *Files) user(uid string) (*os.Root, error) {
	if !simple(uid) {
		return nil, Invalid
	}
	return os.OpenRoot(filepath.Join(s.root, "users", uid))
}

func (s *Files) Prepare(uid string) error {
	if !simple(uid) {
		return Invalid
	}
	if err := os.MkdirAll(filepath.Join(s.root, "users", uid), 0700); err != nil {
		return err
	}
	r, err := s.user(uid)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, dir := range []string{"home/data", "_internal/tmp", "_internal/stage", "_internal/trash", "_internal/pinned", "_internal/unpacked", "_internal/runs"} {
		if err = r.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	if err = syncDir(r, "home", "_internal", "."); err != nil {
		return err
	}
	users, err := os.OpenRoot(filepath.Join(s.root, "users"))
	if err != nil {
		return err
	}
	defer users.Close()
	return syncDir(users, ".")
}

func inode(fi os.FileInfo) string {
	stat := fi.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}

func (s *Files) namespace(uid string) *sync.Mutex {
	v, _ := s.locks.LoadOrStore(uid, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// Namespace lock precedes all write transactions. A post-commit failure
// fences subsequent reads and writes until the pending intent is applied.
func (s *Files) lock(ctx context.Context, uid string) (func(), error) {
	mu := s.namespace(uid)
	mu.Lock()
	if err := s.replay(ctx, uid); err != nil {
		mu.Unlock()
		return nil, err
	}
	return mu.Unlock, nil
}

// Check every component, including the final one. os.Root additionally
// confines concurrent path resolution to the selected tree.
func checked(r *os.Root, p string) (os.FileInfo, error) {
	if !valid(p) {
		return nil, Invalid
	}
	var fi os.FileInfo
	var err error
	prefix := ""
	for part := range strings.SplitSeq(p, "/") {
		prefix += part
		fi, err = r.Lstat(prefix)
		if errors.Is(err, syscall.ENOTDIR) {
			return nil, fs.ErrNotExist
		}
		if err != nil {
			return nil, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil, Invalid
		}
		prefix += "/"
	}
	return fi, nil
}

func (s *Files) resolve(ctx context.Context, uid, p string) (string, string, error) {
	if !valid(p) {
		return "", "", Invalid
	}
	if simple(p) {
		var found int
		err := s.db.ReadDB().QueryRowContext(ctx, "SELECT 1 FROM data_files WHERE user_id=? AND name=?", uid, p).Scan(&found)
		return "data/" + p, "", err
	}
	parts := strings.SplitN(p, "/", 3)
	if parts[0] == "data" {
		return "", "", Invalid
	}
	var state string
	err := s.db.ReadDB().QueryRowContext(ctx, "SELECT state FROM tasks WHERE user_id=? AND kind=? AND task_id=? AND is_deleted=0", uid, parts[0], parts[1]).Scan(&state)
	return p, state, err
}

func (s *Files) Open(ctx context.Context, uid, p string) (*os.File, error) {
	unlock, err := s.lock(ctx, uid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	rel, _, err := s.resolve(ctx, uid, strings.TrimSuffix(p, "/"))
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(p, "/") {
		return nil, Invalid
	}
	home, err := os.OpenRoot(filepath.Join(s.root, "users", uid, "home"))
	if err != nil {
		return nil, err
	}
	defer home.Close()
	fi, err := checked(home, rel)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, Invalid
	}
	f, err := home.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(fi, actual) {
		f.Close()
		return nil, errors.Join(Invalid, err)
	}
	return f, nil
}
