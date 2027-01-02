package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/many-question/seancer/internal/idgen"
)

type cacheEntry struct {
	ready chan struct{}
	refs  int
	size  int64
	used  time.Time
	err   error
}
type cacheKey struct{ uid, sha string }
type Cache struct {
	files   *Files
	limits  UnpackLimits
	mu      sync.Mutex
	entries map[cacheKey]*cacheEntry
}

func (c *Cache) SetLimits(limits UnpackLimits) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limits.Single <= 0 {
		limits.Single = limits.Bytes
	}
	c.limits = limits
}

func (s *Files) NewCache(limits UnpackLimits) *Cache {
	if limits.Single <= 0 {
		limits.Single = limits.Bytes
	}
	return &Cache{files: s, limits: limits, entries: make(map[cacheKey]*cacheEntry)}
}

// Acquire validates the optional entry and returns the unpacked root. Release the returned
// lease only after the task no longer has access to its workspace.
func (c *Cache) Acquire(uid, name string, f *os.File, entry *string) (string, func(), error) {
	if !simple(uid) || !archive(name) || entry != nil && !valid(*entry) {
		return "", nil, InvalidInput
	}
	fi, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	sum, err := digest(f, fi.Size())
	if err != nil {
		return "", nil, err
	}
	k := cacheKey{uid, sum}
	c.mu.Lock()
	e, exists := c.entries[k]
	if !exists {
		e = &cacheEntry{ready: make(chan struct{})}
		c.entries[k] = e
	}
	e.refs++
	c.mu.Unlock()
	if !exists {
		e.size, e.err = c.populate(k, name, f, fi.Size())
		close(e.ready)
	} else {
		<-e.ready
	}
	release := sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		e.refs--
		e.used = time.Now()
		if e.err != nil && e.refs == 0 {
			delete(c.entries, k)
		}
	})
	if e.err != nil {
		release()
		return "", nil, e.err
	}
	dir := filepath.Join(c.files.root, "users", uid, "_internal/unpacked", sum)
	if entry != nil {
		r, err := os.OpenRoot(dir)
		if err == nil {
			_, err = r.Stat(*entry)
			r.Close()
		}
		if err != nil {
			release()
			return "", nil, fmt.Errorf("%w: missing or unsafe archive entry", InvalidInput)
		}
	}
	return dir, release, nil
}

func treeSize(r *os.Root, target string) (int64, error) {
	var n int64
	err := fs.WalkDir(r.FS(), target, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err == nil {
			n += info.Size()
		}
		return err
	})
	return n, err
}

func (c *Cache) populate(k cacheKey, name string, f *os.File, size int64) (int64, error) {
	r, err := c.files.user(k.uid)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	target := "_internal/unpacked/" + k.sha
	if fi, err := r.Lstat(target); err == nil && fi.IsDir() {
		return treeSize(r, target)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, InvalidInput
	}
	id, err := idgen.Operation()
	if err != nil {
		return 0, err
	}
	// Changing a directory's parent requires write access to its ".."
	// entry on Linux. Publish sealed 0555 trees within one parent.
	tmp := "_internal/unpacked/.stage_" + id
	if err = r.Mkdir(tmp, 0700); err != nil {
		return 0, err
	}
	defer removeTree(r, tmp)
	sub, err := r.OpenRoot(tmp)
	if err != nil {
		return 0, err
	}
	defer sub.Close()
	c.mu.Lock()
	limits := c.limits
	c.mu.Unlock()
	n, err := extract(sub, name, f, size, limits)
	if err != nil {
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
			return 0, err
		}
		return 0, fmt.Errorf("%w: %v", InvalidInput, err)
	}
	if err = r.Rename(tmp, target); err != nil {
		return 0, err
	}
	return n, syncDir(r, "_internal/unpacked")
}

// EvictLRU detaches idle trees under the same mutex as lease acquisition.
// Recursive deletion happens outside that mutex.
func (c *Cache) EvictLRU(maxBytes int64) error {
	for {
		c.mu.Lock()
		var total int64
		var oldest *cacheEntry
		var key cacheKey
		for k, e := range c.entries {
			select {
			case <-e.ready:
			default:
				continue
			}
			total += e.size
			if e.refs == 0 && (oldest == nil || e.used.Before(oldest.used)) {
				key, oldest = k, e
			}
		}
		if total <= maxBytes || oldest == nil {
			c.mu.Unlock()
			return nil
		}
		r, err := c.files.user(key.uid)
		if err != nil {
			c.mu.Unlock()
			return err
		}
		id, err := idgen.Operation()
		trash := "_internal/trash/cache_" + id
		target := "_internal/unpacked/" + key.sha
		// Moving a sealed directory across parents updates its .. entry.
		if err == nil {
			err = r.Chmod(target, 0755)
		}
		if err == nil {
			err = r.Rename(target, trash)
			if err != nil {
				r.Chmod(target, 0555)
			}
		}
		if err == nil {
			delete(c.entries, key)
		}
		c.mu.Unlock()
		if err == nil {
			err = removeTree(r, trash)
		}
		r.Close()
		if err != nil {
			return err
		}
	}
}
